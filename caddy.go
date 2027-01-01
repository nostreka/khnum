package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	caddyfilePath = "/etc/caddy/Caddyfile"
	caddyAdmin    = "127.0.0.1:2019"
	caddyProgram  = "/usr/bin/caddy"
	runningConfig = "running config"
)

// Each listener answers whatever name or address the client used to reach it.
// An IP address in the site address would match only that Host header.
func caddyfile(routes []proxyRoute) string {
	var config strings.Builder
	for _, route := range routes {
		fmt.Fprintf(&config, "http://:%d {\n\tbind %s\n\treverse_proxy %s\n}\n", route.listen.Port(), route.listen.Addr(), route.upstream)
	}
	return config.String()
}

// The installed Caddy translates and validates a Caddyfile without loading it.
func adaptCaddyfile(content string) (string, error) {
	out, msg, err := localOutput(content, caddyProgram, "adapt", "--validate", "--config", "-", "--adapter", "caddyfile")
	if err != nil {
		return "", fmt.Errorf("Caddy rejects the Caddyfile: %w: %s", err, msg[strings.LastIndex(msg, "\n")+1:])
	}
	return out, nil
}

// Nothing can validate the file before the first install. Its content comes
// from typed addresses, and no running proxy depends on it yet.
func checkCaddyfile(content string) error {
	if _, err := os.Lstat(caddyProgram); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	_, err := adaptCaddyfile(content)
	return err
}

