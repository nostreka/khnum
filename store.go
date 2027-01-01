package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Sample represents one observation recorded for a declared check.
// ValidUntil is always derived from MeasuredAt + ValidFor, never from ReceivedAt.
type Sample struct {
	Fields     map[string]string
	CheckID    string
	Target     Target
	Source     string
	Revision   string
	MeasuredAt time.Time
	ReceivedAt time.Time
	ValidFor   time.Duration
	Status     int
	Outcome    string
	Filesystem *FilesystemUsage // numbers of an "ok" filesystem reading
}

// RecordResult reports whether a sample updated the current check state.
type RecordResult struct {
	Accepted     bool
	RejectReason string
}

// CheckState holds the persisted latest state, last confirmed state, and open problem for a check.
type CheckState struct {
	LatestFields            map[string]string
	CheckID                 string
	Target                  Target
	Source                  string
	Revision                string
	LatestMeasuredAt        time.Time
	LatestReceivedAt        time.Time
	LatestValidUntil        time.Time
	LatestStatus            int
	LatestOutcome           string
	LatestFilesystem        *FilesystemUsage
	Misses                  int // attempts in a row that got no answer
	LastConfirmedOutcome    string
	LastConfirmedStatus     int
	LastConfirmedAt         time.Time
	LastConfirmedValidUntil time.Time
	ProblemOpen             bool
	ProblemOutcome          string
	ProblemStatus           int
	ProblemOpenedAt         time.Time
	ProblemLastSeenAt       time.Time
}

