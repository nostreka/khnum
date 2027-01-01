package main

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// machineParams holds everything the panel may change on one machine. Roles,
// machines and entries unknown to this version have no place here.
type machineParams struct {
	Machine string      `json:"machine"`
	Caddy   *caddyParam `json:"caddy,omitempty"`
	Disks   *diskParam  `json:"disk_health,omitempty"`
}

type caddyParam struct {
	Routes []routeParam `json:"routes"`
}

type routeParam struct {
	// Was is the listener this route had in the base revision, empty for a new one.
	Was      string `json:"was,omitempty"`
	Listen   string `json:"listen"`
	Upstream string `json:"upstream"`
}

type diskParam struct {
	Arrays []string `json:"arrays"`
	Drives []string `json:"drives"`
}

// fieldConflict is a field changed both in Git and in the panel.
type fieldConflict struct {
	Field string `json:"field"`
	Base  string `json:"base"`
	Git   string `json:"git"`
	Yours string `json:"yours"`
}

type editableDeclaration struct {
	text     string
	roles    []declaredRole
	machines []machineParams
	unknown  []string
}

func (d *editableDeclaration) machine(id string) *machineParams {
	for i := range d.machines {
		if d.machines[i].Machine == id {
			return &d.machines[i]
		}
	}
	return nil
}

// readEditable accepts entries this version does not know and lists them, so
// they can stay in the file. All other rules of a declaration apply.
func readEditable(text string) (*editableDeclaration, error) {
	root, err := decodeDeclaration(strings.NewReader(text))
	if err != nil {
		return nil, err
	}
	d := &editableDeclaration{text: text, machines: []machineParams{}, unknown: []string{}}
	d.dropUnknown(root)
	d.roles, err = checkDeclaration(root, builtInResources)
	if err != nil {
		return nil, err
	}
	for _, r := range d.roles {
		if _, ok := services[r.name]; ok {
			continue // validated, but not editable
		}

		m := d.machine(r.machine)
		if m == nil {
			d.machines = append(d.machines, machineParams{Machine: r.machine})
			m = &d.machines[len(d.machines)-1]
		}
		switch r.name {
		case "caddy":
			m.Caddy = &caddyParam{}
			for _, route := range r.routes {
				listen := route.listen.String()
				m.Caddy.Routes = append(m.Caddy.Routes, routeParam{listen, listen, route.upstream.String()})
			}
		case "disk_health":
			m.Disks = &diskParam{append([]string{}, r.arrays...), append([]string{}, r.drives...)}
		}
	}
	return d, nil
}

func (d *editableDeclaration) dropUnknown(root *yaml.Node) {
	keep := func(n *yaml.Node, at string, known ...string) {
		if n == nil || n.Kind != yaml.MappingNode {
			return
		}
		var kept []*yaml.Node
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind == yaml.ScalarNode && key.ShortTag() == "!!str" && !slices.Contains(known, key.Value) {
				d.unknown = append(d.unknown, at+key.Value)
				continue
			}
			kept = append(kept, key, n.Content[i+1])
		}
		n.Content = kept
	}
	keep(root, "", "version", "machines")
	_, machines := child(root, "machines")
	if machines == nil || machines.Kind != yaml.MappingNode {
		return
	}
	serviceNames := slices.Sorted(maps.Keys(services))
	knownRoles := append([]string{"disk_health", "caddy"}, serviceNames...)
	var kept []*yaml.Node
	for i := 0; i < len(machines.Content); i += 2 {
		id, machine := machines.Content[i], machines.Content[i+1]
		at := "machines." + id.Value + "."
		keep(machine, at, "roles")
		_, roles := child(machine, "roles")
		before := len(d.unknown)
		keep(roles, at+"roles.", knownRoles...)
		if len(d.unknown) > before && len(roles.Content) == 0 {
			continue // nothing on this machine that this version can edit
		}
		for _, name := range serviceNames {
			_, service := child(roles, name)
			keep(service, at+"roles."+name+".", "port")
		}
		_, disks := child(roles, "disk_health")
		keep(disks, at+"roles.disk_health.", "arrays", "drives")
		_, caddy := child(roles, "caddy")
		keep(caddy, at+"roles.caddy.", "routes", "version")
		if _, routes := child(caddy, "routes"); routes != nil && routes.Kind == yaml.SequenceNode {
			for j, route := range routes.Content {
				keep(route, fmt.Sprintf("%sroles.caddy.routes[%d].", at, j), "listen", "upstream")
			}
		}
		kept = append(kept, id, machine)
	}
	machines.Content = kept
}

