package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	defaultMaxConcurrentRechecks = 4
	maxAllowedConcurrentRechecks = 64
	defaultRecheckMaxTimeout     = 30 * time.Second
	maxAllowedRecheckTimeout     = 5 * time.Minute
	maxResponseFields            = 16
	defaultGatusMaxBody          = 4 << 20
	maxGatusBody                 = 16 << 20
)

// RecheckLimits bounds on-demand recheck concurrency, timeout, body size and resolved target IPs.
type RecheckLimits struct {
	MaxConcurrent int      `json:"max_concurrent,omitempty"`
	MaxTimeout    string   `json:"max_timeout,omitempty"`
	MaxBodyBytes  int      `json:"max_body_bytes,omitempty"`
	AllowedCIDRs  []string `json:"allowed_cidrs,omitempty"`

	maxTimeoutDur time.Duration
	allowedNets   []netip.Prefix
}

// PanelConfig declares trusted local checks, Gatus feeds and named scopes for `khnum serve`.
type PanelConfig struct {
	Language    string            `json:"language,omitempty"` // panel language: "en" (default) or "pl"
	Scopes      []ScopeSpec       `json:"scopes"`
	Checks      []CheckSpec       `json:"checks"`
	GatusFeeds  []GatusFeedSpec   `json:"gatus_feeds,omitempty"`
	Recheck     *RecheckLimits    `json:"recheck,omitempty"`
	Updates     *FeedSpec         `json:"updates,omitempty"`
	Backups     *BackupsSpec      `json:"backups,omitempty"`
	Deployments *DeploymentsSpec  `json:"deployments,omitempty"`
	Operations  *OperationsSpec   `json:"operations,omitempty"`
	Declaration *DeclarationSpec  `json:"declaration,omitempty"`
	Agents      []AgentSpec       `json:"agents,omitempty"`
	Events      *EventsSpec       `json:"events,omitempty"`
	Filesystems []FilesystemsSpec `json:"filesystems,omitempty"`
	Runners     []RunnerSpec      `json:"runners,omitempty"`
	// MetricsTokenFile holds a token for programs that only read machine metrics.
	MetricsTokenFile string `json:"metrics_token_file,omitempty"`
	// ChecksTokenFile holds a token for programs that only read check results. It
	// may name the same file.
	ChecksTokenFile string `json:"checks_token_file,omitempty"`

	Resources   []ResourceSpec    `json:"resources,omitempty"`
	Maintenance []MaintenanceSpec `json:"maintenance,omitempty"`

	runnerRevisions map[string]string // loaded list of each runner
	checkIndex      map[string]CheckSpec
	scopeIndex      map[string]ScopeSpec
	resources       map[string]*resource
	resourceIDs     []string
	deployedAs      map[string]string // deployed unit to resource
	targetHosts     map[string]string // target in the lists to machine
}

// GatusFeedSpec declares one read-only Gatus /api/v1/endpoints/statuses feed to poll.
type GatusFeedSpec struct {
	URL          string             `json:"url"`
	Timeout      string             `json:"timeout"`
	Interval     string             `json:"interval"`
	AllowedCIDRs []string           `json:"allowed_cidrs,omitempty"`
	MaxBodyBytes int                `json:"max_body_bytes,omitempty"`
	Bindings     []GatusBindingSpec `json:"bindings"`

	timeoutDur   time.Duration
	intervalDur  time.Duration
	allowedNets  []netip.Prefix
	maxBodyBytes int
	bindings     []GatusBinding
}

