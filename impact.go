package main

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
)

// ResourceSpec adds a display name, dependencies, expected sleep and diagnostics to a machine
// (no service) or to a service installed on it. Every service also depends on
// its machine without declaring it.
type ResourceSpec struct {
	Host         string       `json:"host"`
	Installation string       `json:"installation,omitempty"`
	Service      string       `json:"service,omitempty"`
	Name         string       `json:"name,omitempty"`
	Description  string       `json:"description,omitempty"`
	DependsOn    []string     `json:"depends_on,omitempty"`
	Sleeps       string       `json:"sleeps,omitempty"`
	Diagnostics  []Diagnostic `json:"diagnostics,omitempty"`
	UpdateHost   string       `json:"update_host,omitempty"`
	Deployment   string       `json:"deployment,omitempty"` // "deployment/unit" that runs the service
	Target       string       `json:"target,omitempty"`     // the machine's name in the backups, deployments and operations lists
	Parent       string       `json:"parent,omitempty"`     // machine that hosts this virtual machine
	Pinned       bool         `json:"pinned,omitempty"`     // pinned in the panel by default
}

// Diagnostic points to a place or a manual step outside Khnum.
type Diagnostic struct {
	Label string `json:"label"`
	URL   string `json:"url,omitempty"`
}

// MaintenanceSpec declares one planned outage with a fixed end.
type MaintenanceSpec struct {
	Reason    string   `json:"reason"`
	Starts    string   `json:"starts"`
	Ends      string   `json:"ends"`
	Resources []string `json:"resources"`

	starts, ends time.Time
	covers       map[string]bool
}

// resource is a node of the dependency graph. Cycles are allowed.
type resource struct {
	ResourceSpec
	id        string
	dependsOn []string
	usedBy    []string
	checks    []string
}

func (r *resource) kind() string {
	if r.Service == "" {
		return "machine"
	}
	return "service"
}

type resourceKey struct{ host, installation, service string }

func resourceID(k resourceKey) string {
	id := k.host
	for _, part := range []string{k.installation, k.service} {
		if part != "" {
			id += "/" + part
		}
	}
	return id
}

