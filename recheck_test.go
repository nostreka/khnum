package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitForOperation(t *testing.T, h http.Handler, token, opID string) RecheckOperation {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/rechecks/"+opID, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/rechecks/%s: expected 200, got %d %s", opID, rec.Code, rec.Body.String())
		}
		var payload struct {
			Operation RecheckOperation `json:"operation"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode operation: %v", err)
		}
		if payload.Operation.Status != "running" {
			return payload.Operation
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for operation %s", opID)
	return RecheckOperation{}
}

func TestRecheckDeduplicationPersistenceAndOverview(t *testing.T) {
	var hits atomic.Int32
	gate := make(chan struct{})
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			hits.Add(1)
			<-gate
			fmt.Fprintln(w, "ok")
			return
		}
		http.NotFound(w, r)
	}))
	defer probe.Close()

	dbPath := filepath.Join(t.TempDir(), "khnum.db")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParsePanelConfig(samplePanelJSON(probe.URL))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(cfg, store, "op-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Sign in as a browser session.
	loginReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/session", bytes.NewBufferString(`{"token":"op-token"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("Origin", "http://127.0.0.1:8090")
	loginReq.Header.Set("Sec-Fetch-Site", "same-origin")
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	cookie := loginRec.Result().Cookies()[0]

	// Fire two concurrent requests (simulating double-click) with a canceled caller context
	// on the first request to verify closing the tab does not abort the server operation.
	type triggerResp struct {
		Operation    RecheckOperation `json:"operation"`
		Deduplicated bool             `json:"deduplicated"`
	}
	results := make([]triggerResp, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(`{"check_id":"web-ok"}`)).WithContext(ctx)
			req.AddCookie(cookie)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "http://127.0.0.1:8090")
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Errorf("req %d: expected 202, got %d %s", idx, rec.Code, rec.Body.String())
				return
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &results[idx]); err != nil {
				t.Errorf("req %d: decode: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	if results[0].Operation.ID == "" || results[0].Operation.ID != results[1].Operation.ID {
		t.Fatalf("expected deduplicated operation ID, got %+v vs %+v", results[0], results[1])
	}
	if results[0].Deduplicated == results[1].Deduplicated {
		t.Fatalf("expected exactly one deduplicated=true, got %v and %v", results[0].Deduplicated, results[1].Deduplicated)
	}

	// Release the probe and wait for background completion.
	close(gate)
	srv.RecheckManager().Wait()

	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 probe request for double click, got %d", got)
	}

	// Simulate closing the tab and restarting the server: reopen SQLite and inspect history.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store2, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()

	srv2, err := NewServer(cfg, store2, "op-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	h2 := srv2.Handler()

	// Return to the operation result by ID.
	op := waitForOperation(t, h2, "op-token", results[0].Operation.ID)
	if op.Status != "completed" || op.Outcome != "ok" || op.HTTPStatus != 200 {
		t.Fatalf("unexpected completed operation: %+v", op)
	}
	if op.Initiator != "local-session" || op.Source != probe.URL+"/ok" || op.MeasuredAt == nil || op.ValidUntil == nil {
		t.Fatalf("missing source/initiator/measurement on persisted operation: %+v", op)
	}

	// List must contain exactly one operation.
	listReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/rechecks?check_id=web-ok", nil)
	listReq.Header.Set("Authorization", "Bearer op-token")
	listRec := httptest.NewRecorder()
	h2.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list failed: %d", listRec.Code)
	}
	var listPayload struct {
		Operations []RecheckOperation `json:"operations"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listPayload); err != nil {
		t.Fatal(err)
	}
	if len(listPayload.Operations) != 1 {
		t.Fatalf("expected 1 persisted operation, got %d", len(listPayload.Operations))
	}

	// Overview must now report healthy thanks to the fresh on-demand sample.
	ovReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/overview?scope=demo", nil)
	ovReq.Header.Set("Authorization", "Bearer op-token")
	ovRec := httptest.NewRecorder()
	h2.ServeHTTP(ovRec, ovReq)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("overview failed: %d", ovRec.Code)
	}
	var ov ScopeOverview
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if !ov.Healthy || ov.Verdict != "healthy" {
		t.Fatalf("expected healthy overview after fresh recheck, got %+v", ov)
	}
}

func TestRecheckRejectionsPermissionsRedirectsAndFields(t *testing.T) {
	var redirectTargetHits atomic.Int32
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/secret-target", http.StatusFound)
		case "/secret-target":
			redirectTargetHits.Add(1)
			fmt.Fprintln(w, "ok")
		case "/large":
			fmt.Fprint(w, strings.Repeat("a", 2048))
		case "/json-ok":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"ok","array":"healthy","secret":"top-secret-token","extra":"ignored"}`)
		case "/json-bad":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"degraded","array":"md0 degraded","secret":"top-secret-token"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer probe.Close()

	cfgJSON := fmt.Sprintf(`{
		"recheck": {"max_concurrent": 4, "max_timeout": "2s", "max_body_bytes": 1024},
		"scopes": [{"id": "s", "name": "S", "checks": ["c-redir", "c-large", "c-json-ok", "c-json-bad"]}],
		"checks": [
			{"id":"c-redir","host":"h1","installation":"i1","service":"web","check":"redir","url":"%s/redirect","expect":"ok","timeout":"1s","interval":"1m","valid_for":"30s"},
			{"id":"c-large","host":"h1","installation":"i1","service":"web","check":"large","url":"%s/large","expect":"ok","timeout":"1s","interval":"1m","valid_for":"30s"},
			{"id":"c-json-ok","host":"h1","installation":"i1","service":"storage","check":"status","url":"%s/json-ok","expect":"ok","response_fields":["status","array"],"timeout":"1s","interval":"1m","valid_for":"30s"},
			{"id":"c-json-bad","host":"h1","installation":"i1","service":"storage","check":"bad","url":"%s/json-bad","expect":"ok","response_fields":["status","array"],"timeout":"1s","interval":"1m","valid_for":"30s"}
		]
	}`, probe.URL, probe.URL, probe.URL, probe.URL)

	cfg, err := ParsePanelConfig([]byte(cfgJSON))
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "khnum.db")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv, err := NewServer(cfg, store, "op-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetReadOnlyToken("ro-token")
	h := srv.Handler()

	// 1. Unauthenticated request -> 401.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(`{"check_id":"c-json-ok"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", rec.Code)
	}

	// 2. Read-only Bearer token can read overview & rechecks, but is forbidden from triggering rechecks.
	roOvReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/api/overview?scope=s", nil)
	roOvReq.Header.Set("Authorization", "Bearer ro-token")
	roOvRec := httptest.NewRecorder()
	h.ServeHTTP(roOvRec, roOvReq)
	if roOvRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for read-only overview, got %d", roOvRec.Code)
	}
	var roOv ScopeOverview
	if err := json.Unmarshal(roOvRec.Body.Bytes(), &roOv); err != nil {
		t.Fatal(err)
	}
	if roOv.Capabilities == nil || roOv.Capabilities.CanRecheck {
		t.Fatalf("expected can_recheck=false for read-only token, got %+v", roOv.Capabilities)
	}

	roPost := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(`{"check_id":"c-json-ok"}`))
	roPost.Header.Set("Authorization", "Bearer ro-token")
	roPostRec := httptest.NewRecorder()
	h.ServeHTTP(roPostRec, roPost)
	if roPostRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only token recheck, got %d", roPostRec.Code)
	}

	// Read-only browser session cookie is also forbidden from triggering rechecks.
	roLogin := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/session", bytes.NewBufferString(`{"token":"ro-token"}`))
	roLogin.Header.Set("Content-Type", "application/json")
	roLogin.Header.Set("Origin", "http://127.0.0.1:8090")
	roLogin.Header.Set("Sec-Fetch-Site", "same-origin")
	roLoginRec := httptest.NewRecorder()
	h.ServeHTTP(roLoginRec, roLogin)
	if roLoginRec.Code != http.StatusOK {
		t.Fatalf("read-only login failed: %d", roLoginRec.Code)
	}
	roCookie := roLoginRec.Result().Cookies()[0]

	roSessPost := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(`{"check_id":"c-json-ok"}`))
	roSessPost.AddCookie(roCookie)
	roSessPost.Header.Set("Origin", "http://127.0.0.1:8090")
	roSessPost.Header.Set("Sec-Fetch-Site", "same-origin")
	roSessPostRec := httptest.NewRecorder()
	h.ServeHTTP(roSessPostRec, roSessPost)
	if roSessPostRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only session recheck, got %d", roSessPostRec.Code)
	}

	// 3. Reject client-supplied URL, host, initiator, query params, and unknown check IDs.
	badBodies := []struct {
		name string
		url  string
		body string
		want int
	}{
		{"client url in body", "http://127.0.0.1:8090/api/rechecks", `{"check_id":"c-json-ok","url":"http://127.0.0.1:9999/evil"}`, http.StatusBadRequest},
		{"client host in body", "http://127.0.0.1:8090/api/rechecks", `{"check_id":"c-json-ok","host":"evil"}`, http.StatusBadRequest},
		{"client initiator in body", "http://127.0.0.1:8090/api/rechecks", `{"check_id":"c-json-ok","initiator":"admin"}`, http.StatusBadRequest},
		{"query param url", "http://127.0.0.1:8090/api/rechecks?url=http://127.0.0.1:9999", `{"check_id":"c-json-ok"}`, http.StatusBadRequest},
		{"unknown check", "http://127.0.0.1:8090/api/rechecks", `{"check_id":"nonexistent"}`, http.StatusNotFound},
	}
	for _, tc := range badBodies {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, tc.url, bytes.NewBufferString(tc.body))
			r.Header.Set("Authorization", "Bearer op-token")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("expected %d, got %d %s", tc.want, w.Code, w.Body.String())
			}
		})
	}

	// Helper to trigger and wait.
	trigger := func(checkID string) RecheckOperation {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(fmt.Sprintf(`{"check_id":%q}`, checkID)))
		r.Header.Set("Authorization", "Bearer op-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusAccepted {
			t.Fatalf("trigger %s: expected 202, got %d %s", checkID, w.Code, w.Body.String())
		}
		var payload struct {
			Operation RecheckOperation `json:"operation"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return waitForOperation(t, h, "op-token", payload.Operation.ID)
	}

	// 4. Redirect is rejected and redirect target is never requested.
	opRedir := trigger("c-redir")
	if opRedir.Outcome != "unexpected_status" || opRedir.HTTPStatus != 302 {
		t.Fatalf("expected redirect rejection (302 unexpected_status), got %+v", opRedir)
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("redirect target was followed %d times", redirectTargetHits.Load())
	}

	// 5. Oversized response body is rejected.
	opLarge := trigger("c-large")
	if opLarge.Outcome != "body_too_large" || opLarge.HTTPStatus != 200 {
		t.Fatalf("expected body_too_large, got %+v", opLarge)
	}

	// 6. Allowed response fields keep only declared fields and discard secrets/extras.
	opJSONOK := trigger("c-json-ok")
	if opJSONOK.Outcome != "ok" || opJSONOK.Fields["status"] != "ok" || opJSONOK.Fields["array"] != "healthy" {
		t.Fatalf("unexpected allowed fields result: %+v", opJSONOK)
	}
	if _, leaked := opJSONOK.Fields["secret"]; leaked {
		t.Fatalf("undeclared secret field leaked: %+v", opJSONOK.Fields)
	}
	if _, leaked := opJSONOK.Fields["extra"]; leaked {
		t.Fatalf("undeclared extra field leaked: %+v", opJSONOK.Fields)
	}
	rawJSON, _ := json.Marshal(opJSONOK)
	if strings.Contains(string(rawJSON), "top-secret-token") {
		t.Fatalf("secret leaked into serialized operation: %s", rawJSON)
	}

	opJSONBad := trigger("c-json-bad")
	if opJSONBad.Outcome != "unexpected_body" || opJSONBad.Fields["array"] != "md0 degraded" {
		t.Fatalf("expected unexpected_body with allowed fields, got %+v", opJSONBad)
	}
	if _, leaked := opJSONBad.Fields["secret"]; leaked {
		t.Fatalf("undeclared secret field leaked on failing response: %+v", opJSONBad.Fields)
	}
}

func TestRecheckConcurrencyLimit(t *testing.T) {
	gate := make(chan struct{})
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow1" {
			<-gate
		}
		fmt.Fprintln(w, "ok")
	}))
	defer probe.Close()

	cfgJSON := fmt.Sprintf(`{
		"recheck": {"max_concurrent": 1, "max_timeout": "5s"},
		"scopes": [{"id": "s", "name": "S", "checks": ["c1", "c2"]}],
		"checks": [
			{"id":"c1","host":"h1","installation":"i1","service":"web","check":"c1","url":"%s/slow1","expect":"ok","timeout":"2s","interval":"1m","valid_for":"30s"},
			{"id":"c2","host":"h1","installation":"i1","service":"web","check":"c2","url":"%s/ok","expect":"ok","timeout":"2s","interval":"1m","valid_for":"30s"}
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

	srv, err := NewServer(cfg, store, "op-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Start c1 (occupies the only concurrency slot).
	r1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(`{"check_id":"c1"}`))
	r1.Header.Set("Authorization", "Bearer op-token")
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, r1)
	if w1.Code != http.StatusAccepted {
		t.Fatalf("c1: expected 202, got %d", w1.Code)
	}

	// Triggering c2 while slot is full must return 429 Too Many Requests.
	r2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(`{"check_id":"c2"}`))
	r2.Header.Set("Authorization", "Bearer op-token")
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, r2)
	if w2.Code != http.StatusTooManyRequests {
		t.Fatalf("c2 while full: expected 429, got %d %s", w2.Code, w2.Body.String())
	}

	// Deduplicating c1 while slot is full must still succeed (joins existing operation).
	r1Dup := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(`{"check_id":"c1"}`))
	r1Dup.Header.Set("Authorization", "Bearer op-token")
	w1Dup := httptest.NewRecorder()
	h.ServeHTTP(w1Dup, r1Dup)
	if w1Dup.Code != http.StatusAccepted {
		t.Fatalf("c1 duplicate while full: expected 202, got %d", w1Dup.Code)
	}

	// Release c1; c2 must now be accepted.
	close(gate)
	srv.RecheckManager().Wait()

	r2After := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/api/rechecks", bytes.NewBufferString(`{"check_id":"c2"}`))
	r2After.Header.Set("Authorization", "Bearer op-token")
	w2After := httptest.NewRecorder()
	h.ServeHTTP(w2After, r2After)
	if w2After.Code != http.StatusAccepted {
		t.Fatalf("c2 after release: expected 202, got %d", w2After.Code)
	}
	srv.RecheckManager().Wait()
}

