package main

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func addrs(list ...string) []netip.AddrPort {
	var result []netip.AddrPort
	for _, s := range list {
		result = append(result, netip.MustParseAddrPort(s))
	}
	return result
}

func TestClosedListeners(t *testing.T) {
	const config = `{"apps":{"http":{"servers":{
		"a":{"listen":["127.0.0.1:8080","tcp/127.0.0.1:8081"]},
		"b":{"listen":[":8082","[::1]:8083","unix//run/web.sock","127.0.0.1:8000-8010"]}}}}}`
	before := configListeners([]byte(config))
	if !slices.Equal(before, addrs("0.0.0.0:8082", "127.0.0.1:8080", "127.0.0.1:8081", "[::1]:8083")) {
		t.Fatal(before)
	}
	got := closedListeners(before, addrs("127.0.0.1:8081", "127.0.0.1:8082", "127.0.0.1:9999"))
	if !slices.Equal(got, addrs("127.0.0.1:8080", "[::1]:8083")) {
		t.Fatal(got)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	open := netip.MustParseAddrPort(l.Addr().String())
	l.Close()
	var p machinePlan
	p.closed([]netip.AddrPort{open}, 0)
	if len(p.Problems)+len(p.Missing) != 0 || len(p.Evidence) != 1 {
		t.Fatal(p)
	}
	got = closedListeners(addrs("[::]:80", "0.0.0.0:81", "[::]:82"), addrs("0.0.0.0:80", "[::]:81", "127.0.0.1:82"))
	if !slices.Equal(got, addrs("[::]:80", "[::]:82")) {
		t.Fatal(got)
	}
}

func TestClosedNeedsRefusal(t *testing.T) {
	// A TCP connection to the broadcast address fails without a refusal.
	var p machinePlan
	p.closed(addrs("255.255.255.255:80"), 0)
	if len(p.Evidence) != 0 || len(p.Missing) != 1 {
		t.Error(p)
	}
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	defer l.Close()
	port := netip.MustParseAddrPort(l.Addr().String()).Port()
	p = machinePlan{}
	p.closed([]netip.AddrPort{netip.AddrPortFrom(netip.IPv6Unspecified(), port)}, 0)
	if len(p.Evidence) != 0 || len(p.Problems) != 1 {
		t.Error("open IPv6 listener reported as closed", p)
	}
}

func TestCaddyfileAnswersAnyHost(t *testing.T) {
	got := caddyfile([]proxyRoute{
		{listen: netip.MustParseAddrPort("0.0.0.0:8080"), upstream: netip.MustParseAddrPort("127.0.0.1:9000")},
		{listen: netip.MustParseAddrPort("[::1]:8081"), upstream: netip.MustParseAddrPort("[::1]:9000")},
	})
	want := "http://:8080 {\n\tbind 0.0.0.0\n\treverse_proxy 127.0.0.1:9000\n}\n" +
		"http://:8081 {\n\tbind ::1\n\treverse_proxy [::1]:9000\n}\n"
	if got != want {
		t.Fatal(got)
	}
}

func TestFileChangedBeforeLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	must(t, os.WriteFile(path, []byte("planned"), 0o644))
	planned := liveFile(path)
	p := machinePlan{Observe: []observedTarget{{Target: path, Live: planned, Desired: planned}}}
	must(t, p.loadsExpected(&attempt{}, path))
	must(t, os.WriteFile(path, []byte("edit"), 0o644))
	if p.loadsExpected(&attempt{}, path) == nil {
		t.Error("loads an edit")
	}
	p.Observe[0].Desired = liveFile(path)
	must(t, p.loadsExpected(&attempt{Done: []string{path}}, path))
	must(t, os.Remove(path))
	if p.loadsExpected(&attempt{Done: []string{path}}, path) == nil {
		t.Error("loads a missing file")
	}
}

func TestCaddyParameters(t *testing.T) {
	read := func(old, new string) ([]declaredRole, error) {
		return readDeclaration(strings.NewReader(strings.Replace(declarationSample, old, new, 1)), builtInResources)
	}
	hold := roleResource{"hold", "caddy"}
	roles, err := read("routes:", "version: 2.11.4\n        routes:")
	must(t, err)
	if roles[1].version != "2.11.4" || roles[1].resources[1] != hold || slices.Contains(builtInResources["caddy"], hold) {
		t.Fatal(roles[1], builtInResources["caddy"])
	}
	for _, version := range []string{"2.11", "latest", "'2.11.4 --force'", "[2.11.4]"} {
		if _, err := read("routes:", "version: "+version+"\n        routes:"); err == nil || !strings.Contains(err.Error(), "9:18: expected an exact package version") {
			t.Error(version, err)
		}
	}
	if _, err := read("routes:", "version?: 2.11.4\n        routes:"); err == nil || !strings.Contains(err.Error(), `unknown field "version?"`) {
		t.Error(err)
	}
	for _, listen := range []string{caddyAdmin, "0.0.0.0:2019"} {
		if _, err := read("127.0.0.1:8080", listen); err == nil || !strings.Contains(err.Error(), "admin API") {
			t.Error(listen, err)
		}
	}
}

