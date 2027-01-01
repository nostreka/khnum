package main

import (
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

type roleResource struct{ kind, name string }

// Only the compiled role definitions can assign resources. Host input supplies
// the typed parameters below, never paths, templates or lifecycle commands.
var builtInResources = map[string][]roleResource{
	"disk_health": {
		{"package", "smartmontools"},
		{"file", diskProbePath},
		{"file", "/etc/khnum/disk-health.json"},
		{"file", "/etc/systemd/system/khnum-disk-health.socket"},
		{"file", "/etc/systemd/system/khnum-disk-health@.service"},
		{"unit", "khnum-disk-health.socket"},
		{"unit", "khnum-disk-health@.service"},
	},
	"caddy": {{"package", "caddy"}, {"file", caddyfilePath}, {"unit", "caddy.service"}, {"running", "config"}},
	// Affects no service, for trying out changes on a machine.
	"test_file": {{"file", testFilePath}},
}

type declaredRole struct {
	machine, name, location string
	resources               []roleResource
	arrays, drives          []string
	routes                  []proxyRoute
	version                 string // of the package, empty for any
	content                 string
	client                  netip.AddrPort
}

const diskListener = "127.0.0.1:9000"
const testFilePath = stateDir + "/test-file"
const diskProbePath = "/usr/local/libexec/khnum-disk-health"

type proxyRoute struct{ listen, upstream netip.AddrPort }

func runValidate(args []string, out, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "Usage: khnum validate FILE")
		return 2
	}
	f, err := os.Open(args[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	defer f.Close()
	roles, err := readDeclaration(f, builtInResources)
	if err != nil {
		fmt.Fprintf(stderr, "%s:%v\n", args[0], err)
		return 2
	}
	for _, role := range roles {
		for _, resource := range role.resources {
			fmt.Fprintf(out, "%s %s %s owned by %s (%s:%s)\n", role.machine, resource.kind, resource.name, role.name, args[0], role.location)
		}
	}
	return 0
}

func location(n *yaml.Node) string { return fmt.Sprintf("%d:%d", n.Line, n.Column) }

// Retain the source nodes for diagnostics. Never expand aliases or merge keys.
// A trailing question mark makes an allowed field optional.
func fields(n *yaml.Node, allowed ...string) (map[string]*yaml.Node, error) {
	if n.Kind != yaml.MappingNode || n.ShortTag() != "!!map" || len(n.Content) == 0 {
		return nil, fmt.Errorf("%s: expected a nonempty mapping", location(n))
	}
	result := make(map[string]*yaml.Node)
	for i := 0; i < len(n.Content); i += 2 {
		key, value := n.Content[i], n.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || key.Value == "" {
			return nil, fmt.Errorf("%s: expected a string key", location(key))
		}
		if len(allowed) > 0 && !slices.ContainsFunc(allowed, func(a string) bool { return strings.TrimSuffix(a, "?") == key.Value }) {
			return nil, fmt.Errorf("%s: unknown field %q", location(key), key.Value)
		}
		if prev := result[key.Value]; prev != nil {
			return nil, fmt.Errorf("%s: duplicate %q (first value at %s)", location(key), key.Value, location(prev))
		}
		result[key.Value] = value
	}
	for _, key := range allowed {
		if result[key] == nil && !strings.HasSuffix(key, "?") {
			return nil, fmt.Errorf("%s: missing %s", location(n), key)
		}
	}
	return result, nil
}

var machineName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func readDeclaration(r io.Reader, resources map[string][]roleResource) ([]declaredRole, error) {
	root, err := decodeDeclaration(r)
	if err != nil {
		return nil, err
	}
	return checkDeclaration(root, resources)
}

func decodeDeclaration(r io.Reader) (*yaml.Node, error) {
	dec := yaml.NewDecoder(r)
	var doc, extra yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("expected a declaration: %w", err)
	}
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("%s: unexpected second document", location(&extra))
	} else if err != io.EOF {
		return nil, err
	}
	return doc.Content[0], nil
}

