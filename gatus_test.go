package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

const feed = "https://monitor.example.org/api/v1/endpoints/statuses"

var webBinding = GatusBinding{
	Key: "apps_web", CheckID: "web",
	Target:   Target{Host: "edge-01", Installation: "edge-01-a", Service: "web", Check: "readiness"},
	ValidFor: time.Minute,
}

func TestGatusSnapshot(t *testing.T) {
	received := time.Date(2026, 1, 1, 12, 0, 10, 0, time.UTC)
	disks := GatusBinding{Key: "hosts_storage", CheckID: "storage", Target: Target{Host: "db-01", Installation: "db-01-b", Service: "storage", Check: "disks"}, ValidFor: time.Minute}
	readings, err := ReadGatus([]byte(`[
 {"key":"hosts_storage","results":[{"timestamp":"2026-01-01T12:00:02Z","success":false}]},
 {"key":"apps_web","name":"web","results":[
 {"timestamp":"2026-01-01T13:00:00+01:00","success":true,"status":200,"duration":123},
 {"timestamp":"2026-01-01T11:59:55Z","success":false,"status":503}]}
 ]`), feed, received, []GatusBinding{webBinding, disks})
	if err != nil || len(readings) != 2 {
		t.Fatalf("readings %v, error %v", readings, err)
	}
	web, disk := readings[0].Sample, readings[1].Sample
	if web == nil || web.Target != webBinding.Target || web.Source != feed || web.CheckID != "web" || web.Status != 200 || web.Outcome != "ok" || !web.MeasuredAt.Equal(received.Add(-10*time.Second)) || !web.ReceivedAt.Equal(received) {
		t.Fatalf("web: %+v", web)
	}
	if disk == nil || disk.Target != disks.Target || disk.Outcome != "gatus_failed" || disk.Status != 0 {
		t.Fatalf("storage without details: %+v", disk)
	}
}

