package main

import (
	"fmt"
	"io"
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
			e.Applied == "absent" || e.Adopt == "absent" {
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
}

func (p *machinePlan) observe(r declaredRole, target, live, desired string) {
	x := observedTarget{Role: r.name, Target: target, Live: live, Desired: desired}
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
	case e.Applied != "" && live != e.Applied && !p.accountedFor(r, target, e.Applied, live):
		x.Decision = "drift"
	case live == desired:
		x.Decision = "unchanged"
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
	return x.Decision == "create" || x.Decision == "update"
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
	e := basisEntry{Machine: p.Machine, Role: x.Role, Target: target, Applied: x.Desired}
	if i := p.basis.index(target); i >= 0 {
		p.basis[i] = e
	} else {
		p.basis = append(p.basis, e)
	}
	return true
}
