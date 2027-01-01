package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

//go:embed disk-health.py
var diskProbe string

func (p *machinePlan) record(src, value string) {
	p.Evidence = append(p.Evidence, observation{src, value})
}

func (p *machinePlan) unknown(src, why string) { p.Missing = append(p.Missing, src+": "+why) }

func localOutput(input, path string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(input)
	var msg bytes.Buffer
	cmd.Stderr = &msg
	b, err := cmd.Output()
	return strings.TrimSpace(string(b)), strings.TrimSpace(msg.String()), err
}

func (p *machinePlan) installed(r declaredRole, name string) {
	if p.ignores(r, "package "+name) {
		return
	}
	var live string
	desired := "installed"
	if r.version != "" {
		desired += " " + r.version
	}
	defer func() { p.observe(r, "package "+name, live, desired) }()
	src := "dpkg-query " + name
	value, msg, err := localOutput("", "/usr/bin/dpkg-query", "-W", "-f=${db:Status-Status} ${Version}", name)
	if err != nil {
		if msg != "dpkg-query: no packages found matching "+name {
			p.unknown(src, "package query failed")
			return
		}
		value = "absent"
	}
	p.record(src, value)
	state, _, _ := strings.Cut(value, " ")
	if state == "" {
		p.unknown(src, "empty status")
		return
	}
	live = state
	if state == "installed" && r.version != "" {
		live = value
	}
	if live == desired {
		return
	}
	effect, risk := p.installEffect(name, r.version, state == "installed")
	p.compare(r, name, live, desired, effect, risk)
}

// Without a hold, the next system upgrade would leave the declared version.
func (p *machinePlan) held(r declaredRole, name string) {
	if p.ignores(r, "hold "+name) {
		return
	}
	var live string
	defer func() { p.observe(r, "hold "+name, live, "held") }()
	src := "dpkg-query " + name + " selection"
	value, msg, err := localOutput("", "/usr/bin/dpkg-query", "-W", "-f=${db:Status-Want}", name)
	if err != nil && msg != "dpkg-query: no packages found matching "+name {
		p.unknown(src, "package query failed")
		return
	}
	live = "absent"
	if value == "hold" {
		live = "held"
	}
	p.record(src, live)
	p.compare(r, name+" hold", live, "held", "keep this version during system upgrades", "routine")
}

// What the scripts of a reviewed package do. The effect of any other package is unknown.
var reviewedPackages = map[string]string{"smartmontools": "start its smartd service", "caddy": "start its caddy service"}

var aptStep = regexp.MustCompile(`(?m)^(Inst|Remv|Conf) (\S+)(?: \[[^\]]*\])?(?: \((\S+))?`)

// Simulate without writing the package cache. The accepted scope then names the
// exact version, and nothing but the reviewed package may change.
func (p *machinePlan) installEffect(name, version string, replace bool) (effect, risk string) {
	script, ok := reviewedPackages[name]
	if !ok {
		return "install package. Dependencies and scripts may affect services", "unknown"
	}
	spec := name
	if version != "" {
		spec += "=" + version
	}
	// With -y APT also refuses a downgrade.
	out, _, err := localOutput("", "/usr/bin/apt-get", "-s", "-y", "-o", "Dir::Cache::pkgcache=", "-o", "Dir::Cache::srcpkgcache=",
		"install", "--no-install-recommends", "--allow-change-held-packages", spec)
	if err != nil {
		return "install package. APT cannot resolve " + spec + " or it is a downgrade, its package lists may need an update", "unknown"
	}
	version, others := simulatedInstall(out, name)
	if version == "" || len(others) > 0 {
		return fmt.Sprintf("install package. APT would also change %q", others), "unknown"
	}
	if p.packages == nil {
		p.packages = map[string]string{}
	}
	p.packages[name] = version
	if replace {
		return "replace the installed version with " + version + " alone and restart its service", "disruptive"
	}
	return "install version " + version + " alone and " + script, "routine"
}

func simulatedInstall(out, name string) (version string, others []string) {
	for _, m := range aptStep.FindAllStringSubmatch(out, -1) {
		switch {
		case m[2] == name && m[1] == "Inst":
			version = m[3]
		case m[2] != name && !slices.Contains(others, m[2]):
			others = append(others, m[2])
		}
	}
	return version, others
}

const unitDir = "/etc/systemd/system/"

// Nothing else uses a unit whose definition belongs to the role.
func (r declaredRole) providesUnit(name string) bool {
	return slices.Contains(r.resources, roleResource{"file", unitDir + name})
}

