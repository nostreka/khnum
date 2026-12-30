package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func samplePanelJSON(baseURL string) []byte {
	cfg := PanelConfig{
		Scopes: []ScopeSpec{
			{
				ID:     "demo",
				Name:   "Demo scope",
				Checks: []string{"web-ok"},
				Unmonitored: []UnmonitoredItem{
					{Host: "app-02", Service: "mail", Reason: "no check configured"},
				},
			},
			{
				ID:     "empty",
				Name:   "Empty scope",
				Checks: []string{},
			},
		},
		Checks: []CheckSpec{
			{
				ID:       "web-ok",
				Target:   Target{Host: "edge-01", Installation: "edge-01-main", Service: "web", Check: "readiness"},
				URL:      baseURL + "/ok",
				Expect:   "ok",
				Timeout:  "1s",
				Interval: "5s",
				ValidFor: "30s",
			},
		},
	}
	data, _ := json.Marshal(cfg)
	return data
}

func TestParsePanelConfig(t *testing.T) {
	cfg, err := ParsePanelConfig(samplePanelJSON("http://127.0.0.1:8080"))
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if len(cfg.Scopes) != 2 || len(cfg.Checks) != 1 {
		t.Fatalf("unexpected counts: %+v", cfg)
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"no scopes", `{"scopes":[],"checks":[]}`},
		{"unknown check ref", `{"scopes":[{"id":"s","name":"S","checks":["missing"]}],"checks":[]}`},
		{"url with query", `{"scopes":[{"id":"s","name":"S","checks":["c"]}],"checks":[{"id":"c","host":"h","installation":"i","service":"s","check":"c","url":"http://127.0.0.1/ok?x=1","expect":"ok","timeout":"1s","interval":"5s","valid_for":"30s"}]}`},
		{"zero interval", `{"scopes":[{"id":"s","name":"S","checks":["c"]}],"checks":[{"id":"c","host":"h","installation":"i","service":"s","check":"c","url":"http://127.0.0.1/ok","expect":"ok","timeout":"1s","interval":"0s","valid_for":"30s"}]}`},
		{"unknown field", `{"scopes":[{"id":"s","name":"S","checks":[]}],"checks":[],"extra":true}`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParsePanelConfig([]byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestStoreFreshnessLateRefetchAndRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "khnum.db")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	cfg, err := ParsePanelConfig(samplePanelJSON("http://127.0.0.1:8080"))
	if err != nil {
		t.Fatalf("ParsePanelConfig: %v", err)
	}
	spec, _ := cfg.Check("web-ok")
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	// 1. Empty scope is never healthy.
	states, err := store.AllStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	emptyOv, err := EvaluateScope(cfg, "empty", states, t0)
	if err != nil {
		t.Fatal(err)
	}
	if emptyOv.Healthy || emptyOv.Verdict != "empty" {
		t.Fatalf("empty scope must not be healthy: %+v", emptyOv)
	}

	// 2. Never observed check is incomplete, not healthy.
	initOv, err := EvaluateScope(cfg, "demo", states, t0)
	if err != nil {
		t.Fatal(err)
	}
	if initOv.Healthy || initOv.Verdict != "incomplete" || initOv.Counts.Gaps != 1 || initOv.Counts.Current != 0 {
		t.Fatalf("never observed scope must be incomplete: %+v", initOv)
	}

	// 3. Fresh OK makes scope healthy while reporting unmonitored count separately.
	res, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: t0, ReceivedAt: t0.Add(time.Second), ValidFor: 30 * time.Second,
		Status: 200, Outcome: "ok",
	})
	if err != nil || !res.Accepted {
		t.Fatalf("RecordSample ok: res=%+v err=%v", res, err)
	}
	states, _ = store.AllStates(ctx)
	okOv, _ := EvaluateScope(cfg, "demo", states, t0.Add(10*time.Second))
	if !okOv.Healthy || okOv.Verdict != "healthy" || okOv.Counts.Current != 1 || okOv.Counts.Unmonitored != 1 {
		t.Fatalf("expected healthy scope with 1 unmonitored: %+v", okOv)
	}

	// 4. Stale sample (past valid_until) is NOT healthy.
	staleOv, _ := EvaluateScope(cfg, "demo", states, t0.Add(31*time.Second))
	if staleOv.Healthy || staleOv.Verdict != "incomplete" || staleOv.Counts.Gaps != 1 || *staleOv.Checks[0].Gap != "stale" {
		t.Fatalf("stale sample must not be healthy: %+v", staleOv)
	}

	// 5. Re-fetching the exact same sample (same measured_at, later received_at) must NOT refresh valid_until or make it green.
	refetchRes, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: t0, ReceivedAt: t0.Add(35 * time.Second), ValidFor: 30 * time.Second,
		Status: 200, Outcome: "ok",
	})
	if err != nil || refetchRes.Accepted || refetchRes.RejectReason != "duplicate_sample" {
		t.Fatalf("re-fetched sample must be rejected: res=%+v err=%v", refetchRes, err)
	}
	states, _ = store.AllStates(ctx)
	afterRefetchOv, _ := EvaluateScope(cfg, "demo", states, t0.Add(35*time.Second))
	if afterRefetchOv.Healthy || afterRefetchOv.Verdict != "incomplete" {
		t.Fatalf("re-fetched stale sample must not turn healthy: %+v", afterRefetchOv)
	}

	// 6. Confirmed failure (HTTP 502) opens a problem and counts as current while fresh.
	tFail := t0.Add(40 * time.Second)
	if _, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: tFail, ReceivedAt: tFail, ValidFor: 30 * time.Second,
		Status: 502, Outcome: "unexpected_status",
	}); err != nil {
		t.Fatal(err)
	}
	states, _ = store.AllStates(ctx)
	failOv, _ := EvaluateScope(cfg, "demo", states, tFail.Add(5*time.Second))
	if failOv.Healthy || failOv.Verdict != "degraded" || failOv.Counts.Problems != 1 || failOv.Counts.Current != 1 || failOv.Counts.Gaps != 0 {
		t.Fatalf("fresh 502 must be degraded, current=1, problems=1: %+v", failOv)
	}

	// 7. Late OK sample (older measured_at than tFail) must NOT overwrite failure or turn healthy.
	lateRes, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: t0.Add(38 * time.Second), ReceivedAt: tFail.Add(2 * time.Second), ValidFor: 30 * time.Second,
		Status: 200, Outcome: "ok",
	})
	if err != nil || lateRes.Accepted || lateRes.RejectReason != "late_sample" {
		t.Fatalf("late sample must be rejected: res=%+v err=%v", lateRes, err)
	}

	// 8. Restart (close + reopen SQLite) and lose the source (read_error):
	// last confirmed failure + timestamp and open problem must persist alongside unreachable gap.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer store.Close()

	tLost := tFail.Add(15 * time.Second)
	if _, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: tLost, ReceivedAt: tLost, ValidFor: 30 * time.Second,
		Status: 0, Outcome: "read_error",
	}); err != nil {
		t.Fatal(err)
	}
	states, _ = store.AllStates(ctx)
	lostOv, _ := EvaluateScope(cfg, "demo", states, tLost.Add(2*time.Second))
	if lostOv.Healthy || lostOv.Verdict != "degraded" || lostOv.Counts.Problems != 1 || lostOv.Counts.Gaps != 1 {
		t.Fatalf("after restart & source loss expected degraded with problem+gap: %+v", lostOv)
	}
	ch := lostOv.Checks[0]
	if ch.Problem == nil || !ch.Problem.OpenedAt.Equal(tFail) {
		t.Fatalf("problem opened_at not preserved across restart: %+v", ch.Problem)
	}
	if ch.LastConfirmed == nil || ch.LastConfirmed.Outcome != "unexpected_status" || ch.LastConfirmed.HTTPStatus != 502 || !ch.LastConfirmed.MeasuredAt.Equal(tFail) {
		t.Fatalf("last confirmed state/time not preserved across restart: %+v", ch.LastConfirmed)
	}
	if ch.Gap == nil || *ch.Gap != "unreachable" {
		t.Fatalf("expected unreachable gap: %+v", ch.Gap)
	}

	// 9. Newer fresh OK closes the open problem and restores healthy.
	tRecover := tLost.Add(10 * time.Second)
	if _, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: tRecover, ReceivedAt: tRecover, ValidFor: 30 * time.Second,
		Status: 200, Outcome: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	states, _ = store.AllStates(ctx)
	recOv, _ := EvaluateScope(cfg, "demo", states, tRecover.Add(time.Second))
	if !recOv.Healthy || recOv.Verdict != "healthy" || recOv.Counts.Problems != 0 || recOv.Counts.Gaps != 0 {
		t.Fatalf("expected recovery to healthy: %+v", recOv)
	}
}

