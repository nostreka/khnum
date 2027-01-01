package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	operationRunsPath = "/api/operations/runs"

	operationRunValidity  = 5 * time.Minute // the executor starts nothing later
	operationRunMargin    = time.Minute     // for clocks that differ
	operationRunGiveUp    = 24 * time.Hour  // then the result stays unknown
	maxActiveRuns         = 4               // at the same time
	operationRunsKept     = 1000            // in the history
	operationRunsListed   = 50              // in one answer
	maxOperationRunAnswer = 64 << 10        // bytes
)

// RequestsSpec lets people start selected operations from the panel. The
// executor behind URL keeps its own permissions and runs them.
type RequestsSpec struct {
	// URL is where one operation is requested with PUT and read with GET, under an
	// ID that Khnum chooses and adds to the path.
	URL       string `json:"url"`
	TokenFile string `json:"token_file"`
	// HistoryURL is the executor's own history. Khnum adds the operation as the
	// parameter name and the run as the fragment run-ID.
	HistoryURL string              `json:"history_url,omitempty"`
	Checks     []RequestableCheck  `json:"checks"`
	Changes    []RequestableChange `json:"changes,omitempty"`
}

// A change is pinned to one machine in one revision of the executor's catalog.
type RequestableChange struct {
	Operation string   `json:"operation"`
	Machine   string   `json:"machine"`
	Revision  string   `json:"revision"`
	State     []string `json:"state,omitempty"`
}

func (s *RequestsSpec) change(operation, revision string) *RequestableChange {
	if s != nil {
		for i := range s.Changes {
			c := &s.Changes[i]
			if c.Operation == operation && c.Revision == revision {
				return c
			}
		}
	}
	return nil
}

// RequestableCheck is one step that changes nothing.
type RequestableCheck struct {
	Operation string `json:"operation"`
	Mode      string `json:"mode"` // check or verify
	// State lists the checks of Khnum that measure the same thing. They say how
	// the machine is, whatever the run reported.
	State []string `json:"state,omitempty"`
}

func (s *RequestsSpec) validate() error {
	feed := FeedSpec{URL: s.URL, TokenFile: s.TokenFile, Timeout: "1s", Interval: "1s"}
	if err := feed.validate(); err != nil {
		return err
	}
	if s.TokenFile == "" {
		return fmt.Errorf("token_file is required")
	}
	if u, err := url.Parse(s.HistoryURL); s.HistoryURL != "" && (err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil) {
		return fmt.Errorf("history_url must be an HTTP(S) URL without credentials")
	}
	seen := map[[2]string]bool{}
	for _, c := range s.Checks {
		key := [2]string{c.Operation, c.Mode}
		if c.Operation == "" || c.Mode != "check" && c.Mode != "verify" {
			return fmt.Errorf("each of checks needs an operation and the mode check or verify")
		}
		if seen[key] {
			return fmt.Errorf("%s of %q is listed more than once", c.Mode, c.Operation)
		}
		seen[key] = true
	}
	for _, c := range s.Changes {
		if c.Operation == "" || c.Machine == "" || c.Revision == "" {
			return errors.New("each change needs an operation, machine and revision")
		}
		key := [2]string{c.Operation, "apply"}
		if seen[key] {
			return fmt.Errorf("apply of %q is listed more than once", c.Operation)
		}
		seen[key] = true
	}
	if len(seen) == 0 {
		return fmt.Errorf("list at least one check or change")
	}
	return nil
}

func (s *RequestsSpec) find(operation, mode string) *RequestableCheck {
	if s == nil {
		return nil
	}
	for i := range s.Checks {
		if s.Checks[i].Operation == operation && s.Checks[i].Mode == mode {
			return &s.Checks[i]
		}
	}
	return nil
}

func (s *RequestsSpec) historyURL(run OperationRun) string {
	u, err := url.Parse(s.HistoryURL)
	if s.HistoryURL == "" || err != nil || run.Status == runRequested || run.Status == runRefused {
		return ""
	}
	q := u.Query()
	q.Set("name", run.Operation)
	u.RawQuery = q.Encode()
	u.Fragment = "run-" + run.ID
	return u.String()
}

