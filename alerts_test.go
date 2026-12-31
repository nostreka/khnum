package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSignalIncidents(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "runner.db")
	now := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	var messages []string
	offline := false
	r := alertRule{ID: "job", Failures: 1, Successes: 2, Resolve: true, SignalFile: "job.token", silence: time.Hour, reminder: 3 * time.Hour}
	a := &alerts{Rules: []alertRule{r}, Email: &EmailSpec{}, now: func() time.Time { return now }, send: func(_ context.Context, _ EmailSpec, subject, body string) error {
		if offline {
			return errors.New("unavailable")
		}
		messages = append(messages, subject)
		return nil
	}}
	restart := func() {
		if a.db != nil {
			if err := a.db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		a.db = testProbeStore(t, path).db
		if err := initAlertStorage(a.db); err != nil {
			t.Fatal(err)
		}
	}
	tick := func(n int) {
		t.Helper()
		err := a.tick(ctx, a.Rules[0])
		if (err != nil) != offline || len(messages) != n {
			t.Fatalf("tick: %v, got %v, want %d messages", err, messages, n)
		}
	}
	signal := func(ok bool) {
		t.Helper()
		if err := a.signal(ctx, r.ID, now, ok); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	tick(0)
	now = now.Add(50 * time.Minute)
	restart()
	tick(0)
	now = now.Add(10 * time.Minute)
	tick(1)
	now = now.Add(time.Minute)
	signal(true)
	tick(1)
	now = now.Add(time.Hour)
	tick(1) // silence breaks the recovery streak
	signal(true)
	tick(1)
	now = now.Add(time.Minute)
	signal(true)
	tick(2)
	now = now.Add(time.Minute)
	signal(false)
	offline = true
	tick(2)
	restart()
	if !errors.Is(a.signal(ctx, r.ID, now, true), errSignalReplay) {
		t.Fatal("replayed success")
	}
	if !errors.Is(a.signal(ctx, r.ID, now.Add(-time.Hour), true), errSignalReplay) {
		t.Fatal("old success")
	}
	now = now.Add(time.Minute)
	signal(true)
	now = now.Add(time.Minute)
	signal(true)
	offline = false
	tick(3)
	restart()
	tick(4)
	tick(4)
	now = now.Add(time.Minute)
	signal(false)
	tick(5)
	a.Rules[0].Paused = true
	now = now.Add(4 * time.Hour)
	tick(5)
	restart()
	a.Rules[0].Paused = false
	tick(6)
	restart()
	tick(6)
	want := []string{"Khnum: job (no signal)", "Khnum: job (recovered)", "Khnum: job (failed)", "Khnum: job (recovered)", "Khnum: job (failed)", "Khnum: job (reminder: no signal)"}
	if !slices.Equal(messages, want) {
		t.Fatalf("got %v", messages)
	}
}

// Catches: an outage message that waits for the mail server and then quotes the
// healthy reading that followed.
func TestQueuedMessageKeepsItsReading(t *testing.T) {
	ctx := t.Context()
	db := testProbeStore(t, ":memory:").db
	// A queue from before readings were kept.
	for _, q := range []string{alertSchema, `INSERT INTO alert_queue(rule,kind,at) VALUES ('mail/disks','earlier','then')`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := initAlertStorage(db); err != nil {
		t.Fatal(err)
	}
	r := alertRule{ID: "disks", Failures: 1, Successes: 1, Resolve: true}
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	offline := true
	var bodies []string
	a := &alerts{db: db, Rules: []alertRule{r}, Email: &EmailSpec{}, now: func() time.Time { return now }, send: func(_ context.Context, _ EmailSpec, _, body string) error {
		if offline {
			return errors.New("unavailable")
		}
		bodies = append(bodies, body)
		return nil
	}}
	for _, reading := range []struct{ raid, reason string }{{"md1 degraded", "unexpected_body"}, {"ok", ""}} {
		now = now.Add(time.Minute)
		if err := a.update(ctx, r, func(s *alertState) (string, error) {
			s.Detail = fieldsText(map[string]string{"raid": reading.raid})
			return s.observe(r, now, reading.reason), nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := a.tick(ctx, r); err == nil && reading.reason != "" {
			t.Fatal("mail went out while the server was away")
		}
	}
	offline = false
	now = now.Add(time.Hour)
	for range 4 {
		if err := a.tick(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if len(bodies) != 3 || strings.Contains(bodies[0], "raid") || !strings.Contains(bodies[1], "raid: md1 degraded") || !strings.Contains(bodies[2], "raid: ok") {
		t.Fatalf("got %q", bodies)
	}
}

// Catches: a message that names a rule but not what is wrong or what to do.
func TestAlertMessage(t *testing.T) {
	r := alertRule{ID: "disks", Description: "Replace the drive."}
	got := r.message("unexpected_body", "Khnum: disks (unexpected_body)", "2030-01-10T12:00:00Z", fieldsText(map[string]string{"smart": "ok", "raid": "md1 degraded"}))
	want := "Khnum: disks (unexpected_body)\n2030-01-10T12:00:00Z\n\nraid: md1 degraded\nsmart: ok\n\nReplace the drive.\n"
	if got != want {
		t.Fatalf("got %q", got)
	}
	if got := r.message(recovered, "Khnum: disks (recovered)", "2030-01-10T12:05:00Z", "raid: ok"); strings.Contains(got, r.Description) {
		t.Fatalf("a recovery asks for a repair: %q", got)
	}
}

func TestAlertGates(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var roots, children, independent int
	status := "ok"
	bad := true
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			roots++
			fmt.Fprintf(w, `{"status":%q,"jobs":[]}`, status)
		case "/child":
			children++
			if bad {
				w.WriteHeader(503)
			}
		case "/independent":
			independent++
		}
	}))
	defer target.Close()
	list := filepath.Join(dir, "list")
	var checks string
	for i, name := range []string{"root", "child", "independent"} {
		path := "/"
		if i != 0 {
			checks += ","
			path += name
		}
		checks += fmt.Sprintf(`{"id":%q,"host":"app","installation":"prod","check":%q,"url":%q,"statuses":["200"],"timeout":"1s","interval":"1m","valid_for":"3m"}`, name, name, target.URL+path)
	}
	if err := os.WriteFile(list, fmt.Appendf(nil, `{"version":1,"runner":"west","revision":"r1","checks":[%s]}`, checks), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "alerts")
	if err := os.WriteFile(file, []byte(`{"rules":[
 {"id":"available","check":"root","require":{"status":["ok"],"lists":["jobs"]},"failures":1,"successes":1,"resolve":true},
 {"id":"jobs","check":"root","when":{"status":["ok"]},"require":{"empty":["jobs"]},"failures":1,"successes":1},
 {"id":"dependent","gate":"root","when":{"status":["ok"]},"check":"child","failures":2,"successes":1,"resolve":true,"reminder":"1h"},
 {"id":"other","gate":"root","when":{"status":["ok","paused"]},"check":"independent","failures":1,"successes":1}
 ]}`), 0600); err != nil {
		t.Fatal(err)
	}
	store := testProbeStore(t, ":memory:")
	a, err := readAlerts(file, store)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a.now = func() time.Time { return now }
	var messages []string
	a.send = func(_ context.Context, _ EmailSpec, subject, body string) error {
		messages = append(messages, subject)
		return nil
	}
	r := runner{alerts: a, store: store, allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}
	g, err := r.load(list)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := NewScheduler(g.cfg, store, nil)
	scheduler.alerts = a
	cycle := func() {
		t.Helper()
		scheduler.runOnce(ctx, g.cfg.Checks[0])
		for _, rule := range a.Rules {
			if err := a.tick(ctx, rule); err != nil {
				t.Fatal(err)
			}
		}
	}
	cycle()
	cycle()
	if len(messages) != 0 {
		t.Fatal("comparison sent mail")
	}
	a.Email = &EmailSpec{}
	cycle()
	cycle()
	status = "paused"
	now = now.Add(2 * time.Hour)
	cycle()
	cycle()
	if roots != 6 || children != 4 || independent != 6 {
		t.Fatalf("requests %d %d %d", roots, children, independent)
	}
	bad = false
	status = "ok"
	cycle()
	want := []string{"Khnum: dependent (unexpected_status)", "Khnum: available (condition failed)", "Khnum: available (recovered)", "Khnum: dependent (recovered)"}
	if !slices.Equal(messages, want) {
		t.Fatalf("got %v", messages)
	}
}
func TestSignalModesAndRestartGap(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "alerts")
	tokenPath := filepath.Join(dir, "token")
	token, err := generateRandomToken()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(tokenPath, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"listen":"127.0.0.1:0","rules":[{"id":"job","failures":1,"successes":1,"silence":"1h","resolve":true,"signal_token_file":%q}]}`, tokenPath)
	if err = os.WriteFile(file, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := readAlerts(file, testProbeStore(t, ":memory:"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	a.now = func() time.Time { return now }
	h := signalHandler(a.tokens, a.now, a.signal)
	post := func(at time.Time, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/signals/v1/job", strings.NewReader(fmt.Sprintf(`{"measured_at":%q,"success":true}`, at.Format(time.RFC3339Nano))))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("got %d, want %d", w.Code, want)
		}
	}
	post(now.Add(-2*time.Hour), 409)
	post(now, 204)
	a.Email = &EmailSpec{}
	post(now, 409)
	now = now.Add(2 * time.Hour)
	post(now, 204) // a fresh result arrives before the first timer tick
	var got []string
	a.send = func(_ context.Context, _ EmailSpec, subject, body string) error {
		got = append(got, subject)
		return nil
	}
	for range 3 {
		if err := a.tick(t.Context(), a.Rules[0]); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(got, []string{"Khnum: job (no signal)", "Khnum: job (recovered)"}) {
		t.Fatalf("unexpected notifications %v", got)
	}
}
func TestSharedMailBackoff(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := &alerts{db: testProbeStore(t, ":memory:").db, Email: &EmailSpec{}, now: func() time.Time { return now }}
	if err := initAlertStorage(a.db); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "quiet"} {
		r := alertRule{ID: id, SignalFile: id, Failures: 1, Successes: 1, Resolve: true, silence: 48 * time.Hour}
		if id == "quiet" {
			r.silence = 30 * time.Second
		}
		a.Rules = append(a.Rules, r)
		if err := a.signal(ctx, id, now, id == "quiet"); err != nil {
			t.Fatal(err)
		}
	}
	failure := errors.New("mail unavailable")
	offline := true
	attempts := 0
	var sent []string
	a.send = func(_ context.Context, _ EmailSpec, subject, body string) error {
		attempts++
		if offline {
			return failure
		}
		sent = append(sent, subject)
		return nil
	}
	tick := func(want int) {
		t.Helper()
		for _, r := range a.Rules {
			if err := a.tick(ctx, r); err != nil && !errors.Is(err, failure) {
				t.Fatal(err)
			}
		}
		if attempts != want {
			t.Fatalf("%v: got %d attempts, want %d", now, attempts, want)
		}
	}
	tick(1)
	for i, minutes := range []int{1, 2, 4, 8, 16, 30, 30} {
		now = now.Add(time.Duration(minutes)*time.Minute - 2*time.Second)
		tick(i + 1)
		if i == 0 {
			var n int
			if err := a.db.QueryRow("SELECT count(*) FROM alert_queue WHERE kind='no signal'").Scan(&n); err != nil || n != 1 {
				t.Fatalf("queued silence: %d, %v", n, err)
			}
			if err := a.signal(ctx, "a", now, true); err != nil {
				t.Fatal(err)
			}
		}
		now = now.Add(2 * time.Second)
		tick(i + 2)
	}
	// After 91 minutes, another 44 half-hour intervals reach minute
	// 1411. No further attempt is due during the first day.
	for i := range 44 {
		now = now.Add(30 * time.Minute)
		tick(9 + i)
	}
	offline = false
	now = now.Add(29 * time.Minute)
	tick(52)
	now = now.Add(time.Minute)
	tick(55)
	tick(56)
	want := []string{"Khnum: a (failed)", "Khnum: b (failed)", "Khnum: quiet (no signal)", "Khnum: a (recovered)"}
	if !slices.Equal(sent, want) {
		t.Fatalf("got %v", sent)
	}
	offline = true
	if err := a.signal(ctx, "a", now, false); err != nil {
		t.Fatal(err)
	}
	tick(57)
	now = now.Add(time.Minute)
	tick(58) // first retry after a successful delivery
}

// Catches: a job that fails or falls silent without a trace in the panel, and a
// new list that forgets its last report.
func TestSignalAsCheck(t *testing.T) {
	ctx := t.Context()
	store := testProbeStore(t, ":memory:")
	now := time.Now().UTC().Truncate(time.Second)
	a := &alerts{db: store.db, store: store, now: func() time.Time { return now }, tokens: map[string]string{"import": "x"},
		Rules: []alertRule{{ID: "import", SignalFile: "f", silence: 9 * time.Hour, Failures: 1, Successes: 1}}}
	if err := initAlertStorage(a.db); err != nil {
		t.Fatal(err)
	}
	list := func(signal string) string {
		return fmt.Sprintf(`{"version":1,"runner":"west","revision":"a","checks":[{"id":"job","host":"h","installation":"i","service":"import","check":"import","url":%q,"valid_for":"9h"}]}`, signal)
	}
	load := func(data string) (*PanelConfig, error) {
		l, err := parseProbeList([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
		return parsePanelConfig([]byte(`{}`), l)
	}
	if cfg, err := load(list("signal:other")); err != nil || a.validate(cfg) == nil {
		t.Fatal("unknown signal accepted", err)
	}
	cfg, err := load(list("signal:import"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.validate(cfg); err != nil {
		t.Fatal(err)
	}
	want := func(state string) {
		t.Helper()
		states, err := store.AllStates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		st, found := states["job"]
		if got := readingState(viewCheck(cfg.Checks[0], st, found, now), st, now); got != state {
			t.Fatalf("got %s, want %s: %+v", got, state, st)
		}
	}
	if err := a.signal(ctx, "import", now, false); err != nil {
		t.Fatal(err)
	}
	want("unknown") // no list shows it yet
	if err := a.follow(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	want("failing")
	late := now
	now = now.Add(time.Hour)
	if err := a.signal(ctx, "import", now, true); err != nil {
		t.Fatal(err)
	}
	want("ok")
	if err := a.signal(ctx, "import", late, false); !errors.Is(err, errSignalReplay) {
		t.Fatal("replay:", err)
	}
	want("ok")
	now = now.Add(9 * time.Hour)
	want("unknown")
	for _, r := range []probeResult{{Outcome: "timeout"}, {Outcome: "ok", Status: 200}} {
		r.Measured = now
		if r.valid(cfg.Checks[0], now) {
			t.Errorf("panel accepts %+v for a signal", r)
		}
	}
	if !(probeResult{Outcome: "job_failed", Measured: now}).valid(cfg.Checks[0], now) {
		t.Error("panel refuses a reported failure")
	}
}

// Catches: a failure reported during a pause or in the other mode that a new
// list shows as a success, and an unknown outcome shown as either.
func TestLastReportSurvivesPauseAndMode(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, c := range []struct {
		name          string
		pause, mail   bool // while the last report arrives, and after it
		first, second bool
		forget        bool // state from before outcomes were kept
		want          string
	}{
		{name: "failure in a pause", pause: true, first: true, second: false, want: "failing"},
		{name: "success in a pause", pause: true, first: false, second: true, want: "ok"},
		{name: "failure before mail", mail: true, first: true, second: false, want: "failing"},
		{name: "failure after mail was prepared", pause: true, mail: true, first: true, second: false, want: "failing"},
		{name: "older state", first: true, second: true, forget: true, want: "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			store := testProbeStore(t, ":memory:")
			at := now
			rule := alertRule{ID: "import", SignalFile: "f", silence: 9 * time.Hour, Failures: 1, Successes: 1}
			a := &alerts{db: store.db, store: store, now: func() time.Time { return at }, Rules: []alertRule{rule}}
			if err := initAlertStorage(a.db); err != nil {
				t.Fatal(err)
			}
			if err := a.signal(ctx, "import", at, c.first); err != nil {
				t.Fatal(err)
			}
			if c.pause && c.mail {
				if _, err := a.db.Exec(`INSERT INTO alert_state SELECT 'mail/import', state FROM alert_state`); err != nil {
					t.Fatal(err)
				}
			}
			at = at.Add(time.Hour)
			a.Rules[0].Paused = c.pause
			if err := a.signal(ctx, "import", at, c.second); err != nil {
				t.Fatal(err)
			}
			a.Rules[0].Paused = false
			if c.mail {
				a.Email = &EmailSpec{}
			}
			if c.forget {
				if _, err := a.db.Exec(`UPDATE alert_state SET state=json_remove(state,'$.Reported')`); err != nil {
					t.Fatal(err)
				}
			}
			l, err := parseProbeList([]byte(`{"version":1,"runner":"west","revision":"a","checks":[{"id":"job","host":"h","installation":"i","check":"import","url":"signal:import","valid_for":"9h"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := parsePanelConfig([]byte(`{}`), l)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.follow(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			states, err := store.AllStates(ctx)
			if err != nil {
				t.Fatal(err)
			}
			st, found := states["job"]
			if got := readingState(viewCheck(cfg.Checks[0], st, found, at), st, at); got != c.want {
				t.Fatalf("got %s, want %s: %+v", got, c.want, st)
			}
		})
	}
}

func TestGateInList(t *testing.T) {
	check := func(id, gate string) string {
		return strings.Replace(routeJSON(id, "mail", "main"), "{", fmt.Sprintf(`{"gate":%q,`, gate), 1)
	}
	f := newInboxFixture(t)
	if _, err := f.send(routesJSON("a", check("root", ""), check("part", "root"))); err != nil {
		t.Fatal(err)
	}
	if _, got := f.checks("metrics-token"); got["part"].Gate != "root" || got["root"].Gate != "" {
		t.Fatalf("got %+v", got)
	}
	for _, gate := range []string{"part", "missing"} {
		l, err := parseProbeList([]byte(routesJSON("b", check("part", gate))))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parsePanelConfig([]byte(`{}`), l); err == nil {
			t.Errorf("gate %q accepted", gate)
		}
	}
}