func TestValidateLoopbackAddr(t *testing.T) {
	for _, good := range []string{"127.0.0.1:8090", "[::1]:8090", "localhost:8090", "127.0.0.2:0"} {
		if err := validateLoopbackAddr(good); err != nil {
			t.Errorf("expected loopback addr %q to be allowed, got %v", good, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:8090", "[::]:8090", ":8090", "192.168.1.10:8090", "example.com:8090", "127.0.0.1"} {
		if err := validateLoopbackAddr(bad); err == nil {
			t.Errorf("expected non-loopback addr %q to be rejected", bad)
		}
	}
}

func TestServerSecurityAndSession(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "khnum.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg, err := ParsePanelConfig(samplePanelJSON("http://127.0.0.1:8080"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(cfg, store, "test-secret-token", func() time.Time {
		return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Unauthenticated API returns 401.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/overview", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("missing security headers: %+v", rec.Header())
	}

	// Sign in via POST /session.
	loginReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/session", bytes.NewBufferString(`{"token":"test-secret-token"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("Origin", "http://127.0.0.1:8090")
	loginReq.Header.Set("Sec-Fetch-Site", "same-origin")
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	cookies := loginRec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != sessionCookieName || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected session cookie: %+v", cookies)
	}
	sessionCookie := cookies[0]

	// Valid same-origin request with cookie succeeds.
	okReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/overview?scope=demo", nil)
	okReq.AddCookie(sessionCookie)
	okReq.Header.Set("Sec-Fetch-Site", "same-origin")
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 with session cookie, got %d", okRec.Code)
	}

	// Foreign browser requests MUST be rejected with 403 even with a valid session cookie.
	foreignCases := []struct {
		name   string
		host   string
		origin string
		sfs    string
	}{
		{"foreign host (DNS rebinding)", "evil.example:8090", "", ""},
		{"foreign origin", "127.0.0.1:8090", "https://evil.example", "cross-site"},
		{"cross-port localhost origin", "127.0.0.1:8090", "http://127.0.0.1:9999", "same-site"},
		{"null origin", "127.0.0.1:8090", "null", "cross-site"},
		{"cross-site sec-fetch-site", "127.0.0.1:8090", "", "cross-site"},
		{"same-site sec-fetch-site", "127.0.0.1:8090", "", "same-site"},
	}
	for _, tc := range foreignCases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/overview?scope=demo", nil)
			r.Host = tc.host
			r.AddCookie(sessionCookie)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.sfs != "" {
				r.Header.Set("Sec-Fetch-Site", tc.sfs)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Fatalf("expected 403 for %s, got %d", tc.name, w.Code)
			}
		})
	}

	// Client-supplied URL parameter must be rejected.
	urlReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/overview?scope=demo&url=http://127.0.0.1:8080/health", nil)
	urlReq.AddCookie(sessionCookie)
	urlRec := httptest.NewRecorder()
	h.ServeHTTP(urlRec, urlReq)
	if urlRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for browser-supplied url param, got %d", urlRec.Code)
	}

	// Bearer token works for non-browser API clients.
	bearerReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/overview?scope=empty", nil)
	bearerReq.Header.Set("Authorization", "Bearer test-secret-token")
	bearerRec := httptest.NewRecorder()
	h.ServeHTTP(bearerRec, bearerReq)
	if bearerRec.Code != http.StatusOK {
		t.Fatalf("expected 200 with bearer token, got %d", bearerRec.Code)
	}

	// Logout invalidates the session cookie.
	logoutReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/session/logout", nil)
	logoutReq.AddCookie(sessionCookie)
	logoutReq.Header.Set("Origin", "http://127.0.0.1:8090")
	logoutReq.Header.Set("Sec-Fetch-Site", "same-origin")
	logoutReq.Header.Set("Accept", "application/json")
	logoutRec := httptest.NewRecorder()
	h.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout failed: %d", logoutRec.Code)
	}

	afterLogout := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/overview?scope=demo", nil)
	afterLogout.AddCookie(sessionCookie)
	afterLogoutRec := httptest.NewRecorder()
	h.ServeHTTP(afterLogoutRec, afterLogout)
	if afterLogoutRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", afterLogoutRec.Code)
	}
}