// A package can bring the unit that has its name.
func (r declaredRole) packagedUnit(unit string) (pkg string, ok bool) {
	if s, ok := services[r.name]; ok && s.Unit == unit {
		return "package " + s.Package, true
	}
	pkg = "package " + strings.TrimSuffix(unit, ".service")
	return pkg, slices.ContainsFunc(r.resources, func(x roleResource) bool { return x.kind == "package" && x.name+".service" == unit })
}

func (p *machinePlan) unit(r declaredRole, name string) {
	if p.ignores(r, "unit "+name) {
		return
	}
	var live string
	desired := "loaded current"
	template := strings.Contains(name, "@.")
	if !template {
		desired += " enabled active"
	}
	reloadRisk, startRisk, provideRisk := "disruptive", "disruptive", "unknown"
	if r.providesUnit(name) {
		reloadRisk, startRisk, provideRisk = "routine", "routine", "routine"
	} else if pkg, ok := r.packagedUnit(name); ok && p.observation(pkg).Live == "absent" {
		provideRisk = "routine"
	}
	defer func() { p.observe(r, "unit "+name, live, desired) }()
	// Resolve an instance of a template without starting it.
	target := strings.Replace(name, "@.", "@plan.", 1)
	src := "systemctl show " + target
	value, _, err := localOutput("", "/usr/bin/systemctl", "show", "-p", "LoadState,ActiveState,UnitFileState,NeedDaemonReload", target)
	if err != nil {
		p.unknown(src, "systemd query failed")
		return
	}
	p.record(src, value)
	props := map[string]string{}
	for _, line := range strings.Split(value, "\n") {
		k, v, _ := strings.Cut(line, "=")
		props[k] = v
	}
	switch props["LoadState"] {
	case "not-found":
		live = "absent"
		p.compare(r, name, "absent", "loaded", "provide unit and reload systemd", provideRisk)
		return
	case "loaded":
	default:
		p.unknown(src, "unit not readable or masked")
		return
	}
	switch props["NeedDaemonReload"] {
	default:
		p.unknown(src, "reload state unavailable")
	case "yes":
		p.compare(r, name+" definition", "stale", "current", "reload systemd unit definitions", reloadRisk)
		live = "loaded stale"
	case "no":
		live = "loaded current"
	}
	if template {
		return
	}
	if props["UnitFileState"] == "" || props["ActiveState"] == "" {
		live = ""
		p.unknown(src, "incomplete unit state")
		return
	}
	if live != "" {
		live += " " + props["UnitFileState"] + " " + props["ActiveState"]
	}
	p.compare(r, name+" boot", props["UnitFileState"], "enabled", "enable at boot", "routine")
	p.compare(r, name+" state", props["ActiveState"], "active", "start listener", startRisk)
}

func digest(data string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(data))) }

func (p *machinePlan) file(r declaredRole, path, want, effect, risk string) {
	p.fileMode(r, path, want, 0o644, effect, risk)
}

func (p *machinePlan) fileMode(r declaredRole, path, want string, mode os.FileMode, effect, risk string) {
	if p.files == nil {
		p.files = map[string]plannedFile{}
	}
	p.files[path] = plannedFile{content: want, mode: mode}
	if p.ignores(r, path) {
		return
	}
	attrsWanted := fmt.Sprintf("0:0 %04o", mode)
	// Apply creates its own state directory before it compares the machine.
	if dir := filepath.Dir(path); dir != stateDir {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			p.compare(r, path+" directory", "absent", "0:0 0755", "create "+dir, "routine")
		}
	}
	var live string
	defer func() { p.observe(r, path, live, attrsWanted+" "+digest(want)) }()
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		live = "absent"
		p.record(path, "absent")
		if r.providesUnit(filepath.Base(path)) {
			risk = "routine" // nothing uses it yet
		}
		p.compare(r, path, "absent", attrsWanted+" "+digest(want), "create file and "+effect, risk)
		return
	}
	if err != nil {
		p.unknown(path, err.Error())
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		p.unknown(path, "expected regular file")
		return
	}
	attrs := fileAttributes(info)
	p.record(path+" uid:gid mode", attrs)
	p.compare(r, path+" permissions", attrs, attrsWanted, "restore owner and permissions of the declared content", "routine")
	data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(data) > 1<<20 {
		p.unknown(path, "read failed or exceeds 1 MiB")
		return
	}
	if svc, ok := services[r.name]; ok && path == svc.File && !svc.compatible(string(data)) {
		p.unknown(path, "custom service configuration would be lost")
		return
	}
	actual := digest(string(data))
	live = attrs + " " + actual
	p.record(path, actual)
	p.compare(r, path, actual, digest(want), "replace file and "+effect, risk)
}