// buildResources derives machines and services from checks and unmonitored
// items, adds the declared resources and links dependencies both ways.
func (c *PanelConfig) buildResources() error {
	c.resources = make(map[string]*resource)
	add := func(k resourceKey) (*resource, error) {
		for _, key := range []resourceKey{{host: k.host}, k} {
			id := resourceID(key)
			r, ok := c.resources[id]
			if !ok {
				c.resources[id] = &resource{id: id, ResourceSpec: ResourceSpec{Host: key.host, Installation: key.installation, Service: key.service}}
			} else if (resourceKey{r.Host, r.Installation, r.Service}) != key {
				return nil, fmt.Errorf("two different resources share the id %q", id)
			}
		}
		return c.resources[resourceID(k)], nil
	}
	// An item without an installation means the only service of that name on the
	// machine, if there is exactly one.
	resolve := func(host, installation, service string) resourceKey {
		k := resourceKey{host, installation, service}
		if installation != "" || service == "" {
			return k
		}
		matches := 0
		for _, r := range c.resources {
			if r.Host == host && r.Service == service && r.Installation != "" {
				k.installation = r.Installation
				matches++
			}
		}
		if matches != 1 {
			k.installation = ""
		}
		return k
	}

	for i := range c.Checks {
		ch := &c.Checks[i]
		k := resourceKey{ch.Host, ch.Installation, ch.Service}
		if ch.Service == "" {
			k.installation = ""
		}
		r, err := add(k)
		if err != nil {
			return err
		}
		ch.resource = r.id
		r.checks = append(r.checks, ch.ID)
	}
	for i, spec := range c.Resources {
		if strings.TrimSpace(spec.Host) == "" {
			return fmt.Errorf("resource[%d]: host is required", i)
		}
		if spec.Service == "" && spec.Installation != "" {
			return fmt.Errorf("resource[%d]: installation needs a service", i)
		}
		if spec.Service != "" && spec.Sleeps != "" {
			return fmt.Errorf("resource[%d]: only a machine can declare sleeps", i)
		}
		for _, d := range spec.Diagnostics {
			if strings.TrimSpace(d.Label) == "" {
				return fmt.Errorf("resource[%d]: diagnostics need a label", i)
			}
			if d.URL == "" {
				continue
			}
			u, err := url.Parse(d.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
				return fmt.Errorf("resource[%d]: diagnostics url must be HTTP(S) without credentials", i)
			}
		}
	}
	// Full identities first, so that shorter references can resolve to them.
	for _, withInstallation := range []bool{true, false} {
		for _, spec := range c.Resources {
			if (spec.Installation != "") == withInstallation {
				if _, err := add(resolve(spec.Host, spec.Installation, spec.Service)); err != nil {
					return err
				}
			}
		}
		for _, s := range c.Scopes {
			for _, u := range s.Unmonitored {
				if (u.Installation != "") == withInstallation {
					if _, err := add(resolve(u.Host, u.Installation, u.Service)); err != nil {
						return err
					}
				}
			}
		}
	}

	links := make(map[[2]string]bool)
	link := func(from, to string) {
		if !links[[2]string{from, to}] {
			links[[2]string{from, to}] = true
			c.resources[from].dependsOn = append(c.resources[from].dependsOn, to)
			c.resources[to].usedBy = append(c.resources[to].usedBy, from)
		}
	}
	updateHosts := make(map[string]bool)
	declared := make(map[string]bool)
	c.deployedAs = make(map[string]string)
	c.targetHosts = make(map[string]string)
	for i, spec := range c.Resources {
		k := resolve(spec.Host, spec.Installation, spec.Service)
		id := resourceID(k)
		if declared[id] {
			return fmt.Errorf("resource %q is declared more than once", id)
		}
		declared[id] = true
		spec.Installation = k.installation
		c.resources[id].ResourceSpec = spec
		if host := spec.UpdateHost; host != "" {
			if c.Updates == nil || spec.Service != "" || updateHosts[host] || strings.TrimSpace(host) != host {
				return fmt.Errorf("resource[%d]: update_host needs a machine, an updates feed and a unique host name", i)
			}
			updateHosts[host] = true
		}
		if unit := spec.Deployment; unit != "" {
			if c.Deployments == nil && c.Backups == nil || spec.Service == "" || c.deployedAs[unit] != "" {
				return fmt.Errorf("resource[%d]: deployment needs a service, a deployments or backups list and a unit no other resource names", i)
			}
			c.deployedAs[unit] = id
		}
		if target := spec.Target; target != "" {
			if c.Deployments == nil && c.Backups == nil && c.Operations == nil || spec.Service != "" || c.targetHosts[target] != "" {
				return fmt.Errorf("resource[%d]: target needs a machine, a deployments, backups or operations list and a name no other machine uses", i)
			}
			c.targetHosts[target] = id
		}
		if spec.Parent != "" {
			parent := c.resources[spec.Parent]
			if spec.Service != "" || parent == nil || parent.Service != "" {
				return fmt.Errorf("resource[%d]: parent needs a machine and must name another known machine, got %q", i, spec.Parent)
			}
		}
		for _, dep := range spec.DependsOn {
			if c.resources[dep] == nil || dep == id {
				return fmt.Errorf("resource[%d]: depends_on must name another known resource, got %q", i, dep)
			}
			link(id, dep)
		}
	}
	// A service known only from a runner's list still belongs to its deployment.
	for _, ch := range c.Checks {
		unit := ch.Service + "/" + ch.Installation
		if ch.runner == "" || ch.Service == "" || declared[ch.resource] || c.deployedAs[unit] != "" {
			continue
		}
		c.deployedAs[unit] = ch.resource
		if c.Deployments != nil && c.resources[ch.resource].Name == "" {
			c.resources[ch.resource].Name = c.Deployments.nameOf(unit, ch.Service)
		}
	}
	for i, spec := range c.Resources {
		seen := map[string]bool{spec.Host: true}
		for parent := spec.Parent; parent != ""; parent = c.resources[parent].Parent {
			if seen[parent] {
				return fmt.Errorf("resource[%d]: parents of %q form a loop", i, spec.Host)
			}
			seen[parent] = true
		}
	}
	for id, r := range c.resources {
		if r.Service != "" {
			link(id, r.Host)
		}
	}
	for id, r := range c.resources {
		sort.Strings(r.dependsOn)
		sort.Strings(r.usedBy)
		c.resourceIDs = append(c.resourceIDs, id)
	}
	sort.Strings(c.resourceIDs)

	for i := range c.Maintenance {
		m := &c.Maintenance[i]
		var errStart, errEnd error
		m.starts, errStart = time.Parse(time.RFC3339, m.Starts)
		m.ends, errEnd = time.Parse(time.RFC3339, m.Ends)
		if errStart != nil || errEnd != nil || !m.starts.Before(m.ends) {
			return fmt.Errorf("maintenance[%d]: starts and ends must be RFC 3339 times with an offset, starts first", i)
		}
		if strings.TrimSpace(m.Reason) == "" || len(m.Resources) == 0 {
			return fmt.Errorf("maintenance[%d]: reason and resources are required", i)
		}
		m.covers = make(map[string]bool)
		for _, id := range m.Resources {
			r := c.resources[id]
			if r == nil {
				return fmt.Errorf("maintenance[%d]: unknown resource %q", i, id)
			}
			m.covers[id] = true
			if r.Service == "" {
				for _, other := range c.resources {
					if other.Host == r.Host {
						m.covers[other.id] = true
					}
				}
			}
		}
	}
	return nil
}