// Store persists check observations and state in SQLite.
type Store struct {
	updates updateCache
	db      *sql.DB
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS check_state (
	check_id TEXT PRIMARY KEY,
	host TEXT NOT NULL,
	installation TEXT NOT NULL,
	service TEXT NOT NULL,
	check_name TEXT NOT NULL,
	source TEXT NOT NULL,
	revision TEXT NOT NULL,
	latest_measured_at TEXT NOT NULL,
	latest_received_at TEXT NOT NULL,
	latest_valid_until TEXT NOT NULL,
	latest_status INTEGER NOT NULL,
	latest_outcome TEXT NOT NULL,
	last_confirmed_outcome TEXT NOT NULL DEFAULT '',
	last_confirmed_status INTEGER NOT NULL DEFAULT 0,
	last_confirmed_at TEXT NOT NULL DEFAULT '',
	last_confirmed_valid_until TEXT NOT NULL DEFAULT '',
	problem_open INTEGER NOT NULL DEFAULT 0,
	problem_outcome TEXT NOT NULL DEFAULT '',
	problem_status INTEGER NOT NULL DEFAULT 0,
	problem_opened_at TEXT NOT NULL DEFAULT '',
	problem_last_seen_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS observations (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	check_id TEXT NOT NULL,
	host TEXT NOT NULL,
	installation TEXT NOT NULL,
	service TEXT NOT NULL,
	check_name TEXT NOT NULL,
	source TEXT NOT NULL,
	revision TEXT NOT NULL,
	measured_at TEXT NOT NULL,
	received_at TEXT NOT NULL,
	valid_until TEXT NOT NULL,
	http_status INTEGER NOT NULL,
	outcome TEXT NOT NULL,
	accepted INTEGER NOT NULL,
	reject_reason TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_observations_check_measured
	ON observations(check_id, measured_at DESC);

CREATE TABLE IF NOT EXISTS recheck_operations (
	id TEXT PRIMARY KEY,
	check_id TEXT NOT NULL,
	host TEXT NOT NULL,
	installation TEXT NOT NULL,
	service TEXT NOT NULL,
	check_name TEXT NOT NULL,
	source TEXT NOT NULL,
	revision TEXT NOT NULL,
	initiator TEXT NOT NULL,
	status TEXT NOT NULL,
	requested_at TEXT NOT NULL,
	finished_at TEXT NOT NULL DEFAULT '',
	measured_at TEXT NOT NULL DEFAULT '',
	received_at TEXT NOT NULL DEFAULT '',
	valid_until TEXT NOT NULL DEFAULT '',
	http_status INTEGER NOT NULL DEFAULT 0,
	outcome TEXT NOT NULL DEFAULT '',
	fields_json TEXT NOT NULL DEFAULT '',
	accepted INTEGER,
	reject_reason TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_recheck_operations_requested
	ON recheck_operations(requested_at DESC);

CREATE INDEX IF NOT EXISTS idx_recheck_operations_check_requested
	ON recheck_operations(check_id, requested_at DESC);

CREATE TABLE IF NOT EXISTS filesystem_measurements (
	check_id TEXT NOT NULL,
	measured_at TEXT NOT NULL,
	total_bytes INTEGER NOT NULL,
	free_bytes INTEGER NOT NULL,
	available_bytes INTEGER NOT NULL,
	inodes_total INTEGER NOT NULL,
	inodes_free INTEGER NOT NULL,
	PRIMARY KEY (check_id, measured_at)
) WITHOUT ROWID;
`

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("sqlite %s: %w", pragma, err)
		}
	}
	if _, err := db.Exec(schemaSQL + resourceSchema + backupSchemaSQL + deploymentSchemaSQL + operationSchemaSQL + operationRunSchemaSQL + runnerListSchemaSQL + eventSchemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := initProbeStorage(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := addColumn(db, "filesystem_measurements", "shared_space", "TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, err
	}
	if err := addColumn(db, "check_state", "misses", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`UPDATE recheck_operations SET status = 'interrupted' WHERE status = 'running'`); err != nil {
		db.Close()
		return nil, fmt.Errorf("reconcile interrupted rechecks: %w", err)
	}
	return &Store{db: db}, nil
}

// addColumn extends a table from an earlier version.
func addColumn(db *sql.DB, table, name, definition string) error {
	var exists bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)`, table, name).Scan(&exists); err != nil || exists {
		return err
	}
	_, err := db.Exec("ALTER TABLE " + table + " ADD COLUMN " + name + " " + definition)
	return err
}

func (s *Store) Close() error {
	return s.db.Close()
}

func noAnswer(outcome string) bool {
	return outcome == "timeout" || outcome == "read_error" || outcome == "disallowed_address"
}

func isConfirmedOutcome(outcome string) bool {
	switch outcome {
	case "ok", mountNotMounted, "gatus_failed", "unexpected_status", "unexpected_body", "body_too_large", "certificate_error", "job_failed":
		return true
	default:
		return false
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, v)
}

// RecordSample records an observation while enforcing freshness and ordering guarantees:
// - ValidUntil is always MeasuredAt + ValidFor (re-fetching never refreshes ValidUntil).
// - Late samples (MeasuredAt < latest MeasuredAt) never overwrite newer state.
// - Duplicate/re-fetched samples (MeasuredAt == latest MeasuredAt) never refresh state.
// - Source loss (timeout/read_error) preserves last confirmed state and open problems.
// - Only a newer, currently-fresh "ok" sample closes an open problem.
func (s *Store) RecordSample(ctx context.Context, sample Sample) (RecordResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RecordResult{}, err
	}
	defer tx.Rollback()

	result, err := recordSampleTx(ctx, tx, sample)
	if err != nil {
		return RecordResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return RecordResult{}, err
	}
	return result, nil
}

func recordSampleTx(ctx context.Context, tx *sql.Tx, sample Sample) (RecordResult, error) {
	if sample.CheckID == "" || sample.MeasuredAt.IsZero() || sample.ValidFor <= 0 || sample.Outcome == "" {
		return RecordResult{}, fmt.Errorf("invalid sample: check_id, measured_at, valid_for and outcome are required")
	}
	measuredAt := sample.MeasuredAt.UTC()
	receivedAt := sample.ReceivedAt.UTC()
	if receivedAt.IsZero() {
		receivedAt = time.Now().UTC()
	}
	validUntil := measuredAt.Add(sample.ValidFor)

	existing, err := loadCheckStateTx(ctx, tx, sample.CheckID)
	if err != nil {
		return RecordResult{}, err
	}

	if existing != nil && (existing.Target != sample.Target || existing.Source != sample.Source || existing.Revision != sample.Revision) {
		// Measurement identity (target, url, expect) changed under the same check_id:
		// do not inherit history, last confirmed state, or open problems from the previous target.
		existing = nil
	}

	existingInFuture := existing != nil && existing.LatestMeasuredAt.After(receivedAt)
	if existing != nil && !existingInFuture {
		// A retry after a lost runner acknowledgement must not append another row.
		if strings.HasPrefix(sample.Revision, "runner:") && !measuredAt.After(existing.LatestMeasuredAt) {
			return RecordResult{RejectReason: "already_received"}, nil
		}
		// For Gatus-backed samples, a gap stores the poll time in LatestMeasuredAt while
		// real results carry the source timestamp. When recovering from a gap, compare a
		// confirmed Gatus sample against LastConfirmedAt instead of the gap's poll time,
		// accepting equal timestamps so an already-confirmed result clears the gap
		// without renewing ValidUntil.
		if strings.HasPrefix(sample.Revision, "gatus:") && !isConfirmedOutcome(existing.LatestOutcome) && isConfirmedOutcome(sample.Outcome) {
			if !existing.LastConfirmedAt.IsZero() && measuredAt.Before(existing.LastConfirmedAt) {
				if err := insertObservationTx(ctx, tx, sample, measuredAt, receivedAt, validUntil, false, "late_sample"); err != nil {
					return RecordResult{}, err
				}
				return RecordResult{Accepted: false, RejectReason: "late_sample"}, nil
			}
		} else {
			if measuredAt.Before(existing.LatestMeasuredAt) {
				if err := insertObservationTx(ctx, tx, sample, measuredAt, receivedAt, validUntil, false, "late_sample"); err != nil {
					return RecordResult{}, err
				}
				return RecordResult{Accepted: false, RejectReason: "late_sample"}, nil
			}
			if measuredAt.Equal(existing.LatestMeasuredAt) {
				if err := insertObservationTx(ctx, tx, sample, measuredAt, receivedAt, validUntil, false, "duplicate_sample"); err != nil {
					return RecordResult{}, err
				}
				return RecordResult{Accepted: false, RejectReason: "duplicate_sample"}, nil
			}
		}
	}

	next := CheckState{
		CheckID:          sample.CheckID,
		Target:           sample.Target,
		Source:           sample.Source,
		Revision:         sample.Revision,
		LatestMeasuredAt: measuredAt,
		LatestReceivedAt: receivedAt,
		LatestValidUntil: validUntil,
		LatestStatus:     sample.Status,
		LatestOutcome:    sample.Outcome,
		LatestFields:     sample.Fields,
	}
	if existing != nil {
		next.LastConfirmedOutcome = existing.LastConfirmedOutcome
		next.LastConfirmedStatus = existing.LastConfirmedStatus
		next.LastConfirmedAt = existing.LastConfirmedAt
		next.LastConfirmedValidUntil = existing.LastConfirmedValidUntil
		next.ProblemOpen = existing.ProblemOpen
		next.ProblemOutcome = existing.ProblemOutcome
		next.ProblemStatus = existing.ProblemStatus
		next.ProblemOpenedAt = existing.ProblemOpenedAt
		next.ProblemLastSeenAt = existing.ProblemLastSeenAt
	}
	if noAnswer(sample.Outcome) {
		next.Misses = 1
		if existing != nil {
			next.Misses += existing.Misses
		}
	}

	if isConfirmedOutcome(sample.Outcome) {
		next.LastConfirmedOutcome = sample.Outcome
		next.LastConfirmedStatus = sample.Status
		next.LastConfirmedAt = measuredAt
		next.LastConfirmedValidUntil = validUntil

		if sample.Outcome == "ok" {
			// Only a sample that is fresh at receipt (not expired and not from the future)
			// closes an open problem. A future-dated problem_opened_at must not block recovery.
			sampleFreshNow := !measuredAt.After(receivedAt) && receivedAt.Before(validUntil)
			problemInFuture := next.ProblemOpenedAt.After(receivedAt)
			if next.ProblemOpen && sampleFreshNow && (measuredAt.After(next.ProblemOpenedAt) || problemInFuture) {
				next.ProblemOpen = false
				next.ProblemOutcome = ""
				next.ProblemStatus = 0
				next.ProblemOpenedAt = time.Time{}
				next.ProblemLastSeenAt = time.Time{}
			}
		} else {
			if !next.ProblemOpen {
				next.ProblemOpen = true
				next.ProblemOpenedAt = measuredAt
			}
			next.ProblemOutcome = sample.Outcome
			next.ProblemStatus = sample.Status
			next.ProblemLastSeenAt = measuredAt
		}
	}

	if err := upsertCheckStateTx(ctx, tx, next); err != nil {
		return RecordResult{}, err
	}
	if err := insertObservationTx(ctx, tx, sample, measuredAt, receivedAt, validUntil, true, ""); err != nil {
		return RecordResult{}, err
	}

	return RecordResult{Accepted: true}, nil
}

func loadCheckStateTx(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, checkID string) (*CheckState, error) {
	row := q.QueryRowContext(ctx, `
		SELECT check_id, host, installation, service, check_name, source, revision,
			latest_measured_at, latest_received_at, latest_valid_until, latest_status, latest_outcome,
			last_confirmed_outcome, last_confirmed_status, last_confirmed_at, last_confirmed_valid_until,
			problem_open, problem_outcome, problem_status, problem_opened_at, problem_last_seen_at, fields_json, misses
		FROM check_state WHERE check_id = ?`, checkID)
	st, err := scanCheckState(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

func scanCheckState(s interface{ Scan(...any) error }) (CheckState, error) {
	var st CheckState
	var fields string
	var latestMeasured, latestReceived, latestValid string
	var lastConfAt, lastConfValid string
	var probOpen int
	var probOpened, probLastSeen string
	err := s.Scan(
		&st.CheckID, &st.Target.Host, &st.Target.Installation, &st.Target.Service, &st.Target.Check,
		&st.Source, &st.Revision,
		&latestMeasured, &latestReceived, &latestValid, &st.LatestStatus, &st.LatestOutcome,
		&st.LastConfirmedOutcome, &st.LastConfirmedStatus, &lastConfAt, &lastConfValid,
		&probOpen, &st.ProblemOutcome, &st.ProblemStatus, &probOpened, &probLastSeen, &fields, &st.Misses,
	)
	if err != nil {
		return CheckState{}, err
	}
	if err := json.Unmarshal([]byte(fields), &st.LatestFields); err != nil {
		return CheckState{}, err
	}
	if st.LatestMeasuredAt, err = parseTime(latestMeasured); err != nil {
		return CheckState{}, err
	}
	if st.LatestReceivedAt, err = parseTime(latestReceived); err != nil {
		return CheckState{}, err
	}
	if st.LatestValidUntil, err = parseTime(latestValid); err != nil {
		return CheckState{}, err
	}
	if st.LastConfirmedAt, err = parseTime(lastConfAt); err != nil {
		return CheckState{}, err
	}
	if st.LastConfirmedValidUntil, err = parseTime(lastConfValid); err != nil {
		return CheckState{}, err
	}
	st.ProblemOpen = probOpen != 0
	if st.ProblemOpenedAt, err = parseTime(probOpened); err != nil {
		return CheckState{}, err
	}
	if st.ProblemLastSeenAt, err = parseTime(probLastSeen); err != nil {
		return CheckState{}, err
	}
	return st, nil
}

func upsertCheckStateTx(ctx context.Context, tx *sql.Tx, st CheckState) error {
	probOpen := 0
	if st.ProblemOpen {
		probOpen = 1
	}
	fields, _ := json.Marshal(st.LatestFields)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO check_state (
			check_id, host, installation, service, check_name, source, revision,
			latest_measured_at, latest_received_at, latest_valid_until, latest_status, latest_outcome,
			last_confirmed_outcome, last_confirmed_status, last_confirmed_at, last_confirmed_valid_until,
			problem_open, problem_outcome, problem_status, problem_opened_at, problem_last_seen_at, fields_json, misses
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(check_id) DO UPDATE SET
			host=excluded.host,
			installation=excluded.installation,
			service=excluded.service,
			check_name=excluded.check_name,
			source=excluded.source,
			revision=excluded.revision,
			latest_measured_at=excluded.latest_measured_at,
			latest_received_at=excluded.latest_received_at,
			latest_valid_until=excluded.latest_valid_until,
			latest_status=excluded.latest_status,
			latest_outcome=excluded.latest_outcome,
			last_confirmed_outcome=excluded.last_confirmed_outcome,
			last_confirmed_status=excluded.last_confirmed_status,
			last_confirmed_at=excluded.last_confirmed_at,
			last_confirmed_valid_until=excluded.last_confirmed_valid_until,
			problem_open=excluded.problem_open,
			problem_outcome=excluded.problem_outcome,
			problem_status=excluded.problem_status,
			problem_opened_at=excluded.problem_opened_at,
			problem_last_seen_at=excluded.problem_last_seen_at, fields_json=excluded.fields_json,
			misses=excluded.misses`,
		st.CheckID, st.Target.Host, st.Target.Installation, st.Target.Service, st.Target.Check,
		st.Source, st.Revision,
		formatTime(st.LatestMeasuredAt), formatTime(st.LatestReceivedAt), formatTime(st.LatestValidUntil),
		st.LatestStatus, st.LatestOutcome,
		st.LastConfirmedOutcome, st.LastConfirmedStatus, formatTime(st.LastConfirmedAt), formatTime(st.LastConfirmedValidUntil),
		probOpen, st.ProblemOutcome, st.ProblemStatus, formatTime(st.ProblemOpenedAt), formatTime(st.ProblemLastSeenAt), string(fields), st.Misses,
	)
	return err
}

func insertObservationTx(ctx context.Context, tx *sql.Tx, s Sample, measuredAt, receivedAt, validUntil time.Time, accepted bool, reason string) error {
	acc := 0
	if accepted {
		acc = 1
	}
	fields, _ := json.Marshal(s.Fields)
	result, err := tx.ExecContext(ctx, `
		INSERT INTO observations (
			check_id, host, installation, service, check_name, source, revision,
			measured_at, received_at, valid_until, http_status, outcome, accepted, reject_reason, fields_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.CheckID, s.Target.Host, s.Target.Installation, s.Target.Service, s.Target.Check,
		s.Source, s.Revision,
		formatTime(measuredAt), formatTime(receivedAt), formatTime(validUntil),
		s.Status, s.Outcome, acc, reason, string(fields),
	)
	if err != nil {
		return err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	if id%256 == 0 {
		_, err = tx.ExecContext(ctx, `DELETE FROM observations WHERE id > (SELECT preserved FROM probe_history) AND id <= ?`, id-historyLimit)
	}
	if u := s.Filesystem; err == nil && u != nil {
		// A repeated reading keeps the numbers that came first.
		_, err = tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO filesystem_measurements (
				check_id, measured_at, total_bytes, free_bytes, available_bytes, inodes_total, inodes_free, shared_space
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			s.CheckID, formatTime(measuredAt), u.TotalBytes, u.FreeBytes, u.AvailableBytes, u.InodesTotal, u.InodesFree, u.SharedSpace)
	}
	return err
}

// AllStates returns all persisted check states keyed by check_id.
func (s *Store) AllStates(ctx context.Context) (map[string]CheckState, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	filesystems, err := latestFilesystemsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT check_id, host, installation, service, check_name, source, revision,
			latest_measured_at, latest_received_at, latest_valid_until, latest_status, latest_outcome,
			last_confirmed_outcome, last_confirmed_status, last_confirmed_at, last_confirmed_valid_until,
			problem_open, problem_outcome, problem_status, problem_opened_at, problem_last_seen_at, fields_json, misses
		FROM check_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]CheckState)
	for rows.Next() {
		st, err := scanCheckState(rows)
		if err != nil {
			return nil, err
		}
		st.LatestFilesystem = filesystems[st.CheckID]
		out[st.CheckID] = st
	}
	return out, rows.Err()
}

// latestFilesystemsTx returns the numbers behind the latest readings. A reading
// that failed has none, so older numbers never stand in for it.
func latestFilesystemsTx(ctx context.Context, tx *sql.Tx) (map[string]*FilesystemUsage, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT m.check_id, m.total_bytes, m.free_bytes, m.available_bytes, m.inodes_total, m.inodes_free, m.shared_space
		FROM filesystem_measurements m
		JOIN check_state s ON s.check_id = m.check_id AND s.latest_measured_at = m.measured_at
		WHERE s.latest_outcome = 'ok'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]*FilesystemUsage)
	for rows.Next() {
		var id string
		var u FilesystemUsage
		if err := rows.Scan(&id, &u.TotalBytes, &u.FreeBytes, &u.AvailableBytes, &u.InodesTotal, &u.InodesFree, &u.SharedSpace); err != nil {
			return nil, err
		}
		out[id] = &u
	}
	return out, rows.Err()
}

// SessionCapabilities describes what the current authenticated session may do.
type SessionCapabilities struct {
	Actor      string `json:"actor"`
	CanRecheck bool   `json:"can_recheck"`
	CanApply   bool   `json:"can_apply,omitempty"`
	// Declaration says that the panel has a machine declaration to show.
	Declaration bool `json:"declaration,omitempty"`
}

// ScopeOverview is the evaluated health answer for one selected scope at a point in time.
type ScopeOverview struct {
	GeneratedAt time.Time         `json:"generated_at"`
	Scope       ScopeSummary      `json:"scope"`
	Scopes      []ScopeOption     `json:"scopes"`
	Verdict     string            `json:"verdict"` // "healthy", "expected", "degraded", "incomplete", "empty"
	Healthy     bool              `json:"healthy"`
	Counts      OverviewCounts    `json:"counts"`
	Checks      []CheckView       `json:"checks"`
	Unmonitored []UnmonitoredItem `json:"unmonitored"`
	Resources   []ResourceView    `json:"resources"`
	Incidents   []IncidentView    `json:"incidents"`
	Maintenance []MaintenanceView `json:"maintenance"`
	Backups     *BackupsView      `json:"backups,omitempty"`
	Deployments *DeploymentsView  `json:"deployments,omitempty"`

	Capabilities *SessionCapabilities `json:"capabilities,omitempty"`
}

type ScopeSummary struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type ScopeOption struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Required int    `json:"required"`
}