func child(n *yaml.Node, name string) (key, value *yaml.Node) {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value == name {
			return n.Content[i], n.Content[i+1]
		}
	}
	return nil, nil
}

// normalize checks submitted values and writes addresses the way base has them.
func (m *machineParams) normalize(base *machineParams) error {
	if (m.Caddy == nil) != (base.Caddy == nil) || (m.Disks == nil) != (base.Disks == nil) {
		return errors.New("roles cannot be added or removed here")
	}
	if m.Disks != nil {
		for _, list := range []struct {
			devices []string
			pattern *regexp.Regexp
		}{{m.Disks.Arrays, arrayName}, {m.Disks.Drives, driveName}} {
			for i, v := range list.devices {
				if !list.pattern.MatchString(v) || slices.Contains(list.devices[:i], v) {
					return fmt.Errorf("invalid or duplicate device %q", v)
				}
			}
		}
		if len(m.Disks.Arrays)+len(m.Disks.Drives) == 0 {
			return errors.New("expected at least one device")
		}
	}
	if m.Caddy == nil {
		return nil
	}
	if len(m.Caddy.Routes) == 0 {
		return errors.New("expected at least one route")
	}
	claimed := map[string]bool{}
	for i := range m.Caddy.Routes {
		r := &m.Caddy.Routes[i]
		for _, v := range []*string{&r.Listen, &r.Upstream} {
			addr, ok := parseEndpoint(strings.TrimSpace(*v))
			if !ok {
				return fmt.Errorf("%q: expected a literal IP and port 1-65535", *v)
			}
			*v = addr.String()
		}
		if r.Was == "" {
			continue
		}
		if claimed[r.Was] || base.Caddy.route(r.Was) < 0 {
			return fmt.Errorf("unknown or repeated route %q", r.Was)
		}
		claimed[r.Was] = true
	}
	// A route removed and entered again is the same route.
	for i := range m.Caddy.Routes {
		r := &m.Caddy.Routes[i]
		if r.Was == "" && !claimed[r.Listen] && base.Caddy.route(r.Listen) >= 0 {
			r.Was = r.Listen
			claimed[r.Was] = true
		}
	}
	return nil
}

func (c *caddyParam) route(listen string) int {
	return slices.IndexFunc(c.Routes, func(r routeParam) bool { return r.Listen == listen })
}

