package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type agentLab struct {
	*testing.T
	dir, repo string
	cfg       *PanelConfig
	store     *Store
	server    *Server
	web       *httptest.Server
}

func (l *agentLab) git(args ...string) string {
	l.Helper()
	out, err := exec.Command("git", append([]string{"-c", "user.name=Ann", "-c", "user.email=ann@example.org"}, args...)...).CombinedOutput()
	if err != nil {
		l.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (l *agentLab) token(name string) string { return filepath.Join(l.dir, name) }

func newAgentLab(t *testing.T) *agentLab {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	l := &agentLab{T: t, dir: t.TempDir()}
	l.repo = filepath.Join(l.dir, "repo.git")
	work := filepath.Join(l.dir, "work")
	l.git("init", "-q", "--bare", "-b", "main", l.repo)
	l.git("init", "-q", "-b", "main", work)
	must(t, os.WriteFile(filepath.Join(work, "machines.yaml"), []byte(editedYAML), 0o600))
	l.git("-C", work, "add", ".")
	l.git("-C", work, "commit", "-q", "-m", "First")
	l.git("-C", work, "push", "-q", l.repo, "main")
	for name, token := range map[string]string{"reader": "read-secret", "keeper": "keep-secret", "twin-a": "shared", "twin-b": "shared"} {
		must(t, os.WriteFile(l.token(name), []byte(token+"\n"), 0o600))
	}
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	t.Cleanup(probe.Close)
	var err error
	l.cfg, err = ParsePanelConfig(fmt.Appendf(nil, `{"scopes":[{"id":"s","name":"S","checks":["c"]}],
		"checks":[{"id":"c","host":"lab-01","installation":"one","check":"up","url":%q,"expect":"ok","timeout":"1s","interval":"1h","valid_for":"1h"}],
		"declaration":{"repository":%q,"branch":"main","path":"machines.yaml"},
		"agents":[{"id":"reader","token_file":%q},{"id":"keeper","token_file":%q,"recheck":true,"propose":["lab-01"]},
			{"id":"twin-a","token_file":%q,"recheck":true},{"id":"twin-b","token_file":%q}]}`,
		probe.URL, l.repo, l.token("reader"), l.token("keeper"), l.token("twin-a"), l.token("twin-b")))
	must(t, err)
	l.store, err = OpenStore(filepath.Join(l.dir, "khnum.db"))
	must(t, err)
	t.Cleanup(func() { l.store.Close() })
	l.server, err = NewServer(l.cfg, l.store, "owner", nil)
	must(t, err)
	l.web = httptest.NewServer(l.server.Handler())
	t.Cleanup(l.web.Close)
	return l
}

func (l *agentLab) call(name, method, path, body string, want int, into any) {
	l.Helper()
	token, err := loadCLIToken(l.token(name))
	must(l.T, err)
	r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	l.server.Handler().ServeHTTP(w, r)
	if w.Code != want {
		l.Fatalf("%s %s %s: got %d, want %d: %s", name, method, path, w.Code, want, w.Body)
	}
	if into != nil {
		must(l.T, json.Unmarshal(w.Body.Bytes(), into))
	}
}

// edit moves the first route of a machine to another port.
func (l *agentLab) edit(machine string, port int) declarationEdit {
	l.Helper()
	var view declarationView
	l.call("reader", "GET", "/api/declaration", "", 200, &view)
	i := slices.IndexFunc(view.Machines, func(m machineParams) bool { return m.Machine == machine })
	edit := declarationEdit{Base: view.Revision, machineParams: view.Machines[i]}
	edit.Caddy.Routes[0].Listen = fmt.Sprintf("127.0.0.1:%d", port)
	return edit
}

func text(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	must(t, err)
	return string(data)
}

// Catches: an agent that reaches past its own permissions, and access that
// outlives its token file.
func TestAgentAccess(t *testing.T) {
	l := newAgentLab(t)
	const path = "/api/declaration"
	tip := l.git("--git-dir="+l.repo, "rev-parse", "main")
	edit := l.edit("lab-01", 8090)
	plan := text(t, edit)
	direct, review := edit, edit
	direct.SaveOn, review.SaveOn, review.Review = edit.Base, edit.Base, true

	l.call("reader", "GET", "/api/overview", "", 200, nil)
	l.call("reader", "POST", path, plan, 403, nil)
	l.call("reader", "POST", path, text(t, review), 403, nil)
	l.call("reader", "POST", "/api/rechecks", `{"check_id":"c"}`, 403, nil)
	l.call("keeper", "POST", path, text(t, l.edit("lab-02", 8095)), 403, nil)
	l.call("keeper", "POST", path, text(t, direct), 403, nil)
	l.call("keeper", "POST", "/session", `{"token":"keep-secret"}`, 401, nil)
	l.call("twin-a", "GET", path, "", 401, nil)
	if refs := l.git("--git-dir="+l.repo, "for-each-ref", "--format=%(objectname)"); refs != tip {
		t.Fatalf("a refused request wrote to Git: %s", refs)
	}

	var preview declarationPreview
	l.call("keeper", "POST", path, plan, 200, &preview)
	var first, again struct{ Revision string }
	l.call("keeper", "POST", path, text(t, review), 200, &first)
	l.call("keeper", "POST", path, text(t, review), 200, &again)
	if first != again || preview.Revision != edit.Base || len(preview.Effects) == 0 {
		t.Fatal(first, again, preview)
	}
	var change changeView
	l.call("reader", "GET", changePath+first.Revision, "", 200, &change)
	if change.Actor != "agent:keeper" || change.Subject != "Edit lab-01" || change.Review != "pending" || change.InBranch || change.OnMachine {
		t.Fatalf("%+v", change)
	}
	l.call("reader", "GET", changePath+tip, "", 404, nil)

	// The reviewer squashes the proposal on top of another change.
	work := filepath.Join(l.dir, "work")
	must(t, os.WriteFile(filepath.Join(work, "notes"), []byte("x"), 0o600))
	l.git("-C", work, "add", ".")
	l.git("-C", work, "commit", "-q", "-m", "Notes")
	l.git("-C", work, "fetch", "-q", l.repo, "refs/khnum/pulls/*:refs/pulls/*")
	l.git("-C", work, "cherry-pick", "--no-commit", first.Revision)
	l.git("-C", work, "commit", "-q", "-m", "Squashed")
	l.git("-C", work, "push", "-q", l.repo, "main")
	l.call("reader", "GET", changePath+first.Revision, "", 200, &change)
	if !change.InBranch {
		t.Fatalf("%+v", change)
	}

	// A probe already accepted must not start after the token is gone.
	var probes atomic.Int32
	l.server.rechecks.probe = func(context.Context, CheckSpec) Observation {
		probes.Add(1)
		return Observation{Status: 200, Outcome: "ok"}
	}
	l.call("keeper", "POST", "/api/rechecks", `{"check_id":"c"}`, 202, nil)
	l.server.rechecks.Wait()
	r := httptest.NewRequest("POST", "/api/rechecks", strings.NewReader(`{"check_id":"c"}`))
	r.Header.Set("Authorization", "Bearer keep-secret")
	principal, ok := l.server.authenticate(r)
	if !ok || probes.Load() != 1 {
		t.Fatal(principal, probes.Load())
	}
	l.server.rechecks.mu.Lock() // hold the start until the token is gone
	done := make(chan int)
	go func() {
		w := httptest.NewRecorder()
		l.server.handleAPITriggerRecheck(w, r)
		done <- w.Code
	}()
	time.Sleep(50 * time.Millisecond)
	must(t, os.Remove(l.token("keeper")))
	l.server.rechecks.mu.Unlock()
	<-done
	l.server.rechecks.Wait()
	if probes.Load() != 1 {
		t.Fatal("probe ran after revocation")
	}
	if _, ok := l.server.authenticate(r); ok {
		t.Fatal("a removed token still works")
	}
	// Access of everybody else stays.
	l.call("reader", "GET", path, "", 200, nil)
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

// Catches: a difference between what the same agent may do through MCP, the
// CLI and the API.
func TestAgentMCPAndCLI(t *testing.T) {
	l := newAgentLab(t)
	connect := func(token string) (*mcp.ClientSession, error) {
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		return client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: l.web.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer(token)}}, nil)
	}
	if _, err := connect("owner"); err == nil {
		t.Fatal("MCP accepted the token of the owner")
	}
	tools := func(s *mcp.ClientSession) (names []string) {
		list, err := s.ListTools(t.Context(), nil)
		must(t, err)
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
		}
		return names
	}
	use := func(s *mcp.ClientSession, name string, args any) (string, bool) {
		t.Helper()
		result, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		must(t, err)
		return result.Content[0].(*mcp.TextContent).Text, result.IsError
	}
	reader, err := connect("read-secret")
	must(t, err)
	defer reader.Close()
	if names := tools(reader); slices.Contains(names, "propose_change") || slices.Contains(names, "run_check") || !slices.Contains(names, "get_change") {
		t.Fatal(names)
	}
	keeper, err := connect("keep-secret")
	must(t, err)
	defer keeper.Close()

	edit := l.edit("lab-01", 8090)
	answer, failed := use(keeper, "plan_change", planInput{edit.Base, edit.machineParams})
	var preview declarationPreview
	if failed || json.Unmarshal([]byte(answer), &preview) != nil || preview.Diff == "" {
		t.Fatal(answer)
	}
	other := l.edit("lab-02", 8095)
	if answer, failed := use(keeper, "plan_change", planInput{other.Base, other.machineParams}); !failed || !strings.Contains(answer, "may not propose") {
		t.Fatal(answer)
	}
	if answer, failed := use(keeper, "propose_change", proposeInput{planInput: planInput{edit.Base, edit.machineParams}}); !failed {
		t.Fatal(answer)
	}
	answer, failed = use(keeper, "propose_change", proposeInput{planInput{edit.Base, edit.machineParams}, preview.Revision})
	var saved struct{ Revision string }
	if failed || json.Unmarshal([]byte(answer), &saved) != nil {
		t.Fatal(answer)
	}

	file := filepath.Join(l.dir, "edit.json")
	must(t, os.WriteFile(file, []byte(text(t, edit)), 0o600))
	cli := func(want int, token string, args ...string) string {
		t.Helper()
		var out, problems bytes.Buffer
		args = append([]string{args[0], "-server", l.web.URL, "-token-file", l.token(token)}, args[1:]...)
		if code := runChange(args, nil, &out, &problems); code != want {
			t.Fatalf("%v: exit %d: %s", args, code, &problems)
		}
		return out.String() + problems.String()
	}
	if !strings.Contains(cli(0, "reader", "show"), edit.Base) || !strings.Contains(cli(0, "keeper", "plan", file), `"diff"`) {
		t.Fatal("missing plan")
	}
	if again := cli(0, "keeper", "propose", "-preview", preview.Revision, file); !strings.Contains(again, saved.Revision) {
		t.Fatal(again)
	}
	if out := cli(2, "reader", "propose", "-preview", preview.Revision, file); !strings.Contains(out, "HTTP 403") {
		t.Fatal(out)
	}
	cli(2, "keeper", "propose", file)
	if out := cli(0, "reader", "result", saved.Revision); !strings.Contains(out, `"review":"pending"`) {
		t.Fatal(out)
	}
	if answer, failed := use(reader, "get_change", map[string]string{"revision": saved.Revision}); failed || !strings.Contains(answer, `"in_branch":false`) {
		t.Fatal(answer)
	}
	must(t, os.Remove(l.token("reader")))
	if _, err := reader.ListTools(t.Context(), nil); err == nil {
		t.Fatal("an open MCP session outlived the token")
	}
}

