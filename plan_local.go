package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"time"
)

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
	p.compare(r, name, state, "installed", "install package. Dependencies and scripts may affect services", "unknown")
}

func (p *machinePlan) unit(r declaredRole, name string) {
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
		p.compare(r, name, "absent", "loaded", "provide unit and reload systemd", "unknown")
		return
	case "loaded":
	default:
		p.unknown(src, "unit not readable or masked")
		return
	}
	if props["NeedDaemonReload"] != "yes" && props["NeedDaemonReload"] != "no" {
		p.unknown(src, "reload state unavailable")
	} else if props["NeedDaemonReload"] == "yes" {
		p.compare(r, name+" definition", "stale", "current", "reload systemd unit definitions", "disruptive")
	}
	if strings.Contains(name, "@.") {
		return
	}
	if props["UnitFileState"] == "" || props["ActiveState"] == "" {
		p.unknown(src, "incomplete unit state")
		return
	}
	p.compare(r, name+" boot", props["UnitFileState"], "enabled", "enable at boot", "routine")
	p.compare(r, name+" state", props["ActiveState"], "active", "start listener", "disruptive")
}

func digest(data string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(data))) }

func (p *machinePlan) file(r declaredRole, path, want, effect string) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		p.record(path, "absent")
		p.compare(r, path, "absent", "root:root 0644 "+digest(want), "create file and "+effect, "disruptive")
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
	stat := info.Sys().(*syscall.Stat_t)
	attrs := fmt.Sprintf("%d:%d %04o", stat.Uid, stat.Gid, stat.Mode&07777)
	p.record(path+" uid:gid mode", attrs)
	p.compare(r, path+" permissions", attrs, "0:0 0644", "change owner and permissions, potentially exposing existing content", "unknown")
	data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(data) > 1<<20 {
		p.unknown(path, "read failed or exceeds 1 MiB")
		return
	}
	actual := digest(string(data))
	p.record(path, actual)
	p.compare(r, path, actual, digest(want), "replace file and "+effect, "disruptive")
}

// Do not follow redirects or use ambient proxy settings.
func localRequest(method, url string) (*http.Response, error) {
	client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func (p *machinePlan) probe(url string) {
	resp, err := localRequest("HEAD", url)
	if err != nil {
		p.unknown(url, "no HTTP response")
		return
	}
	defer resp.Body.Close()
	status := fmt.Sprint(resp.StatusCode)
	p.record("HEAD "+url, status)
	if resp.StatusCode/100 != 2 {
		p.Problems = append(p.Problems, url+": HTTP "+status)
	}
}

func (p *machinePlan) running(r declaredRole, config string) {
	const url = "http://127.0.0.1:2019/config/"
	expected, _, err := localOutput(config, "/usr/bin/caddy", "adapt", "--config", "-", "--adapter", "caddyfile")
	if err != nil {
		p.unknown(url, "cannot adapt desired Caddyfile")
		return
	}
	resp, err := localRequest("GET", url)
	if err != nil {
		p.unknown(url, "admin API unavailable")
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if resp.StatusCode != 200 || err != nil || len(data) > 1<<20 {
		p.unknown(url, "invalid admin response")
		return
	}
	p.compareRunning(r, url, data, []byte(expected))
}

func (p *machinePlan) compareRunning(r declaredRole, url string, data, expected []byte) {
	var actual, want map[string]any
	if json.Unmarshal(data, &actual) != nil || json.Unmarshal(expected, &want) != nil || actual["apps"] == nil || want["apps"] == nil {
		p.unknown(url, "invalid config")
		return
	}
	if reflect.DeepEqual(actual, want) {
		p.record(url, "matches adapted declaration")
		return
	}
	p.record(url, "differs from adapted declaration")
	p.compare(r, "running config", "different", "declared routes", "reload Caddy, potentially changing listeners and upstreams", "disruptive")
}

func (p *machinePlan) inspect(r declaredRole) {
	for _, res := range r.resources {
		switch res.kind {
		case "package":
			p.installed(r, res.name)
		case "unit":
			p.unit(r, res.name)
		}
	}
	switch r.name {
	case "caddy":
		var config strings.Builder
		for _, route := range r.routes {
			fmt.Fprintf(&config, "http://%s {\n\tbind %s\n\treverse_proxy %s\n}\n", route.listen, route.listen.Addr(), route.upstream)
		}
		p.file(r, "/etc/caddy/Caddyfile", config.String(), "validate Caddyfile before any reload")
		p.running(r, config.String())
		for _, route := range r.routes {
			if !route.listen.Addr().IsLoopback() {
				p.unknown(route.listen.String(), "only loopback probes supported")
				continue
			}
			p.probe("http://" + route.listen.String() + "/")
		}
	case "disk_health":
		const probePath = "/usr/local/libexec/khnum-disk-health"
		info, err := os.Lstat(probePath)
		switch {
		case errors.Is(err, os.ErrNotExist):
			p.record(probePath, "absent")
			p.compare(r, probePath, "absent", "executable", "install probe for socket activation", "unknown")
		case err != nil || !info.Mode().IsRegular():
			p.unknown(probePath, "cannot verify executable")
		case info.Mode().Perm()&0111 == 0:
			p.record(probePath, "not executable")
			p.compare(r, probePath, "not executable", "executable", "allow systemd to run probe", "unknown")
		default:
			p.record(probePath, "executable")
		}
		devices, _ := json.Marshal(map[string][]string{"arrays": append([]string{}, r.arrays...), "drives": append([]string{}, r.drives...)})
		p.file(r, "/etc/khnum/disk-health.json", string(devices)+"\n", "use new device list on the next probe")
		p.file(r, "/etc/systemd/system/khnum-disk-health.socket", "[Socket]\nListenStream=127.0.0.1:9000\nAccept=yes\n\n[Install]\nWantedBy=sockets.target\n", "reload systemd and restart socket")
		p.file(r, "/etc/systemd/system/khnum-disk-health@.service", "[Service]\nExecStart=/usr/local/libexec/khnum-disk-health /etc/khnum/disk-health.json\nStandardInput=socket\n", "reload systemd for future connections")
		p.probe("http://127.0.0.1:9000/")
	}
}
