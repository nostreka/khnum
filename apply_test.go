package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Closing the state without finishing releases the lock like a killed process.
func lab(t *testing.T) (*targetState, func(id, content string) attempt) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := lockTarget(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.close() })
	path := filepath.Join(dir, "file")
	return s, func(id, content string) attempt {
		// Files keep the group of their directory on some systems.
		probe := filepath.Join(dir, "attrs")
		if err := installFile(probe, nil, 0o644, false, nil); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(probe)
		if err != nil {
			t.Fatal(err)
		}
		return attempt{ID: id, Machine: "lab", Role: "test_file", Target: path, Before: liveFile(path),
			Desired: fmt.Sprintf("%s %s", fileAttributes(info), digest(content))}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAttemptWritesOnce(t *testing.T) {
	s, next := lab(t)
	for i, content := range []string{"one", "two"} {
		a := next(fmt.Sprint("op-", i), content)
		must(t, s.begin(&a))
		if s.begin(&a) == nil {
			t.Fatal("ID used twice")
		}
		must(t, s.finish(&a, s.write(&a, content, 0o644)))
		if a.Effect != "written" || a.Reason != "" {
			t.Fatal(a)
		}
		basis, err := readBasis(s.basisPath(), "lab")
		must(t, err)
		if len(basis) != 1 || basis[0].Applied != a.Desired {
			t.Fatal(basis)
		}
	}
}

func TestTargetLock(t *testing.T) {
	s, next := lab(t)
	a := next("op", "one")
	must(t, s.begin(&a))
	if _, err := lockTarget(s.dir); !errors.Is(err, errTargetBusy) {
		t.Fatal(err)
	}
	if got, err := inspectAttempt(s.dir, "op"); err != nil || got.State != "running" {
		t.Fatal(got, err)
	}
	s.close()
	if got, err := inspectAttempt(s.dir, "op"); err != nil || got.State != "finished" || got.Effect != "not_written" {
		t.Fatal(got, err)
	}
}

// Leave the journal and the prepared file as a process killed just before the
// last step would.
func interruptBeforeInstall(t *testing.T, s *targetState, a *attempt) {
	t.Helper()
	tmp := a.Target + ".khnum-new"
	must(t, os.WriteFile(tmp, []byte("new"), 0o644))
	a.Inode = inode(tmp)
	must(t, s.record(a, "writing", 0))
}

func TestInterruptedCreateLeavesForeignFileUnowned(t *testing.T) {
	for _, killed := range []bool{true, false} {
		s, next := lab(t)
		a := next("op", "new")
		must(t, s.begin(&a))
		interruptBeforeInstall(t, s, &a)
		must(t, os.WriteFile(a.Target, []byte("new"), 0o644))
		must(t, os.Chmod(a.Target, 0o644))
		if liveFile(a.Target) != a.Desired {
			t.Fatal("files differ")
		}
		want := "unknown"
		if killed {
			s.close()
			got, err := inspectAttempt(s.dir, "op")
			must(t, err)
			a = got
		} else {
			want = "not_written"
			must(t, s.finish(&a, os.Link(a.Target+".khnum-new", a.Target)))
		}
		if a.State != "finished" || a.Effect != want {
			t.Fatal(a)
		}
		if _, err := os.Stat(s.basisPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("took over a foreign file", err)
		}
	}
}

// The lock passes from one attempt to the next while a query waits for it.
func TestFinishedAttemptWhileAnotherRuns(t *testing.T) {
	s, next := lab(t)
	a := next("op-a", "one")
	must(t, s.begin(&a))
	type result struct {
		a   attempt
		err error
	}
	done := make(chan result)
	go func() {
		got, err := inspectAttempt(s.dir, "op-a")
		done <- result{got, err}
	}()
	time.Sleep(200 * time.Millisecond)
	must(t, s.finish(&a, s.write(&a, "one", 0o644)))
	b := next("op-b", "two")
	must(t, s.begin(&b))
	if r := <-done; r.err != nil || r.a.State != "finished" || r.a.Effect != "written" {
		t.Fatal(r)
	}
	if got, err := inspectAttempt(s.dir, "op-b"); err != nil || got.State != "running" {
		t.Fatal(got, err)
	}
}

func TestInterruptedAttempt(t *testing.T) {
	for _, tc := range []struct {
		name, effect string
		stop         func(t *testing.T, s *targetState, a *attempt)
	}{
		{"before writing", "not_written", func(*testing.T, *targetState, *attempt) {}},
		{"before writing, same content from elsewhere", "not_written", func(t *testing.T, s *targetState, a *attempt) {
			must(t, installFile(a.Target, []byte("new"), 0o644, false, nil))
		}},
		{"before the file changed", "not_written", func(t *testing.T, s *targetState, a *attempt) {
			must(t, s.record(a, "writing", 0))
		}},
		{"after the file changed", "written", func(t *testing.T, s *targetState, a *attempt) {
			must(t, s.write(a, "new", 0o644))
		}},
		{"edited after the file changed", "unknown", func(t *testing.T, s *targetState, a *attempt) {
			must(t, s.write(a, "new", 0o644))
			must(t, os.WriteFile(a.Target, []byte("edit"), 0o644))
		}},
		{"before the file changed, same content from elsewhere", "unknown", func(t *testing.T, s *targetState, a *attempt) {
			interruptBeforeInstall(t, s, a)
			must(t, os.Remove(a.Target))
			must(t, os.WriteFile(a.Target, []byte("new"), 0o644))
			must(t, os.Chmod(a.Target, 0o644))
			if liveFile(a.Target) != a.Desired {
				t.Fatal("files differ")
			}
		}},
		{"torn record", "not_written", func(t *testing.T, s *targetState, a *attempt) {
			f, err := os.OpenFile(journalPath(s.dir, a.ID), os.O_WRONLY|os.O_APPEND, 0)
			must(t, err)
			defer f.Close()
			_, err = f.WriteString(`{"id":"op","state":"wri`)
			must(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, next := lab(t)
			a := next("op", "new")
			must(t, installFile(a.Target, []byte("old"), 0o644, true, nil))
			a = next("op", "new")
			must(t, s.begin(&a))
			tc.stop(t, s, &a)
			if id, err := s.unfinished(); err != nil || id != "op" {
				t.Fatal("new attempts are not blocked", id, err)
			}
			s.close()
			before := liveFile(a.Target)
			for range 2 {
				got, err := inspectAttempt(s.dir, "op")
				if err != nil || got.State != "finished" || got.Effect != tc.effect {
					t.Fatal(got, err)
				}
			}
			if liveFile(a.Target) != before {
				t.Fatal("inspection changed the target")
			}
			_, err := os.Stat(s.basisPath())
			if (err == nil) != (tc.effect == "written") {
				t.Fatal("basis", err)
			}
			if id, err := s.unfinished(); err != nil || id != "" {
				t.Fatal(id, err)
			}
		})
	}
}

func TestUnreadableEffectStaysOpen(t *testing.T) {
	s, next := lab(t)
	a := next("op", "new")
	must(t, s.begin(&a))
	must(t, s.write(&a, "new", 0o644))
	must(t, os.Remove(a.Target))
	must(t, os.Symlink("elsewhere", a.Target))
	s.close()
	if got, err := inspectAttempt(s.dir, "op"); err == nil {
		t.Fatal(got)
	}
	if id, _ := s.unfinished(); id != "op" {
		t.Fatal("unestablished effect no longer blocks")
	}
}

func TestEditBeforeReplacement(t *testing.T) {
	for _, existing := range []bool{false, true} {
		s, next := lab(t)
		a := next("op", "new")
		if existing {
			must(t, os.WriteFile(a.Target, []byte("old"), 0o644))
			a = next("op", "new")
		}
		must(t, s.begin(&a))
		must(t, os.WriteFile(a.Target, []byte("edit"), 0o644))
		must(t, s.finish(&a, s.write(&a, "new", 0o644)))
		data, err := os.ReadFile(a.Target)
		if err != nil || string(data) != "edit" || a.Effect != "not_written" || a.Reason == "" {
			t.Fatal(string(data), a, err)
		}
	}
}

func TestAuthorizeAcceptedScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	policy := hostPolicy{Machine: "lab"}
	plan := func(installation, risk string) *machinePlan {
		r := declaredRole{name: "test_file", resources: []roleResource{{"file", path}}}
		p := &machinePlan{Machine: "lab", Installation: installation, roles: []declaredRole{r}}
		p.file(r, path, "new", "affect no service", risk)
		return p
	}
	accepted := plan("one", "routine").scope(policy, "test_file").fingerprint()
	try := func(p *machinePlan, policy hostPolicy, accepted string) error {
		return p.authorize(policy, "test_file", accepted, &attempt{ID: "op", Actor: "operator"})
	}
	must(t, try(plan("one", "routine"), policy, accepted))
	if try(plan("two", "routine"), policy, accepted) == nil {
		t.Error("another installation under the same name")
	}
	for _, p := range []*machinePlan{plan("one", "disruptive"), plan("", "routine")} {
		if try(p, policy, p.scope(policy, "test_file").fingerprint()) == nil {
			t.Error("window or installation skipped")
		}
	}
	strict := hostPolicy{Machine: "lab", RequireApproval: true}
	p := plan("one", "routine")
	if try(p, strict, p.scope(strict, "test_file").fingerprint()) == nil {
		t.Error("approval skipped")
	}
	p.compare(declaredRole{name: "test_file"}, "other", "off", "on", "start", "routine")
	if try(p, policy, p.scope(policy, "test_file").fingerprint()) == nil {
		t.Error("unsupported step skipped")
	}
	must(t, os.WriteFile(path, []byte("edit"), 0o644))
	if try(plan("one", "routine"), policy, accepted) == nil {
		t.Error("edit after acceptance")
	}
}

// A role with two files, one of them in a directory that does not exist yet.
func TestStepsStopAndContinue(t *testing.T) {
	s, _ := lab(t)
	first, second := filepath.Join(s.dir, "first"), filepath.Join(s.dir, "new", "second")
	r := declaredRole{name: "test_file", resources: []roleResource{{"file", first}, {"file", second}}}
	policy := hostPolicy{Machine: "lab"}
	start := func(id string) (*machinePlan, attempt) {
		t.Helper()
		basis, err := readBasis(s.basisPath(), "lab")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		p := &machinePlan{Machine: "lab", Installation: "one", roles: []declaredRole{r}, basis: basis}
		p.file(r, first, "one", "use", "routine")
		p.file(r, second, "two", "use", "routine")
		// Expect the ownership that this test process can produce.
		info, err := os.Stat(s.dir)
		must(t, err)
		owner := strings.Fields(fileAttributes(info))[0]
		for i := range p.Observe {
			p.Observe[i].Desired = strings.Replace(p.Observe[i].Desired, "0:0", owner, 1)
		}
		a := attempt{ID: id, Actor: "operator"}
		must(t, p.authorize(policy, r.name, p.scope(policy, r.name).fingerprint(), &a))
		must(t, s.begin(&a))
		return p, a
	}

	p, a := start("op-1")
	must(t, os.Mkdir(filepath.Dir(second), 0o755))
	must(t, os.WriteFile(second, []byte("somebody else's"), 0o644))
	must(t, s.run(p, &a))
	if a.Effect != "partial" || !slices.Equal(a.Done, []string{first}) || !slices.Equal(a.Left, []string{second}) {
		t.Fatal(a)
	}
	if data, _ := os.ReadFile(second); string(data) != "somebody else's" {
		t.Fatal("overwrote a foreign file")
	}
	must(t, os.RemoveAll(filepath.Dir(second)))

	// Killed after the first of the two steps of another attempt is journaled.
	p, a = start("op-2")
	before := inode(first)
	if !slices.Equal(a.Left, []string{second}) {
		t.Fatal("repeats a finished step", a.Left)
	}
	must(t, s.step(p, &a))
	s.close()
	got, err := inspectAttempt(s.dir, "op-2")
	must(t, err)
	if got.Effect != "written" || len(got.Left) != 0 || inode(first) != before {
		t.Fatal(got)
	}
	if info, err := os.Stat(filepath.Dir(second)); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatal(info, err)
	}
}

