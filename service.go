package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Reviewed with the binary. Only a decimal client port comes from the machine.
type serviceRole struct {
	Package, Unit, File, Template string
	Peer                          uint16
	Health, Field, Expected       string
}

//go:embed services.yaml
var serviceDefinitions string
var services map[string]serviceRole

func init() {
	d := yaml.NewDecoder(strings.NewReader(serviceDefinitions))
	d.KnownFields(true)
	if err := d.Decode(&services); err != nil {
		panic(err)
	}
	for name, s := range services {
		if builtInResources[name] != nil || s.Package == "" || s.Unit == "" || s.File == "" ||
			!strings.Contains(s.Template, "{port}") || s.Health == "" || s.Field == "" || s.Expected == "" {
			panic("invalid service role: " + name)
		}
		// Write first: maintainer scripts start the service at install time.
		builtInResources[name] = []roleResource{{"file", s.File}, {"package", s.Package}, {"unit", s.Unit}, {"listener", name}}
		reviewedPackages[s.Package] = "start " + s.Unit
	}
}

func (s serviceRole) parse(n *yaml.Node) (netip.AddrPort, error) {
	params, err := fields(n, "port")
	if err != nil {
		return netip.AddrPort{}, err
	}
	v := params["port"]
	port, err := strconv.ParseUint(v.Value, 10, 16)
	if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!int" || err != nil || strconv.FormatUint(port, 10) != v.Value || port == 0 || uint16(port) == s.Peer {
		return netip.AddrPort{}, fmt.Errorf("%s: expected a decimal client port 1-65535 distinct from the peer port", location(v))
	}
	return netip.MustParseAddrPort("127.0.0.1:" + v.Value), nil
}

func (s serviceRole) config(addr netip.AddrPort) string {
	return strings.ReplaceAll(s.Template, "{port}", strconv.Itoa(int(addr.Port())))
}

// Replacing a whole environment file must not discard custom settings such
// as a data directory, credentials or cluster membership.
func (s serviceRole) compatible(data string) bool {
	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		prefix, _, _ := strings.Cut(s.Template, "{port}")
		port := regexp.MustCompile("^" + regexp.QuoteMeta(prefix) + "([0-9]+)").FindStringSubmatch(data)
		if port == nil {
			return false
		}
		addr, ok := parseEndpoint("127.0.0.1:" + port[1])
		return ok && data == s.config(addr)
	}
	return true
}

// A response from some other service on the requested port is not evidence
// that this process picked up the file. Require exactly one client listener.
func (s serviceRole) listener() string {
	pid, _, err := localOutput("", "/usr/bin/systemctl", "show", "--value", "-p", "MainPID", s.Unit)
	if err != nil || pid == "" {
		return ""
	}
	if pid == "0" {
		return "absent"
	}
	out, _, err := localOutput("", "/usr/bin/ss", "-H", "-ltnp")
	if err != nil {
		return ""
	}
	return s.clientAddress(pid, out)
}

func (s serviceRole) clientAddress(pid, out string) string {
	found := ""
	for line := range strings.SplitSeq(out, "\n") {
		if !strings.Contains(line, ",pid="+pid+",") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 6 {
			return ""
		}
		addr, ok := parseEndpoint(f[3])
		if !ok || !addr.Addr().IsLoopback() {
			return ""
		}
		if addr.Port() == s.Peer {
			continue
		}
		if found != "" || addr.Addr().String() != "127.0.0.1" {
			return ""
		}
		found = addr.String()
	}
	return found
}

// Do not take a healthy service down to discover a port conflict.
func portFree(port uint16) bool {
	out, _, err := localOutput("", "/usr/bin/ss", "-H", "-ltn", "sport", "=", strconv.Itoa(int(port)))
	return err == nil && out == ""
}

func (p *machinePlan) service(r declaredRole, s serviceRole) {
	unit := p.observation("unit " + s.Unit)
	active := strings.HasSuffix(unit.Live, " active")
	live := "absent"
	risk := "routine"
	// Nothing is known about an ignored unit, so ask for its process.
	if active || unit.Decision == "ignored" {
		live = s.listener()
		if live != "absent" {
			risk = "disruptive"
		} else if active {
			live, risk = "", "disruptive"
		}
	}
	p.file(r, s.File, s.config(r.client), "configure "+s.Unit, risk)
	target := "listener " + r.name
	if p.ignores(r, target) {
		return
	}
	p.observe(r, target, live, r.client.String())
	if live == "" {
		p.unknown(target, "cannot determine the service's loopback listener")
		return
	}
	if live == "absent" && s.Peer != 0 && !portFree(s.Peer) {
		p.compare(r, target, live, r.client.String(), "peer port unavailable", "unknown")
		return
	}
	if live != r.client.String() && !portFree(r.client.Port()) {
		p.compare(r, target, live, r.client.String(), "port unavailable", "unknown")
		return
	}
	if live != "absent" {
		p.compare(r, target, live, r.client.String(), "restart "+s.Unit, "disruptive")
		if !p.skipHTTP {
			p.serviceHealth(s, netip.MustParseAddrPort(live))
		}
	}
}

func (p *machinePlan) serviceHealth(s serviceRole, addr netip.AddrPort) {
	url := "http://" + addr.String() + s.Health
	src := "GET " + url
	resp, err := localRequest("GET", url, 3*time.Second)
	if err != nil {
		p.unknown(src, "request failed")
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	var result map[string]string
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &result) != nil {
		p.unknown(src, "invalid health response")
		return
	}
	if resp.StatusCode != 200 || result[s.Field] != s.Expected {
		p.Problems = append(p.Problems, src+": unhealthy")
		return
	}
	p.record(src, s.Field+"="+s.Expected)
}

func (s *targetState) activate(p *machinePlan, a *attempt, svc serviceRole) error {
	planned := a.Before
	a.Before = svc.listener()
	if err := s.record(a, "started", 0); err != nil {
		return err
	}
	if err := p.loadsExpected(a, svc.File); err != nil {
		return err
	}
	if a.Before == a.Desired {
		return s.record(a, "writing", 0)
	}
	if a.Before == "" || a.Before == "absent" || a.Before != planned {
		return errors.New("listener changed after it was checked")
	}
	if !portFree(a.Listen[0].Port()) {
		return errors.New("port unavailable")
	}
	if err := s.record(a, "writing", 0); err != nil {
		return err
	}
	return s.command(a, "/usr/bin/systemctl", "restart", svc.Unit)
}
