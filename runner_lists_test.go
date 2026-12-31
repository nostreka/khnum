package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const deployerPanel = `{
	"runners": [{"name": "deployer", "label": "Routes", "token_file": %[1]q}],
	"metrics_token_file": %[2]q,
	"checks_token_file": %[2]q,
	"deployments": {"url": "https://deployer.example.org/fleet", "timeout": "5s", "interval": "1m", "names": {"files": "Files"}},
	"resources": [
		{"host": "machine-1", "name": "Server", "target": "app-01"},
		{"host": "machine-1", "installation": "i", "service": "mail", "name": "Mail", "deployment": "mail/main"}]
}`

func routeJSON(id, service, unit string) string {
	return fmt.Sprintf(`{"id":%q,"host":"app-01","installation":%q,"service":%q,"check":%q,"url":"https://%s.example.org/","statuses":["200"],"timeout":"1s","interval":"1m","valid_for":"3m"}`,
		id, unit, service, id, service)
}

func routesJSON(revision string, routes ...string) string {
	return fmt.Sprintf(`{"version":1,"runner":"deployer","revision":%q,"checks":[%s]}`, revision, strings.Join(routes, ","))
}

type inboxFixture struct {
	t            *testing.T
	config, path string
	now          time.Time
	srv          *Server
	server       *httptest.Server
	runner       runner
}

func (f *inboxFixture) start() {
	f.t.Helper()
	inbox, cfg, err := newProbeInbox([]byte(f.config), "", "")
	if err != nil {
		f.t.Fatal(err)
	}
	store, err := OpenStore(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	if cfg, err = inbox.restore(f.t.Context(), store, cfg); err != nil {
		f.t.Fatal(err)
	}
	if f.srv, err = NewServer(cfg, store, "session", func() time.Time { return f.now }); err != nil {
		f.t.Fatal(err)
	}
	inbox.attach(f.srv)
	f.server = httptest.NewServer(f.srv.Handler())
	f.runner.origin = f.server.URL
}

func (f *inboxFixture) stop() {
	f.server.Close()
	f.srv.store.Close()
}

func (f *inboxFixture) send(list string) (*generation, error) {
	f.t.Helper()
	parsed, err := parseProbeList([]byte(list))
	if err != nil {
		f.t.Fatal(err)
	}
	cfg, err := parsePanelConfig([]byte(`{}`), parsed)
	if err != nil {
		f.t.Fatal(err)
	}
	g := &generation{list: parsed, cfg: cfg, data: []byte(list)}
	return g, f.runner.sendList(f.t.Context(), g)
}

// measure records one result of every check at the runner and forwards it.
func (f *inboxFixture) measure(g *generation, outcome string, status int) error {
	f.t.Helper()
	for _, c := range g.cfg.Checks {
		if _, err := f.runner.store.RecordSample(f.t.Context(), Sample{CheckID: c.ID, Target: c.Target, Source: c.URL, Revision: c.revision,
			MeasuredAt: f.now, ReceivedAt: f.now, ValidFor: c.validForDur, Status: status, Outcome: outcome}); err != nil {
			f.t.Fatal(err)
		}
	}
	_, err := f.runner.forward(f.t.Context(), g)
	return err
}

func (f *inboxFixture) checks(token string) (int, map[string]checkReading) {
	f.t.Helper()
	req := httptest.NewRequest("GET", "http://127.0.0.1/api/checks", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	var v struct{ Checks []checkReading }
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			f.t.Fatal(err)
		}
	}
	out := map[string]checkReading{}
	for _, c := range v.Checks {
		out[c.ID] = c
	}
	return w.Code, out
}

func newInboxFixture(t *testing.T) *inboxFixture {
	t.Helper()
	dir := t.TempDir()
	write := func(name, value string) string {
		path := filepath.Join(dir, name)
		if err := writeTokenFile(path, value); err != nil {
			t.Fatal(err)
		}
		return path
	}
	f := &inboxFixture{t: t, path: filepath.Join(dir, "panel.db"), now: time.Now().UTC().Add(-3 * time.Hour)}
	f.config = fmt.Sprintf(deployerPanel, write("runner", "runner-token-of-the-deployer"), write("metrics", "metrics-token"))
	f.runner = runner{store: testProbeStore(t, ":memory:"), token: "runner-token-of-the-deployer"}
	f.start()
	t.Cleanup(func() { f.stop() })
	return f
}

