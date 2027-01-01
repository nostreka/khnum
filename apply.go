package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
)

// State lives on the machine being changed. Every caller, whether a local
// shell or a panel connecting over SSH, runs this code there and shares it.
const stateDir = "/var/lib/khnum"

var (
	errTargetBusy = errors.New("another operation is running on this machine")
	attemptID     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

// An attempt is journaled before it can have an effect. States follow
// started, writing, finished. Only finished has an effect.
type attempt struct {
	ID           string    `json:"id"`
	State        string    `json:"state"`
	Effect       string    `json:"effect,omitempty"` // written, not_written or unknown
	Reason       string    `json:"reason,omitempty"`
	Actor        string    `json:"actor,omitempty"`
	Machine      string    `json:"machine,omitempty"`
	Installation string    `json:"installation,omitempty"`
	Role         string    `json:"role,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	Target       string    `json:"target,omitempty"`
	Before       string    `json:"before,omitempty"`
	Desired      string    `json:"desired,omitempty"`
	Inode        uint64    `json:"inode,omitempty"` // of the prepared file, set when writing
	At           time.Time `json:"at,omitzero"`
}

type targetState struct {
	dir  string
	lock *os.File
}

// The kernel drops the lock when its process ends, so a free lock proves that
// no attempt is still working. Retry briefly to ride out a status query.
func lockTarget(dir string) (*targetState, error) {
	if err := os.MkdirAll(filepath.Join(dir, "attempts"), 0o755); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o022 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return nil, fmt.Errorf("%s: expected a directory writable only by its owner", dir)
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(time.Second); ; time.Sleep(20 * time.Millisecond) {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &targetState{dir, f}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) || time.Now().After(deadline) {
			f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				err = errTargetBusy
			}
			return nil, err
		}
	}
}

func (s *targetState) close() { s.lock.Close() }

func journalPath(dir, id string) string { return filepath.Join(dir, "attempts", id+".jsonl") }

func (s *targetState) basisPath() string { return filepath.Join(s.dir, "basis.yaml") }

// A crash can tear the last record. Its step had not begun, because each
// record reaches the disk first, so the previous record still holds.
func readAttempt(dir, id string) (attempt, error) {
	data, err := os.ReadFile(journalPath(dir, id))
	if err != nil {
		return attempt{}, err
	}
	a := attempt{ID: id, State: "started"}
	for _, line := range bytes.Split(data, []byte("\n")) {
		var next attempt
		if json.Unmarshal(line, &next) == nil && next.ID == id {
			a = next
		}
	}
	return a, nil
}

func (s *targetState) record(a *attempt, state string, flags int) error {
	a.State, a.At = state, time.Now().UTC()
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	path := journalPath(s.dir, a.ID)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|flags, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	// Start on a new line in case the previous record is torn.
	if _, err := fmt.Fprintf(f, "\n%s\n", data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// Creating the journal claims the ID, so a repeated delivery cannot run twice.
func (s *targetState) begin(a *attempt) error { return s.record(a, "started", os.O_CREATE|os.O_EXCL) }

func (s *targetState) unfinished() (string, error) {
	paths, err := filepath.Glob(filepath.Join(s.dir, "attempts", "*.jsonl"))
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		name := filepath.Base(path)
		a, err := readAttempt(s.dir, name[:len(name)-len(".jsonl")])
		if err != nil {
			return "", err
		}
		if a.State != "finished" {
			return a.ID, nil
		}
	}
	return "", nil
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// The last step replaces the whole file at once, or refuses an existing file
// when create is set. The ready callback runs immediately before that step
// with the inode that the installed file will keep.
func installFile(path string, data []byte, mode os.FileMode, create bool, ready func(inode uint64) error) error {
	tmp := path + ".khnum-new"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	_, err = f.Write(data)
	err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close())
	if err == nil && ready != nil {
		err = ready(inode(tmp))
	}
	if err != nil {
		return err
	}
	if create {
		err = os.Link(tmp, path)
	} else {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// Empty when the file cannot be read or is not a regular file.
func liveFile(path string) string {
	var p machinePlan
	p.file(declaredRole{}, path, "", "", "")
	return p.Observe[0].Live
}

// The prepared file and its target share a directory, so the inode is enough.
// Device numbers can change when the machine restarts. Zero means no file.
func inode(path string) uint64 {
	info, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	return info.Sys().(*syscall.Stat_t).Ino
}

func (s *targetState) write(a *attempt, content string) error {
	return installFile(a.Target, []byte(content), 0o644, a.Before == "absent", func(prepared uint64) error {
		if liveFile(a.Target) != a.Before {
			return errors.New("target changed after it was checked")
		}
		if prepared == 0 {
			return errors.New("cannot identify the prepared file")
		}
		a.Inode = prepared
		return s.record(a, "writing", 0)
	})
}

// Decide the effect from the journal and a fresh reading, never by writing
// again. An unreadable target stays unfinished and keeps blocking new attempts.
func (s *targetState) finish(a *attempt, cause error) error {
	if cause != nil {
		a.Reason = cause.Error()
	}
	live := liveFile(a.Target)
	switch {
	case a.State != "writing", errors.Is(cause, os.ErrExist):
		// Only the final link of a new file can report an existing target.
		a.Effect = "not_written"
	case live == "":
		return fmt.Errorf("cannot read %s to establish the effect of attempt %s", a.Target, a.ID)
	case live == a.Desired && a.Inode != 0 && inode(a.Target) == a.Inode:
		// Equal content alone could be somebody else's file.
		if err := s.advanceBasis(a, live); err != nil {
			return err
		}
		a.Effect = "written"
	case live == a.Before:
		a.Effect = "not_written"
	default:
		a.Effect = "unknown"
	}
	return s.record(a, "finished", 0)
}

func (s *targetState) advanceBasis(a *attempt, live string) error {
	basis, err := readBasis(s.basisPath(), a.Machine)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	target := observedTarget{Role: a.Role, Target: a.Target, Live: live, Desired: a.Desired, Decision: "update"}
	p := machinePlan{Machine: a.Machine, basis: basis, Observe: []observedTarget{target}}
	if !p.recordVerified(a.Target, &p) {
		return fmt.Errorf("cannot verify %s", a.Target)
	}
	data, err := yaml.Marshal(p.basis)
	if err != nil {
		return err
	}
	return installFile(s.basisPath(), data, 0o600, false, nil)
}

// Report an attempt. If its process is gone, establish the effect first.
func inspectAttempt(dir, id string) (attempt, error) {
	a, err := readAttempt(dir, id)
	if err != nil || a.State == "finished" {
		return a, err
	}
	s, err := lockTarget(dir)
	if errors.Is(err, errTargetBusy) {
		// The attempt may have finished and passed the lock to another one. While
		// it is unfinished no other attempt can begin.
		a, err = readAttempt(dir, id)
		if err == nil && a.State != "finished" {
			a.State = "running"
		}
		return a, err
	}
	if err != nil {
		return a, err
	}
	defer s.close()
	// It may have finished while this call waited for the lock.
	a, err = readAttempt(dir, id)
	if err != nil || a.State == "finished" {
		return a, err
	}
	err = s.finish(&a, errors.New("process ended before recording the result"))
	return a, err
}

// Recompute the accepted scope under the lock. Without a window or a stored
// approval, only changes that need neither can pass.
func (p *machinePlan) authorize(policy hostPolicy, role, accepted string, a *attempt) error {
	scope := p.scope(policy, role)
	if len(scope.Actions) == 0 {
		return fmt.Errorf("role %q has nothing to change", role)
	}
	if scope.fingerprint() != accepted {
		return errors.New("the machine, policy or planned change differs from the accepted scope, run plan again")
	}
	target := scope.Actions[0].Resource
	if _, ok := p.files[target]; !ok || len(scope.Actions) != 1 {
		return fmt.Errorf("role %q needs steps that apply does not support yet", role)
	}
	x := p.observation(target)
	ctx := operationContext{Operation: a.ID, Installation: p.Installation, TargetID: target, Actor: a.Actor, Permissions: "root"}
	if !x.allowsWrite() || !scope.permits(ctx, true, false, time.Now(), nil) {
		return fmt.Errorf("policy does not allow this change now, see policy and observe in the plan for role %q", role)
	}
	a.Machine, a.Installation, a.Role, a.Scope = p.Machine, p.Installation, role, accepted
	a.Target, a.Before, a.Desired = target, x.Live, x.Desired
	return nil
}

func runApply(args []string, out, stderr io.Writer) int {
	var role, accepted, policyPath string
	a := attempt{}
	flags := flag.NewFlagSet("apply", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&a.ID, "id", "", "new attempt ID, kept by the caller")
	flags.StringVar(&role, "role", "", "role to apply")
	flags.StringVar(&accepted, "accept", "", "scope digest from the reviewed plan")
	flags.StringVar(&policyPath, "policy", "", "active host policy")
	flags.StringVar(&a.Actor, "actor", "", "who asked for the change")
	if flags.Parse(args) != nil {
		return 2
	}
	if !attemptID.MatchString(a.ID) || role == "" || accepted == "" || flags.NArg() != 1 || runtime.GOOS != "linux" {
		fmt.Fprintln(stderr, "Usage: khnum apply --id ID --role ROLE --accept SCOPE [--policy POLICY.json] [--actor WHO] FILE (local Linux host)")
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(stderr, "apply needs root")
		return 2
	}
	if a.Actor == "" {
		a.Actor = os.Getenv("SUDO_USER")
	}
	if a.Actor == "" {
		a.Actor = "root"
	}
	// A lost SSH session must not stop the attempt halfway.
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	refuse := func(err error) int {
		fmt.Fprintln(stderr, "not applied:", err)
		return 1
	}
	s, err := lockTarget(stateDir)
	if err != nil {
		return refuse(err)
	}
	defer s.close()
	if _, err := os.Lstat(journalPath(s.dir, a.ID)); !errors.Is(err, os.ErrNotExist) {
		return refuse(fmt.Errorf("attempt %s already exists, run khnum attempt %s", a.ID, a.ID))
	}
	if id, err := s.unfinished(); err != nil {
		return refuse(err)
	} else if id != "" {
		return refuse(fmt.Errorf("attempt %s has no established result, run khnum attempt %s", id, id))
	}
	basisPath := s.basisPath()
	if _, err := os.Lstat(basisPath); errors.Is(err, os.ErrNotExist) {
		basisPath = ""
	}
	p, policy, err := localPlan(flags.Arg(0), basisPath, policyPath, "")
	if err != nil {
		return refuse(err)
	}
	if err := p.authorize(policy, role, accepted, &a); err != nil {
		return refuse(err)
	}
	if err := s.begin(&a); err != nil {
		return refuse(err)
	}
	if err := s.finish(&a, s.write(&a, p.files[a.Target])); err != nil {
		fmt.Fprintf(stderr, "result not established, run khnum attempt %s: %v\n", a.ID, err)
		return 2
	}
	return reportAttempt(a, out, stderr)
}

func runAttempt(args []string, out, stderr io.Writer) int {
	if len(args) != 1 || !attemptID.MatchString(args[0]) {
		fmt.Fprintln(stderr, "Usage: khnum attempt ID")
		return 2
	}
	a, err := inspectAttempt(stateDir, args[0])
	if errors.Is(err, os.ErrNotExist) {
		a, err = attempt{ID: args[0], State: "not_found"}, nil
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	return reportAttempt(a, out, stderr)
}

func reportAttempt(a attempt, out, stderr io.Writer) int {
	if err := json.NewEncoder(out).Encode(a); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if a.Effect != "written" {
		return 1
	}
	return 0
}