// locate finds the declared service of a "deployment/unit" and its machine. Without
// a declared service, only the machine that declares the target is known.
func (c *PanelConfig) locate(unit, target string) (resource, host string) {
	if id := c.deployedAs[unit]; id != "" {
		return id, c.resources[id].Host
	}
	return "", c.targetHosts[target]
}

func (m *MaintenanceSpec) active(now time.Time) bool {
	return !now.Before(m.starts) && now.Before(m.ends)
}

// AffectedView is a resource that depends on another one. Via names the
// neighbour through which it was reached.
type AffectedView struct {
	ID  string `json:"id"`
	Via string `json:"via"`
}

// reach walks a dependency direction breadth first and visits each resource
// once, so a cycle ends the walk.
func (c *PanelConfig) reach(start []string, next func(*resource) []string) []AffectedView {
	seen := make(map[string]bool, len(start))
	for _, id := range start {
		seen[id] = true
	}
	queue := append([]string(nil), start...)
	out := []AffectedView{}
	for len(queue) > 0 {
		via := queue[0]
		queue = queue[1:]
		for _, id := range next(c.resources[via]) {
			if !seen[id] {
				seen[id] = true
				out = append(out, AffectedView{ID: id, Via: via})
				queue = append(queue, id)
			}
		}
	}
	return out
}

func dependents(r *resource) []string   { return r.usedBy }
func dependencies(r *resource) []string { return r.dependsOn }

// ExpectedView explains why a missing or failing result needs no attention.
type ExpectedView struct {
	Kind   string     `json:"kind"` // "sleep" or "maintenance"
	Reason string     `json:"reason"`
	Until  *time.Time `json:"until"` // null for sleep, which ends with the next answer
}

// Silence from a periodic sender is compatible with sleep. An explicit
// shutdown or a failed measurement while awake is not.
func sleepGap(v *CheckView) bool {
	if v.Latest == nil {
		return false
	}
	if v.Mount != "" {
		return v.Latest.Outcome == "sleeping" || v.Gap != nil && *v.Gap == "stale"
	}
	return v.Latest.Outcome == "timeout" || v.Latest.Outcome == "read_error"
}