func checkDeclaration(doc *yaml.Node, resources map[string][]roleResource) ([]declaredRole, error) {
	root, err := fields(doc, "version", "machines")
	if err != nil {
		return nil, err
	}
	if v := root["version"]; v.Kind != yaml.ScalarNode || v.ShortTag() != "!!int" || v.Value != "1" {
		return nil, fmt.Errorf("%s: unsupported version, expected integer 1", location(v))
	}
	machines, err := fields(root["machines"])
	if err != nil {
		return nil, err
	}
	var result []declaredRole
	for i := 0; i < len(root["machines"].Content); i += 2 {
		host := root["machines"].Content[i]
		if !machineName.MatchString(host.Value) {
			return nil, fmt.Errorf("%s: invalid machine name", location(host))
		}
		machine, err := fields(machines[host.Value], "roles")
		if err != nil {
			return nil, err
		}
		roles, err := fields(machine["roles"])
		if err != nil {
			return nil, err
		}
		owners := make(map[roleResource]declaredRole)
		ports := map[uint16]string{}
		var routes []proxyRoute
		for j := 0; j < len(machine["roles"].Content); j += 2 {
			key := machine["roles"].Content[j]
			role := declaredRole{machine: host.Value, name: key.Value, location: location(key), resources: resources[key.Value]}
			if len(role.resources) == 0 {
				return nil, fmt.Errorf("%s: unknown role %q on %s", role.location, role.name, role.machine)
			}
			if err := role.parse(roles[key.Value]); err != nil {
				return nil, fmt.Errorf("%w (machine %s, role %q)", err, host.Value, key.Value)
			}
			if disk := roles["disk_health"]; disk != nil {
				reserved := netip.MustParseAddrPort(diskListener)
				for _, route := range role.routes {
					listen := route.listen
					if listen == reserved || (listen.Port() == reserved.Port() && listen.Addr().IsUnspecified()) {
						return nil, fmt.Errorf("%s: caddy on %s listens on %s, conflicting with disk_health %s at %s", role.location, role.machine, listen, diskListener, location(disk))
					}
				}
			}
			routes = append(routes, role.routes...)
			if svc, ok := services[role.name]; ok {
				for _, port := range []uint16{role.client.Port(), svc.Peer} {
					if port == 0 {
						continue
					}
					if prev := ports[port]; prev != "" {
						return nil, fmt.Errorf("%s: port %d already claimed at %s", role.location, port, prev)
					}
					ports[port] = role.location
				}
			}
			for _, id := range role.resources {
				if prev, ok := owners[id]; ok {
					return nil, fmt.Errorf("%s: %s on %s claims %s %s already owned by %s at %s", role.location, role.name, role.machine, id.kind, id.name, prev.name, prev.location)
				}
				owners[id] = role
			}
			result = append(result, role)
		}
		if len(ports) > 0 {
			if roles["disk_health"] != nil && ports[netip.MustParseAddrPort(diskListener).Port()] != "" {
				return nil, fmt.Errorf("%s: service conflicts with disk_health", location(host))
			}
			if roles["caddy"] != nil && ports[netip.MustParseAddrPort(caddyAdmin).Port()] != "" {
				return nil, fmt.Errorf("%s: service conflicts with Caddy admin API", location(host))
			}
			for _, route := range routes {
				addr := route.listen.Addr()
				if prev := ports[route.listen.Port()]; prev != "" && (addr.IsUnspecified() || addr.IsLoopback()) {
					return nil, fmt.Errorf("%s: listener conflicts with service at %s", location(roles["caddy"]), prev)
				}
			}
		}
	}
	return result, nil
}

var packageVersion = regexp.MustCompile(`^[0-9][A-Za-z0-9.+~:-]*$`)
var arrayName = regexp.MustCompile(`^md[0-9]+$`)
var driveName = regexp.MustCompile(`^/dev/(sd[a-z]+|vd[a-z]+|nvme[0-9]+n[0-9]+)$`)

