package main

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

// FeedSpec declares one trusted read-only JSON source to poll.
type FeedSpec struct {
	URL          string   `json:"url"`
	TokenFile    string   `json:"token_file,omitempty"`
	Timeout      string   `json:"timeout"`
	Interval     string   `json:"interval"`
	AllowedCIDRs []string `json:"allowed_cidrs,omitempty"`

	timeoutDur  time.Duration
	intervalDur time.Duration
	allowedNets []netip.Prefix
}

func (f *FeedSpec) validate() error {
	u, err := url.Parse(f.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("expected an HTTP(S) URL without credentials, query or fragment")
	}
	if f.TokenFile != "" && u.Scheme != "https" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("token_file needs an HTTPS or loopback URL")
	}
	f.timeoutDur, _ = time.ParseDuration(f.Timeout)
	f.intervalDur, _ = time.ParseDuration(f.Interval)
	if f.timeoutDur <= 0 || f.intervalDur <= 0 {
		return fmt.Errorf("timeout and interval must be positive durations")
	}
	f.allowedNets, err = parseCIDRList(f.AllowedCIDRs)
	return err
}

// unknownAfter is how long one good reading may stand.
func (f *FeedSpec) unknownAfter() time.Duration { return 3 * f.intervalDur }

func (f FeedSpec) fetch(ctx context.Context) ([]byte, string) {
	token := ""
	if f.TokenFile != "" {
		raw, err := os.ReadFile(f.TokenFile)
		if token = strings.TrimSpace(string(raw)); err != nil || token == "" {
			return nil, "no_token"
		}
	}
	return fetchFeed(ctx, f.URL, token, f.timeoutDur, f.allowedNets, defaultGatusMaxBody)
}

// firstName returns the first declared name for the given keys, or the last key.
// nameOf returns the declared name of a deployed unit, or nothing.
func (d *DeploymentsSpec) nameOf(unit, deployment string) string {
	if name := d.Names[unit]; name != "" {
		return name
	}
	return d.Names[deployment]
}

func firstName(names map[string]string, keys ...string) string {
	for _, key := range keys {
		if name := names[key]; name != "" {
			return name
		}
	}
	return keys[len(keys)-1]
}
