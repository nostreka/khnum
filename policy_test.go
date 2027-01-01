package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestScopePolicy(t *testing.T) {
	for _, tc := range []struct {
		risk, want                string
		approval, window, blocked bool
	}{
		{"routine", "routine", false, false, false},
		{"disruptive", "disruptive", false, true, false},
		{"new_cost", "high", true, false, false},
		{"access_loss", "high", true, false, false},
		{"destructive", "high", true, false, false},
		{"policy_change", "high", true, false, false},
		{"unknown", "unknown", false, false, true},
		{"future", "unknown", false, false, true},
	} {
		s := changeScope{Actions: []difference{{Risk: tc.risk}, {Risk: "routine"}}}
		d := s.evaluate()
		if d.Risk != tc.want || d.Approval != tc.approval || d.Window != tc.window || (len(d.Blocked) > 0) != tc.blocked {
			t.Errorf("%s: %+v", tc.risk, d)
		}
	}
}

func TestActivePolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy")
	read := func(input string) (hostPolicy, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		return readPolicy(path, "lab")
	}
	for _, input := range []string{
		"machine: other",
		"machine: lab\nallow_cost: true",
		"machine: lab\n---\nmachine: lab",
		"machine: lab\nrequire_window: true\nrequire_window: false",
		"machine: lab\ndrift: {/etc/caddy/Caddyfile: overwrite}",
		"machine: lab\ndrift: {/etc/passwd: ignore}",
	} {
		if _, err := read(input); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
	policy, err := read("machine: lab\nrequire_approval: true\nrequire_window: true")
	if err != nil {
		t.Fatal(err)
	}
	s := changeScope{Policy: policy, Actions: []difference{{Risk: "routine"}}}
	if d := s.evaluate(); !d.Approval || !d.Window || d.Risk != "routine" {
		t.Fatal(d)
	}
	// A proposed relaxation cannot turn off the currently required window.
	p := machinePlan{Machine: "lab"}
	p.comparePolicy(policy, hostPolicy{Machine: "lab"}, "proposed.json")
	if d := p.Policy[0]; !d.Approval || !d.Window || d.Risk != "high" {
		t.Fatal(d)
	}
	active := hostPolicy{Machine: "lab", RequireWindow: true}
	p = machinePlan{Machine: "lab"}
	p.comparePolicy(active, hostPolicy{Machine: "lab"}, "proposed.json")
	if d := p.Policy[0]; !d.Approval || !d.Window {
		t.Fatal(d)
	}
}

func TestIgnoredTargets(t *testing.T) {
	socket := unitDir + "khnum-disk-health.socket"
	for _, tc := range []struct {
		role, ignored, changed string
		blocked                bool
	}{
		{"caddy", caddyfilePath, runningConfig, true},
		{"caddy", runningConfig, caddyfilePath, true},
		{"caddy", caddyfilePath, "package caddy", true},
		{"caddy", "hold caddy", "package caddy", true},
		{"caddy", "hold caddy", caddyfilePath, false},
		{"etcd", "listener etcd", "/etc/default/etcd", true},
		{"disk_health", "/etc/khnum/disk-health.json", diskProbePath, false},
		{"disk_health", "unit khnum-disk-health.socket", socket, true},
		{"disk_health", socket, "unit khnum-disk-health.socket", true},
		{"disk_health", socket, "unit khnum-disk-health@.service", false},
	} {
		p := machinePlan{Machine: "lab", drift: map[string]string{tc.ignored: "ignore"}}
		r := declaredRole{name: tc.role}
		if !p.ignores(r, tc.ignored) || p.ignores(r, tc.changed) {
			t.Fatal(tc)
		}
		p.observe(r, tc.changed, "absent", "new")
		if d := p.scope(hostPolicy{}, tc.role).evaluate(); (len(d.Blocked) > 0) != tc.blocked {
			t.Errorf("%+v: %v", tc, d.Blocked)
		}
	}
	// A reload for one role loads the waiting definitions of all units.
	for changed, blocked := range map[string]bool{"unit khnum-disk-health@.service": true, unitDir + "khnum-disk-health@.service": true,
		"package etcd-server": true, "listener etcd": false, diskProbePath: false} {
		p := machinePlan{Machine: "lab", waiting: []string{"khnum-disk-health.socket"}}
		p.observe(declaredRole{name: "other"}, changed, "absent", "new")
		if d := p.scope(hostPolicy{}, "other").evaluate(); (len(d.Blocked) > 0) != blocked {
			t.Errorf("%s: %v", changed, d.Blocked)
		}
	}
	path := filepath.Join(t.TempDir(), "policy")
	must(t, os.WriteFile(path, []byte("machine: lab\ndrift: {/etc/caddy/Caddyfile: ignore, running config: observe}"), 0o600))
	proposed, err := readPolicy(path, "lab")
	must(t, err)
	if len(proposed.Drift) != 1 {
		t.Fatal(proposed)
	}
	p := machinePlan{Machine: "lab"}
	p.comparePolicy(hostPolicy{Machine: "lab"}, proposed, path)
	if d := p.Policy[0]; !d.Approval {
		t.Fatal(d)
	}
}