// explainExpected marks results covered by sleep or a maintenance window.
// Sleep explains only silence, and only while nothing on the machine answers.
// A window does not explain a problem that was open before it started.
func (c *PanelConfig) explainExpected(views map[string]*CheckView, now time.Time) {
	answering := make(map[string]bool)
	for _, v := range views {
		if v.Gap == nil {
			answering[v.Target.Host] = true
		}
	}
	for _, v := range views {
		var window *MaintenanceSpec
		for i := range c.Maintenance {
			m := &c.Maintenance[i]
			if m.active(now) && m.covers[v.Resource] && (window == nil || m.ends.After(window.ends)) {
				window = m
			}
		}
		gapExpected, problemExpected := false, false
		if window != nil {
			gapExpected = v.Gap != nil
			problemExpected = v.Problem != nil && !v.Problem.OpenedAt.Before(window.starts)
			if gapExpected || problemExpected {
				until := window.ends.UTC()
				v.Expected = &ExpectedView{Kind: "maintenance", Reason: window.Reason, Until: &until}
			}
		} else if reason := c.resources[v.Target.Host].Sleeps; reason != "" && sleepGap(v) && !answering[v.Target.Host] {
			gapExpected = true
			v.Expected = &ExpectedView{Kind: "sleep", Reason: reason}
		}
		v.problemAlarm = v.Problem != nil && !problemExpected
		v.gapAlarm = v.Gap != nil && !gapExpected
		v.NeedsAttention = v.problemAlarm || v.gapAlarm
	}
}

// ResourceView is a machine or service with its dependencies in both directions.
type ResourceView struct {
	Updates      *UpdateView `json:"updates,omitempty"`
	ID           string      `json:"id"`
	Kind         string      `json:"kind"` // "machine" or "service"
	Host         string      `json:"host"`
	Installation string      `json:"installation,omitempty"`
	Service      string      `json:"service,omitempty"`
	Name         string      `json:"name,omitempty"`
	Description  string      `json:"description,omitempty"`
	State        string      `json:"state"` // "failing", "unknown", "expected", "ok", "unmonitored"
	InScope      bool        `json:"in_scope"`
	Sleeps       string      `json:"sleeps,omitempty"`
	Parent       string      `json:"parent,omitempty"` // placement only, says nothing about health
	Pinned       bool        `json:"pinned"`
	DependsOn    []string    `json:"depends_on"` // direct only
	// Affected lists everything that depends on the resource, nearest first.
	Affected    []AffectedView `json:"affected"`
	Diagnostics []Diagnostic   `json:"diagnostics"`
	Checks      []CheckView    `json:"checks"`
}

// IncidentView groups symptoms along declared dependencies. It says what may
// be connected and never claims that the first resource is the cause.
type IncidentView struct {
	Resource string `json:"resource"`
	// InScope is false when no required check of the scope needs attention here,
	// but the scope contains something that depends on the resource.
	InScope  bool           `json:"in_scope"`
	Affected []AffectedView `json:"affected"`
	// ExpectedUpstream lists dependencies that are asleep or under maintenance.
	ExpectedUpstream []string `json:"expected_upstream"`
}

// MaintenanceView is an active or upcoming window.
type MaintenanceView struct {
	Reason    string         `json:"reason"`
	Starts    time.Time      `json:"starts"`
	Ends      time.Time      `json:"ends"`
	Active    bool           `json:"active"`
	Resources []string       `json:"resources"`
	Affected  []AffectedView `json:"affected"`
}

func resourceState(r *resource, views map[string]*CheckView) string {
	if len(r.checks) == 0 {
		return "unmonitored"
	}
	state := "ok"
	for _, id := range r.checks {
		switch v := views[id]; {
		case v.problemAlarm:
			return "failing"
		case v.gapAlarm:
			state = "unknown"
		case v.Expected != nil && state == "ok":
			state = "expected"
		}
	}
	return state
}