// mergeEdit carries the changes from base to mine over to the current text.
// Fields changed on one side only are combined. It returns the conflicts
// instead of a text when both sides changed the same field differently.
func mergeEdit(base, tip *editableDeclaration, mine machineParams) (*editableDeclaration, []fieldConflict, error) {
	was := base.machine(mine.Machine)
	if was == nil {
		return nil, nil, fmt.Errorf("unknown machine %q", mine.Machine)
	}
	if err := mine.normalize(was); err != nil {
		return nil, nil, err
	}
	now := tip.machine(mine.Machine)
	if now == nil {
		now = &machineParams{}
	}
	var conflicts []fieldConflict
	e := textEdit{text: tip.text, machine: mine.Machine}
	conflict := func(field, base, git, yours string) {
		conflicts = append(conflicts, fieldConflict{mine.Machine + " " + field, base, git, yours})
	}

	if mine.Disks != nil {
		git := now.Disks
		if git == nil {
			git = &diskParam{}
		}
		for _, f := range []struct {
			name             string
			base, git, yours []string
		}{{"arrays", was.Disks.Arrays, git.Arrays, mine.Disks.Arrays}, {"drives", was.Disks.Drives, git.Drives, mine.Disks.Drives}} {
			switch {
			case slices.Equal(f.yours, f.base) || slices.Equal(f.yours, f.git):
			case now.Disks == nil || !slices.Equal(f.base, f.git):
				conflict("disk_health "+f.name, strings.Join(f.base, " "), strings.Join(f.git, " "), strings.Join(f.yours, " "))
			default:
				e.devices(f.name, f.base, f.yours)
			}
		}
	}

	if mine.Caddy != nil {
		git := now.Caddy
		if git == nil {
			git = &caddyParam{}
		}
		const routes = "caddy route "
		var removed []int
		for _, b := range was.Caddy.Routes {
			i := slices.IndexFunc(mine.Caddy.Routes, func(r routeParam) bool { return r.Was == b.Listen })
			at := git.route(b.Listen)
			if i < 0 {
				if at < 0 {
					conflict(routes+b.Listen, b.Upstream, "", "")
				} else if g := git.Routes[at]; g.Upstream != b.Upstream {
					conflict(routes+b.Listen, b.Upstream, g.Upstream, "")
				} else {
					removed = append(removed, at)
				}
				continue
			}
			m := mine.Caddy.Routes[i]
			if m.Listen == b.Listen && m.Upstream == b.Upstream {
				continue
			}
			if at < 0 {
				if j := git.route(m.Listen); j < 0 || git.Routes[j].Upstream != m.Upstream {
					conflict(routes+b.Listen, b.Upstream, "", m.Listen+" → "+m.Upstream)
				}
				continue
			}
			g := git.Routes[at]
			if j := git.route(m.Listen); j >= 0 && was.Caddy.route(m.Listen) < 0 {
				conflict(routes+m.Listen, "", git.Routes[j].Upstream, m.Upstream)
				continue
			}
			if m.Upstream != b.Upstream && m.Upstream != g.Upstream {
				if g.Upstream != b.Upstream {
					conflict(routes+b.Listen, b.Upstream, g.Upstream, m.Upstream)
					continue
				}
				e.setRoute(at, "upstream", m.Upstream)
			}
			if m.Listen != b.Listen {
				e.setRoute(at, "listen", m.Listen)
			}
		}
		for _, m := range mine.Caddy.Routes {
			if m.Was != "" {
				continue
			}
			if at := git.route(m.Listen); at < 0 || was.Caddy.route(m.Listen) >= 0 {
				e.addRoute(m)
			} else if g := git.Routes[at]; g.Upstream != m.Upstream {
				conflict(routes+m.Listen, "", g.Upstream, m.Upstream)
			}
		}
		// Last, so the list never runs empty. Additions went to the end, and
		// going backwards keeps the other positions valid.
		slices.Sort(removed)
		for _, at := range slices.Backward(removed) {
			e.removeRoute(at)
		}
	}
	if len(conflicts) > 0 {
		return nil, conflicts, nil
	}
	if e.err != nil {
		return nil, nil, e.err
	}
	after, err := readEditable(e.text)
	if err != nil {
		return nil, nil, err
	}
	// The edit touches bytes, so prove that it stayed within one machine.
	if !slices.Equal(after.unknown, tip.unknown) || !reflect.DeepEqual(others(after, mine.Machine), others(tip, mine.Machine)) {
		return nil, nil, errUnsafeEdit
	}
	return after, nil, nil
}

func others(d *editableDeclaration, id string) []machineParams {
	return slices.DeleteFunc(slices.Clone(d.machines), func(m machineParams) bool { return m.Machine == id })
}

var errUnsafeEdit = errors.New("this part of the file is written in a way the panel cannot edit without touching the rest, change it in Git")

// textEdit replaces single values in the source text, so comments, formatting
// and unknown entries keep their bytes. Every step reads the text anew because
// the previous one moved the positions.
type textEdit struct {
	text, machine string
	err           error
}

func (e *textEdit) edit(role, list string, change func(key, list *yaml.Node) (string, error)) {
	if e.err != nil {
		return
	}
	n, err := decodeDeclaration(strings.NewReader(e.text))
	if err != nil {
		e.err = err
		return
	}
	// An unknown entry may refer to an anchor and would change with it.
	var key *yaml.Node
	anchored := n.Anchor != ""
	for _, name := range []string{"machines", e.machine, "roles", role, list} {
		key, n = child(n, name)
		anchored = anchored || n != nil && n.Anchor != ""
	}
	if anchored || n == nil || n.Kind != yaml.SequenceNode {
		e.err = errUnsafeEdit
		return
	}
	text, err := change(key, n)
	if err != nil {
		e.err = err
		return
	}
	e.text = text
}

func (e *textEdit) devices(name string, base, yours []string) {
	missing := func(from, in []string) []string {
		return slices.DeleteFunc(slices.Clone(from), func(v string) bool { return slices.Contains(in, v) })
	}
	gone, added := missing(base, yours), missing(yours, base)
	for len(gone) > 0 || len(added) > 0 {
		e.edit("disk_health", name, func(key, list *yaml.Node) (string, error) {
			if len(gone) == 0 {
				style := key.Style
				if len(list.Content) > 0 {
					style = list.Content[len(list.Content)-1].Style
				}
				return appendItem(e.text, list, quoted(added[0], style), "")
			}
			at := slices.IndexFunc(list.Content, func(n *yaml.Node) bool { return n.Value == gone[0] })
			if at < 0 {
				return "", errUnsafeEdit
			}
			if len(added) > 0 {
				return setScalar(e.text, list.Content[at], added[0])
			}
			return removeItem(e.text, key, list, at)
		})
		gone, added = gone[min(1, len(gone)):], added[min(1, len(added)):]
	}
}