func TestScopeIsolation(t *testing.T) {
	p := machinePlan{Machine: "lab"}
	r := declaredRole{name: "caddy"}
	p.compare(r, "running config", "old", "new", "reload", "disruptive")
	p.Observe = []observedTarget{{Role: "caddy", Target: "Caddyfile", Decision: "drift"}, {Role: "caddy", Target: "running config", Decision: "update"}}
	p.compare(declaredRole{name: "disk_health"}, "boot", "disabled", "enabled", "enable", "routine")
	policy := hostPolicy{Machine: "lab"}
	if d := p.scope(policy, "caddy").evaluate(); len(d.Blocked) != 1 || !d.Window {
		t.Fatal(d)
	}
	if d := p.scope(policy, "disk_health").evaluate(); len(d.Blocked) != 0 || d.Window {
		t.Fatal(d)
	}
}

func TestPlanApproval(t *testing.T) {
	now := time.Now()
	ctx := operationContext{"op1", "lab", "vm1", "operator", "admin", "version 1"}
	p := machinePlan{Machine: "lab"}
	r := declaredRole{name: "service", location: "branch:2"}
	policy := hostPolicy{Machine: "lab"}
	scope := func() changeScope { return p.scope(policy, r.name) }
	p.compare(r, "listener", "off", "on", "restart", "disruptive")
	p.observe(r, "listener", "absent", "on")
	if scope().permits(ctx, true, false, now, nil) || !scope().permits(ctx, true, true, now, nil) {
		t.Fatal("restart window")
	}
	p.compare(r, "storage", "1", "2", "increase cost", "new_cost")
	s := scope()
	if d := s.evaluate(); !d.Window || !d.Approval || d.Risk != "high" || s.permits(ctx, true, true, now, nil) {
		t.Fatal(d)
	}
	a := planApproval{Context: ctx, Revision: "before-squash", ScopeDigest: s.fingerprint(), From: now, Until: now.Add(time.Hour)}
	if s.permits(ctx, true, false, now, &a) || !s.permits(ctx, true, true, now, &a) {
		t.Fatal("ordinary approval must respect window")
	}
	a.ApplyNow = true
	p.Changes[0].Location = "main:10"
	if !scope().permits(ctx, true, false, now, &a) {
		t.Fatal("same effects after squash")
	}
	if s.permits(ctx, false, true, now, &a) || s.permits(ctx, true, true, a.Until, &a) || s.permits(ctx, true, true, now.Add(-time.Second), &a) {
		t.Fatal("revoked or outside validity")
	}
	for _, field := range []*string{&ctx.Operation, &ctx.Installation, &ctx.TargetID, &ctx.Actor, &ctx.Permissions, &ctx.Conditions, &p.Machine, &p.Changes[0].Effect, &p.Changes[1].Desired, &p.Observe[0].Live, &p.Observe[0].Desired} {
		old := *field
		*field += "changed"
		if scope().permits(ctx, true, true, now, &a) {
			t.Errorf("accepted changed %s", old)
		}
		*field = old
	}
	policy.RequireApproval = true
	if scope().permits(ctx, true, true, now, &a) {
		t.Fatal("changed policy")
	}
	policy.RequireApproval = false
	p.compare(r, "extra", "0", "1", "enable", "routine")
	if scope().permits(ctx, true, true, now, &a) {
		t.Fatal("additional action")
	}
	p.Changes[0].Risk = "unknown"
	a.ScopeDigest = scope().fingerprint()
	if scope().permits(ctx, true, true, now, &a) {
		t.Fatal("approved an unexplained effect")
	}
}