type OverviewCounts struct {
	Required    int `json:"required"`
	Current     int `json:"current"`
	Problems    int `json:"problems"`
	Gaps        int `json:"gaps"`
	Expected    int `json:"expected"`
	Unmonitored int `json:"unmonitored"`
}

type AttemptView struct {
	Fields     map[string]string `json:"fields,omitempty"`
	Outcome    string            `json:"outcome"`
	HTTPStatus int               `json:"http_status,omitempty"`
	MeasuredAt time.Time         `json:"measured_at"`
	ReceivedAt time.Time         `json:"received_at"`
	ValidUntil time.Time         `json:"valid_until"`
	Filesystem *FilesystemUsage  `json:"filesystem,omitempty"`
}

type ConfirmedView struct {
	Outcome    string    `json:"outcome"`
	HTTPStatus int       `json:"http_status,omitempty"`
	MeasuredAt time.Time `json:"measured_at"`
}

type ProblemView struct {
	Outcome    string    `json:"outcome"`
	HTTPStatus int       `json:"http_status,omitempty"`
	OpenedAt   time.Time `json:"opened_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

type CheckView struct {
	Runner        string         `json:"runner,omitempty"`
	ID            string         `json:"id"`
	Target        Target         `json:"target"`
	Source        string         `json:"source"`
	Mount         string         `json:"mount,omitempty"` // set for a reported filesystem
	Gap           *string        `json:"gap"`             // null, "never_observed", "unreachable", "stale", "future"
	Latest        *AttemptView   `json:"latest"`
	LastConfirmed *ConfirmedView `json:"last_confirmed"`
	Problem       *ProblemView   `json:"problem"`

	Resource       string        `json:"resource"`
	Recheckable    bool          `json:"recheckable"`
	Expected       *ExpectedView `json:"expected"`
	NeedsAttention bool          `json:"needs_attention"`

	problemAlarm bool
	gapAlarm     bool
}

func strPtr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// viewCheck describes the stored state of one check at time `now`.
func viewCheck(spec CheckSpec, st CheckState, found bool, now time.Time) *CheckView {
	cv := &CheckView{
		ID:          spec.ID,
		Target:      spec.Target,
		Source:      spec.URL,
		Mount:       spec.mount,
		Resource:    spec.resource,
		Recheckable: !spec.external,
		Runner:      spec.runner,
	}
	if !found || st.Target != spec.Target || st.Source != spec.URL || st.Revision != spec.revision {
		cv.Gap = strPtr("never_observed")
		return cv
	}

	cv.Latest = &AttemptView{
		Fields:     st.LatestFields,
		Outcome:    st.LatestOutcome,
		HTTPStatus: st.LatestStatus,
		MeasuredAt: st.LatestMeasuredAt.UTC(),
		ReceivedAt: st.LatestReceivedAt.UTC(),
		ValidUntil: st.LatestValidUntil.UTC(),
		Filesystem: st.LatestFilesystem,
	}
	if st.LastConfirmedOutcome != "" && !st.LastConfirmedAt.IsZero() {
		cv.LastConfirmed = &ConfirmedView{
			Outcome:    st.LastConfirmedOutcome,
			HTTPStatus: st.LastConfirmedStatus,
			MeasuredAt: st.LastConfirmedAt.UTC(),
		}
	}
	if st.ProblemOpen {
		cv.Problem = &ProblemView{
			Outcome:    st.ProblemOutcome,
			HTTPStatus: st.ProblemStatus,
			OpenedAt:   st.ProblemOpenedAt.UTC(),
			LastSeenAt: st.ProblemLastSeenAt.UTC(),
		}
	}
	switch {
	case holdsThroughMiss(spec, st, now):
	case !isConfirmedOutcome(st.LatestOutcome):
		cv.Gap = strPtr("unreachable")
	case st.LatestMeasuredAt.After(now):
		cv.Gap = strPtr("future")
	case !now.Before(st.LatestValidUntil):
		cv.Gap = strPtr("stale")
	}
	return cv
}

// holdsThroughMiss reports whether a runner's last certain result still counts
// although a newer attempt got no answer. A single lost connection, such as a
// proxy reload, is no outage. The result stops counting when its validity ends.
func holdsThroughMiss(spec CheckSpec, st CheckState, now time.Time) bool {
	return spec.runner != "" && noAnswer(st.LatestOutcome) &&
		!st.LatestMeasuredAt.After(now) && !st.LastConfirmedAt.IsZero() && now.Before(st.LastConfirmedValidUntil)
}

// views describes every configured check at time now.
func (c *PanelConfig) views(states map[string]CheckState, now time.Time) map[string]*CheckView {
	views := make(map[string]*CheckView, len(c.Checks))
	for _, spec := range c.Checks {
		st, found := states[spec.ID]
		views[spec.ID] = viewCheck(spec, st, found, now)
	}
	c.explainExpected(views, now)
	return views
}

// EvaluateScope computes the honest health verdict for a scope at time `now`.
// - Required (N): checks declared in the selected scope.
// - Current (X): checks whose latest attempt is conclusive and unexpired.
// - Gaps: checks without a current result (never_observed, unreachable, stale, future) that nothing explains.
// - Problems: checks with an open confirmed failure (not closed by timeout, expiry, or restart) that nothing explains.
// - Expected: checks whose gap or failure is explained by sleep or maintenance and that need no attention.
// - Unmonitored: declared items outside monitoring; reported separately so they stay visible.
func EvaluateScope(cfg *PanelConfig, scopeID string, states map[string]CheckState, now time.Time) (ScopeOverview, error) {
	now = now.UTC()
	scope, ok := cfg.Scope(scopeID)
	if !ok {
		return ScopeOverview{}, fmt.Errorf("unknown scope %q", scopeID)
	}

	options := make([]ScopeOption, 0, len(cfg.Scopes))
	for _, s := range cfg.Scopes {
		options = append(options, ScopeOption{ID: s.ID, Label: s.Name, Required: len(s.Checks)})
	}

	overview := ScopeOverview{
		GeneratedAt: now,
		Scope:       ScopeSummary{ID: scope.ID, Label: scope.Name},
		Scopes:      options,
		Checks:      make([]CheckView, 0, len(scope.Checks)),
		Unmonitored: append([]UnmonitoredItem{}, scope.Unmonitored...),
	}

	// Dependencies can lead outside the scope, so every check gets a view.
	views := cfg.views(states, now)

	counts := &overview.Counts
	for _, cid := range scope.Checks {
		cv := views[cid]
		if cv.Gap == nil {
			counts.Current++
		}
		if cv.problemAlarm {
			counts.Problems++
		}
		if cv.gapAlarm {
			counts.Gaps++
		}
		if cv.Expected != nil && !cv.NeedsAttention {
			counts.Expected++
		}
		overview.Checks = append(overview.Checks, *cv)
	}
	counts.Required = len(scope.Checks)
	counts.Unmonitored = len(overview.Unmonitored)

	switch {
	case counts.Required == 0:
		overview.Verdict = "empty"
	case counts.Problems > 0:
		overview.Verdict = "degraded"
	case counts.Gaps > 0:
		overview.Verdict = "incomplete"
	case counts.Expected > 0:
		// Nothing needs attention, but not everything is confirmed to work.
		overview.Verdict = "expected"
	default:
		overview.Verdict = "healthy"
		overview.Healthy = true
	}

	cfg.addImpact(&overview, scope, views, now)
	return overview, nil
}

// RecheckOperation records one persisted on-demand check request and its result.
type RecheckOperation struct {
	ID           string            `json:"id"`
	CheckID      string            `json:"check_id"`
	Target       Target            `json:"target"`
	Source       string            `json:"source"`
	Revision     string            `json:"revision"`
	Initiator    string            `json:"initiator"`
	Status       string            `json:"status"` // "running", "completed", "interrupted"
	RequestedAt  time.Time         `json:"requested_at"`
	FinishedAt   *time.Time        `json:"finished_at,omitempty"`
	MeasuredAt   *time.Time        `json:"measured_at,omitempty"`
	ReceivedAt   *time.Time        `json:"received_at,omitempty"`
	ValidUntil   *time.Time        `json:"valid_until,omitempty"`
	HTTPStatus   int               `json:"http_status,omitempty"`
	Outcome      string            `json:"outcome,omitempty"`
	Fields       map[string]string `json:"fields,omitempty"`
	Accepted     *bool             `json:"accepted,omitempty"`
	RejectReason string            `json:"reject_reason,omitempty"`
}

func formatTimePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return formatTime(*t)
}

func parseTimePtr(v string) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	t, err := parseTime(v)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *Store) CreateRecheckOperation(ctx context.Context, op RecheckOperation) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO recheck_operations (
			id, check_id, host, installation, service, check_name, source, revision,
			initiator, status, requested_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		op.ID, op.CheckID, op.Target.Host, op.Target.Installation, op.Target.Service, op.Target.Check,
		op.Source, op.Revision, op.Initiator, op.Status, formatTime(op.RequestedAt),
	)
	return err
}

func (s *Store) CompleteRecheckOperation(ctx context.Context, op RecheckOperation) error {
	var fieldsJSON string
	if len(op.Fields) > 0 {
		raw, err := json.Marshal(op.Fields)
		if err != nil {
			return err
		}
		fieldsJSON = string(raw)
	}
	var accepted sql.NullInt64
	if op.Accepted != nil {
		accepted.Valid = true
		if *op.Accepted {
			accepted.Int64 = 1
		}
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE recheck_operations
		SET status = ?, finished_at = ?, measured_at = ?, received_at = ?, valid_until = ?,
			http_status = ?, outcome = ?, fields_json = ?, accepted = ?, reject_reason = ?
		WHERE id = ?`,
		op.Status, formatTimePtr(op.FinishedAt), formatTimePtr(op.MeasuredAt),
		formatTimePtr(op.ReceivedAt), formatTimePtr(op.ValidUntil),
		op.HTTPStatus, op.Outcome, fieldsJSON, accepted, op.RejectReason, op.ID,
	)
	return err
}

