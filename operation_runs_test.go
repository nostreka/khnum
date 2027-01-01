package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeExecutor keeps requested checks the way Wepwawet does: one ID is one run.
type fakeExecutor struct {
	mu      sync.Mutex
	runs    map[string]map[string]any
	started int
	puts    int
	gets    int
	finish  map[string]any // added to a run when it is read
	lose    bool           // take the request but break the connection
	down    bool           // break the connection at once
	answer  int            // refuse to start with this status
	revoked bool           // refuse everything
}

func (f *fakeExecutor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/operations" {
		http.Error(w, "not now", http.StatusInternalServerError)
		return
	}
	if f.revoked || r.Header.Get("Authorization") != "Bearer secret" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if f.down {
		panic(http.ErrAbortHandler)
	}
	id := strings.TrimPrefix(r.URL.Path, "/checks/")
	if r.Method == http.MethodPut {
		f.puts++
		if f.answer != 0 {
			if f.answer == http.StatusServiceUnavailable {
				w.Header().Set("Retry-After", "10")
			}
			http.Error(w, "refused", f.answer)
			return
		}
		if f.runs[id] == nil {
			var run map[string]any
			_ = json.NewDecoder(r.Body).Decode(&run)
			run["id"], run["status"] = id, "running"
			f.runs[id] = run
			f.started++
		}
		if f.lose {
			panic(http.ErrAbortHandler)
		}
	}
	if r.Method == http.MethodGet {
		f.gets++
	}
	run := f.runs[id]
	if run == nil {
		http.Error(w, "no such check", http.StatusNotFound)
		return
	}
	for k, v := range f.finish {
		run[k] = v
	}
	_ = json.NewEncoder(w).Encode(run)
}

func (f *fakeExecutor) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

type runsFixture struct {
	t        *testing.T
	executor *fakeExecutor
	server   *Server
	store    *Store
	cfg      *PanelConfig
	now      time.Time
	mu       sync.Mutex
	stop     context.CancelFunc
}