// hostInput returns the input that takes the machine, if there is any. A step
// that needs something else cannot be requested from here.
func (s CatalogStep) hostInput() (name string, hosts []string, ok bool) {
	switch {
	case len(s.Inputs) == 0:
		return "", nil, true
	case len(s.Inputs) == 1 && s.Inputs[0].Host && s.Inputs[0].Name != "" && len(s.Inputs[0].Hosts) > 0:
		return s.Inputs[0].Name, s.Inputs[0].Hosts, true
	}
	return "", nil, false
}

// States of a run. The executor reports those from queued to rejected.
const (
	runRequested = "requested" // the executor has not confirmed it yet
	runQueued    = "queued"
	runRunning   = "running"
	runSucceeded = "succeeded"
	runFailed    = "failed"   // it started, and what it did is not known from here
	runRejected  = "rejected" // the executor took it and ran nothing
	runRefused   = "refused"  // the executor never took it, so nothing ran
	runUnknown   = "unknown"  // the result can no longer be read
)

// OperationRun is one operation requested from the panel. It has the same ID in the
// executor's history. Output of commands is never read or kept.
type OperationRun struct {
	ID          string            `json:"id"`
	Operation   string            `json:"operation"`
	Mode        string            `json:"mode"`
	Machine     string            `json:"machine,omitempty"` // name in the catalog
	Revision    string            `json:"revision"`
	Parameters  map[string]string `json:"parameters"`
	Initiator   string            `json:"initiator"`
	RequestedAt time.Time         `json:"requested_at"`
	ExpiresAt   time.Time         `json:"expires_at"`
	FinishedAt  *time.Time        `json:"finished_at,omitempty"`
	Status      string            `json:"status"`
	Reason      string            `json:"reason,omitempty"`
	// Error says why the latest contact brought no answer. Until the next one
	// Status is only the last known state.
	Error   string `json:"error,omitempty"`
	Changed *int   `json:"changed,omitempty"`
	Added   *int   `json:"added,omitempty"`
	Removed *int   `json:"removed,omitempty"`
}

func (r OperationRun) done() bool {
	return !slices.Contains(activeRunStates, r.Status)
}

var activeRunStates = []string{runRequested, runQueued, runRunning}

const operationRunSchemaSQL = `
CREATE TABLE IF NOT EXISTS operation_runs (
	id TEXT PRIMARY KEY,
	requested_at TEXT NOT NULL,
	active INTEGER NOT NULL,
	run_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_operation_runs_requested ON operation_runs(requested_at DESC);
`

// SaveOperationRun stores the whole state of one run.
func (s *Store) SaveOperationRun(ctx context.Context, run OperationRun) error {
	raw, err := json.Marshal(run)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO operation_runs (id, requested_at, active, run_json) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET active = excluded.active, run_json = excluded.run_json`,
		run.ID, run.RequestedAt.UTC().Format(time.RFC3339), !run.done(), string(raw))
	return err
}

func (s *Store) pruneOperationRuns(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM operation_runs WHERE active = 0 AND id NOT IN (
		SELECT id FROM operation_runs ORDER BY requested_at DESC, rowid DESC LIMIT ?)`, operationRunsKept)
	return err
}