// Do not follow redirects or use ambient proxy settings.
func localRequest(method, url string, timeout time.Duration) (*http.Response, error) {
	client := http.Client{Timeout: timeout, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func (p *machinePlan) probe(url string, allowed bool) {
	if p.skipHTTP {
		return
	}
	if !allowed {
		p.unknown("HEAD "+url, "disk probe is missing or unsafe to activate")
		return
	}
	resp, err := localRequest("HEAD", url, 3*time.Second)
	if err != nil {
		p.unknown(url, "no HTTP response")
		return
	}
	defer resp.Body.Close()
	status := fmt.Sprint(resp.StatusCode)
	p.record("HEAD "+url, status)
	if via := resp.Header.Get("Via"); via != "" {
		p.record("HEAD "+url+" via", via)
	}
	if resp.StatusCode/100 != 2 {
		p.Problems = append(p.Problems, url+": HTTP "+status)
	}
}

// Socket activation runs the probe as root, so nobody else may be able to change it.
func safeProbe(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && fileAttributes(info) == "0:0 0755" && safeDir(filepath.Dir(path))
}

func safeDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode().Perm()&0o022 == 0 && info.Sys().(*syscall.Stat_t).Uid == 0
}

// Hardware problems are separate from configuration changes. Installing the
// probe again cannot repair a drive.
func (p *machinePlan) askDisks(url string, allowed bool) {
	if p.skipHTTP {
		return
	}
	src := "GET " + url
	if !allowed {
		p.unknown(src, "disk probe is missing or unsafe to activate")
		return
	}
	resp, err := localRequest("GET", url, 30*time.Second)
	if err != nil {
		p.unknown(src, "no HTTP response")
		return
	}
	defer resp.Body.Close()
	var status map[string]string
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&status) != nil || status["raid"]+status["smart"] == "" {
		p.unknown(src, "invalid disk probe answer")
		return
	}
	for _, key := range []string{"raid", "smart"} {
		if value := status[key]; value != "" {
			p.record(key, value)
			if value != "ok" {
				p.Problems = append(p.Problems, key+": "+value)
			}
		}
	}
}

func fileAttributes(info os.FileInfo) string {
	stat := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d %04o", stat.Uid, stat.Gid, stat.Mode&07777)
}

func (p *machinePlan) inspect(r declaredRole, allowProbes bool) {
	for _, res := range r.resources {
		switch res.kind {
		case "package":
			p.installed(r, res.name)
		case "hold":
			p.held(r, res.name)
		case "unit":
			p.unit(r, res.name)
		}
	}
	if s, ok := services[r.name]; ok {
		p.service(r, s)
		return
	}
	switch r.name {
	case "caddy":
		p.caddy(r, allowProbes)
	case "test_file":
		p.file(r, testFilePath, r.content+"\n", "affect no service", "routine")
	case "disk_health":
		devices, _ := json.Marshal(map[string][]string{"arrays": append([]string{}, r.arrays...), "drives": append([]string{}, r.drives...)})
		if dir := filepath.Dir(diskProbePath); p.drift[diskProbePath] != "ignore" && !safeDir(dir) {
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				p.unknown(dir, "expected a directory writable only by root")
				p.observe(r, "directory "+dir, "", "")
			}
		}
		p.fileMode(r, diskProbePath, diskProbe, 0o755, "use the probe for the next request", "routine")
		p.file(r, "/etc/khnum/disk-health.json", string(devices)+"\n", "use the device list for the next request", "routine")
		p.file(r, unitDir+"khnum-disk-health.socket", diskSocketUnit, "reload systemd and restart socket", "disruptive")
		p.file(r, unitDir+"khnum-disk-health@.service", diskServiceUnit, "reload systemd for future connections", "routine")
		p.askDisks("http://"+diskListener+"/", allowProbes)
	}
}

const diskSocketUnit = `[Unit]
Description=Disk health for Khnum

[Socket]
ListenStream=` + diskListener + `
Accept=yes

[Install]
WantedBy=sockets.target
`

// smartctl needs root and raw access to the drives.
const diskServiceUnit = `[Unit]
Description=Disk health answer
CollectMode=inactive-or-failed

[Service]
ExecStart=` + diskProbePath + ` /etc/khnum/disk-health.json
StandardInput=socket
StandardError=journal
RuntimeMaxSec=60
CapabilityBoundingSet=CAP_SYS_ADMIN CAP_SYS_RAWIO
NoNewPrivileges=yes
PrivateNetwork=yes
ProtectHome=yes
ProtectSystem=strict
`