func TestSchedulerPeriodicAndNoRedirects(t *testing.T) {
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			fmt.Fprintln(w, "ok")
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		}
	}))
	defer probe.Close()

	cfgJSON := fmt.Sprintf(`{
		"scopes":[{"id":"s","name":"S","checks":["c-ok","c-redir"]}],
		"checks":[
			{"id":"c-ok","host":"h1","installation":"i1","service":"web","check":"ok","url":"%s/ok","expect":"ok","timeout":"1s","interval":"50ms","valid_for":"10s"},
			{"id":"c-redir","host":"h1","installation":"i1","service":"web","check":"redir","url":"%s/redirect","expect":"ok","timeout":"1s","interval":"50ms","valid_for":"10s"}
		]
	}`, probe.URL, probe.URL)

	cfg, err := ParsePanelConfig([]byte(cfgJSON))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "khnum.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx, cancel := context.WithCancel(context.Background())
	sched := NewScheduler(cfg, store, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sched.Run(ctx)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		states, err := store.AllStates(context.Background())
		if err == nil && len(states) == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done

	states, err := store.AllStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if states["c-ok"].LatestOutcome != "ok" {
		t.Fatalf("expected c-ok to be ok, got %+v", states["c-ok"])
	}
	if states["c-redir"].LatestOutcome != "unexpected_status" || states["c-redir"].LatestStatus != 302 {
		t.Fatalf("redirect must not be followed, got %+v", states["c-redir"])
	}
}