// The child keeps the target locked after the attempt itself is gone.
func TestCommandKeepsLock(t *testing.T) {
	s, next := lab(t)
	a := next("op", "one")
	release := filepath.Join(s.dir, "release")
	done := make(chan error)
	go func() {
		done <- s.command(&a, "/bin/sh", "-c", "echo started; while ! test -e "+release+"; do sleep 0.05; done; exit 3")
	}()
	log := filepath.Join(s.dir, "attempts", "op.log")
	for range 100 {
		if data, _ := os.ReadFile(log); len(data) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.close()
	if _, err := lockTarget(s.dir); !errors.Is(err, errTargetBusy) {
		t.Error("unlocked while the command runs", err)
	}
	must(t, os.WriteFile(release, nil, 0o600))
	if err := <-done; err == nil || !strings.Contains(err.Error(), log) {
		t.Error(err)
	}
	again, err := lockTarget(s.dir)
	must(t, err)
	again.close()
}

func TestInstallationID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "machine-id")
	for content, valid := range map[string]bool{"0123456789abcdef0123456789abcdef\n": true, "uninitialized\n": false, "": false} {
		must(t, os.WriteFile(path, []byte(content), 0o600))
		if id, err := installationID(path); (err == nil && id != "") != valid {
			t.Error(content, id, err)
		}
	}
}
