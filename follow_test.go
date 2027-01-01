package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type followLab struct {
	*testing.T
	follower
	file    string
	policy  hostPolicy
	planned func()             // runs between planning and the write
	check   func(string) error // of the file before the write
}

// A real repository and journal around a file that the test user can own.
func newFollowLab(t *testing.T) *followLab {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	s, next := lab(t)
	l := &followLab{T: t, policy: hostPolicy{Machine: "lab"}}
	l.state, l.file = s, next("x", "").Target
	l.spec = DeclarationSpec{Repository: filepath.Join(t.TempDir(), "repo.git"), Branch: "main", Path: "machines.yaml"}
	l.git("init", "-q", "--bare", "-b", "main", l.spec.Repository)
	l.plan = func(text string) (machinePlan, hostPolicy, error) {
		roles, err := readDeclaration(strings.NewReader(text), builtInResources)
		if err != nil {
			return machinePlan{}, hostPolicy{}, err
		}
		r := roles[0]
		r.resources = []roleResource{{"file", l.file}}
		p := machinePlan{Machine: "lab", Installation: "one", roles: []declaredRole{r}, drift: l.policy.Drift}
		if path := s.currentBasis(); path != "" {
			p.basis, err = readBasis(path, "lab")
			must(t, err)
		}
		a := next("x", r.content)
		p.files = map[string]plannedFile{l.file: {content: r.content, mode: 0o644, check: l.check}}
		if !p.ignores(r, l.file) {
			p.compare(r, l.file, a.Before, a.Desired, "affect no service", "routine")
			p.observe(r, l.file, a.Before, a.Desired)
		}
		if l.planned != nil {
			l.planned()
		}
		return p, l.policy, nil
	}
	return l
}