// Catches: a panel that needs a restart for a new route, keeps a removed one,
// forgets the list in a restart or shows a route apart from its service.
func TestRunnerSendsItsList(t *testing.T) {
	f := newInboxFixture(t)
	mail, files := routeJSON("route/mail", "mail", "main"), routeJSON("route/files", "files", "main")
	g, err := f.send(routesJSON("a", mail, files))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.measure(g, "ok", 200); err != nil {
		t.Fatal(err)
	}
	code, got := f.checks("metrics-token")
	if code != 200 || len(got) != 2 {
		t.Fatal(code, got)
	}
	if c := got["route/mail"]; c.State != "ok" || c.Resource != "machine-1/i/mail" || c.Name != "Mail" || c.Runner != "deployer" {
		t.Errorf("declared service: %+v", c)
	}
	if c := got["route/files"]; c.State != "ok" || c.Resource != "machine-1/main/files" || c.Name != "Files" {
		t.Errorf("service known only from the list: %+v", c)
	}
	if resource, host := f.srv.config().locate("files/main", "app-01"); resource != "machine-1/main/files" || host != "machine-1" {
		t.Errorf("deployment stands apart from its route: %q %q", resource, host)
	}
	overview, err := EvaluateScope(f.srv.config(), "runner/deployer", nil, f.now)
	if err != nil || overview.Scope.Label != "Routes" || overview.Counts.Required != 2 {
		t.Errorf("scope: %+v %v", overview.Scope, err)
	}

	f.stop()
	f.start()
	if _, got = f.checks("metrics-token"); got["route/mail"].State != "ok" {
		t.Fatalf("restart lost the list: %+v", got)
	}

	next, err := parseProbeList([]byte(routesJSON("b", mail)))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parsePanelConfig([]byte(`{}`), next)
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	g = &generation{list: next, cfg: cfg, data: []byte(routesJSON("b", mail))}
	if err := f.measure(g, "ok", 200); err != errPanelMismatch {
		t.Fatalf("results of an unknown list: %v", err)
	}
	if err := f.runner.sendList(t.Context(), g); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.forward(t.Context(), g); err != nil {
		t.Fatal(err)
	}
	if _, got = f.checks("metrics-token"); len(got) != 1 || !got["route/mail"].MeasuredAt.Equal(f.now) {
		t.Fatalf("removed route stays: %+v", got)
	}
}

// Catches: a runner that changes another runner's checks, and a bad list that
// replaces a good one.
func TestRunnerListIsRefused(t *testing.T) {
	f := newInboxFixture(t)
	if _, err := f.send(routesJSON("a", routeJSON("route/mail", "mail", "main"))); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		token, body string
		want        int
	}{
		"no token":       {"", routesJSON("b"), 401},
		"metrics token":  {"metrics-token", routesJSON("b"), 401},
		"another runner": {f.runner.token, strings.Replace(routesJSON("b"), "deployer", "west", 1), 403},
		"not a list":     {f.runner.token, `{"version":2}`, 400},
		"bad check":      {f.runner.token, strings.Replace(routesJSON("b", routeJSON("x", "mail", "main")), `"1m"`, `"often"`, 1), 422},
	} {
		req := httptest.NewRequest("PUT", "http://127.0.0.1/api/probes/v1/list", strings.NewReader(c.body))
		req.Header.Set("Authorization", "Bearer "+c.token)
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		if w.Code != c.want {
			t.Errorf("%s: got %d %s", name, w.Code, w.Body)
		}
	}
	if code, got := f.checks("metrics-token"); code != 200 || len(got) != 1 {
		t.Fatalf("good list replaced: %+v", got)
	}
	if code, _ := f.checks(f.runner.token); code != 401 {
		t.Fatal("the runner token reads checks:", code)
	}
}