func deviceList(n *yaml.Node, pattern *regexp.Regexp) ([]string, error) {
	if n.Kind != yaml.SequenceNode || n.ShortTag() != "!!seq" {
		return nil, fmt.Errorf("%s: expected a device list", location(n))
	}
	var devices []string
	seen := make(map[string]bool)
	for _, item := range n.Content {
		if item.Kind != yaml.ScalarNode || item.ShortTag() != "!!str" || !pattern.MatchString(item.Value) || seen[item.Value] {
			return nil, fmt.Errorf("%s: invalid or duplicate device", location(item))
		}
		seen[item.Value] = true
		devices = append(devices, item.Value)
	}
	return devices, nil
}

func endpoint(n *yaml.Node) (netip.AddrPort, error) {
	addr, ok := parseEndpoint(n.Value)
	if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!str" || !ok {
		return netip.AddrPort{}, fmt.Errorf("%s: expected a literal IP and port 1-65535", location(n))
	}
	return addr, nil
}

func parseEndpoint(s string) (netip.AddrPort, bool) {
	addr, err := netip.ParseAddrPort(s)
	if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port()), true
}

func (role *declaredRole) parse(n *yaml.Node) error {
	if svc, ok := services[role.name]; ok {
		var err error
		role.client, err = svc.parse(n)
		return err
	}
	switch role.name {
	case "disk_health":
		params, err := fields(n, "arrays", "drives")
		if err != nil {
			return err
		}
		role.arrays, err = deviceList(params["arrays"], arrayName)
		if err != nil {
			return err
		}
		role.drives, err = deviceList(params["drives"], driveName)
		if err != nil {
			return err
		}
		if len(role.arrays)+len(role.drives) == 0 {
			return fmt.Errorf("%s: expected at least one device", location(n))
		}
	case "caddy":
		params, err := fields(n, "routes", "version?")
		if err != nil {
			return err
		}
		if v := params["version"]; v != nil {
			if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!str" || !packageVersion.MatchString(v.Value) {
				return fmt.Errorf("%s: expected an exact package version in quotes", location(v))
			}
			role.version = v.Value
			role.resources = slices.Insert(slices.Clone(role.resources), 1, roleResource{"hold", "caddy"})
		}
		routes := params["routes"]
		if routes.Kind != yaml.SequenceNode || routes.ShortTag() != "!!seq" || len(routes.Content) == 0 {
			return fmt.Errorf("%s: expected a nonempty route list", location(routes))
		}
		listeners := make(map[netip.AddrPort]string)
		for _, route := range routes.Content {
			pair, err := fields(route, "listen", "upstream")
			if err != nil {
				return err
			}
			listen, err := endpoint(pair["listen"])
			if err != nil {
				return err
			}
			if admin := netip.MustParseAddrPort(caddyAdmin); listen == admin || listen.Port() == admin.Port() && listen.Addr().IsUnspecified() {
				return fmt.Errorf("%s: %s is the Caddy admin API", location(pair["listen"]), caddyAdmin)
			}
			if prev, ok := listeners[listen]; ok {
				return fmt.Errorf("%s: duplicate listener %s (first at %s)", location(pair["listen"]), listen, prev)
			}
			listeners[listen] = location(pair["listen"])
			upstream, err := endpoint(pair["upstream"])
			if err != nil {
				return err
			}
			role.routes = append(role.routes, proxyRoute{listen, upstream})
		}
	case "test_file":
		params, err := fields(n, "content")
		if err != nil {
			return err
		}
		content := params["content"]
		if content.Kind != yaml.ScalarNode || content.ShortTag() != "!!str" || len(content.Value) > 4096 {
			return fmt.Errorf("%s: expected text up to 4096 bytes", location(content))
		}
		role.content = content.Value
	default:
		return fmt.Errorf("%s: unknown role", role.location)
	}
	return nil
}
