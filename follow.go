package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

// What this machine did with the branch. The panel shows it beside the file.
type followStatus struct {
	Repository string         `json:"repository,omitempty"`
	Branch     string         `json:"branch"`
	Path       string         `json:"path"`
	Machine    string         `json:"machine,omitempty"`
	Revision   string         `json:"revision,omitempty"` // last commit read, never an older one again
	CheckedAt  time.Time      `json:"checked_at"`
	Problem    string         `json:"problem,omitempty"` // why Roles may be out of date
	Roles      []followedRole `json:"roles"`
}

// State says what happened to the change, Health what its service answers.
type followedRole struct {
	Role    string    `json:"role"`
	State   string    `json:"state"` // in_place, pending, waiting, blocked, failed or unknown
	Scope   string    `json:"scope"`
	Since   time.Time `json:"since"` // unchanged while a new commit has the same effect
	Reasons []string  `json:"reasons,omitempty"`
	Ignored []string  `json:"ignored,omitempty"` // targets that the policy leaves alone
	// The newest attempt for the role, also one made by hand.
	Attempt     string        `json:"attempt,omitempty"`
	Effect      string        `json:"effect,omitempty"`
	AttemptedAt time.Time     `json:"attempted_at,omitzero"`
	Health      string        `json:"health,omitempty"` // ok, failing or unknown, empty without a service
	Checks      []observation `json:"checks,omitempty"`
	Problems    []string      `json:"problems,omitempty"`
}

// One commit gets this many attempts at the same change, one in each run.
const followTries = 3

type follower struct {
	policyPath   string
	schedulePath string
	state        *targetState
	spec         DeclarationSpec
	plan         func(text string) (machinePlan, hostPolicy, error)
	status       followStatus
	tried        map[string]bool
}

func followPath(dir string) string { return filepath.Join(dir, "follow.json") }

func readFollow(dir string) (followStatus, error) {
	var s followStatus
	data, err := os.ReadFile(followPath(dir))
	if err == nil {
		err = json.Unmarshal(data, &s)
	}
	return s, err
}

func (s followStatus) follows(spec *DeclarationSpec) bool {
	return s.Repository == filepath.Clean(spec.Repository) && s.Branch == spec.Branch && s.Path == spec.Path
}

func (f *follower) save() error {
	f.status.CheckedAt = time.Now().UTC()
	data, err := json.Marshal(f.status)
	if err != nil {
		return err
	}
	return installFile(followPath(f.state.dir), data, 0o644, false, nil)
}