func (e *textEdit) setRoute(at int, field, value string) {
	e.edit("caddy", "routes", func(_, list *yaml.Node) (string, error) {
		if list.Content[at].Anchor != "" {
			return "", errUnsafeEdit
		}
		_, n := child(list.Content[at], field)
		return setScalar(e.text, n, value)
	})
}

func (e *textEdit) removeRoute(at int) {
	e.edit("caddy", "routes", func(key, list *yaml.Node) (string, error) {
		return removeItem(e.text, key, list, at)
	})
}

func (e *textEdit) addRoute(r routeParam) {
	e.edit("caddy", "routes", func(_, list *yaml.Node) (string, error) {
		last := list.Content[len(list.Content)-1]
		key, value := child(last, "listen")
		listen := quoted("listen", key.Style) + ": " + quoted(netip.MustParseAddrPort(r.Listen).String(), value.Style)
		upstream := quoted("upstream", key.Style) + ": " + quoted(netip.MustParseAddrPort(r.Upstream).String(), value.Style)
		if list.Style&yaml.FlowStyle != 0 {
			return appendItem(e.text, list, "{"+listen+", "+upstream+"}", "")
		}
		return appendItem(e.text, list, listen, upstream)
	})
}

// offset turns a position reported by the parser into a byte offset. Callers
// compare the text found there with the parsed value before they use it.
func offset(text string, line, column int) int {
	pos := 0
	for ; line > 1; line-- {
		i := strings.IndexByte(text[pos:], '\n')
		if i < 0 {
			return len(text)
		}
		pos += i + 1
	}
	for ; column > 1 && pos < len(text); column-- {
		_, size := utf8.DecodeRuneInString(text[pos:])
		pos += size
	}
	return pos
}

func quoted(value string, style yaml.Style) string {
	switch {
	case style == yaml.DoubleQuotedStyle:
		return `"` + value + `"`
	case style == yaml.SingleQuotedStyle || strings.HasPrefix(value, "["): // an IPv6 address
		return "'" + value + "'"
	}
	return value
}

// scalarSpan refuses escapes, anchors, tags and values over several lines.
func scalarSpan(text string, n *yaml.Node) (int, int, error) {
	var quote string
	switch n.Style {
	case 0:
	case yaml.SingleQuotedStyle:
		quote = "'"
	case yaml.DoubleQuotedStyle:
		quote = `"`
	default:
		return 0, 0, errUnsafeEdit
	}
	start := offset(text, n.Line, n.Column)
	raw := quote + n.Value + quote
	if n.Kind != yaml.ScalarNode || n.Anchor != "" || !strings.HasPrefix(text[start:], raw) {
		return 0, 0, errUnsafeEdit
	}
	return start, start + len(raw), nil
}

func setScalar(text string, n *yaml.Node, value string) (string, error) {
	start, end, err := scalarSpan(text, n)
	if err != nil {
		return "", err
	}
	return text[:start] + quoted(value, n.Style) + text[end:], nil
}

// itemSpan covers a device or a route. A route with unknown entries is refused,
// because its end is not known and removing it would remove them too.
func itemSpan(text string, n *yaml.Node) (int, int, error) {
	if n.Kind == yaml.ScalarNode {
		return scalarSpan(text, n)
	}
	if n.Kind != yaml.MappingNode || len(n.Content) != 4 || n.Anchor != "" || n.Style&yaml.TaggedStyle != 0 {
		return 0, 0, errUnsafeEdit
	}
	_, end, err := scalarSpan(text, n.Content[3])
	if err != nil {
		return 0, 0, err
	}
	if n.Style&yaml.FlowStyle != 0 {
		end += len(text[end:]) - len(strings.TrimLeft(text[end:], " \t\r\n,"))
		if !strings.HasPrefix(text[end:], "}") {
			return 0, 0, errUnsafeEdit
		}
		end++
	}
	return offset(text, n.Line, n.Column), end, nil
}

var itemDash = regexp.MustCompile(`^ *- +$`)

