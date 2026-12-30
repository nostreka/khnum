package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testProbeStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func awaitProbe(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for probe")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunnerReloadOutageAndRestart(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"db":"ok","queue":"down","extra":"hidden"}`)
	}))
	defer target.Close()
	source := filepath.Join(dir, "list")
	db := filepath.Join(dir, "worker.db")
	tokenPath := filepath.Join(dir, "token")
	token, err := generateRandomToken()
	if err != nil {
		t.Fatal(err)
	}
	if err = writeTokenFile(tokenPath, token); err != nil {
		t.Fatal(err)
	}
	list := fmt.Sprintf(`{"version":1,"runner":"west","revision":"a","checks":[{"id":"api","host":"node","installation":"prod","check":"health","url":%q,"expect_json":{"db":"ok","queue":"ok"},"response_fields":["db","queue"],"timeout":"1s","interval":"40ms","valid_for":"1m"}]}`, target.URL)
	write := func(data string) {
		t.Helper()
		if err := writePrivateFile(source, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	write(list)
	inbox, cfg, err := newProbeInbox([]byte(`{}`), source, tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	panel := testProbeStore(t, filepath.Join(dir, "panel.db"))
	srv, err := NewServer(cfg, panel, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	inbox.attach(srv)
	var offline atomic.Bool
	offline.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(503)
			return
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	defer server.Close()
	if _, _, err := srv.rechecks.Trigger("api", "test", nil); !errors.Is(err, errCheckNotRecheckable) {
		t.Fatalf("panel could recheck: %v", err)
	}
	r := runner{source: source, loaded: db + ".loaded.json", store: testProbeStore(t, db), origin: server.URL, token: token, allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}
	start := func() func() {
		child, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- r.run(child, 10*time.Millisecond) }()
		return func() {
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
	}
	latest := func(s *Store) CheckState {
		t.Helper()
		states, err := s.AllStates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return states["api"]
	}
	stop := start()
	awaitProbe(t, func() bool { return latest(r.store).LatestOutcome == "unexpected_body" })
	first := latest(r.store)
	if !latest(panel).LatestMeasuredAt.IsZero() {
		t.Fatal("offline panel has result")
	}
	write(strings.Replace(list, `"interval":"40ms"`, `"interval":"bad"`, 1))
	awaitProbe(t, func() bool { return latest(r.store).LatestMeasuredAt.After(first.LatestMeasuredAt) })
	stop()
	r.store.Close()
	saved, err := readProbeList(r.loaded)
	if err != nil || saved.Revision != "a" || saved.Checks[0].Interval != "40ms" {
		t.Fatalf("saved list: %+v %v", saved, err)
	}
	r.store = testProbeStore(t, db)
	write(strings.Replace(list, target.URL, "http://192.0.2.1", 1))
	if _, err := r.load(source); err == nil {
		t.Fatal("forbidden target accepted")
	}
	write(strings.Replace(list, `"timeout":"1s"`, `"allowed_cidrs":["0.0.0.0/0"],"timeout":"1s"`, 1))
	if _, err := r.load(source); err == nil {
		t.Fatal("check widened runner networks")
	}
	g, err := r.load(r.loaded)
	if err != nil {
		t.Fatal(err)
	}
	offline.Store(false)
	bad := r
	bad.token = "invalid"
	if _, err = bad.forward(ctx, g); err == nil {
		t.Fatal("wrong token accepted")
	}
	write(strings.Replace(list, target.URL, target.URL+"/other", 1))
	changed, err := r.load(source)
	if err != nil {
		t.Fatal(err)
	}
	// A changed definition cannot be submitted for the configured ID.
	other := r
	other.store = testProbeStore(t, filepath.Join(dir, "other.db"))
	NewScheduler(changed.cfg, other.store, nil).runOnce(ctx, changed.cfg.Checks[0])
	if _, err = other.forward(ctx, changed); err == nil {
		t.Fatal("substituted target accepted")
	}
	if !latest(panel).LatestMeasuredAt.IsZero() {
		t.Fatal("rejected batch updated panel")
	}
	if _, err = r.forward(ctx, g); err != nil {
		t.Fatal(err)
	}
	state := latest(panel)
	view := viewCheck(cfg.Checks[0], state, true, state.LatestValidUntil)
	if state.LatestOutcome != "unexpected_body" || state.LatestStatus != 200 || !state.ProblemOpen || view.Runner != "west" || view.Recheckable || view.Gap == nil || *view.Gap != "stale" || view.Latest.Fields["queue"] != "down" || len(view.Latest.Fields) != 2 || !state.LatestMeasuredAt.After(first.LatestMeasuredAt) {
		t.Fatalf("panel result: %+v", state)
	}
	count := func() int {
		var n int
		if err := panel.db.QueryRow("SELECT count(*) FROM observations").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	if before < 2 {
		t.Fatal("lost offline history")
	}
	if _, err = r.store.db.Exec("UPDATE probe_history SET delivered=0"); err != nil {
		t.Fatal(err)
	}
	if _, err = r.forward(ctx, g); err != nil || count() != before {
		t.Fatalf("replayed rows: %v", err)
	}
	write(`{"version":2}`)
	stop = start()
	defer stop()
	awaitProbe(t, func() bool { return latest(panel).LatestMeasuredAt.After(state.LatestMeasuredAt) })
	write(strings.Replace(list, `"revision":"a"`, `"revision":"b"`, 1))
	awaitProbe(t, func() bool { l, err := readProbeList(r.loaded); return err == nil && l.Revision == "b" })
}

func TestProbeHistoryUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(schemaSQL + `INSERT INTO observations(check_id,host,installation,service,check_name,source,revision,measured_at,received_at,valid_until,http_status,outcome,accepted) VALUES("old","","","","","","","","","",200,"ok",1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	store := testProbeStore(t, path)
	sample := Sample{CheckID: "new", MeasuredAt: time.Now(), ValidFor: time.Minute, Outcome: "ok"}
	if _, err = store.RecordSample(t.Context(), sample); err != nil {
		t.Fatal(err)
	}
	if _, err = store.db.Exec(`UPDATE sqlite_sequence SET seq=? WHERE name='observations'`, (historyLimit/256+1)*256-1); err != nil {
		t.Fatal(err)
	}
	sample.MeasuredAt = sample.MeasuredAt.Add(time.Second)
	if _, err = store.RecordSample(t.Context(), sample); err != nil {
		t.Fatal(err)
	}
	var count, old int
	if err = store.db.QueryRow(`SELECT count(*),min(id) FROM observations`).Scan(&count, &old); err != nil || count != 2 || old != 1 {
		t.Fatalf("retention: %d %d %v", count, old, err)
	}
}

func TestRunnerClockCorrection(t *testing.T) {
	ctx := t.Context()
	list := &probeList{Version: 1, Runner: "west", Revision: "a"}
	for _, id := range []string{"web", "api"} {
		list.Checks = append(list.Checks, CheckSpec{ID: id, Target: Target{Host: "node", Installation: "main", Check: id}, URL: "https://example.org/" + id, Statuses: []string{"204"}, Timeout: "1s", Interval: "1m", ValidFor: "3m"})
	}
	cfg, err := parsePanelConfig([]byte(`{}`), list)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token, err := generateRandomToken()
	if err != nil {
		t.Fatal(err)
	}
	panel := testProbeStore(t, ":memory:")
	srv, err := NewServer(cfg, panel, "", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	(&probeInbox{fixed: list, tokens: map[string]string{list.Runner: token}}).attach(srv)
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	r := runner{store: testProbeStore(t, ":memory:"), origin: server.URL, token: token}
	record := func(c CheckSpec, at time.Time) {
		t.Helper()
		result, err := r.store.RecordSample(ctx, Sample{CheckID: c.ID, Target: c.Target, Source: c.URL, Revision: c.revision, MeasuredAt: at, ReceivedAt: at, ValidFor: c.validForDur, Status: 204, Outcome: "ok"})
		if err != nil || !result.Accepted {
			t.Errorf("record %s: %+v %v", c.ID, result, err)
		}
	}
	record(cfg.Checks[0], now.Add(time.Hour))
	for _, c := range cfg.Checks {
		record(c, now)
	}
	if _, err := r.forward(ctx, &generation{list: list, cfg: cfg}); err != nil {
		t.Fatal(err)
	}
	states, err := panel.AllStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cfg.Checks {
		if !states[c.ID].LatestMeasuredAt.Equal(now) {
			t.Errorf("missing corrected result for %s", c.ID)
		}
	}
	var count int
	if err := panel.db.QueryRow("SELECT count(*) FROM observations").Scan(&count); err != nil || count != 2 {
		t.Fatalf("panel received %d observations: %v", count, err)
	}
}

func TestRunnerLocalModeAndLoadedFileMode(t *testing.T) {
	if code := runRunner([]string{"-list", "x", "-allow", "127.0.0.1/32", "-panel", "https://example.org"}); code != 2 {
		t.Fatalf("expected usage error when -token-file is missing, got %d", code)
	}
	if code := runRunner([]string{"-list", "x", "-allow", "127.0.0.1/32", "-token-file", "t"}); code != 2 {
		t.Fatalf("expected usage error when -panel is missing, got %d", code)
	}

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	dir := t.TempDir()
	source := filepath.Join(dir, "probes.json")
	dbPath := filepath.Join(dir, "runner.db")
	list := fmt.Sprintf(`{"version":1,"runner":"wepwawet","revision":"sha256:1","checks":[{"id":"route/a","host":"node","installation":"main","check":"route/a","url":%q,"statuses":["204"],"timeout":"1s","interval":"40ms","valid_for":"1m"}]}`, target.URL)
	if err := os.WriteFile(source, []byte(list), 0o644); err != nil {
		t.Fatal(err)
	}
	store := testProbeStore(t, dbPath)
	r := runner{
		source:  source,
		loaded:  dbPath + ".loaded.json",
		store:   store,
		allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.run(ctx, 20*time.Millisecond) }()
	defer func() { cancel(); <-done }()

	awaitProbe(t, func() bool {
		states, err := store.AllStates(t.Context())
		return err == nil && states["route/a"].LatestOutcome == "ok"
	})
	info, err := os.Stat(r.loaded)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o640 {
		t.Fatalf("loaded list mode = %04o, want 0640", mode)
	}
}