func (s *Store) GetRecheckOperation(ctx context.Context, id string) (*RecheckOperation, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, check_id, host, installation, service, check_name, source, revision,
			initiator, status, requested_at, finished_at, measured_at, received_at, valid_until,
			http_status, outcome, fields_json, accepted, reject_reason
		FROM recheck_operations WHERE id = ?`, id)
	op, err := scanRecheckOperation(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

func (s *Store) ListRecheckOperations(ctx context.Context, checkID string, limit int) ([]RecheckOperation, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	var rows *sql.Rows
	var err error
	if checkID != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, check_id, host, installation, service, check_name, source, revision,
				initiator, status, requested_at, finished_at, measured_at, received_at, valid_until,
				http_status, outcome, fields_json, accepted, reject_reason
			FROM recheck_operations
			WHERE check_id = ?
			ORDER BY requested_at DESC, rowid DESC
			LIMIT ?`, checkID, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, check_id, host, installation, service, check_name, source, revision,
				initiator, status, requested_at, finished_at, measured_at, received_at, valid_until,
				http_status, outcome, fields_json, accepted, reject_reason
			FROM recheck_operations
			ORDER BY requested_at DESC, rowid DESC
			LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]RecheckOperation, 0)
	for rows.Next() {
		op, err := scanRecheckOperation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

func scanRecheckOperation(s interface{ Scan(...any) error }) (RecheckOperation, error) {
	var op RecheckOperation
	var requestedAt, finishedAt, measuredAt, receivedAt, validUntil string
	var fieldsJSON string
	var accepted sql.NullInt64
	err := s.Scan(
		&op.ID, &op.CheckID, &op.Target.Host, &op.Target.Installation, &op.Target.Service, &op.Target.Check,
		&op.Source, &op.Revision, &op.Initiator, &op.Status, &requestedAt, &finishedAt,
		&measuredAt, &receivedAt, &validUntil, &op.HTTPStatus, &op.Outcome, &fieldsJSON, &accepted, &op.RejectReason,
	)
	if err != nil {
		return RecheckOperation{}, err
	}
	if op.RequestedAt, err = parseTime(requestedAt); err != nil {
		return RecheckOperation{}, err
	}
	if op.FinishedAt, err = parseTimePtr(finishedAt); err != nil {
		return RecheckOperation{}, err
	}
	if op.MeasuredAt, err = parseTimePtr(measuredAt); err != nil {
		return RecheckOperation{}, err
	}
	if op.ReceivedAt, err = parseTimePtr(receivedAt); err != nil {
		return RecheckOperation{}, err
	}
	if op.ValidUntil, err = parseTimePtr(validUntil); err != nil {
		return RecheckOperation{}, err
	}
	if fieldsJSON != "" {
		var fields map[string]string
		if err := json.Unmarshal([]byte(fieldsJSON), &fields); err != nil {
			return RecheckOperation{}, err
		}
		op.Fields = fields
	}
	if accepted.Valid {
		v := accepted.Int64 != 0
		op.Accepted = &v
	}
	return op, nil
}