func (s *Store) operationRuns(ctx context.Context, rest string, args ...any) ([]OperationRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT run_json FROM operation_runs `+rest, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := []OperationRun{}
	for rows.Next() {
		var raw string
		var run OperationRun
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &run); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

func (s *Store) RecentOperationRuns(ctx context.Context) ([]OperationRun, error) {
	return s.operationRuns(ctx, `ORDER BY requested_at DESC, rowid DESC LIMIT ?`, operationRunsListed)
}

func (s *Store) activeOperationRuns(ctx context.Context) ([]OperationRun, error) {
	return s.operationRuns(ctx, `WHERE active = 1`)
}

func (s *Store) OperationRun(ctx context.Context, id string) (OperationRun, error) {
	runs, err := s.operationRuns(ctx, `WHERE id = ?`, id)
	if err == nil && len(runs) == 0 {
		err = sql.ErrNoRows
	}
	if err != nil {
		return OperationRun{}, err
	}
	return runs[0], nil
}

// OperationRuns requests checks and follows each one to its result, also after
// the browser is closed or Khnum restarts.
type OperationRuns struct {
	store  *Store
	now    func() time.Time
	ctx    context.Context
	logger *log.Logger
	pause  func(attempt int) time.Duration
	mu     sync.Mutex
	wg     sync.WaitGroup
}

func NewOperationRuns(ctx context.Context, store *Store, now func() time.Time, logger *log.Logger) *OperationRuns {
	if now == nil {
		now = time.Now
	}
	return &OperationRuns{store: store, now: now, ctx: ctx, logger: logger, pause: func(attempt int) time.Duration {
		switch {
		case attempt < 30:
			return 2 * time.Second
		case attempt < 60:
			return 10 * time.Second
		}
		return time.Minute
	}}
}

// Resume goes back to the runs that an earlier process did not see to the end.
// It never sends them again, because nobody can be asked whether the person
// behind them may still do it.
func (m *OperationRuns) Resume(spec *OperationsSpec) error {
	runs, err := m.store.activeOperationRuns(m.ctx)
	if err != nil || spec == nil || spec.Requests == nil {
		return err
	}
	for _, run := range runs {
		m.wg.Go(func() { m.follow(spec, run, nil) })
	}
	return nil
}

func (m *OperationRuns) Wait() { m.wg.Wait() }

var changeID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var errRunConflict = errors.New("this ID belongs to another request or a change is already running")
var errTooManyRuns = errors.New("too many checks are running")

// A replay reads a recorded result. Only new work needs a current catalog and grant.
func (s *Store) previousChange(ctx context.Context, run OperationRun) (OperationRun, error) {
	previous, err := s.OperationRun(ctx, run.ID)
	if err != nil {
		return OperationRun{}, err
	}
	if previous.Mode != run.Mode || previous.Operation != run.Operation || previous.Revision != run.Revision ||
		previous.Machine != run.Machine || previous.Initiator != run.Initiator || !previous.ExpiresAt.Equal(run.ExpiresAt) {
		return OperationRun{}, errRunConflict
	}
	return previous, nil
}

// Start records a run before anything is sent, so its ID is never lost. The
// same check of the same machine joins a run that has not finished.
func (m *OperationRuns) Start(spec *OperationsSpec, run OperationRun, authorize func(context.Context) bool) (OperationRun, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if run.Mode == "apply" {
		// Another delivery may have recorded the ID while we checked the catalog.
		previous, err := m.store.previousChange(m.ctx, run)
		if !errors.Is(err, sql.ErrNoRows) {
			return previous, err == nil, err
		}
	}
	active, err := m.store.activeOperationRuns(m.ctx)
	if err != nil {
		return OperationRun{}, false, err
	}
	for _, other := range active {
		if other.Operation == run.Operation && other.Mode == run.Mode && other.Machine == run.Machine {
			if run.Mode == "apply" {
				return OperationRun{}, false, errRunConflict
			}
			return other, true, nil
		}
	}
	if len(active) >= maxActiveRuns {
		return OperationRun{}, false, errTooManyRuns
	}
	run.RequestedAt = m.now().UTC().Truncate(time.Second)
	if run.Mode != "apply" {
		if run.ID, err = newUUID(); err != nil {
			return OperationRun{}, false, err
		}
		run.ExpiresAt = run.RequestedAt.Add(operationRunValidity)
	}
	run.Status = runRequested
	if err := m.store.SaveOperationRun(m.ctx, run); err != nil {
		return OperationRun{}, false, err
	}
	if err := m.store.pruneOperationRuns(m.ctx); err != nil {
		m.logger.Printf("operation runs: %v", err)
	}
	m.wg.Go(func() { m.follow(spec, run, authorize) })
	return run, false, nil
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func (m *OperationRuns) follow(spec *OperationsSpec, run OperationRun, authorize func(context.Context) bool) {
	from := sender{authorize: authorize}
	for attempt := 0; ; attempt++ {
		if !run.done() {
			m.contact(spec, &run, &from)
		}
		if m.ctx.Err() != nil {
			return // the next process reads the result
		}
		if err := m.store.SaveOperationRun(m.ctx, run); err != nil {
			m.logger.Printf("operation run %s: %v", run.ID, err)
		} else if run.done() {
			break
		}
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(m.pause(attempt)):
		}
	}
	// The catalog also holds the last runs, and a refusal can mean that it changed.
	// The regular reading tells when the source is away, so this one only adds.
	if data, failure := spec.fetch(m.ctx); failure == "" && m.ctx.Err() == nil {
		if err := recordOperationReading(m.ctx, m.store, data, "", m.now().UTC()); err != nil {
			m.logger.Printf("operations: %v", err)
		}
	}
}

// refusals are answers to a request that the executor did not take.
var refusals = map[int]string{
	http.StatusBadRequest:          "invalid_request",
	http.StatusUnauthorized:        "not_granted",
	http.StatusForbidden:           "not_granted",
	http.StatusNotFound:            "no_catalog",
	http.StatusConflict:            "id_taken",
	http.StatusGone:                "expired",
	http.StatusPreconditionFailed:  "catalog_changed",
	http.StatusUnprocessableEntity: "not_allowed",
}

// sender knows whether a run may still be sent.
type sender struct {
	authorize func(context.Context) bool // nil when the run may only be read
	maybeSent bool                       // an answer was lost, so it may have arrived
}

// contact asks the executor once. Sending the same ID again is safe, because it
// never starts a second run, so a lost answer needs no guess.
func (m *OperationRuns) contact(spec *OperationsSpec, run *OperationRun, from *sender) {
	send := run.Status == runRequested && from.authorize != nil && from.authorize(m.ctx)
	if run.Mode == "apply" && (!send || !m.now().Before(run.ExpiresAt)) {
		send, from.authorize = false, nil
	}
	code, failure := spec.exchange(m.ctx, run, send)
	if run.Mode == "apply" && failure != "busy" {
		// Only an explicit busy response guarantees nothing was queued. After
		// a lost or malformed answer, read the durable result by ID.
		from.authorize = nil
	}
	if send && refusals[code] == "not_granted" && from.maybeSent {
		// An earlier request whose answer was lost may have run. The executor
		// checks the permission to start before the ID, and reading needs less.
		// A permission that comes back later must not start this run any more.
		send, from.authorize = false, nil
		code, failure = spec.exchange(m.ctx, run, false)
	}
	now := m.now().UTC()
	refusal := ""
	if send {
		refusal = refusals[code]
	}
	switch {
	case failure == "":
		run.Error = ""
	case refusal != "":
		run.Status, run.Reason, run.Error, run.FinishedAt = runRefused, refusal, "", &now
	case code == http.StatusNotFound && !send && now.After(run.ExpiresAt.Add(operationRunMargin)):
		// It can no longer arrive.
		if run.Status == runRequested {
			run.Status, run.Reason, run.Error, run.FinishedAt = runRefused, "not_accepted", "", &now
		} else {
			run.Status, run.Error = runUnknown, failure
		}
	default:
		run.Error = failure
		if send && (code == 0 || code >= 500 && failure != "busy" || code == http.StatusOK) {
			from.maybeSent = true
		}
	}
	if !run.done() && now.After(run.RequestedAt.Add(operationRunGiveUp)) {
		run.Status = runUnknown
	}
}

// exchange sends or reads one run. Only a complete answer about this very run
// changes it. A successful transfer alone says nothing about the check.
func (s *OperationsSpec) exchange(ctx context.Context, run *OperationRun, send bool) (code int, failure string) {
	raw, err := os.ReadFile(s.Requests.TokenFile)
	token := strings.TrimSpace(string(raw))
	if err != nil || token == "" {
		return http.StatusUnauthorized, "no_token"
	}
	method, body := http.MethodGet, []byte(nil)
	if send {
		method = http.MethodPut
		body, err = json.Marshal(map[string]any{"revision": run.Revision, "name": run.Operation, "mode": run.Mode,
			"parameters": run.Parameters, "expires": run.ExpiresAt.Format(time.RFC3339)})
		if err != nil {
			return 0, "read_error"
		}
	}
	client := feedClient(s.timeoutDur, s.allowedNets)
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(s.Requests.URL, "/")+"/"+run.ID, bytes.NewReader(body))
	if err != nil {
		return 0, "read_error"
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if send {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, feedFailure(err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "":
		return resp.StatusCode, "busy"
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return resp.StatusCode, "no_access"
	case resp.StatusCode == http.StatusNotFound:
		return resp.StatusCode, "not_found"
	case resp.StatusCode != http.StatusOK:
		return resp.StatusCode, "read_error"
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxOperationRunAnswer))
	if err != nil {
		return resp.StatusCode, feedFailure(err)
	}
	if !run.apply(data) {
		return resp.StatusCode, "invalid_answer"
	}
	return resp.StatusCode, ""
}

var runReasons = []string{"", "revision_changed", "invalid_input", "access_revoked", "unavailable", "execution_failed"}

func (r *OperationRun) apply(data []byte) bool {
	var answer struct {
		ID         string            `json:"id"`
		Name       string            `json:"name"`
		Mode       string            `json:"mode"`
		Revision   string            `json:"revision"`
		Parameters map[string]string `json:"parameters"`
		FinishedAt *time.Time        `json:"finished_at"`
		Status     string            `json:"status"`
		Reason     string            `json:"reason"`
		Changed    *int              `json:"changed"`
		Added      *int              `json:"added"`
		Removed    *int              `json:"removed"`
	}
	if json.Unmarshal(data, &answer) != nil || answer.ID != r.ID || answer.Name != r.Operation || answer.Mode != r.Mode ||
		answer.Revision != r.Revision || !maps.Equal(answer.Parameters, r.Parameters) {
		return false
	}
	switch answer.Status {
	case runQueued, runRunning:
		answer.FinishedAt = nil
	case runSucceeded, runFailed, runRejected:
		if answer.FinishedAt == nil || answer.FinishedAt.IsZero() {
			return false
		}
	default:
		return false
	}
	if !slices.Contains(runReasons, answer.Reason) {
		answer.Reason = "other"
	}
	r.Status, r.Reason, r.FinishedAt = answer.Status, answer.Reason, answer.FinishedAt
	r.Changed, r.Added, r.Removed = answer.Changed, answer.Added, answer.Removed
	return true
}

// OperationRunView adds what Khnum measured itself to what the executor said.
type OperationRunView struct {
	OperationRun
	Active      bool           `json:"active"`
	MachineName string         `json:"machine_name,omitempty"`
	URL         string         `json:"url,omitempty"` // in the executor's history
	State       []MeasuredFact `json:"state"`         // empty when Khnum measures nothing related
}

// MeasuredFact is the newest certain result of one check.
type MeasuredFact struct {
	CheckID    string     `json:"check_id"`
	Machine    string     `json:"machine"`
	Check      string     `json:"check"`
	Outcome    string     `json:"outcome,omitempty"` // empty before the first certain result
	HTTPStatus int        `json:"http_status,omitempty"`
	MeasuredAt *time.Time `json:"measured_at,omitempty"`
	Current    bool       `json:"current"`   // false when it has expired or the latest attempt got no answer
	AfterRun   bool       `json:"after_run"` // measured since the run ended
}

func (c *PanelConfig) viewOperationRuns(runs []OperationRun, states map[string]CheckState, now time.Time) []OperationRunView {
	checks := c.views(states, now)
	out := make([]OperationRunView, 0, len(runs))
	for _, run := range runs {
		view := OperationRunView{OperationRun: run, Active: !run.done(), State: []MeasuredFact{}}
		if spec := c.Operations.Requests; spec != nil {
			view.URL = spec.historyURL(run)
			if change := spec.change(run.Operation, run.Revision); run.Mode == "apply" && change != nil && change.Machine == run.Machine {
				view.State = c.measuredFacts(change.State, run, checks)
			} else if step := spec.find(run.Operation, run.Mode); step != nil {
				view.State = c.measuredFacts(step.State, run, checks)
			}
		}
		if run.Machine != "" {
			view.MachineName = c.operationHosts([]string{run.Machine})[0].Name
		}
		out = append(out, view)
	}
	return out
}

func (c *PanelConfig) measuredFacts(ids []string, run OperationRun, checks map[string]*CheckView) []MeasuredFact {
	facts := []MeasuredFact{}
	machine := c.resources[c.Operations.Machines[run.Machine]]
	since := run.RequestedAt
	if run.FinishedAt != nil {
		since = *run.FinishedAt
	}
	for _, id := range ids {
		check := checks[id]
		if check == nil || run.Machine != "" && (machine == nil || machine.Host != check.Target.Host) {
			continue
		}
		fact := MeasuredFact{CheckID: id, Machine: check.Target.Host, Check: check.Target.Check}
		if r := c.resources[check.Target.Host]; r != nil && r.Name != "" {
			fact.Machine = r.Name
		}
		if last := check.LastConfirmed; last != nil {
			fact.Outcome, fact.HTTPStatus, fact.MeasuredAt = last.Outcome, last.HTTPStatus, &last.MeasuredAt
			fact.Current = check.Gap == nil
			fact.AfterRun = last.MeasuredAt.After(since)
		}
		facts = append(facts, fact)
	}
	return facts
}

func (s *Server) handleOperationRuns(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	cfg := s.config()
	if cfg.Operations == nil {
		writeJSONError(w, http.StatusNotFound, "no operation catalog is configured")
		return
	}
	id := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, operationRunsPath), "/")
	switch {
	case r.Method == http.MethodGet && id != "":
		run, err := s.store.OperationRun(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			writeJSONError(w, http.StatusNotFound, "run not found")
			return
		}
		s.writeOperationRuns(w, r, cfg, []OperationRun{run}, err, func(views []OperationRunView) any { return map[string]any{"run": views[0]} })
	case r.Method == http.MethodGet:
		runs, err := s.store.RecentOperationRuns(r.Context())
		s.writeOperationRuns(w, r, cfg, runs, err, func(views []OperationRunView) any { return map[string]any{"runs": views} })
	case r.Method == http.MethodPost && id == "":
		s.requestOperationRun(w, r, cfg, principal)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) writeOperationRuns(w http.ResponseWriter, r *http.Request, cfg *PanelConfig, runs []OperationRun, err error, wrap func([]OperationRunView) any) {
	var states map[string]CheckState
	if err == nil {
		states, err = s.store.AllStates(r.Context())
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not read the requested checks")
		return
	}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		status = http.StatusAccepted
	}
	writeJSON(w, status, wrap(cfg.viewOperationRuns(runs, states, s.now())))
}

func (s *Server) requestOperationRun(w http.ResponseWriter, r *http.Request, cfg *PanelConfig, principal Principal) {
	// The access of an agent covers the checks that Khnum makes itself.
	if principal.agent != nil || (!principal.CanRecheck && !principal.CanApply) {
		writeJSONError(w, http.StatusForbidden, "permission to start operations required")
		return
	}
	var body struct {
		ID        string    `json:"id"`
		Expires   time.Time `json:"expires"`
		Revision  string    `json:"revision"`
		Operation string    `json:"operation"`
		Mode      string    `json:"mode"`
		Machine   string    `json:"machine"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "expected one JSON object with revision, operation, mode and machine")
		return
	}
	run := OperationRun{Operation: body.Operation, Mode: body.Mode, Machine: body.Machine, Revision: body.Revision,
		Parameters: map[string]string{}, Initiator: principal.Actor}
	if body.Mode == "apply" || body.ID != "" {
		run.ID, run.ExpiresAt = body.ID, body.Expires.UTC()
		if !principal.CanApply {
			writeJSONError(w, http.StatusForbidden, "this change is not allowed")
			return
		}
		if !changeID.MatchString(run.ID) {
			writeJSONError(w, http.StatusBadRequest, "expected a UUIDv4")
			return
		}
		previous, err := s.store.previousChange(r.Context(), run)
		if !errors.Is(err, sql.ErrNoRows) {
			s.writeRunRequest(w, r, cfg, previous, true, err)
			return
		}
		if body.Mode != "apply" {
			writeJSONError(w, http.StatusBadRequest, "only apply accepts a request ID")
			return
		}
		now := s.now()
		if body.Expires.After(now.Add(operationRunValidity)) || body.Expires.Nanosecond() != 0 || body.Expires.IsZero() {
			writeJSONError(w, http.StatusBadRequest, "expected expiry within five minutes, in whole seconds")
			return
		}
		if !now.Before(body.Expires) {
			writeJSONError(w, http.StatusGone, "change request expired")
			return
		}
		change := cfg.Operations.Requests.change(body.Operation, body.Revision)
		if change == nil || body.Machine != change.Machine {
			writeJSONError(w, http.StatusForbidden, "this change is not allowed")
			return
		}
	} else if !principal.CanRecheck || cfg.Operations.Requests.find(body.Operation, body.Mode) == nil {
		writeJSONError(w, http.StatusForbidden, "this operation cannot be started from Khnum")
		return
	}
	feed, err := s.store.Operations(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not read the operation catalog")
		return
	}
	if cfg.EvaluateOperations(feed, s.now()).Unknown {
		writeJSONError(w, http.StatusConflict, "the operation catalog is out of date")
		return
	}
	// The same name can cover other machines in another revision.
	if body.Revision != feed.Catalog.Revision {
		writeJSONError(w, http.StatusConflict, "the operation catalog has changed since it was shown")
		return
	}
	input, hosts, allowed := feed.Catalog.requestable(body.Operation, body.Mode)
	if !allowed {
		writeJSONError(w, http.StatusConflict, "the catalog does not allow this operation now")
		return
	}
	if input == "" && body.Machine != "" || input != "" && !slices.Contains(hosts, body.Machine) {
		writeJSONError(w, http.StatusBadRequest, "this operation does not take that machine")
		return
	}
	if input != "" {
		run.Parameters[input] = body.Machine
	}
	// Sending can take several attempts, so each one asks again who this is.
	asked := r.Clone(context.Background())
	authorize := func(ctx context.Context) bool {
		p, ok := s.authenticate(asked.WithContext(ctx))
		if !ok || p.agent != nil || p.Actor != principal.Actor {
			return false
		}
		if body.Mode == "apply" {
			return p.CanApply
		}
		return p.CanRecheck
	}
	run, joined, err := s.runs.Start(cfg.Operations, run, authorize)
	s.writeRunRequest(w, r, cfg, run, joined, err)
}

func (s *Server) writeRunRequest(w http.ResponseWriter, r *http.Request, cfg *PanelConfig, run OperationRun, joined bool, err error) {
	if errors.Is(err, errRunConflict) {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, errTooManyRuns) {
		writeJSONError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	s.writeOperationRuns(w, r, cfg, []OperationRun{run}, err, func(views []OperationRunView) any {
		return map[string]any{"run": views[0], "deduplicated": joined}
	})
}

// requestable finds the step of an operation, never of a manual procedure.
func (c *OperationCatalog) requestable(operation, mode string) (input string, hosts []string, ok bool) {
	for _, o := range c.Operations {
		for _, step := range o.Steps {
			if o.Name == operation && step.Mode == mode && step.Blocked == "" {
				return step.hostInput()
			}
		}
	}
	return "", nil, false
}