// addImpact fills the resources, incidents and maintenance windows of a scope.
func (c *PanelConfig) addImpact(o *ScopeOverview, scope ScopeSpec, views map[string]*CheckView, now time.Time) {
	inScope := make(map[string]bool)
	alarming := make(map[string]bool)
	for _, id := range scope.Checks {
		v := views[id]
		inScope[v.Resource] = true
		inScope[v.Target.Host] = true
		if v.NeedsAttention {
			alarming[v.Resource] = true
		}
	}
	for _, u := range scope.Unmonitored {
		inScope[u.Host] = true
		for id, r := range c.resources {
			if r.Host == u.Host && r.Service == u.Service && (u.Installation == "" || r.Installation == u.Installation) {
				inScope[id] = true
			}
		}
	}

	states := make(map[string]string, len(c.resources))
	var issues []string
	o.Resources = make([]ResourceView, 0, len(c.resources))
	for _, id := range c.resourceIDs {
		r := c.resources[id]
		states[id] = resourceState(r, views)
		if states[id] == "failing" || states[id] == "unknown" {
			issues = append(issues, id)
		}
		rv := ResourceView{
			ID: id, Kind: r.kind(), Host: r.Host, Installation: r.Installation, Service: r.Service,
			Name: strings.TrimSpace(r.Name), Description: strings.TrimSpace(r.Description),
			State: states[id], InScope: inScope[id], Sleeps: r.Sleeps,
			Parent: r.Parent, Pinned: r.Pinned,
			DependsOn:   append([]string{}, r.dependsOn...),
			Affected:    c.reach([]string{id}, dependents),
			Diagnostics: append([]Diagnostic{}, r.Diagnostics...),
			Checks:      make([]CheckView, 0, len(r.checks)),
		}
		if len(rv.Diagnostics) == 0 {
			rv.Diagnostics = append(rv.Diagnostics, c.resources[r.Host].Diagnostics...)
		}
		for _, cid := range r.checks {
			rv.Checks = append(rv.Checks, *views[cid])
		}
		o.Resources = append(o.Resources, rv)
	}

	// Confirmed failures come first, then machines, then the id.
	sort.SliceStable(issues, func(i, j int) bool {
		a, b := issues[i], issues[j]
		if states[a] != states[b] {
			return states[a] == "failing"
		}
		if ma, mb := c.resources[a].Service == "", c.resources[b].Service == ""; ma != mb {
			return ma
		}
		return a < b
	})
	affected := make(map[string][]AffectedView, len(issues))
	affects := make(map[[2]string]bool)
	for _, id := range issues {
		affected[id] = c.reach([]string{id}, dependents)
		for _, a := range affected[id] {
			affects[[2]string{id, a.ID}] = true
		}
	}
	o.Incidents = []IncidentView{}
	for i, id := range issues {
		// An issue belongs under any issue it depends on. In a cycle the first
		// one in the order above leads.
		leads := true
		for j, other := range issues {
			if affects[[2]string{other, id}] && (j < i || !affects[[2]string{id, other}]) {
				leads = false
				break
			}
		}
		if !leads {
			continue
		}
		inc := IncidentView{Resource: id, InScope: alarming[id], Affected: affected[id], ExpectedUpstream: []string{}}
		touches := inScope[id]
		for _, a := range inc.Affected {
			inc.InScope = inc.InScope || alarming[a.ID]
			touches = touches || inScope[a.ID]
		}
		if !inc.InScope && !touches {
			continue
		}
		for _, up := range c.reach([]string{id}, dependencies) {
			if states[up.ID] == "expected" {
				inc.ExpectedUpstream = append(inc.ExpectedUpstream, up.ID)
			}
		}
		o.Incidents = append(o.Incidents, inc)
	}

	o.Maintenance = []MaintenanceView{}
	for i := range c.Maintenance {
		m := &c.Maintenance[i]
		if !now.Before(m.ends) {
			continue
		}
		var covered []string
		touches := false
		for _, id := range c.resourceIDs {
			if m.covers[id] {
				covered = append(covered, id)
				touches = touches || inScope[id]
			}
		}
		mv := MaintenanceView{
			Reason: m.Reason, Starts: m.starts.UTC(), Ends: m.ends.UTC(), Active: m.active(now),
			Resources: covered, Affected: c.reach(covered, dependents),
		}
		for _, a := range mv.Affected {
			touches = touches || inScope[a.ID]
		}
		if touches {
			o.Maintenance = append(o.Maintenance, mv)
		}
	}
	sort.SliceStable(o.Maintenance, func(i, j int) bool { return o.Maintenance[i].Starts.Before(o.Maintenance[j].Starts) })
}