func removeItem(text string, key, list *yaml.Node, at int) (string, error) {
	start, end, err := itemSpan(text, list.Content[at])
	if err != nil {
		return "", err
	}
	if list.Style&yaml.FlowStyle != 0 {
		if at+1 < len(list.Content) {
			end = offset(text, list.Content[at+1].Line, list.Content[at+1].Column)
		} else if at > 0 {
			if _, start, err = itemSpan(text, list.Content[at-1]); err != nil {
				return "", err
			}
		}
		if strings.Contains(text[start:end], "#") {
			return "", errUnsafeEdit
		}
		return text[:start] + text[end:], nil
	}
	line := offset(text, list.Content[at].Line, 1)
	if !itemDash.MatchString(text[line:start]) {
		return "", errUnsafeEdit
	}
	if i := strings.IndexByte(text[end:], '\n'); i >= 0 {
		end += i + 1
	} else {
		end = len(text)
	}
	text = text[:line] + text[end:]
	if len(list.Content) == 1 {
		_, colon, err := scalarSpan(text, key)
		if err != nil || !strings.HasPrefix(text[colon:], ":") {
			return "", errUnsafeEdit
		}
		text = text[:colon+1] + " []" + text[colon+1:]
	}
	return text, nil
}

// appendItem adds an item after the last one in the style of the list. A
// second line belongs to a block mapping.
func appendItem(text string, list *yaml.Node, item, second string) (string, error) {
	eol := "\n"
	if strings.Contains(text, "\r\n") {
		eol = "\r\n"
	}
	flow := list.Style&yaml.FlowStyle != 0
	if len(list.Content) == 0 {
		at := offset(text, list.Line, list.Column)
		if !flow || !strings.HasPrefix(text[at:], "[") {
			return "", errUnsafeEdit
		}
		return text[:at+1] + item + text[at+1:], nil
	}
	last := list.Content[len(list.Content)-1]
	start, end, err := itemSpan(text, last)
	if err != nil {
		return "", err
	}
	lead := text[offset(text, last.Line, 1):start]
	if flow {
		separator := ", "
		if strings.TrimSpace(lead) == "" {
			separator = "," + eol + lead
		}
		return text[:end] + separator + item + text[end:], nil
	}
	if !itemDash.MatchString(lead) {
		return "", errUnsafeEdit
	}
	if i := strings.IndexByte(text[end:], '\n'); i >= 0 {
		end += i
		if strings.HasSuffix(text[:end], "\r") {
			end--
		}
	} else {
		end = len(text)
	}
	item = eol + lead + item
	if second != "" {
		item += eol + strings.Repeat(" ", len(lead)) + second
	}
	return text[:end] + item + text[end:], nil
}

// editEffect is what a changed declaration means for the machine. It compares
// two declarations and says nothing about the machine's present state.
type editEffect struct {
	Kind string `json:"kind"` // listener, devices, file or reload
	Name string `json:"name"`
	From string `json:"from"`
	To   string `json:"to"`
	Risk string `json:"risk"`
}

func editEffects(before, after *machineParams) []editEffect {
	effects := []editEffect{}
	if before.Caddy != nil && after.Caddy != nil {
		for _, r := range before.Caddy.Routes {
			to := ""
			if i := after.Caddy.route(r.Listen); i >= 0 {
				to = after.Caddy.Routes[i].Upstream
			}
			if to != r.Upstream {
				effects = append(effects, editEffect{"listener", r.Listen, r.Upstream, to, "disruptive"})
			}
		}
		for _, r := range after.Caddy.Routes {
			if before.Caddy.route(r.Listen) < 0 {
				effects = append(effects, editEffect{"listener", r.Listen, "", r.Upstream, "disruptive"})
			}
		}
		if len(effects) > 0 {
			effects = append(effects, editEffect{"file", "/etc/caddy/Caddyfile", "", "", "disruptive"}, editEffect{"reload", "caddy.service", "", "", "disruptive"})
		}
	}
	if before.Disks != nil && after.Disks != nil && !reflect.DeepEqual(before.Disks, after.Disks) {
		join := func(d *diskParam) string { return strings.Join(slices.Concat(d.Arrays, d.Drives), " ") }
		effects = append(effects, editEffect{"devices", "khnum-disk-health", join(before.Disks), join(after.Disks), "routine"},
			editEffect{"file", "/etc/khnum/disk-health.json", "", "", "routine"})
	}
	return effects
}
