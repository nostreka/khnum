package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"
)

// Only the active, trusted policy can constrain a plan. The declaration
// cannot supply these settings, even when proposing a policy change.
type hostPolicy struct {
	Machine         string `yaml:"machine"`
	RequireApproval bool   `yaml:"require_approval"`
	RequireWindow   bool   `yaml:"require_window"`
	// What to do with local edits, by target. Targets left out are observed.
	Drift map[string]string `yaml:"drift" json:",omitempty"`
}

func managedTarget(target string) bool {
	if target == "hold caddy" { // only with a declared version
		return true
	}
	for _, resources := range builtInResources {
		if slices.ContainsFunc(resources, func(r roleResource) bool { return r.target() == target }) {
			return true
		}
	}
	return false
}

func readPolicy(path, host string) (hostPolicy, error) {
	f, err := os.Open(path)
	if err != nil {
		return hostPolicy{}, err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	var policy hostPolicy
	if err := d.Decode(&policy); err != nil {
		return hostPolicy{}, err
	}
	if policy.Machine != host || d.Decode(new(any)) != io.EOF {
		return hostPolicy{}, fmt.Errorf("expected one active policy for %q", host)
	}
	for target, mode := range policy.Drift {
		if !managedTarget(target) {
			return hostPolicy{}, fmt.Errorf("drift: no role manages %q", target)
		}
		switch mode {
		case "observe":
			delete(policy.Drift, target)
		case "reconcile", "ignore":
		default:
			return hostPolicy{}, fmt.Errorf("drift: expected observe, reconcile or ignore for %q", target)
		}
	}
	return policy, nil
}

func (h hostPolicy) settings() string {
	s := fmt.Sprintf("require_approval=%t require_window=%t", h.RequireApproval, h.RequireWindow)
	for _, target := range slices.Sorted(maps.Keys(h.Drift)) {
		s += fmt.Sprintf(" %s %q", h.Drift[target], target)
	}
	return s
}

func (p *machinePlan) comparePolicy(active, proposed hostPolicy, path string) {
	if active.settings() == proposed.settings() {
		return
	}
	risk := "routine"
	if active.RequireApproval && !proposed.RequireApproval || active.RequireWindow && !proposed.RequireWindow ||
		!maps.Equal(active.Drift, proposed.Drift) {
		risk = "policy_change"
	}
	r := declaredRole{name: "host_policy", location: path}
	p.compare(r, "execution policy", active.settings(), proposed.settings(), "change requirements for future operations", risk)
	p.Policy = append(p.Policy, p.scope(active, r.name).evaluate())
}

type scopePolicy struct {
	Role     string   `json:"role"`
	Scope    string   `json:"scope"`
	Risk     string   `json:"risk"`
	Approval bool     `json:"requires_approval"`
	Window   bool     `json:"requires_window"`
	Blocked  []string `json:"blocked_by,omitempty"`
}

// The current roles activate resources together. Keep the inputs used
// to evaluate a role together for re-evaluation after a merge.
type changeScope struct {
	Machine      string
	Installation string
	Policy       hostPolicy
	Role         string
	Actions      []difference
	Targets      []observedTarget
	Waiting      []string `json:",omitempty"` // ignored units that these actions would load
}

func (p machinePlan) scope(policy hostPolicy, role string) changeScope {
	s := changeScope{Machine: p.Machine, Installation: p.Installation, Policy: policy, Role: role}
	for _, a := range p.Changes {
		if a.Role == role {
			a.Location = "" // diagnostics, not the effect of an action
			s.Actions = append(s.Actions, a)
		}
	}
	for _, t := range p.Observe {
		if t.Role == role {
			s.Targets = append(s.Targets, t)
			if t.allowsWrite() && reloadsSystemd(t.Target) {
				s.Waiting = p.waiting
			}
		}
	}
	return s
}

func (s changeScope) evaluate() scopePolicy {
	d := scopePolicy{Role: s.Role, Scope: s.fingerprint(), Risk: "routine", Approval: s.Policy.RequireApproval, Window: s.Policy.RequireWindow}
	for _, a := range s.Actions {
		switch a.Risk {
		case "routine":
		case "disruptive":
			d.Window = true
			if d.Risk == "routine" {
				d.Risk = "disruptive"
			}
		case "destructive", "new_cost", "access_loss", "policy_change":
			d.Approval = true
			if d.Risk != "unknown" {
				d.Risk = "high"
			}
		default:
			d.Risk = "unknown"
			d.Blocked = append(d.Blocked, a.Resource+": unknown effect")
		}
	}
	for _, t := range s.Targets {
		switch t.Decision {
		case "create", "update", "restore", "unchanged", "ignored":
		default:
			d.Blocked = append(d.Blocked, t.Target+": "+t.Decision)
		}
		if t.allowsWrite() && slices.ContainsFunc(s.Targets, func(o observedTarget) bool {
			return o.Decision == "ignored" && coupled(s.Role, t.Target, o.Target)
		}) {
			d.Blocked = append(d.Blocked, t.Target+": affects_ignored")
		}
	}
	for _, unit := range s.Waiting {
		d.Blocked = append(d.Blocked, unit+": loads_ignored")
	}
	return d
}

// Supplied by the trusted operation owner, never by the proposed change.
// Operation identifies one attempt. Conditions include any material facts
// outside the observed targets. Permissions reflect current authorization.
type operationContext struct {
	Operation, Installation, TargetID, Actor, Permissions, Conditions string
}

type planApproval struct {
	Context     operationContext
	Revision    string
	ScopeDigest string
	From, Until time.Time
	ApplyNow    bool
}

func (s changeScope) fingerprint() string {
	data, err := json.Marshal(s)
	if err != nil {
		panic(err)
	} // only strings, booleans and slices
	return digest(string(data))
}

// Revision is retained for audit only. Recompute the scope and check access
// again at start. The execution layer owns atomic consumption of the attempt.
func (s changeScope) permits(ctx operationContext, authorized, inWindow bool, now time.Time, approval *planApproval) bool {
	d := s.evaluate()
	if !authorized || len(s.Actions) == 0 || len(d.Blocked) > 0 || s.Policy.Machine == "" || s.Machine != s.Policy.Machine ||
		ctx.Operation == "" || ctx.Installation == "" || ctx.TargetID == "" || ctx.Actor == "" || ctx.Permissions == "" {
		return false
	}
	if approval == nil {
		return !d.Approval && (!d.Window || inWindow)
	}
	return approval.Revision != "" && approval.Context == ctx && approval.ScopeDigest == s.fingerprint() &&
		!approval.From.IsZero() && !now.Before(approval.From) && now.Before(approval.Until) &&
		(!d.Window || inWindow || approval.ApplyNow)
}
