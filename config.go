package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

// PanelConfig declares trusted local checks and named scopes for `khnum serve`.
type PanelConfig struct {
	Scopes []ScopeSpec `json:"scopes"`
	Checks []CheckSpec `json:"checks"`

	checkIndex map[string]CheckSpec
	scopeIndex map[string]ScopeSpec
}

// ScopeSpec groups required checks and known unmonitored items under one name.
// A scope may intentionally have zero checks; an empty scope is never healthy.
type ScopeSpec struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Checks      []string          `json:"checks"`
	Unmonitored []UnmonitoredItem `json:"unmonitored,omitempty"`
}

// UnmonitoredItem records a known host or service outside active monitoring.
type UnmonitoredItem struct {
	Host         string `json:"host"`
	Installation string `json:"installation,omitempty"`
	Service      string `json:"service"`
	Reason       string `json:"reason"`
}

// CheckSpec declares one trusted local HTTP check with a polling interval.
type CheckSpec struct {
	ID       string `json:"id,omitempty"`
	Target
	URL      string `json:"url"`
	Expect   string `json:"expect"`
	Timeout  string `json:"timeout"`
	Interval string `json:"interval"`
	ValidFor string `json:"valid_for"`

	timeoutDur  time.Duration
	intervalDur time.Duration
	validForDur time.Duration
	revision    string
}

func validateCheckFields(t Target, rawURL, expect, timeoutStr, validForStr string) (time.Duration, time.Duration, error) {
	for _, v := range []string{t.Host, t.Installation, t.Service, t.Check, expect} {
		if strings.TrimSpace(v) == "" {
			return 0, 0, fmt.Errorf("host, installation, service, check and expect are required")
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return 0, 0, fmt.Errorf("expected an HTTP(S) URL without credentials, query or fragment")
	}
	timeout, _ := time.ParseDuration(timeoutStr)
	validFor, _ := time.ParseDuration(validForStr)
	if timeout <= 0 || validFor <= 0 {
		return 0, 0, fmt.Errorf("timeout and valid_for must be positive durations")
	}
	if len(expect) > maxBody || strings.TrimSpace(expect) != expect {
		return 0, 0, fmt.Errorf("expect must be trimmed and at most %d bytes", maxBody)
	}
	return timeout, validFor, nil
}

// ParsePanelConfig validates a trusted local panel configuration file.
func ParsePanelConfig(data []byte) (*PanelConfig, error) {
	var cfg PanelConfig
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&cfg) != nil || d.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("expected one JSON panel config with known fields")
	}
	if len(cfg.Scopes) == 0 {
		return nil, fmt.Errorf("at least one scope is required")
	}

	cfg.checkIndex = make(map[string]CheckSpec, len(cfg.Checks))
	for i := range cfg.Checks {
		c := &cfg.Checks[i]
		timeout, validFor, err := validateCheckFields(c.Target, c.URL, c.Expect, c.Timeout, c.ValidFor)
		if err != nil {
			return nil, fmt.Errorf("check[%d]: %w", i, err)
		}
		interval, _ := time.ParseDuration(c.Interval)
		if interval <= 0 {
			return nil, fmt.Errorf("check[%d]: interval must be a positive duration", i)
		}
		if strings.TrimSpace(c.ID) == "" {
			c.ID = fmt.Sprintf("%s/%s/%s/%s", c.Host, c.Installation, c.Service, c.Check)
		} else if strings.TrimSpace(c.ID) != c.ID {
			return nil, fmt.Errorf("check[%d]: id must not have surrounding whitespace", i)
		}
		if _, dup := cfg.checkIndex[c.ID]; dup {
			return nil, fmt.Errorf("duplicate check id %q", c.ID)
		}
		c.timeoutDur = timeout
		c.intervalDur = interval
		c.validForDur = validFor
		canon, _ := json.Marshal(struct {
			Target Target `json:"target"`
			URL    string `json:"url"`
			Expect string `json:"expect"`
		}{Target: c.Target, URL: c.URL, Expect: c.Expect})
		c.revision = fmt.Sprintf("%x", sha256.Sum256(canon))
		cfg.checkIndex[c.ID] = *c
	}

	cfg.scopeIndex = make(map[string]ScopeSpec, len(cfg.Scopes))
	for i := range cfg.Scopes {
		s := &cfg.Scopes[i]
		if strings.TrimSpace(s.ID) == "" || strings.TrimSpace(s.ID) != s.ID {
			return nil, fmt.Errorf("scope[%d]: id is required without surrounding whitespace", i)
		}
		if strings.TrimSpace(s.Name) == "" {
			return nil, fmt.Errorf("scope %q: name is required", s.ID)
		}
		if _, dup := cfg.scopeIndex[s.ID]; dup {
			return nil, fmt.Errorf("duplicate scope id %q", s.ID)
		}
		seen := make(map[string]struct{}, len(s.Checks))
		for _, cid := range s.Checks {
			if _, ok := cfg.checkIndex[cid]; !ok {
				return nil, fmt.Errorf("scope %q references unknown check %q", s.ID, cid)
			}
			if _, dup := seen[cid]; dup {
				return nil, fmt.Errorf("scope %q lists check %q more than once", s.ID, cid)
			}
			seen[cid] = struct{}{}
		}
		for j, u := range s.Unmonitored {
			if strings.TrimSpace(u.Host) == "" || strings.TrimSpace(u.Service) == "" || strings.TrimSpace(u.Reason) == "" {
				return nil, fmt.Errorf("scope %q unmonitored[%d]: host, service and reason are required", s.ID, j)
			}
		}
		cfg.scopeIndex[s.ID] = *s
	}

	return &cfg, nil
}

func (c *PanelConfig) Scope(id string) (ScopeSpec, bool) {
	if id == "" && len(c.Scopes) > 0 {
		return c.Scopes[0], true
	}
	s, ok := c.scopeIndex[id]
	return s, ok
}

func (c *PanelConfig) Check(id string) (CheckSpec, bool) {
	ch, ok := c.checkIndex[id]
	return ch, ok
}