// Catches: a proxy reload shown as an outage, an outage hidden by the last good
// result, and an old result shown as current when the runner stops.
func TestCheckStates(t *testing.T) {
	f := newInboxFixture(t)
	g, err := f.send(routesJSON("a", routeJSON("route/mail", "mail", "main")))
	if err != nil {
		t.Fatal(err)
	}
	start := f.now
	want := func(state string) checkReading {
		t.Helper()
		_, got := f.checks("metrics-token")
		if got["route/mail"].State != state {
			t.Fatalf("after %s: got %+v, want %s", f.now.Sub(start), got["route/mail"], state)
		}
		return got["route/mail"]
	}
	step := func(outcome string, status int) {
		t.Helper()
		f.now = f.now.Add(time.Minute)
		if err := f.measure(g, outcome, status); err != nil {
			t.Fatal(err)
		}
	}
	want("unknown")
	step("ok", 200)
	good := f.now
	want("ok")
	step("read_error", 0)
	step("timeout", 0)
	if c := want("ok"); c.Outcome != "timeout" || !c.ValidUntil.Equal(good.Add(3*time.Minute)) {
		t.Fatalf("missed attempts are hidden: %+v", c)
	}
	step("read_error", 0)
	want("failing")
	step("ok", 200)
	want("ok")
	step("unexpected_status", 502)
	want("failing")
	step("read_error", 0)
	want("failing")
	step("certificate_error", 0)
	want("failing")
	step("ok", 200)
	f.now = f.now.Add(4 * time.Minute)
	want("unknown")

	// The runner stops after one missed attempt, then comes back to an outage.
	step("ok", 200)
	step("read_error", 0)
	f.now = f.now.Add(time.Hour)
	want("unknown")
	step("read_error", 0)
	want("unknown")
	step("read_error", 0)
	want("failing")
}

// Catches: a new route that starts with an error reported as broken at once,
// or never.
func TestCheckStateFromTheFirstAttempt(t *testing.T) {
	f := newInboxFixture(t)
	g, err := f.send(routesJSON("a", routeJSON("route/mail", "mail", "main")))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"unknown", "unknown", "failing"} {
		f.now = f.now.Add(time.Minute)
		if err := f.measure(g, "timeout", 0); err != nil {
			t.Fatal(err)
		}
		if _, got := f.checks("metrics-token"); got["route/mail"].State != want {
			t.Fatalf("attempt %d: %+v", i+1, got["route/mail"])
		}
	}
	// The panel's clock is set back to before the last attempt.
	f.now = f.now.Add(-10 * time.Minute)
	if _, got := f.checks("metrics-token"); got["route/mail"].State != "unknown" {
		t.Fatalf("attempts from the future: %+v", got["route/mail"])
	}
}

// Catches: a silent Gatus feed reported as an outage of every service in it.
func TestSilentFeedIsNoOutage(t *testing.T) {
	store := testProbeStore(t, ":memory:")
	spec := CheckSpec{ID: "web", Target: Target{Host: "h", Installation: "i", Service: "web", Check: "gatus"}, URL: "https://monitor.example.org/", revision: "gatus:web", external: true}
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct{ outcome, want string }{{"read_error", "unknown"}, {"timeout", "unknown"}, {"read_error", "unknown"}, {"gatus_failed", "failing"}} {
		now = now.Add(time.Minute)
		if _, err := store.RecordSample(t.Context(), Sample{CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
			MeasuredAt: now, ReceivedAt: now, ValidFor: 3 * time.Minute, Outcome: c.outcome}); err != nil {
			t.Fatal(err)
		}
		states, err := store.AllStates(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got := readingState(viewCheck(spec, states["web"], true, now), states["web"], now); got != c.want {
			t.Fatalf("after %s: got %s, want %s", c.outcome, got, c.want)
		}
	}
}

// Catches: a token for a runner with a fixed list that a declaration replaces.
func TestFixedListKeepsItsRunner(t *testing.T) {
	dir := t.TempDir()
	list, fixed, declared := filepath.Join(dir, "list"), filepath.Join(dir, "fixed"), filepath.Join(dir, "declared")
	for path, data := range map[string]string{list: routesJSON("a"), fixed: "token-of-the-fixed-list", declared: "token-of-the-declaration"} {
		if err := writeTokenFile(path, data); err != nil {
			t.Fatal(err)
		}
	}
	config := fmt.Sprintf(`{"runners": [{"name": "deployer", "token_file": %q}]}`, declared)
	if _, _, err := newProbeInbox([]byte(config), list, fixed); err == nil {
		t.Fatal("two tokens for one runner")
	}
}