func TestDNSResolvedAddressVerification(t *testing.T) {
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	}))
	defer probe.Close()

	_, port, err := net.SplitHostPort(strings.TrimPrefix(probe.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	targetURL := "http://probe.example.test:" + port + "/health"
	baseCfg := Config{
		Target:   Target{Host: "edge-01", Installation: "edge-01-main", Service: "web", Check: "dns"},
		URL:      targetURL,
		Expect:   "ok",
		Timeout:  "1s",
		ValidFor: "30s",
	}

	blockedCases := []struct {
		name    string
		ips     []string
		allowed []netip.Prefix
	}{
		{"cloud metadata link-local v4", []string{"169.254.169.254"}, nil},
		{"mapped v4 link-local in v6", []string{"::ffff:169.254.169.254"}, nil},
		{"unspecified v4", []string{"0.0.0.0"}, nil},
		{"multicast v4", []string{"224.0.0.1"}, nil},
		{"mixed safe and metadata IP", []string{"127.0.0.1", "169.254.169.254"}, nil},
		{"outside allowed_cidrs", []string{"10.0.0.5"}, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}},
	}
	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			resolved := make([]net.IPAddr, 0, len(tc.ips))
			for _, s := range tc.ips {
				resolved = append(resolved, net.IPAddr{IP: net.ParseIP(s)})
			}
			obs := observeWithPolicy(context.Background(), baseCfg, 30*time.Second, ProbePolicy{
				Timeout:      time.Second,
				MaxBodyBytes: maxBody,
				AllowedCIDRs: tc.allowed,
				LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
					return resolved, nil
				},
			})
			if obs.Outcome != "disallowed_address" || obs.Status != 0 {
				t.Fatalf("expected disallowed_address, got %+v", obs)
			}
		})
	}

	// Allowed resolved IP dials directly and succeeds.
	obs := observeWithPolicy(context.Background(), baseCfg, 30*time.Second, ProbePolicy{
		Timeout:      time.Second,
		MaxBodyBytes: maxBody,
		AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		},
	})
	if obs.Outcome != "ok" || obs.Status != 200 {
		t.Fatalf("expected ok for allowed resolved IP, got %+v", obs)
	}
}