func TestGatusGaps(t *testing.T) {
	for _, tc := range []struct{ name, data, gap string }{
		{"empty", `[]`, "missing_endpoint"},
		{"different key", `[{"name":"web","key":"other_web"}]`, "missing_endpoint"},
		{"loaded", `[{"key":"apps_web"}]`, "no_results"},
		{"empty history", `[{"key":"apps_web","results":[]}]`, "no_results"},
		{"missing time", `[{"key":"apps_web","results":[{"success":true}]}]`, "invalid_result"},
		{"missing verdict", `[{"key":"apps_web","results":[{"timestamp":"2026-01-01T12:00:00Z","errors":["partial"]}]}]`, "invalid_result"},
		{"conflict", `[{"key":"apps_web","results":[{"timestamp":"2026-01-01T12:00:00Z","success":true},{"timestamp":"2026-01-01T12:00:00Z","success":false}]}]`, "ambiguous_result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadGatus([]byte(tc.data), feed, time.Now(), []GatusBinding{webBinding})
			if err != nil || len(got) != 1 || got[0].Sample != nil || got[0].Gap != tc.gap || got[0].Binding != webBinding {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestGatusInvalidFeedOrMapping(t *testing.T) {
	for _, data := range []string{"", "null", "{}", `[{"key":"apps_web"},{"key":"apps_web"}]`} {
		if _, err := ReadGatus([]byte(data), feed, time.Now(), []GatusBinding{webBinding}); err == nil {
			t.Errorf("accepted %q", data)
		}
	}
	other := webBinding
	other.Target.Host = "edge-02"
	other.CheckID = "alternate"
	if _, err := ReadGatus([]byte("[]"), feed, time.Now(), []GatusBinding{webBinding, other}); err == nil {
		t.Error("one key mapped to two checks")
	}
	other.Key = "apps_other"
	other.Target = webBinding.Target
	if _, err := ReadGatus([]byte("[]"), feed, time.Now(), []GatusBinding{webBinding, other}); err == nil {
		t.Error("two keys mapped to one target")
	}
	other.Target.Host = "edge-02"
	other.CheckID = webBinding.CheckID
	if _, err := ReadGatus([]byte("[]"), feed, time.Now(), []GatusBinding{webBinding, other}); err == nil {
		t.Error("two keys mapped to one check")
	}
}

func TestGatusStore(t *testing.T) {
	db, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	received := time.Date(2026, 1, 1, 12, 0, 10, 0, time.UTC)
	record := func(result, reason string) CheckState {
		t.Helper()
		got, err := ReadGatus([]byte(`[{"key":"apps_web","results":[`+result+`]}]`), feed, received, []GatusBinding{webBinding})
		if err != nil || len(got) != 1 || got[0].Sample == nil {
			t.Fatalf("%v %v", got, err)
		}
		r, err := db.RecordSample(ctx, *got[0].Sample)
		if err != nil || r.Accepted != (reason == "") || r.RejectReason != reason {
			t.Fatalf("%+v %v", r, err)
		}
		states, err := db.AllStates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return states["web"]
	}
	record(`{"timestamp":"2026-01-01T11:57:00Z","success":false}`, "")
	const old = `{"timestamp":"2026-01-01T11:58:00Z","success":true}`
	stale := record(old, "")
	if !stale.ProblemOpen || stale.ProblemOutcome != "gatus_failed" || !stale.LatestValidUntil.Equal(received.Add(-70*time.Second)) {
		t.Fatalf("stale: %+v", stale)
	}
	received = received.Add(time.Second)
	if !reflect.DeepEqual(record(old, "duplicate_sample"), stale) {
		t.Fatal("refetch refreshed state")
	}
	fresh := record(`{"timestamp":"2026-01-01T12:00:00Z","success":true}`, "")
	if fresh.ProblemOpen || fresh.LatestOutcome != "ok" {
		t.Fatalf("fresh: %+v", fresh)
	}
	if !reflect.DeepEqual(record(`{"timestamp":"2026-01-01T11:59:59Z","success":false}`, "late_sample"), fresh) {
		t.Fatal("late failure replaced current state")
	}
}

func TestGatusFeedConfigValidation(t *testing.T) {
	valid := `{
		"scopes": [{"id": "s", "name": "S", "checks": ["web-gatus"]}],
		"checks": [],
		"gatus_feeds": [{
			"url": "https://monitor.example.org/api/v1/endpoints/statuses",
			"timeout": "5s",
			"interval": "1m",
			"bindings": [{
				"id": "web-gatus",
				"key": "apps_web",
				"host": "edge-01",
				"installation": "edge-01-a",
				"service": "web",
				"check": "gatus",
				"valid_for": "3m"
			}]
		}]
	}`
	cfg, err := ParsePanelConfig([]byte(valid))
	if err != nil {
		t.Fatalf("valid config failed: %v", err)
	}
	spec, ok := cfg.Check("web-gatus")
	if !ok || !spec.fromGatus || spec.revision != "gatus:apps_web" {
		t.Fatalf("unexpected spec: %+v ok=%v", spec, ok)
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"query in url", `{"scopes":[{"id":"s","name":"S","checks":["w"]}],"checks":[],"gatus_feeds":[{"url":"https://monitor.example.org/api?x=1","timeout":"5s","interval":"1m","bindings":[{"id":"w","key":"k","host":"h","installation":"i","service":"svc","check":"c","valid_for":"3m"}]}]}`},
		{"empty bindings", `{"scopes":[{"id":"s","name":"S","checks":[]}],"checks":[],"gatus_feeds":[{"url":"https://monitor.example.org/api","timeout":"5s","interval":"1m","bindings":[]}]}`},
		{"duplicate key", `{"scopes":[{"id":"s","name":"S","checks":["a","b"]}],"checks":[],"gatus_feeds":[{"url":"https://monitor.example.org/api","timeout":"5s","interval":"1m","bindings":[{"id":"a","key":"k","host":"h1","installation":"i1","service":"s1","check":"c","valid_for":"3m"},{"id":"b","key":"k","host":"h2","installation":"i2","service":"s2","check":"c","valid_for":"3m"}]}]}`},
		{"duplicate check id with http check", `{"scopes":[{"id":"s","name":"S","checks":["dup"]}],"checks":[{"id":"dup","host":"h1","installation":"i1","service":"s1","check":"http","url":"https://app.example.org/health","expect":"ok","timeout":"1s","interval":"1m","valid_for":"3m"}],"gatus_feeds":[{"url":"https://monitor.example.org/api","timeout":"5s","interval":"1m","bindings":[{"id":"dup","key":"k","host":"h2","installation":"i2","service":"s2","check":"gatus","valid_for":"3m"}]}]}`},
		{"oversized max_body_bytes", `{"scopes":[{"id":"s","name":"S","checks":["w"]}],"checks":[],"gatus_feeds":[{"url":"https://monitor.example.org/api","timeout":"5s","interval":"1m","max_body_bytes":99999999,"bindings":[{"id":"w","key":"k","host":"h","installation":"i","service":"svc","check":"c","valid_for":"3m"}]}]}`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParsePanelConfig([]byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestGatusFeedSchedulerAndOverview(t *testing.T) {
	measuredWeb := time.Now().UTC().Add(-20 * time.Second).Truncate(time.Second)
	measuredDisk := time.Now().UTC().Add(-40 * time.Second).Truncate(time.Second)

	var failFeed atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failFeed.Load() {
			http.Error(w, "upstream down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[
			{"key":"apps_web","results":[{"timestamp":%q,"success":true,"status":200}]},
			{"key":"hosts_storage","results":[{"timestamp":%q,"success":false}]}
		]`, measuredWeb.Format(time.RFC3339), measuredDisk.Format(time.RFC3339))
	}))
	defer ts.Close()

	rawCfg := fmt.Sprintf(`{
		"scopes": [{"id": "pilot", "name": "Pilot", "checks": ["web-gatus", "disk-gatus", "missing-gatus"]}],
		"checks": [],
		"gatus_feeds": [{
			"url": %q,
			"timeout": "2s",
			"interval": "1m",
			"bindings": [
				{"id": "web-gatus", "key": "apps_web", "host": "edge-01", "installation": "edge-01-a", "service": "web", "check": "gatus", "valid_for": "3m"},
				{"id": "disk-gatus", "key": "hosts_storage", "host": "db-01", "installation": "db-01-a", "service": "storage", "check": "disks", "valid_for": "15m"},
				{"id": "missing-gatus", "key": "apps_missing", "host": "edge-02", "installation": "edge-02-a", "service": "worker", "check": "gatus", "valid_for": "3m"}
			]
		}]
	}`, ts.URL)

	cfg, err := ParsePanelConfig([]byte(rawCfg))
	if err != nil {
		t.Fatalf("ParsePanelConfig: %v", err)
	}
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	sched := NewScheduler(cfg, store, nil)
	sched.runGatusOnce(t.Context(), cfg.GatusFeeds[0])

	srv, err := NewServer(cfg, store, "test-token", nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	getOverview := func() ScopeOverview {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/overview?scope=pilot", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("overview status %d: %s", rec.Code, rec.Body.String())
		}
		var ov ScopeOverview
		if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
			t.Fatalf("decode overview: %v", err)
		}
		return ov
	}

	ov := getOverview()
	if ov.Verdict != "degraded" || ov.Counts.Required != 3 || ov.Counts.Problems != 1 || ov.Counts.Gaps != 1 {
		t.Fatalf("unexpected overview counts/verdict: %+v", ov.Counts)
	}
	byID := map[string]CheckView{}
	for _, c := range ov.Checks {
		byID[c.ID] = c
	}
	web := byID["web-gatus"]
	if web.Recheckable || web.Gap != nil || web.Latest == nil || web.Latest.Outcome != "ok" || web.Latest.HTTPStatus != 200 || !web.Latest.MeasuredAt.Equal(measuredWeb) {
		t.Fatalf("unexpected web-gatus view: %+v", web)
	}
	disk := byID["disk-gatus"]
	if disk.Recheckable || disk.Problem == nil || disk.Problem.Outcome != "gatus_failed" || !disk.Latest.MeasuredAt.Equal(measuredDisk) {
		t.Fatalf("unexpected disk-gatus view: %+v", disk)
	}
	missing := byID["missing-gatus"]
	if missing.Gap == nil || *missing.Gap != "unreachable" || missing.Latest == nil || missing.Latest.Outcome != "gatus_missing_endpoint" {
		t.Fatalf("unexpected missing-gatus view: %+v", missing)
	}

	// On-demand recheck must be rejected for read-only Gatus checks.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(`{"check_id":"web-gatus"}`))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for Gatus recheck, got %d: %s", rec.Code, rec.Body.String())
	}

	// Feed outage marks checks unreachable while preserving last confirmed failure.
	failFeed.Store(true)
	sched.runGatusOnce(t.Context(), cfg.GatusFeeds[0])
	ov2 := getOverview()
	byID2 := map[string]CheckView{}
	for _, c := range ov2.Checks {
		byID2[c.ID] = c
	}
	disk2 := byID2["disk-gatus"]
	if disk2.Gap == nil || *disk2.Gap != "unreachable" || disk2.Problem == nil || disk2.Problem.Outcome != "gatus_failed" || disk2.LastConfirmed == nil || disk2.LastConfirmed.Outcome != "gatus_failed" {
		t.Fatalf("feed outage lost last confirmed failure: %+v", disk2)
	}
}

func TestGatusFeedRecoveryAfterGap(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	tInitial := now.Add(-40 * time.Second)
	tFailureBeforeGap := now.Add(-10 * time.Second)
	tExpired := now.Add(-5 * time.Minute)

	var payload atomic.Value
	payload.Store(fmt.Sprintf(`[
		{"key":"apps_web","results":[{"timestamp":%q,"success":true,"status":200}]},
		{"key":"hosts_storage","results":[{"timestamp":%q,"success":true,"status":200}]},
		{"key":"apps_stale","results":[{"timestamp":%q,"success":true,"status":200}]}
	]`, tInitial.Format(time.RFC3339), tInitial.Format(time.RFC3339), tExpired.Format(time.RFC3339)))

	var failFeed atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failFeed.Load() {
			http.Error(w, "upstream down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload.Load().(string)))
	}))
	defer ts.Close()

	rawCfg := fmt.Sprintf(`{
		"scopes": [{"id": "pilot", "name": "Pilot", "checks": ["web-gatus", "disk-gatus", "stale-gatus"]}],
		"checks": [],
		"gatus_feeds": [{
			"url": %q,
			"timeout": "2s",
			"interval": "1m",
			"bindings": [
				{"id": "web-gatus", "key": "apps_web", "host": "edge-01", "installation": "edge-01-a", "service": "web", "check": "gatus", "valid_for": "3m"},
				{"id": "disk-gatus", "key": "hosts_storage", "host": "db-01", "installation": "db-01-a", "service": "storage", "check": "disks", "valid_for": "15m"},
				{"id": "stale-gatus", "key": "apps_stale", "host": "edge-02", "installation": "edge-02-a", "service": "worker", "check": "gatus", "valid_for": "1m"}
			]
		}]
	}`, ts.URL)

	cfg, err := ParsePanelConfig([]byte(rawCfg))
	if err != nil {
		t.Fatalf("ParsePanelConfig: %v", err)
	}
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	sched := NewScheduler(cfg, store, nil)

	// 1. Initial healthy poll.
	sched.runGatusOnce(t.Context(), cfg.GatusFeeds[0])
	states1, err := store.AllStates(t.Context())
	if err != nil {
		t.Fatalf("AllStates: %v", err)
	}
	initialWebValidUntil := states1["web-gatus"].LatestValidUntil

	// 2. Feed outage records a gap with poll time (now).
	failFeed.Store(true)
	sched.runGatusOnce(t.Context(), cfg.GatusFeeds[0])
	statesGap, err := store.AllStates(t.Context())
	if err != nil {
		t.Fatalf("AllStates after gap: %v", err)
	}
	ovGap, err := EvaluateScope(cfg, "pilot", statesGap, time.Now().UTC())
	if err != nil {
		t.Fatalf("EvaluateScope after gap: %v", err)
	}
	for _, c := range ovGap.Checks {
		if c.Gap == nil || *c.Gap != "unreachable" {
			t.Fatalf("expected unreachable gap for %s, got %+v", c.ID, c.Gap)
		}
	}

	// 3. Feed recovers with:
	//    - disk-gatus: failure measured before the outage poll (must open problem and clear gap)
	//    - web-gatus: same sample confirmed before the outage (must clear gap with unchanged valid_until)
	//    - stale-gatus: already expired sample (must clear unreachable and show stale)
	payload.Store(fmt.Sprintf(`[
		{"key":"apps_web","results":[{"timestamp":%q,"success":true,"status":200}]},
		{"key":"hosts_storage","results":[{"timestamp":%q,"success":false}]},
		{"key":"apps_stale","results":[{"timestamp":%q,"success":true,"status":200}]}
	]`, tInitial.Format(time.RFC3339), tFailureBeforeGap.Format(time.RFC3339), tExpired.Format(time.RFC3339)))
	failFeed.Store(false)
	sched.runGatusOnce(t.Context(), cfg.GatusFeeds[0])

	statesRec, err := store.AllStates(t.Context())
	if err != nil {
		t.Fatalf("AllStates after recovery: %v", err)
	}
	ovRec, err := EvaluateScope(cfg, "pilot", statesRec, time.Now().UTC())
	if err != nil {
		t.Fatalf("EvaluateScope after recovery: %v", err)
	}
	byID := map[string]CheckView{}
	for _, c := range ovRec.Checks {
		byID[c.ID] = c
	}

	disk := byID["disk-gatus"]
	if disk.Gap != nil || disk.Problem == nil || disk.Problem.Outcome != "gatus_failed" || !disk.Latest.MeasuredAt.Equal(tFailureBeforeGap) {
		t.Fatalf("disk-gatus did not recover with pre-gap failure: %+v", disk)
	}

	web := byID["web-gatus"]
	if web.Gap != nil || web.Latest == nil || web.Latest.Outcome != "ok" || !web.Latest.ValidUntil.Equal(initialWebValidUntil) {
		t.Fatalf("web-gatus did not clear gap with unchanged valid_until: %+v (want valid_until=%v)", web, initialWebValidUntil)
	}

	stale := byID["stale-gatus"]
	if stale.Gap == nil || *stale.Gap != "stale" || stale.Latest == nil || !stale.Latest.MeasuredAt.Equal(tExpired) {
		t.Fatalf("stale-gatus did not report stale after recovery: %+v", stale)
	}

	// 4. Older sample than LastConfirmedAt is still rejected as late_sample even after a gap.
	failFeed.Store(true)
	sched.runGatusOnce(t.Context(), cfg.GatusFeeds[0])
	res, err := store.RecordSample(t.Context(), Sample{
		CheckID:    "disk-gatus",
		Target:     cfg.GatusFeeds[0].bindings[1].Target,
		Source:     ts.URL,
		Revision:   "gatus:hosts_storage",
		MeasuredAt: tInitial, // older than tFailureBeforeGap
		ReceivedAt: time.Now().UTC(),
		ValidFor:   15 * time.Minute,
		Outcome:    "ok",
	})
	if err != nil || res.Accepted || res.RejectReason != "late_sample" {
		t.Fatalf("expected late_sample for sample older than LastConfirmedAt, got %+v err=%v", res, err)
	}
}