// GatusBindingSpec maps one Gatus endpoint key in a feed to a panel check.
type GatusBindingSpec struct {
	ID string `json:"id,omitempty"`
	Target
	Key      string `json:"key"`
	ValidFor string `json:"valid_for"`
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

// CheckSpec declares one trusted local HTTP or TCP check with a polling interval.
// Without a service it checks the machine itself.
type CheckSpec struct {
	ID string `json:"id,omitempty"`
	Target
	URL            string            `json:"url"` // http://, https://, tcp://host:port or signal:rule
	Expect         string            `json:"expect,omitempty"`
	Statuses       []string          `json:"statuses,omitempty"`    // accepted codes or ranges, e.g. "204", "200-399"
	ExpectJSON     map[string]string `json:"expect_json,omitempty"` // top-level scalars that must all match
	ResponseFields []string          `json:"response_fields,omitempty"`
	AllowedCIDRs   []string          `json:"allowed_cidrs,omitempty"`
	MaxBodyBytes   int               `json:"max_body_bytes,omitempty"`
	Timeout        string            `json:"timeout"`
	Interval       string            `json:"interval"`
	ValidFor       string            `json:"valid_for"`
	Gate           string            `json:"gate,omitempty"` // check that must pass before a runner makes this one

	timeoutDur  time.Duration
	intervalDur time.Duration
	validForDur time.Duration
	allowedNets []netip.Prefix
	revision    string
	resource    string
	runner      string
	external    bool   // measured elsewhere, so Khnum cannot run it
	mount       string // set when the check is a reported filesystem
}

func validateCheckFields(t Target, rawURL, expect, timeoutStr, validForStr string) (time.Duration, time.Duration, error) {
	if strings.TrimSpace(expect) == "" {
		return 0, 0, fmt.Errorf("expect is required")
	}
	if err := validateHTTPURL(rawURL); err != nil {
		return 0, 0, err
	}
	return validateCheckCommon(t, expect, timeoutStr, validForStr)
}

func validateHTTPURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("expected an HTTP(S) URL without credentials, query or fragment")
	}
	return nil
}

