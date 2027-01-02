package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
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
	ID               string    `json:"id"`
	State            string    `json:"state"`
	Effect           string    `json:"effect,omitempty"` // written, not_written, partial or unknown
	Reason           string    `json:"reason,omitempty"`
	Actor            string    `json:"actor,omitempty"`
	Revision         string    `json:"revision,omitempty"`          // commit that asked for the change
	ApprovedRevision string    `json:"approved_revision,omitempty"` // the plan reviewed before a possible no-op commit
	Machine          string    `json:"machine,omitempty"`
	Installation     string    `json:"installation,omitempty"`
	Role             string    `json:"role,omitempty"`
	Scope            string    `json:"scope,omitempty"`
	Target           string    `json:"target,omitempty"`
	Before           string    `json:"before,omitempty"`
	Desired          string    `json:"desired,omitempty"`
	Drift            string    `json:"drift,omitempty"`
	Inode            uint64    `json:"inode,omitempty"` // of the prepared file, set when writing
	At               time.Time `json:"at,omitzero"`
	// Target, Before, Desired, Drift and Inode describe the current step.
	Done []string `json:"done,omitempty"`
	Left []string `json:"left,omitempty"`
	// Waives the maintenance window for this attempt only.
	Now bool `json:"now,omitempty"`
	// Service listeners to check once every step is in place.
	Listen []netip.AddrPort `json:"listen,omitempty"`
	Closed []netip.AddrPort `json:"closed,omitempty"`
	// What the installed service reports. It never changes the effect.
	Checks   []observation `json:"checks,omitempty"`
	Problems []string      `json:"problems,omitempty"`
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

// Empty before the first successful change.
func (s *targetState) currentBasis() string {
	if _, err := os.Lstat(s.basisPath()); errors.Is(err, os.ErrNotExist) {
		return ""
	}
	return s.basisPath()
}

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

func (s *targetState) attempts() ([]attempt, error) {
	paths, err := filepath.Glob(filepath.Join(s.dir, "attempts", "*.jsonl"))
	if err != nil {
		return nil, err
	}
	var result []attempt
	for _, path := range paths {
		a, err := readAttempt(s.dir, strings.TrimSuffix(filepath.Base(path), ".jsonl"))
		if err != nil {
			return nil, err
		}
		result = append(result, a)
	}
	return result, nil
}

