package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// OperationsSpec declares one read-only catalog of administrative operations.
// Khnum shows it and starts only the steps listed in Requests.
type OperationsSpec struct {
	FeedSpec
	// RunURL is the page of the system that runs the operations. Khnum adds the
	// operation and the step to it as the parameters select and mode.
	RunURL string `json:"run_url,omitempty"`
	// Machines maps a name in the catalog to the ID of a known machine. The
	// catalog has its own names, so they are never guessed from other lists.
	Machines map[string]string `json:"machines,omitempty"`
	Requests *RequestsSpec     `json:"requests,omitempty"`
}

func (s *OperationsSpec) validate() error {
	if err := s.FeedSpec.validate(); err != nil {
		return err
	}
	if s.Requests != nil {
		if err := s.Requests.validate(); err != nil {
			return fmt.Errorf("requests: %w", err)
		}
	}
	if s.RunURL == "" {
		return nil
	}
	u, err := url.Parse(s.RunURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("run_url must be an HTTP(S) URL without credentials")
	}
	return nil
}

// linkOperations checks the machine names once all machines are known.
func (c *PanelConfig) linkOperations() error {
	if c.Operations == nil {
		return nil
	}
	for name, id := range c.Operations.Machines {
		if r := c.resources[id]; r == nil || r.Service != "" {
			return fmt.Errorf("operations: machine %q must name a known machine, got %q", name, id)
		}
	}
	if c.Operations.Requests == nil {
		return nil
	}
	var ids []string
	for _, step := range c.Operations.Requests.Checks {
		ids = append(ids, step.State...)
	}
	for _, step := range c.Operations.Requests.Changes {
		ids = append(ids, step.State...)
	}
	for _, id := range ids {
		if _, ok := c.checkIndex[id]; !ok {
			return fmt.Errorf("operations: requests: unknown check %q", id)
		}
	}
	return nil
}

func (s *OperationsSpec) stepURL(name, mode string) string {
	u, err := url.Parse(s.RunURL)
	if s.RunURL == "" || err != nil {
		return ""
	}
	q := u.Query()
	q.Set("select", name)
	q.Set("mode", mode)
	u.RawQuery = q.Encode()
	return u.String()
}

// OperationCatalog is the list as its source publishes it.
type OperationCatalog struct {
	CatalogAt  time.Time          `json:"catalog_at"`
	Revision   string             `json:"revision"`
	Operations []CatalogOperation `json:"operations"`
	Procedures []CatalogOperation `json:"procedures"` // never run by the source
	LatestRuns []CatalogRun       `json:"latest_runs"`
}

type CatalogOperation struct {
	Name     string        `json:"name"`
	Summary  string        `json:"summary"`
	Target   string        `json:"target"`
	Hosts    []string      `json:"hosts"` // empty when Target does not name machines
	Risk     string        `json:"risk"`
	Executor string        `json:"executor"`
	Sources  []string      `json:"sources"`
	Steps    []CatalogStep `json:"steps"`
}

type CatalogStep struct {
	Mode    string `json:"mode"` // check, apply or verify
	Blocked string `json:"blocked"`
	Reason  string `json:"reason"`
	Inputs  []struct {
		Name  string   `json:"name"`
		Host  bool     `json:"host"`
		Hosts []string `json:"hosts"`
	} `json:"inputs"`
}

// CatalogRun is the newest recorded run of one operation or playbook in a mode.
type CatalogRun struct {
	Name     string     `json:"name"`
	Playbook string     `json:"playbook"`
	Mode     string     `json:"mode"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished"`
	Status   string     `json:"status"`
	Hosts    []string   `json:"hosts"`
}

// ReadOperationCatalog decodes the list. An incomplete one yields nothing, so a
// forbidden step can never look allowed.
func ReadOperationCatalog(data []byte) (*OperationCatalog, error) {
	var c OperationCatalog
	if json.Unmarshal(data, &c) != nil || c.CatalogAt.IsZero() || c.Revision == "" || len(c.Operations) == 0 {
		return nil, fmt.Errorf("invalid operation catalog")
	}
	seen := map[string]bool{}
	for i, o := range slices.Concat(c.Operations, c.Procedures) {
		if o.Name == "" || o.Target == "" || seen[o.Name] {
			return nil, fmt.Errorf("incomplete or duplicate operation")
		}
		seen[o.Name] = true
		modes := map[string]bool{}
		for _, step := range o.Steps {
			if !slices.Contains([]string{"check", "apply", "verify"}, step.Mode) || modes[step.Mode] || i >= len(c.Operations) && step.Blocked == "" {
				return nil, fmt.Errorf("invalid step of operation %q", o.Name)
			}
			modes[step.Mode] = true
		}
	}
	for _, run := range c.LatestRuns {
		if (run.Name == "") == (run.Playbook == "") || run.Mode == "" || run.Status == "" || run.Started.IsZero() {
			return nil, fmt.Errorf("incomplete run")
		}
	}
	return &c, nil
}