// Catches: an event lost to an outage, a second event for the same state, and
// a repeated delivery that cannot be recognized.
func TestEvents(t *testing.T) {
	l := newAgentLab(t)
	edit := l.edit("lab-01", 8090)
	edit.SaveOn, edit.Review = edit.Base, true
	var saved struct{ Revision string }
	l.call("keeper", "POST", "/api/declaration", text(t, edit), 200, &saved)

	var received []Event
	answer := http.StatusServiceUnavailable
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte("key"))
		mac.Write(body)
		if r.Header.Get("X-Khnum-Signature-256") != fmt.Sprintf("sha256=%x", mac.Sum(nil)) {
			t.Error("wrong signature")
		}
		var e Event
		must(t, json.Unmarshal(body, &e))
		received = append(received, e)
		w.WriteHeader(answer)
	}))
	defer hook.Close()
	must(t, os.WriteFile(l.token("url"), []byte(hook.URL+"/private-path\n"), 0o600))
	must(t, os.WriteFile(l.token("key"), []byte("key\n"), 0o600))
	now := time.Now()
	start := func() *eventWatcher {
		return &eventWatcher{spec: l.cfg.Declaration, hook: &EventsSpec{URLFile: l.token("url"), SecretFile: l.token("key")},
			store: l.store, dir: l.dir, logger: log.New(io.Discard, "", 0), now: func() time.Time { return now }}
	}
	w := start()
	if err := w.once(t.Context()); err == nil || strings.Contains(err.Error(), "private-path") {
		t.Fatal(err)
	}
	must(t, w.once(t.Context())) // too early for another attempt
	if len(received) != 1 {
		t.Fatal(received)
	}
	// A restart repeats the delivery with the same ID.
	answer = http.StatusNoContent
	w = start()
	must(t, w.once(t.Context()))
	must(t, w.once(t.Context()))
	if len(received) != 2 || received[0].ID == "" || received[0].ID != received[1].ID || received[1].Proposal.Revision != saved.Revision {
		t.Fatalf("%+v", received)
	}

	follow := func(change func(*followStatus)) {
		status := followStatus{Repository: l.repo, Branch: "main", Path: "machines.yaml", Machine: "lab-01", CheckedAt: now,
			Roles: []followedRole{{Role: "caddy", State: "in_place", Health: "ok", Attempt: "one"}}}
		change(&status)
		must(t, os.WriteFile(followPath(l.dir), []byte(text(t, status)), 0o600))
		must(t, w.once(t.Context()))
	}
	l.git("--git-dir="+l.repo, "notes", "--ref=khnum-review", "add", "-m", "approved", saved.Revision)
	must(t, w.once(t.Context()))
	l.git("--git-dir="+l.repo, "update-ref", "refs/heads/main", saved.Revision)
	follow(func(s *followStatus) { s.Roles[0].State = "pending" })
	follow(func(s *followStatus) {})
	now = now.Add(time.Minute)
	follow(func(s *followStatus) { s.Revision = saved.Revision }) // the same result
	follow(func(s *followStatus) { s.Roles[0].Health = "failing" })
	follow(func(s *followStatus) {})
	var got []string
	for _, e := range received[2:] {
		if e.Proposal != nil {
			got = append(got, fmt.Sprint(e.Proposal.Review, " ", e.Proposal.InBranch))
		} else {
			got = append(got, e.Machine.Roles[0].Health)
		}
	}
	if strings.Join(got, " ") != "approved false approved true ok failing ok" {
		t.Fatal(got)
	}

	var page struct {
		Events []Event
		Next   int64
	}
	l.call("reader", "GET", "/api/events?limit=2", "", 200, &page)
	if len(page.Events) != 2 || page.Events[0].ID != received[0].ID {
		t.Fatalf("%+v", page)
	}
	l.call("reader", "GET", fmt.Sprintf("/api/events?after=%d", page.Next), "", 200, &page)
	if len(page.Events) != 4 {
		t.Fatalf("%+v", page)
	}
	l.call("reader", "GET", "/api/events?after=x", "", 400, nil)
}