func TestCLIRecheckEndToEnd(t *testing.T) {
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			fmt.Fprintln(w, "ok")
		case "/fail":
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer probe.Close()

	cfgJSON := fmt.Sprintf(`{
		"scopes": [{"id": "s", "name": "S", "checks": ["c-ok", "c-fail"]}],
		"checks": [
			{"id":"c-ok","host":"h1","installation":"i1","service":"web","check":"ok","url":"%s/ok","expect":"ok","timeout":"1s","interval":"1m","valid_for":"30s"},
			{"id":"c-fail","host":"h1","installation":"i1","service":"web","check":"fail","url":"%s/fail","expect":"ok","timeout":"1s","interval":"1m","valid_for":"30s"}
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

	srv, err := NewServer(cfg, store, "cli-op-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetReadOnlyToken("cli-ro-token")
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	opTokenPath := filepath.Join(t.TempDir(), "op.token")
	roTokenPath := filepath.Join(t.TempDir(), "ro.token")
	if err := os.WriteFile(opTokenPath, []byte("cli-op-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(roTokenPath, []byte("cli-ro-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Trigger healthy check from CLI and wait for JSON result.
	var stdout, stderr bytes.Buffer
	code := runRecheck([]string{"-server", ts.URL, "-token-file", opTokenPath, "-json", "c-ok"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d stderr=%s", code, stderr.String())
	}
	var triggerOut struct {
		Operation RecheckOperation `json:"operation"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &triggerOut); err != nil {
		t.Fatalf("decode cli json: %v (%s)", err, stdout.String())
	}
	if triggerOut.Operation.Outcome != "ok" || triggerOut.Operation.Initiator != "local-token" {
		t.Fatalf("unexpected CLI operation: %+v", triggerOut.Operation)
	}

	// 2. Return to the result by operation ID.
	stdout.Reset()
	stderr.Reset()
	code = runRecheck([]string{"-server", ts.URL, "-token-file", opTokenPath, "-id", triggerOut.Operation.ID}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "id="+triggerOut.Operation.ID) || !strings.Contains(stdout.String(), `initiator="local-token"`) {
		t.Fatalf("unexpected -id output: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// 3. List persisted operations (works with read-only token).
	stdout.Reset()
	stderr.Reset()
	code = runRecheck([]string{"-server", ts.URL, "-token-file", roTokenPath, "-list"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), triggerOut.Operation.ID) {
		t.Fatalf("unexpected -list output: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// 4. Read-only token cannot trigger a recheck from CLI.
	stdout.Reset()
	stderr.Reset()
	code = runRecheck([]string{"-server", ts.URL, "-token-file", roTokenPath, "c-ok"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "403") {
		t.Fatalf("expected exit 2 with 403 for read-only token, got code=%d stderr=%q", code, stderr.String())
	}

	// 5. Failing check returns exit 1.
	stdout.Reset()
	stderr.Reset()
	code = runRecheck([]string{"-server", ts.URL, "-token-file", opTokenPath, "c-fail"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stdout.String(), "unexpected_status") {
		t.Fatalf("expected exit 1 with unexpected_status, got code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// 6. Non-loopback server URL is rejected.
	stdout.Reset()
	stderr.Reset()
	code = runRecheck([]string{"-server", "http://example.com:8090", "-token-file", opTokenPath, "c-ok"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("expected exit 2 for non-loopback server, got %d", code)
	}
}