// An event carries no change. Each run reads the branch as it is now, so a
// late or repeated event changes nothing and a lost one is made up for.
func (f *follower) run(ctx context.Context) error {
	previous, err := readFollow(f.state.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f.status = previous
	if !previous.follows(&f.spec) {
		f.status = followStatus{Repository: filepath.Clean(f.spec.Repository), Branch: f.spec.Branch, Path: f.spec.Path}
	}
	f.tried = map[string]bool{}
	err = f.recover()
	for done := false; err == nil && !done; {
		done, err = f.step(ctx)
	}
	f.status.Problem = ""
	if err != nil {
		f.status.Problem = err.Error()
	}
	return errors.Join(err, f.save())
}

// Establish what an interrupted attempt did before planning anything new.
func (f *follower) recover() error {
	attempts, err := f.state.attempts()
	if err != nil {
		return err
	}
	for _, a := range attempts {
		if a.State != "finished" {
			err := f.state.recover(&a)
			f.note(&a, err)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Apply at most one role, so that the next one is planned on the result.
func (f *follower) step(ctx context.Context) (done bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	tip, err := f.spec.tip(ctx)
	if err != nil {
		return false, err
	}
	if last := f.status.Revision; last != "" && last != tip {
		if _, err := f.spec.git(ctx, nil, "", "merge-base", "--is-ancestor", last, tip); err != nil {
			return false, fmt.Errorf("%s does not continue from %s, which this machine has read. Nothing was applied. To accept the rewritten branch, remove %s (%w)",
				f.spec.Branch, last, followPath(f.state.dir), err)
		}
	}
	f.status.Revision = tip
	text, err := f.spec.text(ctx, tip)
	if err != nil {
		return false, err
	}
	p, policy, err := f.plan(text)
	if err != nil {
		return false, err
	}
	if err := f.state.settleDrift(&p, ""); err != nil {
		return false, err
	}
	attempts, err := f.state.attempts()
	if err != nil {
		return false, err
	}
	schedule, err := f.readSchedule(p.Machine)
	if err != nil {
		return false, err
	}
	var next *attempt
	var roles []followedRole
	for _, r := range p.roles {
		role, a := f.assess(&p, policy, r, attempts, schedule)
		roles = append(roles, role)
		if next == nil {
			next = a
		}
	}
	f.status.Machine, f.status.Roles = p.Machine, roles
	if next == nil {
		f.checkHealth(&p)
		return true, nil
	}
	// Remember the commit before its first effect.
	if err := f.save(); err != nil {
		return false, err
	}
	// A scheduled start must still match the observations the operator saw.
	if f.schedulePath != "" {
		p, policy, err = f.plan(text)
		if err != nil {
			return false, err
		}
	}
	if now, err := f.spec.tip(ctx); err != nil || now != tip {
		return false, err
	}
	if f.policyPath != "" {
		active, err := readPolicy(f.policyPath, p.Machine)
		if err != nil || active.settings() != policy.settings() {
			return false, err
		}
	}
	if f.schedulePath != "" {
		current, err := f.readSchedule(p.Machine)
		if err != nil {
			return false, err
		}
		i := slices.IndexFunc(p.roles, func(r declaredRole) bool { return r.name == next.Role })
		if i < 0 {
			return false, nil
		}
		_, fresh := f.assess(&p, policy, p.roles[i], attempts, current)
		if fresh == nil || fresh.Scope != next.Scope || fresh.ID != next.ID {
			return false, nil
		}
		next = fresh
	}
	f.tried[tip+next.Role] = true
	if err := f.state.begin(next); err != nil {
		return false, err
	}
	err = f.state.run(&p, next)
	f.note(next, err)
	return false, err
}

// Returns an attempt when the role has a change it can start now.
func (f *follower) assess(p *machinePlan, policy hostPolicy, r declaredRole, attempts []attempt, schedule schedule) (followedRole, *attempt) {
	scope := p.scope(policy, r.name)
	d := scope.evaluate()
	role := followedRole{Role: r.name, Scope: d.Scope, Since: time.Now().UTC(), Reasons: d.Blocked}
	var last attempt
	for _, a := range attempts {
		if a.Role == r.name && a.Installation == p.Installation && a.At.After(last.At) {
			last = a
		}
	}
	role.Attempt, role.Effect, role.AttemptedAt = last.ID, last.Effect, last.At
	for _, t := range scope.Targets {
		if t.Decision == "ignored" {
			role.Ignored = append(role.Ignored, t.Target)
		}
	}

	a := &attempt{Actor: "khnum follow", Revision: f.status.Revision}
	// The same local edit can return under one commit, so success starts a new count.
	for n, failed := 1, 0; failed < followTries && !f.tried[a.Revision+r.name]; n++ {
		id := fmt.Sprintf("main-%.12s-%.12s-%d", a.Revision, strings.TrimPrefix(d.Scope, "sha256:"), n)
		i := slices.IndexFunc(attempts, func(a attempt) bool { return a.ID == id })
		if i < 0 {
			a.ID = id
			break
		}
		failed++
		if attempts[i].Effect == "written" {
			failed = 0
		}
	}
	auth, reasons := schedule.permission(p, d, a, attempts, time.Now())
	var ready *attempt
	switch {
	case len(scope.Actions) == 0 && !slices.ContainsFunc(scope.Targets, func(t observedTarget) bool {
		return t.Decision != "ignored" && (t.Live == "" || t.Live != t.Desired)
	}):
		role.State = "in_place"
	case last.Effect == "unknown":
		// Only a later attempt by hand shows that somebody looked into it.
		role.State = "unknown"
		role.Reasons = append([]string{last.Target + ": " + last.Reason}, d.Blocked...)
	case len(d.Blocked) > 0:
		role.State = "blocked"
	case len(reasons) > 0:
		role.State, role.Reasons = "waiting", reasons
	case a.ID == "":
		role.State = "failed"
		role.Reasons = []string{last.Reason}
	default:
		role.State = "pending"
		if err := p.authorizeStart(policy, r.name, d.Scope, a, auth); err != nil {
			role.State, role.Reasons = "blocked", []string{err.Error()}
		} else {
			ready = a
		}
	}
	for _, old := range f.status.Roles {
		if old.Role == role.Role && old.State == role.State && old.Scope == role.Scope {
			role.Since = old.Since
		}
	}
	return role, ready
}

// Keep the result of an attempt in case nothing can be planned after it.
func (f *follower) note(a *attempt, err error) {
	for i := range f.status.Roles {
		role := &f.status.Roles[i]
		if role.Role != a.Role {
			continue
		}
		role.Attempt, role.Effect, role.AttemptedAt, role.Since = a.ID, a.Effect, a.At, a.At
		role.Reasons = nil
		if a.Reason != "" {
			role.Reasons = []string{a.Reason}
		}
		switch {
		case err != nil || a.Effect == "unknown":
			role.State = "unknown"
		case a.Effect == "written":
			role.State = "in_place"
		default:
			role.State = "failed"
		}
	}
}

// A change that waits leaves the service as it was, so ask where it listens now.
func (p *machinePlan) serving(r declaredRole, inPlace bool) []netip.AddrPort {
	if svc, ok := services[r.name]; ok {
		x := p.observation("listener " + r.name)
		if x.Decision == "ignored" {
			x.Live = svc.listener()
		} else if inPlace {
			return []netip.AddrPort{r.client}
		}
		// Somebody else may hold the declared port.
		if addr, ok := parseEndpoint(x.Live); ok {
			return []netip.AddrPort{addr}
		}
		return nil
	}
	if r.name == "caddy" && p.observation(runningConfig).Decision == "ignored" {
		if data, err := caddyConfig(); err == nil {
			return configListeners(data)
		}
	}
	if r.name == "caddy" && !inPlace && len(p.listening) > 0 {
		return p.listening
	}
	return r.listeners()
}

func (f *follower) checkHealth(p *machinePlan) {
	for i, r := range p.roles {
		role := &f.status.Roles[i]
		var h machinePlan
		h.askService(r.name, p.serving(r, role.State == "in_place"))
		role.Checks, role.Problems = h.Evidence, append(h.Problems, h.Missing...)
		switch {
		case len(h.Problems) > 0:
			role.Health = "failing"
		case len(h.Missing) > 0:
			role.Health = "unknown"
		case len(h.Evidence) > 0:
			role.Health = "ok"
		}
	}
}

func runFollow(args []string, out, stderr io.Writer) int {
	f := follower{}
	flags := flag.NewFlagSet("follow", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&f.spec.Repository, "repository", "", "bare Git repository on this machine")
	flags.StringVar(&f.spec.Branch, "branch", "main", "accepted branch")
	flags.StringVar(&f.spec.Path, "path", "", "declaration in the repository")
	flags.StringVar(&f.schedulePath, "schedule", "", "trusted local maintenance windows and decisions")
	flags.StringVar(&f.policyPath, "policy", "", "active host policy")
	if flags.Parse(args) != nil {
		return 2
	}
	if flags.NArg() != 0 || runtime.GOOS != "linux" {
		fmt.Fprintln(stderr, "Usage: khnum follow --repository REPOSITORY --path FILE [--branch main] [--policy POLICY.json] [--schedule SCHEDULE.json] (local Linux host)")
		return 2
	}
	if err := f.spec.validate(); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(stderr, "follow needs root")
		return 2
	}
	if err := f.spec.readAsOwner(); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	s, err := lockTarget(stateDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	defer s.close()
	f.state = s
	f.plan = func(text string) (machinePlan, hostPolicy, error) {
		return readPlan(strings.NewReader(text), f.spec.Path, s.currentBasis(), f.policyPath, "", true)
	}
	if err := f.run(context.Background()); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if err := json.NewEncoder(out).Encode(f.status); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if slices.ContainsFunc(f.status.Roles, func(r followedRole) bool { return r.State != "in_place" }) {
		return 1
	}
	return 0
}
