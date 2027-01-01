package main

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// A basis belongs to one machine and one indivisible managed target.
// Adoption acknowledges an exact existing value, never a wildcard.
type basisEntry struct {
	Machine string `yaml:"machine"`
	Role    string `yaml:"role"`
	Target  string `yaml:"target"`
	Applied string `yaml:"applied,omitempty"`
	Adopt   string `yaml:"adopt,omitempty"`
	// Set once the target matched Applied while the policy said reconcile. An
	// edit made before that stays a conflict that somebody has to settle.
	Reconcile bool `yaml:"reconcile,omitempty"`
}

type planBasis []basisEntry

func (b planBasis) index(target string) int {
	return slices.IndexFunc(b, func(e basisEntry) bool { return e.Target == target })
}

func readBasis(path, host string) (planBasis, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	var entries planBasis
	if err := d.Decode(&entries); err != nil {
		return nil, err
	}
	if entries == nil || d.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("expected a single basis array")
	}
	for i, e := range entries {
		oneValue := (e.Applied != "") != (e.Adopt != "")
		if e.Machine != host || e.Role == "" || e.Target == "" || !oneValue ||
			e.Applied == "absent" || e.Adopt == "absent" || e.Reconcile && e.Applied == "" {
			return nil, fmt.Errorf("invalid basis for %q on %q", e.Target, host)
		}
		if entries[:i].index(e.Target) >= 0 {
			return nil, fmt.Errorf("ambiguous basis for %q", e.Target)
		}
	}
	return entries, nil
}

type observedTarget struct {
	Role     string `json:"role"`
	Target   string `json:"target"`
	Base     string `json:"base,omitempty"`
	Live     string `json:"live,omitempty"`
	Desired  string `json:"desired,omitempty"`
	Decision string `json:"decision"`
	Drift    string `json:"drift,omitempty"` // reconcile or ignore, empty for observe
}

// An ignored target is not even read, so its changes affect no plan or approval.
func (p *machinePlan) ignores(r declaredRole, target string) bool {
	if p.drift[target] != "ignore" {
		return false
	}
	p.Observe = append(p.Observe, observedTarget{Role: r.name, Target: target, Decision: "ignored", Drift: "ignore"})
	return true
}

// Whether changing one target of a role can change or load the other.
func coupled(role, a, b string) bool {
	if _, ok := services[role]; ok || role == "caddy" {
		// The package, its files, its unit and the process form one service.
		if strings.HasPrefix(a, "hold ") || strings.HasPrefix(b, "hold ") {
			return strings.HasPrefix(a, "package ") || strings.HasPrefix(b, "package ")
		}
		return true
	}
	a, b = strings.Replace(a, "unit ", unitDir, 1), strings.Replace(b, "unit ", unitDir, 1)
	return a == b
}

// Reloading systemd loads the changed definition of every unit, whatever role it
// belongs to. Package scripts reload it too, and so does a new unit file.
func reloadsSystemd(target string) bool {
	return strings.HasPrefix(target, "unit ") || strings.HasPrefix(target, "package ") || strings.HasPrefix(target, unitDir)
}

// This is all Khnum asks about an ignored unit. An unclear answer counts as waiting.
func waitingUnits(drift map[string]string) []string {
	var result []string
	for _, target := range slices.Sorted(maps.Keys(drift)) {
		name, ok := strings.CutPrefix(strings.Replace(target, unitDir, "unit ", 1), "unit ")
		// systemd reads a template for each new instance, without a reload.
		if drift[target] != "ignore" || !ok || strings.Contains(name, "@.") || slices.Contains(result, name) {
			continue
		}
		value, _, err := localOutput("", "/usr/bin/systemctl", "show", "--value", "-p", "NeedDaemonReload", name)
		if err != nil || value != "no" {
			result = append(result, name)
		}
	}
	return result
}

func (p *machinePlan) observe(r declaredRole, target, live, desired string) {
	x := observedTarget{Role: r.name, Target: target, Live: live, Desired: desired, Drift: p.drift[target]}
	i := p.basis.index(target)
	known := i >= 0
	var e basisEntry
	if known {
		e = p.basis[i]
	}
	x.Base = e.Applied
	switch {
	case r.name == "" || known && (e.Role != r.name || e.Machine != p.Machine):
		x.Decision = "owner_unknown"
	case live == "" || desired == "":
		x.Decision = "unknown"
	case !known && live == "absent":
		x.Decision = "create"
	case !known && !p.providedUnit(r, target) && !(target == runningConfig && p.fromFile):
		x.Decision = "adoption_required"
	case e.Adopt != "" && live != e.Adopt:
		x.Decision = "adoption_mismatch"
	case live == desired:
		// The declaration may have accepted a local edit. Nothing is left to protect.
		x.Base, x.Decision = live, "unchanged"
	case e.Applied != "" && live != e.Applied && !p.accountedFor(r, target, e.Applied, live):
		x.Decision = "drift"
		if x.Drift == "reconcile" && e.Reconcile {
			x.Decision = "restore"
		}
	default:
		x.Decision = "update"
	}
	p.Observe = append(p.Observe, x)
}

// Differences from the last verified value that are no local edit.
func (p *machinePlan) accountedFor(r declaredRole, target, applied, live string) bool {
	switch {
	case strings.HasPrefix(target, "package "):
		// The declaration started or stopped naming a version.
		return strings.HasPrefix(live, applied+" ") || strings.HasPrefix(applied, live+" ")
	case target == runningConfig:
		return p.fromFile
	}
	return p.providedUnit(r, target) && live == strings.Replace(applied, "loaded current", "loaded stale", 1)
}

// An attempt can stop after writing a unit file and before activating the unit.
// systemd may load the new file by itself, which leaves the unit without a
// basis, or keep an older definition. The file has its own drift check.
// The same goes for a unit that came with a package Khnum installed.
func (p *machinePlan) providedUnit(r declaredRole, target string) bool {
	name, ok := strings.CutPrefix(target, "unit ")
	source := unitDir + name
	if !r.providesUnit(name) {
		source, ok = r.packagedUnit(name)
	}
	if !ok {
		return false
	}
	i := p.basis.index(source)
	return i >= 0 && p.basis[i].Role == r.name && p.basis[i].Applied != ""
}

func (p *machinePlan) observation(target string) observedTarget {
	for _, x := range p.Observe {
		if x.Target == target {
			return x
		}
	}
	return observedTarget{}
}

// Only these decisions pass observe. Execution still needs its own safety checks.
func (x observedTarget) allowsWrite() bool {
	return x.Decision == "create" || x.Decision == "update" || x.Decision == "restore"
}

// Advance only the named successful operation after an independent readback.
// Callers skip failed or uncertain operations even if another target converged.
func (p *machinePlan) recordVerified(target string, after *machinePlan) bool {
	x := p.observation(target)
	if !x.allowsWrite() && x.Decision != "unchanged" {
		return false
	}
	v := after.observation(target)
	if p.Machine != after.Machine || v.Role != x.Role || v.Decision == "owner_unknown" ||
		v.Live != x.Desired || v.Desired != x.Desired {
		return false
	}
	e := basisEntry{Machine: p.Machine, Role: x.Role, Target: target, Applied: x.Desired, Reconcile: x.Drift == "reconcile"}
	if i := p.basis.index(target); i >= 0 {
		p.basis[i] = e
	} else {
		p.basis = append(p.basis, e)
	}
	return true
}