func TestChangedTargetDoesNotInheritHistoryAndIntervalChangeKeepsProblem(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "khnum.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	cfg1, err := ParsePanelConfig([]byte(`{
		"scopes":[{"id":"demo","name":"Demo","checks":["web"]}],
		"checks":[{"id":"web","host":"edge-01","installation":"edge-01-main","service":"web","check":"readiness","url":"http://127.0.0.1:8080/health","expect":"ok","timeout":"1s","interval":"5s","valid_for":"30s"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	spec1, _ := cfg1.Check("web")

	// Record fresh OK for edge-01.
	if _, err := store.RecordSample(ctx, Sample{
		CheckID: spec1.ID, Target: spec1.Target, Source: spec1.URL, Revision: spec1.revision,
		MeasuredAt: t0, ReceivedAt: t0, ValidFor: 30 * time.Second,
		Status: 200, Outcome: "ok",
	}); err != nil {
		t.Fatal(err)
	}

	// Config changes target host & url under the SAME check_id ("web").
	cfg2, err := ParsePanelConfig([]byte(`{
		"scopes":[{"id":"demo","name":"Demo","checks":["web"]}],
		"checks":[{"id":"web","host":"edge-99","installation":"edge-99-main","service":"web","check":"readiness","url":"http://127.0.0.1:9999/health","expect":"ok","timeout":"1s","interval":"5s","valid_for":"30s"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	spec2, _ := cfg2.Check("web")

	// Before any probe of edge-99, overview must report never_observed (not healthy).
	states, _ := store.AllStates(ctx)
	ov, err := EvaluateScope(cfg2, "demo", states, t0.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if ov.Healthy || ov.Verdict != "incomplete" || ov.Checks[0].Gap == nil || *ov.Checks[0].Gap != "never_observed" {
		t.Fatalf("changed target must be never_observed, got %+v", ov)
	}
	if ov.Checks[0].LastConfirmed != nil || ov.Checks[0].Latest != nil || ov.Checks[0].Problem != nil {
		t.Fatalf("changed target must not expose old state: %+v", ov.Checks[0])
	}

	// First probe of edge-99 fails with read_error: must NOT inherit edge-01's last_confirmed OK.
	if _, err := store.RecordSample(ctx, Sample{
		CheckID: spec2.ID, Target: spec2.Target, Source: spec2.URL, Revision: spec2.revision,
		MeasuredAt: t0.Add(6 * time.Second), ReceivedAt: t0.Add(6 * time.Second), ValidFor: 30 * time.Second,
		Status: 0, Outcome: "read_error",
	}); err != nil {
		t.Fatal(err)
	}
	states, _ = store.AllStates(ctx)
	ov2, _ := EvaluateScope(cfg2, "demo", states, t0.Add(7*time.Second))
	if ov2.Checks[0].LastConfirmed != nil {
		t.Fatalf("edge-99 must not inherit last_confirmed from edge-01: %+v", ov2.Checks[0].LastConfirmed)
	}

	// Open a problem on edge-99, then change only interval/timeout/valid_for: open problem MUST persist.
	tFail := t0.Add(10 * time.Second)
	if _, err := store.RecordSample(ctx, Sample{
		CheckID: spec2.ID, Target: spec2.Target, Source: spec2.URL, Revision: spec2.revision,
		MeasuredAt: tFail, ReceivedAt: tFail, ValidFor: 30 * time.Second,
		Status: 502, Outcome: "unexpected_status",
	}); err != nil {
		t.Fatal(err)
	}

	cfg2Tuning, err := ParsePanelConfig([]byte(`{
		"scopes":[{"id":"demo","name":"Demo","checks":["web"]}],
		"checks":[{"id":"web","host":"edge-99","installation":"edge-99-main","service":"web","check":"readiness","url":"http://127.0.0.1:9999/health","expect":"ok","timeout":"2s","interval":"15s","valid_for":"60s"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	states, _ = store.AllStates(ctx)
	ovTuning, err := EvaluateScope(cfg2Tuning, "demo", states, tFail.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if ovTuning.Healthy || ovTuning.Verdict != "degraded" || ovTuning.Counts.Problems != 1 || ovTuning.Checks[0].Problem == nil {
		t.Fatalf("changing only interval/timeout/valid_for must preserve open problem: %+v", ovTuning)
	}
}

func TestFutureTimestampDoesNotHideOutageOrBlockRecovery(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "khnum.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	cfg, err := ParsePanelConfig(samplePanelJSON("http://127.0.0.1:8080"))
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := cfg.Check("web-ok")
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)

	// 1. Future OK (+1h) must NOT count as current/healthy at `now`.
	if _, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: future, ReceivedAt: future, ValidFor: 30 * time.Second,
		Status: 200, Outcome: "ok",
	}); err != nil {
		t.Fatal(err)
	}
	states, _ := store.AllStates(ctx)
	ovFutureOK, _ := EvaluateScope(cfg, "demo", states, now)
	if ovFutureOK.Healthy || ovFutureOK.Verdict != "incomplete" || ovFutureOK.Counts.Gaps != 1 || ovFutureOK.Checks[0].Gap == nil || *ovFutureOK.Checks[0].Gap != "future" {
		t.Fatalf("future OK must not be healthy at now: %+v", ovFutureOK)
	}

	// 2. Real present 502 at `now` must NOT be rejected as late_sample and must report degraded.
	resFail, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: now, ReceivedAt: now, ValidFor: 30 * time.Second,
		Status: 502, Outcome: "unexpected_status",
	})
	if err != nil || !resFail.Accepted {
		t.Fatalf("present 502 after future OK must be accepted: res=%+v err=%v", resFail, err)
	}
	states, _ = store.AllStates(ctx)
	ovFail, _ := EvaluateScope(cfg, "demo", states, now.Add(time.Second))
	if ovFail.Healthy || ovFail.Verdict != "degraded" || ovFail.Counts.Problems != 1 {
		t.Fatalf("expected degraded after present 502: %+v", ovFail)
	}

	// 3. Future problem (+1h) followed by a real fresh OK at `now+5s` must close the problem and recover.
	if _, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: future, ReceivedAt: future, ValidFor: 30 * time.Second,
		Status: 502, Outcome: "unexpected_status",
	}); err != nil {
		t.Fatal(err)
	}
	tRecover := now.Add(5 * time.Second)
	resOK, err := store.RecordSample(ctx, Sample{
		CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
		MeasuredAt: tRecover, ReceivedAt: tRecover, ValidFor: 30 * time.Second,
		Status: 200, Outcome: "ok",
	})
	if err != nil || !resOK.Accepted {
		t.Fatalf("present OK after future problem must be accepted: res=%+v err=%v", resOK, err)
	}
	states, _ = store.AllStates(ctx)
	ovRec, _ := EvaluateScope(cfg, "demo", states, tRecover.Add(time.Second))
	if !ovRec.Healthy || ovRec.Verdict != "healthy" || ovRec.Counts.Problems != 0 || ovRec.Counts.Gaps != 0 {
		t.Fatalf("present fresh OK must close future-dated problem: %+v", ovRec)
	}
}

func TestWriteTokenFileMode0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("old-token\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeTokenFile(path, "new-secret-token"); err != nil {
		t.Fatalf("writeTokenFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected mode 0600, got %04o", perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new-secret-token\n" {
		t.Fatalf("unexpected token content: %q", string(data))
	}
}

// Links on the dashboard must survive serialization even if the scope has no
// checks for the parent or a feed names the host differently.
func TestPanelOverviewLinks(t *testing.T) {
	cfg := impactConfig(t, `,"backups":{"url":"https://lists.example.org/","timeout":"5s","interval":"1m"},
 "deployments":{"url":"https://lists.example.org/","timeout":"5s","interval":"1m"},
 "resources":[{"host":"node"},{"host":"guest","parent":"node","target":"remote","pinned":true},
 {"host":"guest","service":"web","deployment":"app/main","pinned":true}]`, "guest/web")
	store, err := OpenStore(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := impactNow
	if err := store.RecordDeployments(t.Context(), now, now, []DeployedUnit{{Deployment: "app", Unit: "main", Target: "remote", Health: "healthy", HealthAt: now}}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordBackupList(t.Context(), now, now, []BackupCopy{{Deployment: "app", Unit: "main", Target: "remote", Backup: "data", Destination: "archive", LastSuccessAt: now, CompletedAt: now, Outcome: "ok"}}); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(cfg, store, "", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "http://127.0.0.1/api/overview", nil)
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var ov ScopeOverview
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &ov) != nil || ov.Backups == nil || ov.Deployments == nil || len(ov.Backups.Services) != 1 || len(ov.Deployments.Units) != 1 {
		t.Fatalf("overview: %d %s", rec.Code, rec.Body.String())
	}
	unit, backup := ov.Deployments.Units[0], ov.Backups.Services[0]
	if unit.Host != "guest" || unit.Resource != "guest/main/web" || backup.Host != unit.Host || backup.Unit != unit.ID || backup.Resource != unit.Resource {
		t.Fatalf("mismatched links: %+v %+v", unit, backup)
	}
	pins := map[string]string{}
	for _, r := range ov.Resources {
		if r.Pinned {
			pins[r.ID] = r.Parent
		}
	}
	if len(pins) != 2 || pins["guest"] != "node" {
		t.Fatalf("pinned: %v", pins)
	}
	if _, ok := pins[unit.Resource]; !ok {
		t.Fatalf("missing service pin: %v", pins)
	}
}