func (f *runsFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *runsFixture) pass(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// process replaces the running Khnum, as a restart does.
func (f *runsFixture) process() {
	if f.stop != nil {
		f.stop()
		f.server.runs.Wait()
	}
	ctx, stop := context.WithCancel(context.Background())
	f.stop = stop
	f.server.runs = NewOperationRuns(ctx, f.store, f.clock, log.New(io.Discard, "", 0))
	f.server.runs.pause = func(int) time.Duration { return 5 * time.Millisecond }
	if err := f.server.runs.Resume(f.cfg.Operations); err != nil {
		f.t.Fatal(err)
	}
}

func newRunsFixture(t *testing.T) *runsFixture {
	t.Helper()
	f := &runsFixture{t: t, executor: &fakeExecutor{runs: map[string]map[string]any{}}, now: time.Date(2030, 1, 10, 12, 1, 0, 0, time.UTC)}
	upstream := httptest.NewUnstartedServer(f.executor)
	upstream.Config.ErrorLog = log.New(io.Discard, "", 0)
	upstream.Start()
	t.Cleanup(upstream.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := strings.NewReplacer(
		"https://runner.example.org/operations", upstream.URL+"/operations",
		`"timeout": "5s", "interval": "5m",`, `"timeout": "5s", "interval": "5m", "allowed_cidrs": ["127.0.0.0/8"], "requests": {
			"url": "`+upstream.URL+`/checks", "token_file": "`+token+`", "history_url": "https://runner.example.org/history?tab=all",
			"checks": [{"operation": "other", "mode": "check", "state": ["web"]}, {"operation": "disk-probe", "mode": "verify"}]},`,
	).Replace(operationsConfig)
	var err error
	if f.cfg, err = ParsePanelConfig([]byte(config)); err != nil {
		t.Fatal(err)
	}
	if f.store, err = OpenStore(filepath.Join(t.TempDir(), "khnum.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.Close() })
	if f.server, err = NewServer(f.cfg, f.store, "session-token", f.clock); err != nil {
		t.Fatal(err)
	}
	f.server.SetReadOnlyToken("reader")
	f.process()
	t.Cleanup(func() { f.stop(); f.server.runs.Wait() })
	catalog := strings.Replace(operationsDocument, `{"host": true`, `{"name": "HOST", "host": true`, 1)
	if err := recordOperationReading(context.Background(), f.store, []byte(catalog), "", f.now); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *runsFixture) call(token, method, path, body string, want int) map[string]json.RawMessage {
	f.t.Helper()
	r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, r)
	var out map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != want {
		f.t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, want, w.Body)
	}
	return out
}

const requestOther = `{"revision":"abc","operation":"other","mode":"check","machine":"app-01"}`

func (f *runsFixture) start() OperationRunView {
	f.t.Helper()
	return f.view(f.call("session-token", http.MethodPost, operationRunsPath, requestOther, http.StatusAccepted))
}

func (f *runsFixture) view(out map[string]json.RawMessage) (run OperationRunView) {
	f.t.Helper()
	if err := json.Unmarshal(out["run"], &run); err != nil {
		f.t.Fatal(err)
	}
	return run
}

func (f *runsFixture) until(id, what string, ok func(OperationRunView) bool) OperationRunView {
	f.t.Helper()
	var run OperationRunView
	for range 1000 {
		run = f.view(f.call("session-token", http.MethodGet, operationRunsPath+"/"+id, "", http.StatusOK))
		if ok(run) {
			return run
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatalf("%s: still %+v", what, run)
	return run
}

func status(want string) func(OperationRunView) bool {
	return func(r OperationRunView) bool { return r.Status == want }
}

// Catches: a refusal inside a successful answer taken for success, and what the
// executor said standing in for the state of the machine.
func TestRequestedCheckReadsTheStatusNotTheTransfer(t *testing.T) {
	f := newRunsFixture(t)
	measure := func(outcome string) {
		web, _ := f.cfg.Check("web")
		if _, err := f.store.RecordSample(context.Background(), Sample{CheckID: "web", Target: web.Target, Source: web.URL, Revision: web.revision,
			MeasuredAt: f.clock(), ReceivedAt: f.clock(), ValidFor: 3 * time.Minute, Outcome: outcome, Status: 200}); err != nil {
			t.Fatal(err)
		}
	}
	measure("unexpected_body")
	f.executor.finish = map[string]any{"status": "rejected", "reason": "revision_changed", "finished_at": "2030-01-10T12:01:10Z"}
	run := f.until(f.start().ID, "rejected", status("rejected"))
	if run.Reason != "revision_changed" || run.Active {
		t.Errorf("rejection: %+v", run)
	}

	f.executor.set(func() {
		f.executor.finish = map[string]any{"status": "succeeded", "finished_at": "2030-01-10T12:01:10Z", "reason": "", "output": "PASSWORD=hunter2"}
	})
	run = f.until(f.start().ID, "succeeded", status("succeeded"))
	if len(run.State) != 1 || run.State[0].Outcome != "unexpected_body" || run.State[0].AfterRun || run.MachineName != "Server one" {
		t.Fatalf("state beside the result: %+v", run)
	}
	if want := "https://runner.example.org/history?name=other&tab=all#run-" + run.ID; run.URL != want {
		t.Errorf("history link %q, want %q", run.URL, want)
	}
	f.pass(time.Minute)
	measure("ok")
	run = f.until(run.ID, "measured again", func(r OperationRunView) bool { return r.State[0].AfterRun })
	if run.State[0].Outcome != "ok" || !run.State[0].Current {
		t.Errorf("new measurement: %+v", run.State)
	}
	var raw string
	if err := f.store.db.QueryRow(`SELECT group_concat(run_json) FROM operation_runs`).Scan(&raw); err != nil || strings.Contains(raw, "hunter2") {
		t.Errorf("output was kept: %v %s", err, raw)
	}
}

// Catches: a second run after a lost answer, a double click or a restart, and
// an unfinished check shown as a result while the executor is away.
func TestRequestedCheckSurvivesALostConnection(t *testing.T) {
	f := newRunsFixture(t)
	f.executor.lose = true
	run := f.start()
	f.until(run.ID, "lost answer", func(r OperationRunView) bool { return r.Status == "requested" && r.Error != "" })
	if again := f.start(); again.ID != run.ID {
		t.Errorf("a second click started %s beside %s", again.ID, run.ID)
	}
	f.process()
	f.executor.set(func() { f.executor.lose = false })
	f.until(run.ID, "found again", status("running"))
	f.executor.set(func() { f.executor.down = true })
	f.until(run.ID, "no contact", func(r OperationRunView) bool { return r.Status == "running" && r.Error != "" && r.Active })
	f.process()
	f.executor.set(func() {
		f.executor.down = false
		f.executor.finish = map[string]any{"status": "failed", "reason": "execution_failed", "finished_at": "2030-01-10T12:02:00Z"}
	})
	if run := f.until(run.ID, "result", status("failed")); run.Error != "" {
		t.Errorf("result: %+v", run)
	}
	f.executor.set(func() {
		if f.executor.started != 1 {
			t.Errorf("started %d runs", f.executor.started)
		}
	})
}

// Catches: a request sent after a restart without the person behind it, and a
// guess about a request that cannot be read.
func TestRequestedCheckWithoutAnAnswer(t *testing.T) {
	f := newRunsFixture(t)
	f.executor.down = true
	run := f.start()
	f.until(run.ID, "no contact", func(r OperationRunView) bool { return r.Error != "" })
	f.process()
	f.executor.set(func() { f.executor.down, f.executor.puts = false, 0 })
	f.until(run.ID, "not found yet", func(r OperationRunView) bool { return r.Error == "not_found" && r.Active })
	f.pass(operationRunValidity + 2*operationRunMargin)
	if run := f.until(run.ID, "never arrived", status("refused")); run.Reason != "not_accepted" || run.URL != "" {
		t.Errorf("never arrived: %+v", run)
	}
	f.executor.set(func() {
		if f.executor.puts != 0 || f.executor.started != 0 {
			t.Error("a resumed run was sent again")
		}
	})

	// Access is withdrawn after the answer got lost, so it may have run.
	f.pass(-operationRunValidity - 2*operationRunMargin)
	f.executor.set(func() { f.executor.lose = true })
	run = f.start()
	f.until(run.ID, "lost answer", func(r OperationRunView) bool { return r.Error == "read_error" })
	f.executor.set(func() { f.executor.lose, f.executor.revoked = false, true })
	f.until(run.ID, "no access", func(r OperationRunView) bool { return r.Error == "no_access" && r.Status == "requested" })
	f.pass(operationRunGiveUp + time.Minute)
	f.until(run.ID, "given up", status("unknown"))
}

// Catches: a result that stays hidden because the permission to start the check
// was withdrawn after the answer got lost.
func TestRequestedCheckIsReadAfterItsGrantEnds(t *testing.T) {
	f := newRunsFixture(t)
	f.executor.lose = true
	run := f.start()
	f.until(run.ID, "lost answer", func(r OperationRunView) bool { return r.Error == "read_error" })
	f.executor.set(func() {
		f.executor.lose, f.executor.answer = false, http.StatusForbidden
		f.executor.finish = map[string]any{"status": "succeeded", "finished_at": "2030-01-10T12:01:10Z"}
	})
	f.until(run.ID, "result", status("succeeded"))

	// The request never arrived, and the permission comes back before it expires.
	f.executor.set(func() { f.executor.down, f.executor.answer, f.executor.started = true, 0, 0 })
	run = f.start()
	f.until(run.ID, "no contact", func(r OperationRunView) bool { return r.Error == "read_error" })
	f.executor.set(func() { f.executor.down, f.executor.answer = false, http.StatusForbidden })
	f.until(run.ID, "refused, then not found", func(r OperationRunView) bool { return r.Error == "not_found" })
	f.executor.set(func() { f.executor.answer, f.executor.puts, f.executor.gets = 0, 0, 0 })
	for contacts := 0; contacts < 5 && f.view(f.call("session-token", http.MethodGet, operationRunsPath+"/"+run.ID, "", http.StatusOK)).Active; time.Sleep(time.Millisecond) {
		f.executor.set(func() { contacts = f.executor.gets + f.executor.puts })
	}
	f.pass(operationRunValidity + 2*operationRunMargin)
	if run := f.until(run.ID, "never arrived", status("refused")); run.Reason != "not_accepted" {
		t.Errorf("never arrived: %+v", run)
	}
	f.executor.set(func() {
		if f.executor.puts != 0 || f.executor.started != 0 || f.executor.runs[run.ID] != nil {
			t.Errorf("sent %d times after the refusal", f.executor.puts)
		}
	})
}

// Catches: a group that grew between showing it and the click.
func TestRequestedCheckCoversOnlyWhatWasShown(t *testing.T) {
	f := newRunsFixture(t)
	group := func(revision string) string {
		return `{"revision":"` + revision + `","operation":"disk-probe","mode":"verify"}`
	}
	shown := string(f.call("session-token", http.MethodGet, "/api/operations", "", http.StatusOK)["revision"])
	wider := strings.NewReplacer(`"revision": "abc"`, `"revision": "def"`, `["app-01", "app-02"]`, `["app-01", "app-02", "app-03"]`).Replace(operationsDocument)
	if err := recordOperationReading(context.Background(), f.store, []byte(wider), "", f.now); err != nil {
		t.Fatal(err)
	}
	f.call("session-token", http.MethodPost, operationRunsPath, group(strings.Trim(shown, `"`)), http.StatusConflict)
	f.call("session-token", http.MethodPost, operationRunsPath, `{"operation":"disk-probe","mode":"verify"}`, http.StatusConflict)
	if runs, err := f.store.RecentOperationRuns(context.Background()); err != nil || len(runs) != 0 {
		t.Fatalf("recorded %v, %v", runs, err)
	}
	f.call("session-token", http.MethodPost, operationRunsPath, group("def"), http.StatusAccepted)
}

// Catches: a check that starts after the person who asked for it signed out.
func TestRequestedCheckIsNotSentAfterSignOut(t *testing.T) {
	f := newRunsFixture(t)
	f.executor.answer = http.StatusServiceUnavailable
	do := func(path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.server.Handler().ServeHTTP(w, r)
		return w
	}
	cookie := do("/session", `{"token":"session-token"}`, nil).Result().Cookies()[0]
	w := do(operationRunsPath, requestOther, cookie)
	var out map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusAccepted {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
	run := f.view(out)
	f.until(run.ID, "busy", func(r OperationRunView) bool { return r.Error == "busy" })
	do("/session/logout", "", cookie)
	f.until(run.ID, "only read", func(r OperationRunView) bool { return r.Error == "not_found" })
	f.executor.set(func() { f.executor.answer, f.executor.puts = 0, 0 })
	f.pass(operationRunValidity + 2*operationRunMargin)
	f.until(run.ID, "never sent", status("refused"))
	f.executor.set(func() {
		if f.executor.puts != 0 || f.executor.started != 0 {
			t.Errorf("sent %d times after sign-out", f.executor.puts)
		}
	})
}

func TestRequestedCheckRefusals(t *testing.T) {
	f := newRunsFixture(t)
	f.executor.answer = http.StatusForbidden
	if run := f.until(f.start().ID, "not granted", status("refused")); run.Reason != "not_granted" {
		t.Errorf("%+v", run)
	}
	for name, c := range map[string]struct {
		token, body string
		want        int
	}{
		"reader":            {"reader", requestOther, http.StatusForbidden},
		"stranger":          {"wrong", requestOther, http.StatusUnauthorized},
		"not listed":        {"session-token", `{"revision":"abc","operation":"disk-probe","mode":"check"}`, http.StatusForbidden},
		"a change":          {"session-token", `{"revision":"abc","operation":"disk-probe","mode":"apply","id":"3f0c1f2e-7c55-4f0e-9a51-0f1f6f3c2b11","expires":"2030-01-10T12:05:00Z"}`, http.StatusForbidden},
		"wrong machine":     {"session-token", `{"revision":"abc","operation":"other","mode":"check","machine":"app-02"}`, http.StatusBadRequest},
		"no machine":        {"session-token", `{"revision":"abc","operation":"other","mode":"check"}`, http.StatusBadRequest},
		"machine for group": {"session-token", `{"revision":"abc","operation":"disk-probe","mode":"verify","machine":"app-01"}`, http.StatusBadRequest},
		"own parameters":    {"session-token", `{"revision":"abc","operation":"other","mode":"check","machine":"app-01","parameters":{"X":"y"}}`, http.StatusBadRequest},
	} {
		t.Log(name)
		f.call(c.token, http.MethodPost, operationRunsPath, c.body, c.want)
	}
	f.pass(time.Hour)
	f.call("session-token", http.MethodPost, operationRunsPath, requestOther, http.StatusConflict)

	spec := *f.cfg.Operations.Requests
	spec.Checks = []RequestableCheck{{Operation: "disk-probe", Mode: "apply"}}
	if spec.validate() == nil {
		t.Error("a change was accepted as a requestable check")
	}
}

func TestRequestedChangeIsBoundToOneMachineAndOneAttempt(t *testing.T) {
	f := newRunsFixture(t)
	spec := f.cfg.Operations.Requests
	spec.Changes = []RequestableChange{{Operation: "other", Machine: "app-01", Revision: "abc", State: []string{"web"}}}
	if err := spec.validate(); err != nil {
		t.Fatal(err)
	}
	const body = `{"id":"3f0c1f2e-7c55-4f0e-9a51-0f1f6f3c2b11","expires":"2030-01-10T12:05:00Z","revision":"abc","operation":"other","mode":"apply","machine":"app-01"}`
	post := func(b string, want int) map[string]json.RawMessage {
		return f.call("session-token", http.MethodPost, operationRunsPath, b, want)
	}
	post(body, 409) // no such step yet
	catalog := strings.Replace(operationsDocument, `"mode": "check", "inputs": [{"host": true, "hosts": ["app-01"]`, `"mode": "apply", "inputs": [{"name":"HOST", "host": true, "hosts": ["app-01","app-02"]`, 1)
	if err := recordOperationReading(context.Background(), f.store, []byte(catalog), "", f.now); err != nil {
		t.Fatal(err)
	}
	view := f.call("session-token", http.MethodGet, "/api/operations", "", 200)
	if !strings.Contains(string(view["operations"]), `"change_machine":"app-01"`) {
		t.Fatalf("missing pinned target: %s", view["operations"])
	}
	f.call("reader", http.MethodPost, operationRunsPath, body, 403)
	post(strings.Replace(body, "app-01", "app-02", 1), 403)
	post(strings.Replace(body, "abc", "def", 1), 403)
	post(strings.Replace(body, "12:05", "12:01", 1), 410)
	post(strings.Replace(body, "12:05", "12:07", 1), 400)
	post(strings.Replace(body, "3f0c", "../x", 1), 400)
	f.executor.answer = http.StatusForbidden
	denied := f.view(post(strings.Replace(body, "3f0c", "3f0e", 1), 202))
	if got := f.until(denied.ID, "no grant", status(runRefused)); got.Reason != "not_granted" {
		t.Fatalf("unexpected refusal: %+v", got)
	}
	f.executor.set(func() {
		if f.executor.started != 0 || f.executor.puts != 1 {
			t.Fatalf("unauthorized run: starts=%d puts=%d", f.executor.started, f.executor.puts)
		}
		f.executor.answer, f.executor.puts, f.executor.lose = 0, 0, true
	})
	run := f.view(post(body, 202))
	f.until(run.ID, "lost PUT followed by GET", status(runRunning))
	post(strings.Replace(body, "12:05", "12:04", 1), 409)
	post(strings.Replace(body, "3f0c", "3f0d", 1), 409)
	f.executor.set(func() {
		f.executor.finish = map[string]any{"status": "succeeded", "finished_at": "2030-01-10T12:01:10Z"}
	})
	f.until(run.ID, "finished", status(runSucceeded))
	f.process()
	again := post(body, 202)
	if got := f.view(again); got.ID != run.ID || got.Status != runSucceeded || string(again["deduplicated"]) != "true" || got.Parameters["HOST"] != "app-01" || len(got.State) != 1 {
		t.Fatalf("replay: %+v", got)
	}
	// A replay reads an existing result even if the operation can no longer start.
	replay := func() {
		t.Helper()
		out := post(body, 202)
		if got := f.view(out); got.ID != run.ID || got.Status != runSucceeded || string(out["deduplicated"]) != "true" {
			t.Fatalf("lost completed change: %+v", got)
		}
	}
	changed := strings.Replace(catalog, `"revision": "abc"`, `"revision": "def"`, 1)
	if err := recordOperationReading(context.Background(), f.store, []byte(changed), "", f.clock()); err != nil {
		t.Fatal(err)
	}
	replay()
	spec.Changes[0].Revision = "def"
	f.pass(time.Hour)
	replay()
	post(strings.Replace(body, "apply", "check", 1), 409)
	post(strings.Replace(body, "app-01", "app-02", 1), 409)
	post(strings.Replace(body, "abc", "def", 1), 409)
	post(strings.Replace(body, "12:05", "12:04", 1), 409)
	f.call("reader", http.MethodPost, operationRunsPath, body, 403)
	post(strings.Replace(body, "3f0c", "3f0d", 1), 410)
	f.executor.set(func() {
		if f.executor.puts != 1 || f.executor.started != 1 {
			t.Fatalf("puts=%d started=%d", f.executor.puts, f.executor.started)
		}
	})
}