func (l *followLab) git(args ...string) string {
	l.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Ann", "GIT_AUTHOR_EMAIL=ann@example.org", "GIT_COMMITTER_NAME=Ann", "GIT_COMMITTER_EMAIL=ann@example.org")
	out, err := cmd.CombinedOutput()
	if err != nil {
		l.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (l *followLab) push(content, comment string) string {
	l.Helper()
	work := l.TempDir()
	l.git("clone", "-q", l.spec.Repository, work)
	text := fmt.Sprintf("# %s\nversion: 1\nmachines: {lab: {roles: {test_file: {content: %s}}}}\n", comment, content)
	must(l.T, os.WriteFile(filepath.Join(work, "machines.yaml"), []byte(text), 0o600))
	l.git("-C", work, "add", ".")
	l.git("-C", work, "commit", "-q", "-m", comment)
	l.git("-C", work, "push", "-q", "origin", "HEAD:main")
	return l.git("-C", work, "rev-parse", "HEAD")
}

func (l *followLab) follow(state, content string, attempts int) followedRole {
	l.Helper()
	must(l.T, l.follower.run(l.Context()))
	return l.expect(state, content, attempts)
}

func (l *followLab) expect(state, content string, attempts int) followedRole {
	l.Helper()
	saved, err := readFollow(l.state.dir)
	must(l.T, err)
	all, err := l.state.attempts()
	must(l.T, err)
	data, _ := os.ReadFile(l.file)
	if len(saved.Roles) != 1 || saved.Roles[0].State != state || string(data) != content || len(all) != attempts {
		l.Fatalf("want %s %q after %d attempts, got %q after %d: %+v", state, content, attempts, data, len(all), saved)
	}
	return saved.Roles[0]
}

func TestFollowAppliesTheLatestCommitOnce(t *testing.T) {
	l := newFollowLab(t)
	first := l.push("one", "first")
	l.follow("in_place", "one", 1)
	before := inode(l.file)
	l.follow("in_place", "one", 1)
	if inode(l.file) != before {
		t.Fatal("a repeated event wrote again")
	}
	// Nobody reported these two, and a third arrives after planning.
	l.push("two", "missed")
	l.push("three", "missed")
	l.planned = func() {
		l.planned = nil
		l.push("four", "late")
	}
	role := l.follow("in_place", "four", 2)
	a, err := readAttempt(l.state.dir, role.Attempt)
	must(t, err)
	if tip := l.git("--git-dir="+l.spec.Repository, "rev-parse", "main"); a.Revision != tip || l.status.Revision != tip || role.Effect != "written" {
		t.Fatal(a, l.status)
	}
	// A restored or rewritten repository must not take the machine back.
	l.git("--git-dir="+l.spec.Repository, "update-ref", "refs/heads/main", first)
	if err := l.follower.run(t.Context()); err == nil || l.status.Problem == "" {
		t.Fatal("followed an older commit")
	}
	l.expect("in_place", "four", 2)
}

func TestFollowKeepsLocalEdits(t *testing.T) {
	l := newFollowLab(t)
	l.push("one", "first")
	l.follow("in_place", "one", 1)
	edit := func(content string) { must(t, os.WriteFile(l.file, []byte(content), 0o644)) }

	l.push("two", "second")
	l.planned = func() {
		l.planned = nil
		edit("hotfix")
	}
	if role := l.follow("blocked", "hotfix", 2); role.Effect != "not_written" || role.Reasons[0] != l.file+": drift" {
		t.Fatalf("%+v", role)
	}
	l.push("three", "third")
	l.follow("blocked", "hotfix", 2)
	edit("one")
	l.follow("in_place", "three", 3)
}

// A draft that happens to contain a local edit must not decide to keep it.
func TestApplySettlesOnlyTheAcceptedRole(t *testing.T) {
	l := newFollowLab(t)
	l.push("one", "first")
	l.follow("in_place", "one", 1)
	must(t, os.WriteFile(l.file, []byte("hotfix"), 0o644))
	draft := func() machinePlan {
		p, _, err := l.plan("version: 1\nmachines: {lab: {roles: {test_file: {content: hotfix}}}}\n")
		must(t, err)
		other := declaredRole{name: "other", resources: []roleResource{{"file", "/other"}}}
		p.roles = append(p.roles, other)
		p.compare(other, "/other", "absent", "new", "affect no service", "routine")
		p.observe(other, "/other", "absent", "new")
		return p
	}
	before, err := os.ReadFile(l.state.basisPath())
	must(t, err)
	p := draft()
	scope := p.scope(l.policy, "other").fingerprint()
	for role, accepted := range map[string]string{"test_file": p.scope(l.policy, "test_file").fingerprint(), "other": "sha256:0"} {
		p := draft()
		if l.state.accept(&p, l.policy, role, accepted, &attempt{ID: "refused", Actor: "ann"}) == nil {
			t.Fatal("accepted", role)
		}
	}
	must(t, l.state.accept(&p, l.policy, "other", scope, &attempt{ID: "accepted", Actor: "ann"}))
	if after, err := os.ReadFile(l.state.basisPath()); err != nil || string(after) != string(before) {
		t.Fatalf("%v\n%s", err, after)
	}
	l.follow("blocked", "hotfix", 1)
}

func TestFollowDriftPolicy(t *testing.T) {
	l := newFollowLab(t)
	edit := func(content string) { must(t, os.WriteFile(l.file, []byte(content), 0o644)) }
	mode := func(m string) { l.policy.Drift = map[string]string{l.file: m} }
	l.push("one", "first")
	l.follow("in_place", "one", 1)

	// The declaration accepts an edit, so the next change builds on it.
	edit("hotfix")
	l.follow("blocked", "hotfix", 1)
	l.push("hotfix", "accept")
	l.follow("in_place", "hotfix", 1)
	l.push("two", "second")
	l.follow("in_place", "two", 2)

	// An edit from before reconcile stays until somebody decides.
	edit("conflict")
	mode("reconcile")
	l.follow("blocked", "conflict", 2)
	l.push("three", "third")
	l.follow("blocked", "conflict", 2)
	basis, err := readBasis(l.state.basisPath(), "lab")
	must(t, err)
	basis[0] = basisEntry{Machine: "lab", Role: "test_file", Target: l.file, Adopt: liveFile(l.file)}
	must(t, l.state.saveBasis(basis))
	l.follow("in_place", "three", 3)

	// The same for a deletion. Without its entry the missing file is created.
	l.policy.Drift = nil
	l.follow("in_place", "three", 3)
	must(t, os.Remove(l.file))
	mode("reconcile")
	l.follow("blocked", "", 3)
	must(t, l.state.saveBasis(planBasis{}))
	l.follow("in_place", "three", 4)

	// Later edits are undone, also when the same one keeps coming back.
	for n := range followTries + 2 {
		edit("again")
		l.follow("in_place", "three", 5+n)
	}
	attempts := 4 + followTries + 2
	must(t, os.Remove(l.file))
	attempts++
	l.follow("in_place", "three", attempts)
	l.policy.RequireWindow = true
	edit("waits")
	l.follow("waiting", "waits", attempts)
	l.policy.RequireWindow = false
	attempts++
	l.follow("in_place", "three", attempts)

	mode("ignore")
	edit("mine")
	l.push("four", "fourth")
	if role := l.follow("in_place", "mine", attempts); len(role.Ignored) != 1 {
		t.Fatalf("%+v", role)
	}
	// Neither policy takes back what was edited in the meantime.
	mode("reconcile")
	l.follow("blocked", "mine", attempts)
	l.policy.Drift = nil
	l.follow("blocked", "mine", attempts)
}

func TestFollowWaitsWithOneQuestion(t *testing.T) {
	l := newFollowLab(t)
	l.policy.RequireWindow = true
	l.push("one", "first")
	asked := l.follow("waiting", "", 0)
	time.Sleep(2 * time.Millisecond)
	revision := l.push("one", "only a comment")
	again := l.follow("waiting", "", 0)
	if again.Scope != asked.Scope || !again.Since.Equal(asked.Since) || l.status.Revision != revision {
		t.Fatalf("%+v\n%+v", asked, again)
	}
	l.push("two", "another effect")
	if other := l.follow("waiting", "", 0); other.Scope == asked.Scope || other.Since.Equal(asked.Since) {
		t.Fatalf("%+v", other)
	}
}

func TestFollowAfterAnInterruptedAttempt(t *testing.T) {
	l := newFollowLab(t)
	l.push("one", "first")
	l.follow("in_place", "one", 1)
	interrupted := func(id string) attempt {
		a := attempt{ID: id, Machine: "lab", Installation: "one", Role: "test_file", Target: l.file, Before: liveFile(l.file), Left: []string{l.file}}
		a.Desired = strings.Replace(a.Before, digest("one"), digest("two"), 1)
		must(t, l.state.begin(&a))
		return a
	}
	// Nothing was written, so the change can go on.
	interrupted("killed-before")
	l.push("two", "second")
	l.follow("in_place", "two", 3)

	// Somebody replaced the file while the result was open.
	a := interrupted("killed-after")
	interruptBeforeInstall(t, l.state, &a)
	must(t, os.WriteFile(l.file, []byte("other"), 0o644))
	l.push("three", "third")
	l.follow("unknown", "other", 4)
	// Going back to the known value does not explain what happened.
	must(t, os.WriteFile(l.file, []byte("two"), 0o644))
	l.follow("unknown", "two", 4)
	by := attempt{ID: "by-hand", Machine: "lab", Installation: "one", Role: "test_file", Target: l.file}
	must(t, l.state.begin(&by))
	must(t, l.state.finish(&by, errors.New("looked into it")))
	l.follow("in_place", "three", 6)
}

func TestFollowStopsRepeatingAFailure(t *testing.T) {
	l := newFollowLab(t)
	l.check = func(string) error { return errors.New("rejected") }
	l.push("one", "first")
	for run := 1; run <= followTries+2; run++ {
		if role := l.follow("failed", "", min(run, followTries)); role.Reasons[0] != "rejected" {
			t.Fatalf("%+v", role)
		}
	}
	l.check = nil
	l.follow("failed", "", followTries)
	l.push("one", "try again")
	l.follow("in_place", "one", followTries+1)
}

// Each role is asked where its own service listens, also while a change waits.
func TestFollowHealthBesideAnotherService(t *testing.T) {
	serve := func(body string) netip.AddrPort {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }))
		t.Cleanup(s.Close)
		return netip.MustParseAddrPort(s.Listener.Addr().String())
	}
	healthy, sick, proxy := serve(`{"health":"true"}`), serve(`{"health":"false"}`), serve("")
	unused := httptest.NewServer(nil)
	closed := netip.MustParseAddrPort(unused.Listener.Addr().String())
	unused.Close()
	for _, tc := range []struct {
		name, state string
		declared    netip.AddrPort
		live, want  string
	}{
		{"in place", "in_place", healthy, healthy.String(), "ok"},
		{"in place, sick", "in_place", sick, sick.String(), "failing"},
		{"in place, no answer", "in_place", closed, closed.String(), "unknown"},
		{"waiting", "waiting", closed, healthy.String(), "ok"},
		{"waiting, sick", "waiting", healthy, sick.String(), "failing"},
		{"blocked, not running, port taken", "blocked", healthy, "absent", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := machinePlan{listening: []netip.AddrPort{proxy}, Observe: []observedTarget{{Role: "etcd", Target: "listener etcd", Live: tc.live}},
				roles: []declaredRole{{name: "caddy", routes: []proxyRoute{{listen: closed}}}, {name: "etcd", client: tc.declared}}}
			f := follower{status: followStatus{Roles: []followedRole{{Role: "caddy", State: "waiting"}, {Role: "etcd", State: tc.state}}}}
			f.checkHealth(&p)
			if r := f.status.Roles; r[0].Health != "ok" || r[1].Health != tc.want {
				t.Fatalf("%+v", r)
			}
		})
	}
}