func caddyConfig() ([]byte, error) {
	resp, err := localRequest("GET", "http://"+caddyAdmin+"/config/", 3*time.Second)
	if err != nil {
		return nil, errors.New("admin API unavailable")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if resp.StatusCode != 200 || err != nil || len(data) > 1<<20 {
		return nil, errors.New("invalid admin response")
	}
	return data, nil
}

// Empty unless data is a config with apps. Key order does not matter.
func configDigest(data []byte) string {
	var config map[string]any
	if json.Unmarshal(data, &config) != nil || config["apps"] == nil {
		return ""
	}
	sorted, _ := json.Marshal(config)
	return digest(string(sorted))
}

func liveConfig() string {
	data, err := caddyConfig()
	if err != nil {
		return ""
	}
	return configDigest(data)
}

func (p *machinePlan) caddy(r declaredRole, allowProbes bool) {
	config := caddyfile(r.routes)
	unit := p.observation("unit caddy.service").Live
	stopped := unit != "" && !strings.HasSuffix(unit, " active")
	risk := "disruptive"
	if stopped {
		risk = "routine" // nothing uses the file yet
	}
	p.file(r, caddyfilePath, config, "validate Caddyfile before any reload", risk)
	f := p.files[caddyfilePath]
	f.check = checkCaddyfile
	p.files[caddyfilePath] = f
	if p.ignores(r, runningConfig) {
		return // it may not serve the declared routes
	}
	if !stopped {
		p.running(r, config)
	} else if err := checkCaddyfile(config); err != nil {
		p.unknown(caddyfilePath, err.Error())
		p.observe(r, runningConfig, "", "")
	}
	p.routes(r.listeners(), allowProbes)
}

func (r declaredRole) listeners() []netip.AddrPort {
	var result []netip.AddrPort
	for _, route := range r.routes {
		result = append(result, route.listen)
	}
	return result
}

func (p *machinePlan) running(r declaredRole, config string) {
	const url = "http://" + caddyAdmin + "/config/"
	var live, desired string
	defer func() { p.observe(r, runningConfig, live, desired) }()
	expected, err := adaptCaddyfile(config)
	if err != nil {
		p.unknown(url, err.Error())
		return
	}
	data, err := caddyConfig()
	if err != nil {
		p.unknown(url, err.Error())
		return
	}
	live, desired = p.compareRunning(r, url, data, []byte(expected))
	p.listening = configListeners(data)
	p.fromFile = live != "" && p.appliedFile(r, caddyfilePath) && providedConfig() == live
}

// A restart or a reload by hand can finish what a failed reload left open. The
// running config then comes from the file that Khnum wrote and is no local edit.
func (p *machinePlan) appliedFile(r declaredRole, path string) bool {
	i := p.basis.index(path)
	return i >= 0 && p.basis[i].Role == r.name && p.basis[i].Applied != "" && p.basis[i].Applied == p.observation(path).Live
}

func providedConfig() string {
	content, err := os.ReadFile(caddyfilePath)
	if err != nil {
		return ""
	}
	adapted, err := adaptCaddyfile(string(content))
	if err != nil {
		return ""
	}
	return configDigest([]byte(adapted))
}

func (p *machinePlan) compareRunning(r declaredRole, url string, data, expected []byte) (string, string) {
	live, desired := configDigest(data), configDigest(expected)
	if live == "" || desired == "" {
		p.unknown(url, "invalid config")
		return "", ""
	}
	if live == desired {
		p.record(url, "matches adapted declaration")
	} else {
		p.record(url, "differs from adapted declaration")
		p.compare(r, runningConfig, "different", "declared routes", "reload Caddy, potentially changing listeners and upstreams", "disruptive")
	}
	return live, desired
}

// Listeners that a loopback connection can reach.
func configListeners(data []byte) []netip.AddrPort {
	var config struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Listen []string `json:"listen"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if json.Unmarshal(data, &config) != nil {
		return nil
	}
	var result []netip.AddrPort
	for _, server := range config.Apps.HTTP.Servers {
		for _, listen := range server.Listen {
			host, port, err := net.SplitHostPort(strings.TrimPrefix(listen, "tcp/"))
			if err != nil {
				continue
			}
			if host == "" {
				host = "0.0.0.0"
			}
			if addr, ok := parseEndpoint(net.JoinHostPort(host, port)); ok && !slices.Contains(result, addr) {
				result = append(result, addr)
			}
		}
	}
	slices.SortFunc(result, netip.AddrPort.Compare)
	return result
}

// Where to connect from this machine to reach a listener.
func loopbackTarget(l netip.AddrPort) netip.AddrPort {
	switch l.Addr() {
	case netip.IPv4Unspecified():
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), l.Port())
	case netip.IPv6Unspecified():
		return netip.AddrPortFrom(netip.IPv6Loopback(), l.Port())
	}
	return l
}

// Previous listeners whose address no new listener answers. A new [::] listener
// also takes IPv4 connections.
func closedListeners(before, after []netip.AddrPort) []netip.AddrPort {
	return slices.DeleteFunc(slices.Clone(before), func(old netip.AddrPort) bool {
		target := loopbackTarget(old)
		return slices.ContainsFunc(after, func(l netip.AddrPort) bool {
			return l == target || l.Port() == old.Port() && l.Addr().IsUnspecified() && (l.Addr().Is6() || target.Addr().Is4())
		})
	})
}

func (p *machinePlan) routes(listeners []netip.AddrPort, allowed bool) {
	for _, l := range listeners {
		if !l.Addr().IsLoopback() {
			p.unknown(l.String(), "only loopback probes supported")
			continue
		}
		p.probe("http://"+l.String()+"/", allowed)
	}
}

// Caddy closes old listeners right after it accepts a config. Only a refused
// connection proves that.
func (p *machinePlan) closed(listeners []netip.AddrPort, wait time.Duration) {
	deadline := time.Now().Add(wait)
	for _, l := range listeners {
		for {
			conn, err := net.DialTimeout("tcp", loopbackTarget(l).String(), time.Second)
			if err != nil && !errors.Is(err, syscall.ECONNREFUSED) {
				p.unknown("connect "+l.String(), "cannot tell whether it is closed")
				break
			}
			if err != nil {
				p.record("connect "+l.String(), "closed")
				break
			}
			conn.Close()
			if time.Now().After(deadline) {
				p.Problems = append(p.Problems, l.String()+": still accepts connections")
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}