func (s *targetState) unfinished() (string, error) {
	attempts, err := s.attempts()
	if i := slices.IndexFunc(attempts, func(a attempt) bool { return a.State != "finished" }); i >= 0 {
		return attempts[i].ID, nil
	}
	return "", err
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

// The desired value tells whether the version of a package matters.
func liveTarget(target, desired string) string {
	var p machinePlan
	if name, ok := strings.CutPrefix(target, "listener "); ok {
		return services[name].listener()
	}
	if target == runningConfig {
		return liveConfig()
	} else if name, ok := strings.CutPrefix(target, "package "); ok {
		_, version, _ := strings.Cut(desired, " ")
		p.installed(declaredRole{version: version}, name)
	} else if name, ok := strings.CutPrefix(target, "hold "); ok {
		p.held(declaredRole{}, name)
	} else if name, ok := strings.CutPrefix(target, "unit "); ok {
		p.unit(declaredRole{}, name)
	} else {
		return liveFile(target)
	}
	return p.Observe[0].Live
}

func (s *targetState) write(a *attempt, content string, mode os.FileMode) error {
	return installFile(a.Target, []byte(content), mode, a.Before == "absent", func(prepared uint64) error {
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

// Run the remaining steps in order and stop at the first one that is not verified.
func (s *targetState) run(p *machinePlan, a *attempt) error {
	effect := "not_written"
	for len(a.Left) > 0 {
		var err error
		if effect, err = s.settle(a, s.step(p, a)); err != nil {
			return err
		}
		if effect != "written" {
			break
		}
	}
	return s.conclude(a, effect)
}

func (s *targetState) step(p *machinePlan, a *attempt) error {
	x := p.observation(a.Left[0])
	a.Target, a.Before, a.Desired, a.Drift, a.Inode = a.Left[0], x.Live, x.Desired, x.Drift, 0
	if strings.HasPrefix(a.Target, "listener ") {
		return s.activate(p, a, services[a.Role])
	}
	if a.Target == runningConfig {
		return s.reloadCaddy(p, a)
	}
	unit, isUnit := strings.CutPrefix(a.Target, "unit ")
	if isUnit {
		a.Before = liveTarget(a.Target, a.Desired) // earlier steps provide its definition
	}
	if err := s.record(a, "started", 0); err != nil {
		return err
	}
	if f, ok := p.files[a.Target]; ok {
		if f.check != nil {
			if err := f.check(f.content); err != nil {
				return err
			}
		}
		dir := filepath.Dir(a.Target)
		if err := os.Mkdir(dir, 0o755); err == nil {
			// Independent of the umask and of an inherited group.
			if err := errors.Join(os.Chown(dir, os.Geteuid(), os.Getegid()), os.Chmod(dir, 0o755), syncDir(filepath.Dir(dir))); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
		return s.write(a, f.content, f.mode)
	}
	pkg, isPackage := strings.CutPrefix(a.Target, "package ")
	// Installing the package can change its own hold.
	if isPackage && liveTarget(a.Target, a.Desired) != a.Before {
		return errors.New("target changed after it was checked")
	}
	if svc, ok := services[a.Role]; ok && (isPackage || isUnit) {
		if err := p.loadsExpected(a, svc.File); err != nil {
			return err
		}
	}
	if a.Role == "caddy" && (isPackage || isUnit) {
		if err := p.loadsExpected(a, caddyfilePath); err != nil {
			return err
		}
	}
	if reloadsSystemd(a.Target) {
		if units := waitingUnits(p.drift); len(units) > 0 {
			return fmt.Errorf("reloading systemd would load ignored changes of %s", strings.Join(units, ", "))
		}
	}
	if err := s.record(a, "writing", 0); err != nil {
		return err
	}
	if name, ok := strings.CutPrefix(a.Target, "hold "); ok {
		return s.command(a, "/usr/bin/apt-mark", "hold", name)
	}
	if isPackage {
		return s.command(a, "/usr/bin/apt-get", "-y", "-o", "DPkg::Lock::Timeout=60", "-o", "Dpkg::Options::=--force-confold",
			"install", "--no-install-recommends", "--no-remove", "--allow-change-held-packages", pkg+"="+p.packages[pkg])
	}
	// Enabling first lets one reload cover it. Starting an active unit does
	// nothing. Replacing a socket in use also needs a restart, but that change
	// is disruptive and cannot pass authorize without a window.
	template := strings.Contains(unit, "@.")
	if !template {
		if err := s.command(a, "/usr/bin/systemctl", "--no-reload", "enable", unit); err != nil {
			return err
		}
	}
	err := s.command(a, "/usr/bin/systemctl", "daemon-reload")
	if err == nil && !template {
		err = s.command(a, "/usr/bin/systemctl", "start", unit)
	}
	return err
}

// Ask the running Caddy first. After a failed reload somebody may have repeated
// it, and a package step or a start has already loaded the file.
func (s *targetState) reloadCaddy(p *machinePlan, a *attempt) error {
	planned := a.Before
	a.Before = liveConfig()
	// A package step may have replaced the Caddy that adapted the plan.
	adapted, err := adaptCaddyfile(p.files[caddyfilePath].content)
	a.Desired = configDigest([]byte(adapted))
	if err := errors.Join(s.record(a, "started", 0), err); err != nil {
		return err
	}
	switch {
	case a.Before == "" || a.Desired == "":
		return errors.New("cannot read the running config")
	case a.Before == a.Desired:
		return s.record(a, "writing", 0)
	case planned != "" && a.Before != planned && !slices.Contains(a.Done, "package caddy"):
		return errors.New("running config changed after it was checked")
	}
	if err := p.loadsExpected(a, caddyfilePath); err != nil {
		return err
	}
	if err := s.record(a, "writing", 0); err != nil {
		return err
	}
	return s.command(a, "/usr/bin/systemctl", "reload", "caddy.service")
}

// A reload, a start and a package step make Caddy load the file from disk. Check
// right before them that it is still the planned one.
func (p *machinePlan) loadsExpected(a *attempt, path string) error {
	x := p.observation(path)
	want := x.Live
	if slices.Contains(a.Done, path) {
		want = x.Desired
	}
	if want == "" || liveFile(path) != want {
		return fmt.Errorf("%s changed after it was checked", path)
	}
	return nil
}

// The command inherits the lock and writes to a file, so if this process dies
// it can finish while the target stays locked. Never stop it halfway.
func (s *targetState) command(a *attempt, path string, args ...string) error {
	wait, err := s.startCommand(a, path, args...)
	if err != nil {
		return err
	}
	return wait()
}

func (s *targetState) startCommand(a *attempt, path string, args ...string) (wait func() error, err error) {
	logPath := filepath.Join(s.dir, "attempts", a.ID+".log")
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	cmd := exec.Command(path, args...)
	// needrestart would otherwise restart unrelated services after the install.
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_SUSPEND=1"}
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = log, log, []*os.File{s.lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	result := func(err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w, see %s", filepath.Base(path), err, logPath)
		}
		return nil
	}
	if err := cmd.Start(); err != nil {
		return nil, result(err)
	}
	return func() error { return result(cmd.Wait()) }, nil
}

func (s *targetState) finish(a *attempt, cause error) error {
	effect, err := s.settle(a, cause)
	if err != nil {
		return err
	}
	return s.conclude(a, effect)
}

// Decide the effect of the current step from the journal and a fresh reading,
// never by writing again. An unreadable target stays unfinished and keeps
// blocking new attempts.
func (s *targetState) settle(a *attempt, cause error) (string, error) {
	if cause != nil {
		a.Reason = cause.Error()
	}
	if a.State != "writing" || errors.Is(cause, os.ErrExist) {
		// Only the final link of a new file can report an existing target.
		return "not_written", nil
	}
	live := liveTarget(a.Target, a.Desired)
	// Equal content alone could be somebody else's file. A package or unit has
	// no identity beyond its state.
	ours := !filepath.IsAbs(a.Target) || a.Inode != 0 && inode(a.Target) == a.Inode
	switch {
	case live == "":
		return "", fmt.Errorf("cannot read %s to establish the effect of attempt %s", a.Target, a.ID)
	case live == a.Desired && ours:
		if err := s.advanceBasis(a, live); err != nil {
			return "", err
		}
		a.Done = append(a.Done, a.Target)
		a.Left = slices.DeleteFunc(a.Left, func(t string) bool { return t == a.Target })
		return "written", nil
	case live == a.Before:
		return "not_written", nil
	}
	return "unknown", nil
}

func (s *targetState) conclude(a *attempt, effect string) error {
	if effect == "written" && len(a.Left) > 0 || effect == "not_written" && len(a.Done) > 0 {
		effect = "partial"
	}
	a.Effect = effect
	if effect == "written" {
		var p machinePlan
		p.askService(a.Role, a.Listen)
		p.closed(a.Closed, 5*time.Second)
		a.Checks, a.Problems = p.Evidence, append(p.Problems, p.Missing...)
	}
	return s.record(a, "finished", 0)
}

func (p *machinePlan) askService(role string, listen []netip.AddrPort) {
	if svc, ok := services[role]; ok {
		if len(listen) == 0 {
			p.unknown("listener "+role, "no address to ask")
			return
		}
		p.serviceHealth(svc, listen[0])
	}
	switch role {
	case "disk_health":
		p.askDisks("http://"+diskListener+"/", safeProbe(diskProbePath))
	case "caddy":
		// A route can lead to the disk probe, which runs as root.
		_, err := os.Lstat(diskProbePath)
		p.routes(listen, errors.Is(err, os.ErrNotExist) || safeProbe(diskProbePath))
	}
}

func (s *targetState) advanceBasis(a *attempt, live string) error {
	basis, err := readBasis(s.basisPath(), a.Machine)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	target := observedTarget{Role: a.Role, Target: a.Target, Live: live, Desired: a.Desired, Decision: "update", Drift: a.Drift}
	p := machinePlan{Machine: a.Machine, basis: basis, Observe: []observedTarget{target}}
	if !p.recordVerified(a.Target, &p) {
		return fmt.Errorf("cannot verify %s", a.Target)
	}
	return s.saveBasis(p.basis)
}

func (s *targetState) saveBasis(basis planBasis) error {
	data, err := yaml.Marshal(basis)
	if err != nil {
		return err
	}
	return installFile(s.basisPath(), data, 0o600, false, nil)
}

// Remember what a fresh plan shows without any write: a value that the
// declaration accepted, and which targets had no open conflict under reconcile.
// Name the only role that the caller may settle, or none for the whole branch.
func (s *targetState) settleDrift(p *machinePlan, role string) error {
	before := slices.Clone(p.basis)
	for i := range p.basis {
		e := &p.basis[i]
		if role != "" && e.Role != role {
			continue
		}
		x := p.observation(e.Target)
		e.Reconcile = x.Drift == "reconcile" && x.Role == e.Role && (e.Reconcile || e.Applied != "" && e.Applied == x.Live)
	}
	for _, x := range p.Observe {
		if x.Decision == "unchanged" && (role == "" || x.Role == role) {
			p.recordVerified(x.Target, p)
		}
	}
	if slices.Equal(before, p.basis) {
		return nil
	}
	return s.saveBasis(p.basis)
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
	err = s.recover(&a)
	return a, err
}

func (s *targetState) recover(a *attempt) error {
	return s.finish(a, errors.New("process ended before recording the result"))
}

// Recompute the accepted scope under the lock. The operator can waive the
// window for one attempt. A change that needs approval cannot pass.
func (p *machinePlan) authorize(policy hostPolicy, role, accepted string, a *attempt) error {
	return p.authorizeStart(policy, role, accepted, a, startPermission{now: time.Now(), grant: "root", inWindow: a.Now})
}

func (p *machinePlan) authorizeStart(policy hostPolicy, role, accepted string, a *attempt, auth startPermission) error {
	scope := p.scope(policy, role)
	if len(scope.Actions) == 0 {
		return fmt.Errorf("role %q has nothing to change", role)
	}
	if scope.fingerprint() != accepted {
		return errors.New("the machine, policy or planned change differs from the accepted scope, run plan again")
	}
	i := slices.IndexFunc(p.roles, func(r declaredRole) bool { return r.name == role })
	if i < 0 {
		return fmt.Errorf("role %q is not declared", role)
	}
	resources := p.roles[i].resources
	for _, action := range scope.Actions {
		name, _, _ := strings.Cut(action.Resource, " ")
		if !slices.ContainsFunc(resources, func(r roleResource) bool { return r.name == name || r.target() == action.Resource }) {
			return fmt.Errorf("role %q needs steps that apply does not support yet", role)
		}
		if action.Risk == "disruptive" && strings.HasPrefix(action.Resource, unitDir) {
			return fmt.Errorf("replacing %s needs a restart, which apply does not support yet", action.Resource)
		}
	}
	ctx := operationContext{Operation: a.ID, Installation: p.Installation, TargetID: role, Actor: a.Actor, Permissions: auth.grant}
	if !scope.permits(ctx, true, auth.inWindow, auth.now, auth.approval) {
		hint := ""
		if !a.Now && scope.permits(ctx, true, true, time.Now(), nil) {
			hint = ". It waits for a maintenance window unless you pass --now"
		}
		return fmt.Errorf("policy does not allow this change now, see policy and observe in the plan for role %q%s", role, hint)
	}
	a.Machine, a.Installation, a.Role, a.Scope = p.Machine, p.Installation, role, accepted
	// Resources are listed in the order they depend on each other.
	for _, r := range resources {
		x := p.observation(r.target())
		var after []string
		switch r.kind {
		case "unit":
			after = []string{unitDir + r.name} // needs a reload even when only its mode changed
		case "hold":
			after = []string{"package " + r.name} // an install can drop it
		case "listener":
			svc := services[r.name]
			after = []string{svc.File, "package " + svc.Package, "unit " + svc.Unit}
		case "running":
			after = []string{"package caddy", "unit caddy.service"} // both load the file
		}
		if x.Live != x.Desired || slices.ContainsFunc(after, func(t string) bool { return slices.Contains(a.Left, t) }) {
			a.Left = append(a.Left, r.target())
		}
	}
	// The package starts Caddy. On a clean machine write the file first, so that
	// it never serves the default site. The package keeps an existing file.
	if i := slices.Index(a.Left, caddyfilePath); i > 0 && p.observation("package caddy").Live == "absent" {
		a.Left = slices.Insert(slices.Delete(a.Left, i, i+1), 0, caddyfilePath)
	}
	if _, ok := services[role]; ok {
		a.Listen = []netip.AddrPort{p.roles[i].client}
		x := p.observation("listener " + role)
		if addr, ok := parseEndpoint(x.Live); ok && x.Live != x.Desired {
			a.Closed = []netip.AddrPort{addr}
		}

	}
	if role == "caddy" {
		a.Listen = p.roles[i].listeners()
		a.Closed = closedListeners(p.listening, a.Listen)
	}
	return nil
}

func (r roleResource) target() string {
	if r.kind == "file" {
		return r.name
	}
	return r.kind + " " + r.name
}

// A refused change leaves the basis alone. The file may be a draft, and a value
// in it that matches a local edit must not pass for a decision to keep the edit.
func (s *targetState) accept(p *machinePlan, policy hostPolicy, role, accepted string, a *attempt) error {
	if err := p.authorize(policy, role, accepted, a); err != nil {
		return err
	}
	return s.settleDrift(p, role)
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
	flags.BoolVar(&a.Now, "now", false, "apply a disruptive change outside a maintenance window")
	if flags.Parse(args) != nil {
		return 2
	}
	if !attemptID.MatchString(a.ID) || role == "" || accepted == "" || flags.NArg() != 1 || runtime.GOOS != "linux" {
		fmt.Fprintln(stderr, "Usage: khnum apply --id ID --role ROLE --accept SCOPE [--policy POLICY.json] [--actor WHO] [--now] FILE (local Linux host)")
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
	p, policy, err := localPlan(flags.Arg(0), s.currentBasis(), policyPath, "")
	if err != nil {
		return refuse(err)
	}
	if err := s.accept(&p, policy, role, accepted, &a); err != nil {
		return refuse(err)
	}
	if err := s.begin(&a); err != nil {
		return refuse(err)
	}
	if err := s.run(&p, &a); err != nil {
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