// caddyPlan describes a machine without reading this one.
func caddyPlan(version string, live map[string]string) *machinePlan {
	r := declaredRole{name: "caddy", resources: slices.Insert(slices.Clone(builtInResources["caddy"]), 1, roleResource{"hold", "caddy"}),
		routes: []proxyRoute{{listen: netip.MustParseAddrPort("127.0.0.1:8081")}}}
	p := &machinePlan{Machine: "lab", Installation: "one", roles: []declaredRole{r}, listening: addrs("127.0.0.1:8080")}
	for _, x := range r.resources {
		desired := map[string]string{"package": "installed " + version, "hold": "held", "unit": "loaded current enabled active"}[x.kind]
		if desired == "" {
			desired = "new"
		}
		value, known := live[x.kind]
		if !known {
			value = desired
		}
		if value == "" {
			continue // nothing runs yet
		}
		if value != "absent" {
			p.basis = append(p.basis, basisEntry{Machine: "lab", Role: r.name, Target: x.target(), Applied: value})
		}
		risk := "disruptive"
		if live["package"] == "absent" {
			risk = "routine"
		}
		p.observe(r, x.target(), value, desired)
		p.compare(r, strings.TrimPrefix(x.target(), x.kind+" "), value, desired, "change", risk)
	}
	return p
}

func TestCaddyStepOrder(t *testing.T) {
	policy := hostPolicy{Machine: "lab"}
	for _, tc := range []struct {
		name string
		live map[string]string
		now  bool
		left []string
	}{
		{"clean machine", map[string]string{"package": "absent", "hold": "absent", "file": "absent", "unit": "absent", "running": ""}, false,
			[]string{caddyfilePath, "package caddy", "hold caddy", "unit caddy.service", runningConfig}},
		{"new port", map[string]string{"file": "old"}, true, []string{caddyfilePath}},
		{"after a failed reload", map[string]string{"running": "old"}, true, []string{runningConfig}},
		{"new version", map[string]string{"package": "installed 1"}, true, []string{"package caddy", "hold caddy", runningConfig}},
	} {
		p := caddyPlan("2", tc.live)
		a := attempt{ID: "op", Actor: "operator", Now: tc.now}
		if err := p.authorize(policy, "caddy", p.scope(policy, "caddy").fingerprint(), &a); err != nil {
			t.Error(tc.name, err)
		}
		if !slices.Equal(a.Left, tc.left) || !slices.Equal(a.Closed, addrs("127.0.0.1:8080")) {
			t.Error(tc.name, a.Left, a.Closed)
		}
	}
}

func TestNowWaivesOnlyTheWindow(t *testing.T) {
	try := func(policy hostPolicy, now bool) error {
		p := caddyPlan("2", map[string]string{"file": "old"})
		return p.authorize(policy, "caddy", p.scope(policy, "caddy").fingerprint(), &attempt{ID: "op", Actor: "operator", Now: now})
	}
	must(t, try(hostPolicy{Machine: "lab", RequireWindow: true}, true))
	if err := try(hostPolicy{Machine: "lab"}, false); err == nil || !strings.Contains(err.Error(), "--now") {
		t.Error(err)
	}
	if err := try(hostPolicy{Machine: "lab", RequireApproval: true}, true); err == nil || strings.Contains(err.Error(), "--now") {
		t.Error("approval skipped", err)
	}
	socket := unitDir + "khnum-disk-health.socket"
	r := declaredRole{name: "disk_health", resources: builtInResources["disk_health"]}
	p := &machinePlan{Machine: "lab", Installation: "one", roles: []declaredRole{r}}
	p.compare(r, socket, "old", "new", "restart socket", "disruptive")
	policy := hostPolicy{Machine: "lab"}
	if err := p.authorize(policy, r.name, p.scope(policy, r.name).fingerprint(), &attempt{ID: "op", Actor: "operator", Now: true}); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Error("replaced a socket in use without a restart", err)
	}
}

func TestRejectedContentStaysOut(t *testing.T) {
	s, _ := lab(t)
	path := filepath.Join(s.dir, "new", "file")
	r := declaredRole{name: "test_file", resources: []roleResource{{"file", path}}}
	p := &machinePlan{Machine: "lab", Installation: "one", roles: []declaredRole{r}}
	p.file(r, path, "bad", "use", "routine")
	f := p.files[path]
	f.check = func(content string) error { return errors.New("rejected " + content) }
	p.files[path] = f
	a := attempt{ID: "op", Left: []string{path}}
	must(t, s.begin(&a))
	must(t, s.run(p, &a))
	if a.Effect != "not_written" || a.Reason != "rejected bad" {
		t.Fatal(a)
	}
	if _, err := os.Lstat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("wrote something", err)
	}
}

func TestDifferencesThatAreNoEdit(t *testing.T) {
	r := declaredRole{name: "caddy", resources: builtInResources["caddy"]}
	for _, tc := range []struct {
		target, applied, live, desired string
		fromFile                       bool
		want                           string
	}{
		{"package caddy", "installed", "installed 1", "installed 2", false, "update"},
		{"package caddy", "installed 1", "installed", "installed", false, "unchanged"},
		{"package caddy", "installed 1", "installed 1.1", "installed 2", false, "drift"},
		{"hold caddy", "held", "absent", "held", false, "drift"},
		{runningConfig, "old", "new", "new", true, "unchanged"},
		{runningConfig, "old", "new", "newer", true, "update"},
		{runningConfig, "old", "new", "new", false, "unchanged"},
		{runningConfig, "", "new", "new", true, "unchanged"},
		{runningConfig, "", "new", "new", false, "adoption_required"},
	} {
		p := machinePlan{Machine: "lab", fromFile: tc.fromFile}
		if tc.applied != "" {
			p.basis = planBasis{{Machine: "lab", Role: r.name, Target: tc.target, Applied: tc.applied}}
		}
		p.observe(r, tc.target, tc.live, tc.desired)
		if got := p.Observe[0].Decision; got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
	}
}