func validateCheckCommon(t Target, expect, timeoutStr, validForStr string) (time.Duration, time.Duration, error) {
	for _, v := range []string{t.Host, t.Installation, t.Check} {
		if strings.TrimSpace(v) == "" {
			return 0, 0, fmt.Errorf("host, installation and check are required")
		}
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
	return parsePanelConfig(data)
}

func parsePanelConfig(data []byte, lists ...*probeList) (*PanelConfig, error) {
	var cfg PanelConfig
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&cfg) != nil || d.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("expected one JSON panel config with known fields")
	}
	if err := cfg.addRunners(lists); err != nil {
		return nil, err
	}
	for _, list := range lists {
		scope := cfg.runnerScope(list.Runner)
		for _, c := range list.Checks {
			c.runner = list.Runner
			c.external = true
			cfg.Checks = append(cfg.Checks, c)
			scope.Checks = append(scope.Checks, c.ID)
		}
	}
	if cfg.Language == "" {
		cfg.Language = "en"
	}
	if cfg.Language != "en" && cfg.Language != "pl" {
		return nil, fmt.Errorf("language must be en or pl")
	}
	if len(cfg.Scopes) == 0 {
		return nil, fmt.Errorf("at least one scope is required")
	}
	if err := validateRecheckLimits(cfg.Recheck); err != nil {
		return nil, fmt.Errorf("recheck: %w", err)
	}
	if cfg.Updates != nil {
		if err := cfg.Updates.validate(); err != nil {
			return nil, fmt.Errorf("updates: %w", err)
		}
	}
	if cfg.Backups != nil {
		if err := cfg.Backups.validate(); err != nil {
			return nil, fmt.Errorf("backups: %w", err)
		}
	}
	if cfg.Deployments != nil {
		if err := cfg.Deployments.validate(); err != nil {
			return nil, fmt.Errorf("deployments: %w", err)
		}
	}
	if cfg.Operations != nil {
		if err := cfg.Operations.validate(); err != nil {
			return nil, fmt.Errorf("operations: %w", err)
		}
	}
	if cfg.Declaration != nil {
		if err := cfg.Declaration.validate(); err != nil {
			return nil, fmt.Errorf("declaration: %w", err)
		}
	}
	if err := cfg.validateAgents(); err != nil {
		return nil, err
	}
	if cfg.Events != nil && (cfg.Events.URLFile == "" || cfg.Declaration == nil) {
		return nil, fmt.Errorf("events: url_file and a declaration are required")
	}

	cfg.checkIndex = make(map[string]CheckSpec, len(cfg.Checks))
	for i := range cfg.Checks {
		c := &cfg.Checks[i]
		timeout, validFor, err := validateCheckSpec(*c)
		if err != nil {
			return nil, fmt.Errorf("check[%d]: %w", i, err)
		}
		if c.Service != "" && strings.TrimSpace(c.Service) == "" {
			return nil, fmt.Errorf("check[%d]: service must not be blank; leave it out to check the machine", i)
		}
		interval, _ := time.ParseDuration(c.Interval)
		if isSignal(c.URL) {
			if c.runner == "" || c.Interval != "" {
				return nil, fmt.Errorf("check[%d]: a signal belongs in a runner's list and has no interval", i)
			}
		} else if interval <= 0 {
			return nil, fmt.Errorf("check[%d]: interval must be a positive duration", i)
		}
		if c.MaxBodyBytes < 0 || c.MaxBodyBytes > maxBody {
			return nil, fmt.Errorf("check[%d]: max_body_bytes must be between 1 and %d", i, maxBody)
		}
		if err := validateResponseFields(c.ResponseFields); err != nil {
			return nil, fmt.Errorf("check[%d]: %w", i, err)
		}
		allowedNets, err := parseCIDRList(c.AllowedCIDRs)
		if err != nil {
			return nil, fmt.Errorf("check[%d]: %w", i, err)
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
		c.allowedNets = allowedNets
		canon, _ := json.Marshal(struct {
			Target         Target            `json:"target"`
			URL            string            `json:"url"`
			Expect         string            `json:"expect"`
			ResponseFields []string          `json:"response_fields,omitempty"`
			Statuses       []string          `json:"statuses,omitempty"`
			ExpectJSON     map[string]string `json:"expect_json,omitempty"`
		}{Target: c.Target, URL: c.URL, Expect: c.Expect, ResponseFields: c.ResponseFields, Statuses: c.Statuses, ExpectJSON: c.ExpectJSON})
		c.revision = fmt.Sprintf("%x", sha256.Sum256(canon))
		if c.runner != "" {
			// Include all settings so queued results cannot acquire a different lifetime.
			definition, _ := json.Marshal(c)
			c.revision = fmt.Sprintf("runner:%q:%x", c.runner, sha256.Sum256(definition))
			c.Target = cfg.declaredTarget(c.Target)
		}
		cfg.checkIndex[c.ID] = *c
	}

	for _, c := range cfg.Checks {
		if gate, ok := cfg.checkIndex[c.Gate]; c.Gate != "" && (!ok || c.Gate == c.ID || gate.runner != c.runner) {
			return nil, fmt.Errorf("check %q: gate must name another check of the same runner", c.ID)
		}
	}

	for i := range cfg.GatusFeeds {
		f := &cfg.GatusFeeds[i]
		u, err := url.Parse(f.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("gatus_feed[%d]: expected an HTTP(S) URL without credentials, query or fragment", i)
		}
		timeout, _ := time.ParseDuration(f.Timeout)
		interval, _ := time.ParseDuration(f.Interval)
		if timeout <= 0 || interval <= 0 {
			return nil, fmt.Errorf("gatus_feed[%d]: timeout and interval must be positive durations", i)
		}
		if f.MaxBodyBytes < 0 || f.MaxBodyBytes > maxGatusBody {
			return nil, fmt.Errorf("gatus_feed[%d]: max_body_bytes must be between 1 and %d", i, maxGatusBody)
		}
		maxBytes := f.MaxBodyBytes
		if maxBytes == 0 {
			maxBytes = defaultGatusMaxBody
		}
		allowedNets, err := parseCIDRList(f.AllowedCIDRs)
		if err != nil {
			return nil, fmt.Errorf("gatus_feed[%d]: %w", i, err)
		}
		if len(f.Bindings) == 0 {
			return nil, fmt.Errorf("gatus_feed[%d]: at least one binding is required", i)
		}
		f.timeoutDur = timeout
		f.intervalDur = interval
		f.allowedNets = allowedNets
		f.maxBodyBytes = maxBytes
		f.bindings = make([]GatusBinding, 0, len(f.Bindings))
		seenKeys := make(map[string]bool, len(f.Bindings))
		seenTargets := make(map[Target]bool, len(f.Bindings))
		for j := range f.Bindings {
			b := &f.Bindings[j]
			for _, field := range []string{b.Key, b.Host, b.Installation, b.Service, b.Check} {
				if strings.TrimSpace(field) == "" {
					return nil, fmt.Errorf("gatus_feed[%d].binding[%d]: key, host, installation, service and check are required", i, j)
				}
			}
			validFor, _ := time.ParseDuration(b.ValidFor)
			if validFor <= 0 {
				return nil, fmt.Errorf("gatus_feed[%d].binding[%d]: valid_for must be a positive duration", i, j)
			}
			if strings.TrimSpace(b.ID) == "" {
				b.ID = fmt.Sprintf("%s/%s/%s/%s", b.Host, b.Installation, b.Service, b.Check)
			} else if strings.TrimSpace(b.ID) != b.ID {
				return nil, fmt.Errorf("gatus_feed[%d].binding[%d]: id must not have surrounding whitespace", i, j)
			}
			if _, dup := cfg.checkIndex[b.ID]; dup {
				return nil, fmt.Errorf("duplicate check id %q", b.ID)
			}
			if seenKeys[b.Key] || seenTargets[b.Target] {
				return nil, fmt.Errorf("gatus_feed[%d].binding[%d]: duplicate key or target for %q", i, j, b.ID)
			}
			seenKeys[b.Key] = true
			seenTargets[b.Target] = true
			f.bindings = append(f.bindings, GatusBinding{
				Key:      b.Key,
				CheckID:  b.ID,
				Target:   b.Target,
				ValidFor: validFor,
			})
			spec := CheckSpec{
				ID:          b.ID,
				Target:      b.Target,
				URL:         f.URL,
				ValidFor:    b.ValidFor,
				validForDur: validFor,
				revision:    "gatus:" + b.Key,
				external:    true,
			}
			cfg.Checks = append(cfg.Checks, spec)
			cfg.checkIndex[spec.ID] = spec
		}
	}

	if err := cfg.addFilesystems(); err != nil {
		return nil, err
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

	if err := cfg.buildResources(); err != nil {
		return nil, err
	}
	if err := cfg.linkOperations(); err != nil {
		return nil, err
	}
	for _, c := range cfg.Checks {
		cfg.checkIndex[c.ID] = c
	}
	return &cfg, nil
}

// addRunners gives every runner a scope for its checks, also before its first list.
func (c *PanelConfig) addRunners(lists []*probeList) error {
	c.runnerRevisions = make(map[string]string, len(lists))
	labels := make(map[string]string)
	for i, r := range c.Runners {
		if strings.TrimSpace(r.Name) != r.Name || r.Name == "" || r.TokenFile == "" {
			return fmt.Errorf("runners[%d]: a trimmed name and token_file are required", i)
		}
		if _, dup := labels[r.Name]; dup {
			return fmt.Errorf("runners[%d]: %q is listed more than once", i, r.Name)
		}
		labels[r.Name] = r.Label
		c.Scopes = append(c.Scopes, ScopeSpec{ID: "runner/" + r.Name, Name: firstName(labels, r.Name, r.Name)})
	}
	for _, list := range lists {
		if _, dup := c.runnerRevisions[list.Runner]; dup {
			return fmt.Errorf("runner %q has more than one list", list.Runner)
		}
		c.runnerRevisions[list.Runner] = list.Revision
		if _, declared := labels[list.Runner]; !declared {
			c.Scopes = append(c.Scopes, ScopeSpec{ID: "runner/" + list.Runner, Name: list.Runner})
		}
	}
	return nil
}

func (c *PanelConfig) runnerScope(runner string) *ScopeSpec {
	for i := range c.Scopes {
		if c.Scopes[i].ID == "runner/"+runner {
			return &c.Scopes[i]
		}
	}
	return nil
}

// declaredTarget finds the machine and service that a list names the way the
// deployer does: the target as host and "deployment/unit" as service and
// installation. Anything else stays as it is.
func (c *PanelConfig) declaredTarget(t Target) Target {
	for _, r := range c.Resources {
		if t.Service != "" && r.Deployment == t.Service+"/"+t.Installation {
			t.Host, t.Installation, t.Service = r.Host, r.Installation, r.Service
			return t
		}
	}
	for _, r := range c.Resources {
		if r.Target != "" && r.Target == t.Host {
			t.Host = r.Host
			return t
		}
	}
	return t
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

func validateRecheckLimits(r *RecheckLimits) error {
	if r == nil {
		return nil
	}
	if r.MaxConcurrent < 0 || r.MaxConcurrent > maxAllowedConcurrentRechecks {
		return fmt.Errorf("max_concurrent must be between 1 and %d", maxAllowedConcurrentRechecks)
	}
	if r.MaxTimeout != "" {
		d, err := time.ParseDuration(r.MaxTimeout)
		if err != nil || d <= 0 || d > maxAllowedRecheckTimeout {
			return fmt.Errorf("max_timeout must be a positive duration at most %s", maxAllowedRecheckTimeout)
		}
		r.maxTimeoutDur = d
	}
	if r.MaxBodyBytes < 0 || r.MaxBodyBytes > maxBody {
		return fmt.Errorf("max_body_bytes must be between 1 and %d", maxBody)
	}
	nets, err := parseCIDRList(r.AllowedCIDRs)
	if err != nil {
		return err
	}
	r.allowedNets = nets
	return nil
}

func validateResponseFields(fields []string) error {
	if len(fields) > maxResponseFields {
		return fmt.Errorf("response_fields may list at most %d fields", maxResponseFields)
	}
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		if strings.TrimSpace(f) == "" || strings.TrimSpace(f) != f {
			return fmt.Errorf("response_fields entries must be non-empty without surrounding whitespace")
		}
		if _, dup := seen[f]; dup {
			return fmt.Errorf("duplicate response_fields entry %q", f)
		}
		seen[f] = struct{}{}
	}
	return nil
}

func parseCIDRList(cidrs []string) ([]netip.Prefix, error) {
	if len(cidrs) == 0 {
		return nil, nil
	}
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, raw := range cidrs {
		p, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid allowed_cidrs entry %q", raw)
		}
		out = append(out, p)
	}
	return out, nil
}