// OperationsView keeps what may be done, what it reaches and what was last
// recorded apart. A recorded success says nothing about current health.
type OperationsView struct {
	ReadAt     *time.Time      `json:"read_at"`
	CatalogAt  *time.Time      `json:"catalog_at"`
	ValidUntil *time.Time      `json:"valid_until"` // no link may be used later
	Unknown    bool            `json:"unknown"`     // the latest read failed or the catalog is old
	Error      string          `json:"error,omitempty"`
	Revision   string          `json:"revision"` // a request names the one that was shown
	Requests   bool            `json:"requests"` // some steps can be started from Khnum
	Operations []OperationView `json:"operations"`
}

type OperationView struct {
	Name      string              `json:"name"`
	Summary   string              `json:"summary"`
	Target    string              `json:"target"`
	Hosts     []OperationHost     `json:"hosts"`
	Risk      string              `json:"risk"`
	Executor  string              `json:"executor"`
	Procedure bool                `json:"procedure"`
	Steps     []OperationStepView `json:"steps"`
}

type OperationHost struct {
	Key      string `json:"key"` // name in the catalog
	Name     string `json:"name"`
	Resource string `json:"resource,omitempty"`
}

type OperationStepView struct {
	Mode          string           `json:"mode"`
	Blocked       string           `json:"blocked,omitempty"`
	Reason        string           `json:"reason,omitempty"`
	URL           string           `json:"url,omitempty"` // only for a step allowed now
	ChangeMachine string           `json:"change_machine,omitempty"`
	Request       bool             `json:"request"` // can be started from Khnum now
	Choices       []OperationHost  `json:"choices"` // the run takes one of these
	Last          *OperationResult `json:"last"`    // nil when no run was recorded
}

type OperationResult struct {
	Status   string          `json:"status"`
	At       time.Time       `json:"at"`
	Hosts    []OperationHost `json:"hosts"`
	Playbook string          `json:"playbook,omitempty"` // the run named only its playbook
	// SharedWith lists the other operations the same playbook run may belong to.
	SharedWith []string `json:"shared_with,omitempty"`
}

func (c *PanelConfig) operationHosts(names []string) []OperationHost {
	hosts := make([]OperationHost, 0, len(names))
	for _, name := range names {
		host := OperationHost{Key: name, Name: name, Resource: c.Operations.Machines[name]}
		if r := c.resources[host.Resource]; r != nil && r.Name != "" {
			host.Name = r.Name
		}
		hosts = append(hosts, host)
	}
	return hosts
}

// EvaluateOperations builds the view of the last catalog.
func (c *PanelConfig) EvaluateOperations(feed OperationFeedState, now time.Time) *OperationsView {
	spec := c.Operations
	view := &OperationsView{ReadAt: timePtr(feed.ReadAt), Unknown: true, Requests: spec.Requests != nil, Error: feed.Error, Operations: []OperationView{}}
	catalog := feed.Catalog
	if catalog == nil {
		return view
	}
	view.CatalogAt = timePtr(catalog.CatalogAt)
	view.Revision = catalog.Revision
	oldest := catalog.CatalogAt
	if feed.ReadAt.Before(oldest) {
		oldest = feed.ReadAt
	}
	validUntil := oldest.Add(spec.unknownAfter())
	view.ValidUntil = timePtr(validUntil)
	view.Unknown = feed.Error != "" || !now.Before(validUntil)

	all := slices.Concat(catalog.Operations, catalog.Procedures)
	owners := map[string][]string{}
	for _, o := range all {
		for _, source := range o.Sources {
			owners[source] = append(owners[source], o.Name)
		}
	}
	for i, o := range all {
		item := OperationView{Name: o.Name, Summary: o.Summary, Target: o.Target, Hosts: c.operationHosts(o.Hosts), Risk: o.Risk,
			Executor: o.Executor, Procedure: i >= len(catalog.Operations), Steps: []OperationStepView{}}
		for _, s := range o.Steps {
			step := OperationStepView{Mode: s.Mode, Blocked: s.Blocked, Reason: s.Reason, Choices: []OperationHost{}, Last: c.lastRun(catalog.LatestRuns, o, s.Mode, owners)}
			for _, input := range s.Inputs {
				if input.Host {
					step.Choices = append(step.Choices, c.operationHosts(input.Hosts)...)
				}
			}
			if s.Blocked == "" && !view.Unknown {
				step.URL = spec.stepURL(o.Name, s.Mode)
				_, hosts, simple := s.hostInput()
				if change := spec.Requests.change(o.Name, catalog.Revision); s.Mode == "apply" && !item.Procedure && simple && change != nil && slices.Contains(hosts, change.Machine) {
					step.ChangeMachine = change.Machine
				}
				step.Request = simple && !item.Procedure && spec.Requests.find(o.Name, s.Mode) != nil
			}
			item.Steps = append(item.Steps, step)
		}
		view.Operations = append(view.Operations, item)
	}
	slices.SortFunc(view.Operations, func(a, b OperationView) int { return strings.Compare(a.Name, b.Name) })
	return view
}

// lastRun prefers a run that can only belong to this operation. A run of a
// playbook that several operations use counts only when nothing better exists.
func (c *PanelConfig) lastRun(runs []CatalogRun, o CatalogOperation, mode string, owners map[string][]string) *OperationResult {
	var own, shared *OperationResult
	for _, run := range runs {
		if run.Mode != mode || run.Name != o.Name && !slices.Contains(o.Sources, run.Playbook) {
			continue
		}
		result := &OperationResult{Status: run.Status, At: run.Started, Hosts: c.operationHosts(run.Hosts), Playbook: run.Playbook}
		if run.Finished != nil {
			result.At = *run.Finished
		}
		best := &own
		if run.Playbook != "" {
			for _, name := range owners[run.Playbook] {
				if name != o.Name {
					result.SharedWith = append(result.SharedWith, name)
					best = &shared
				}
			}
		}
		if *best == nil || result.At.After((*best).At) {
			*best = result
		}
	}
	if own != nil {
		return own
	}
	return shared
}

const operationSchemaSQL = `
CREATE TABLE IF NOT EXISTS operation_feed (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	read_at TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	catalog_json TEXT NOT NULL DEFAULT ''
);
`

// OperationFeedState is the last known catalog and how reading it went.
type OperationFeedState struct {
	ReadAt  time.Time
	Error   string
	Catalog *OperationCatalog
}

// RecordOperationFailure notes that the catalog could not be read and keeps the last one.
func (s *Store) RecordOperationFailure(ctx context.Context, reason string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO operation_feed (id, error) VALUES (1, ?)
		ON CONFLICT(id) DO UPDATE SET error = excluded.error`, reason)
	return err
}

func (s *Store) RecordOperations(ctx context.Context, at time.Time, catalog *OperationCatalog) error {
	raw, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO operation_feed (id, read_at, catalog_json) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET read_at = excluded.read_at, error = '', catalog_json = excluded.catalog_json`, formatTime(at), string(raw))
	return err
}

func (s *Store) Operations(ctx context.Context) (OperationFeedState, error) {
	var feed OperationFeedState
	var read, catalog string
	err := s.db.QueryRowContext(ctx, `SELECT read_at, error, catalog_json FROM operation_feed WHERE id = 1`).Scan(&read, &feed.Error, &catalog)
	if errors.Is(err, sql.ErrNoRows) {
		return feed, nil
	}
	if err != nil {
		return feed, err
	}
	if feed.ReadAt, err = parseTime(read); err != nil || catalog == "" {
		return feed, err
	}
	return feed, json.Unmarshal([]byte(catalog), &feed.Catalog)
}

func pollOperations(ctx context.Context, spec *OperationsSpec, store *Store, logger *log.Logger) {
	ticker := time.NewTicker(spec.intervalDur)
	defer ticker.Stop()
	for {
		data, failure := spec.fetch(ctx)
		if ctx.Err() != nil {
			return
		}
		if err := recordOperationReading(ctx, store, data, failure, time.Now().UTC()); err != nil && ctx.Err() == nil {
			logger.Printf("operations: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func recordOperationReading(ctx context.Context, store *Store, data []byte, failure string, now time.Time) error {
	if failure != "" {
		return store.RecordOperationFailure(ctx, failure)
	}
	catalog, err := ReadOperationCatalog(data)
	if err != nil {
		return errors.Join(err, store.RecordOperationFailure(ctx, "invalid_list"))
	}
	return store.RecordOperations(ctx, now, catalog)
}

func (s *Server) handleOperations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := s.authenticate(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	cfg := s.config()
	if cfg.Operations == nil {
		writeJSONError(w, http.StatusNotFound, "no operation catalog is configured")
		return
	}
	feed, err := s.store.Operations(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not read the operation catalog")
		return
	}
	writeJSON(w, http.StatusOK, cfg.EvaluateOperations(feed, s.now()))
}