func (c *PanelConfig) EffectiveMaxConcurrentRechecks() int {
	if c != nil && c.Recheck != nil && c.Recheck.MaxConcurrent > 0 {
		return c.Recheck.MaxConcurrent
	}
	return defaultMaxConcurrentRechecks
}

func (c *PanelConfig) EffectiveMaxRecheckTimeout() time.Duration {
	if c != nil && c.Recheck != nil && c.Recheck.maxTimeoutDur > 0 {
		return c.Recheck.maxTimeoutDur
	}
	return defaultRecheckMaxTimeout
}

func (c *PanelConfig) ProbePolicyFor(spec CheckSpec) ProbePolicy {
	timeout := spec.timeoutDur
	maxTimeout := c.EffectiveMaxRecheckTimeout()
	if timeout <= 0 || timeout > maxTimeout {
		timeout = maxTimeout
	}
	bodyLimit := maxBody
	if c != nil && c.Recheck != nil && c.Recheck.MaxBodyBytes > 0 && c.Recheck.MaxBodyBytes < bodyLimit {
		bodyLimit = c.Recheck.MaxBodyBytes
	}
	if spec.MaxBodyBytes > 0 && spec.MaxBodyBytes < bodyLimit {
		bodyLimit = spec.MaxBodyBytes
	}
	allowed := spec.allowedNets
	if len(allowed) == 0 && c != nil && c.Recheck != nil {
		allowed = c.Recheck.allowedNets
	}
	return ProbePolicy{
		Timeout:        timeout,
		MaxBodyBytes:   bodyLimit,
		ResponseFields: spec.ResponseFields,
		AllowedCIDRs:   allowed,
	}
}
