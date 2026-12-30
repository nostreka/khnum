package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"
)

// Pointers keep a failed measurement distinct from an idle machine.
type ResourceReading struct {
	State    string   `json:"state,omitempty"`
	CPU      *float64 `json:"cpu_percent,omitempty"`
	RAMUsed  *uint64  `json:"ram_used_bytes,omitempty"`
	RAMTotal *uint64  `json:"ram_total_bytes,omitempty"`
	Received *uint64  `json:"received_bytes,omitempty"`
	Sent     *uint64  `json:"sent_bytes,omitempty"`
	Uptime   *uint64  `json:"uptime_seconds,omitempty"`
	Boot     string   `json:"boot,omitempty"`
}

func (r ResourceReading) valid() bool {
	switch r.State {
	case "sleeping", "stopped":
		return r == (ResourceReading{State: r.State})
	case "", "running":
	default:
		return false
	}
	return len(r.Boot) <= 256 && (r.CPU == nil || *r.CPU >= 0 && *r.CPU <= 100) &&
		(r.RAMUsed == nil && r.RAMTotal == nil || r.RAMUsed != nil && r.RAMTotal != nil && *r.RAMTotal > 0 && *r.RAMUsed <= *r.RAMTotal)
}

const resourceSchema = `
CREATE TABLE IF NOT EXISTS resource_latest (
 host TEXT NOT NULL, installation TEXT NOT NULL, measured INTEGER NOT NULL,
 reading BLOB NOT NULL, numbers BLOB NOT NULL,
 PRIMARY KEY(host, installation)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS resource_hourly (
 host TEXT NOT NULL, installation TEXT NOT NULL, hour INTEGER NOT NULL,
 metric TEXT NOT NULL, total REAL NOT NULL, samples INTEGER NOT NULL,
 PRIMARY KEY(host, installation, hour, metric)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS resource_expiry ON resource_hourly(hour);
`

const resourceRetention = 30 * 24 * time.Hour

type resourcePoint struct {
	At     time.Time          `json:"at"`
	Values map[string]float64 `json:"values"`
}

type resourceView struct {
	Now        time.Time          `json:"now"`
	MeasuredAt time.Time          `json:"measured_at"`
	ValidUntil time.Time          `json:"valid_until"`
	State      string             `json:"state"`
	Uptime     *uint64            `json:"uptime_seconds,omitempty"`
	RAMTotal   *uint64            `json:"ram_total_bytes,omitempty"`
	Values     map[string]float64 `json:"values"`
	Hourly     []resourcePoint    `json:"hourly"`
}

// Only the latest counters are needed. Fold each accepted measurement into
// its UTC hour once, under the same transaction as the mount observations.
func recordResources(ctx context.Context, tx *sql.Tx, samples []Sample, r ResourceReading) error {
	s := samples[0]
	at, host, install := s.MeasuredAt, s.Target.Host, s.Target.Installation
	if at.After(s.ReceivedAt) || !at.After(s.ReceivedAt.Add(-resourceRetention)) {
		return nil
	}
	var previous int64
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT measured,reading FROM resource_latest WHERE host=? AND installation=?`, host, install).Scan(&previous, &raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	values := map[string]float64{}
	if r.State == "" {
		r.State = "running"
	}
	if r.CPU != nil {
		values["cpu"] = *r.CPU
	}
	if r.RAMUsed != nil {
		values["ram"] = float64(*r.RAMUsed)
	}
	for _, sample := range samples {
		if sample.Filesystem != nil && r.State == "running" {
			values[sample.Target.Check] = float64(sample.Filesystem.AvailableBytes)
		}
	}
	// After a backward clock correction, recover like the disk checks.
	// A future reading is neither an ordering barrier nor a rate baseline.
	baseline := time.Unix(0, previous)
	if err == nil && !baseline.After(s.ReceivedAt) {
		elapsed := at.Sub(baseline)
		if elapsed <= 0 {
			return nil
		}
		var old ResourceReading
		if err := json.Unmarshal(raw, &old); err != nil {
			return err
		}
		if elapsed < s.ValidFor && r.Boot != "" && old.Boot == r.Boot && (old.Uptime == nil || r.Uptime == nil || *r.Uptime >= *old.Uptime) {
			rate := func(key string, before, after *uint64) {
				if before != nil && after != nil && *after >= *before {
					values[key] = float64(*after-*before) / elapsed.Seconds()
				}
			}
			rate("rx", old.Received, r.Received)
			rate("tx", old.Sent, r.Sent)
		}
	}
	reading, err := json.Marshal(r)
	if err != nil {
		return err
	}
	numbers, err := json.Marshal(values)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO resource_latest(host,installation,measured,reading,numbers) VALUES(?,?,?,?,?)`, host, install, at.UnixNano(), reading, numbers)
	if err != nil {
		return err
	}
	for key, value := range values {
		_, err = tx.ExecContext(ctx, `INSERT INTO resource_hourly(host,installation,hour,metric,total,samples) VALUES(?,?,?,?,?,1)
 ON CONFLICT(host,installation,hour,metric) DO UPDATE SET total=total+excluded.total,samples=samples+1`, host, install, at.Truncate(time.Hour).Unix(), key, value)
		if err != nil {
			return err
		}
	}
	return nil
}

// latestResources returns the last counters of a machine without its history,
// or nil when it has not reported within the retention.
func (s *Store) latestResources(ctx context.Context, f FilesystemsSpec, now time.Time) (time.Time, *ResourceReading, error) {
	var at int64
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT measured,reading FROM resource_latest WHERE host=? AND installation=? AND measured>? AND measured<=?`,
		f.Host, f.Installation, now.Add(-resourceRetention).UnixNano(), now.UnixNano()).Scan(&at, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil, nil
	}
	if err != nil {
		return time.Time{}, nil, err
	}
	var r ResourceReading
	if err := json.Unmarshal(raw, &r); err != nil {
		return time.Time{}, nil, err
	}
	return time.Unix(0, at).UTC(), &r, nil
}

func (s *Store) resources(ctx context.Context, f FilesystemsSpec, now time.Time) (*resourceView, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cutoff := now.Add(-resourceRetention)
	var at int64
	var reading, numbers []byte
	err = tx.QueryRowContext(ctx, `SELECT measured,reading,numbers FROM resource_latest WHERE host=? AND installation=? AND measured>? AND measured<=?`, f.Host, f.Installation, cutoff.UnixNano(), now.UnixNano()).Scan(&at, &reading, &numbers)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r ResourceReading
	if err = json.Unmarshal(reading, &r); err != nil {
		return nil, err
	}
	v := &resourceView{Now: now, MeasuredAt: time.Unix(0, at).UTC(), State: r.State, Uptime: r.Uptime, RAMTotal: r.RAMTotal, Hourly: []resourcePoint{}}
	v.ValidUntil = v.MeasuredAt.Add(f.checks[0].validForDur)
	if err = json.Unmarshal(numbers, &v.Values); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT hour,metric,total/samples FROM resource_hourly WHERE host=? AND installation=? AND hour>? AND hour<=? ORDER BY hour`, f.Host, f.Installation, cutoff.Unix(), now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var hour int64
		var key string
		var value float64
		if err = rows.Scan(&hour, &key, &value); err != nil {
			return nil, err
		}
		if len(v.Hourly) == 0 || v.Hourly[len(v.Hourly)-1].At.Unix() != hour {
			v.Hourly = append(v.Hourly, resourcePoint{At: time.Unix(hour, 0).UTC(), Values: map[string]float64{}})
		}
		v.Hourly[len(v.Hourly)-1].Values[key] = value
	}
	return v, rows.Err()
}

// canReadMetrics accepts any signed-in caller and the metrics token. That token
// opens the two metrics addresses only. Its file is read for every request, so
// replacing or removing it works at once.
func (s *Server) canReadMetrics(r *http.Request) bool {
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && s.config().MetricsTokenFile != "" {
		raw, err := os.ReadFile(s.config().MetricsTokenFile)
		if err == nil && tokenEqual(token, strings.TrimSpace(string(raw))) {
			return true
		}
	}
	_, ok := s.authenticate(r)
	return ok
}

// machineView is the last report of one machine. A machine that has not
// reported within the retention has no measured_at and no numbers.
type machineView struct {
	Host         string           `json:"host"`
	Installation string           `json:"installation"`
	Name         string           `json:"name,omitempty"`
	Sleeps       string           `json:"sleeps,omitempty"`
	State        string           `json:"state,omitempty"`
	MeasuredAt   *time.Time       `json:"measured_at,omitempty"`
	ValidUntil   *time.Time       `json:"valid_until,omitempty"`
	CPU          *float64         `json:"cpu_percent,omitempty"`
	RAMUsed      *uint64          `json:"ram_used_bytes,omitempty"`
	RAMTotal     *uint64          `json:"ram_total_bytes,omitempty"`
	Uptime       *uint64          `json:"uptime_seconds,omitempty"`
	Filesystems  []filesystemView `json:"filesystems"`
}

// filesystemView has no numbers when the last report could not measure the mount.
type filesystemView struct {
	Mount      string           `json:"mount"`
	MeasuredAt *time.Time       `json:"measured_at,omitempty"`
	Usage      *FilesystemUsage `json:"usage,omitempty"`
}

func (s *Server) handleMachines(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, 405, "method not allowed")
		return
	}
	if !s.canReadMetrics(r) {
		writeJSONError(w, 401, "authentication required")
		return
	}
	now := s.now().UTC()
	states, err := s.store.AllStates(r.Context())
	if err != nil {
		writeJSONError(w, 500, "could not read machines")
		return
	}
	cfg := s.config()
	machines := make([]machineView, 0, len(cfg.Filesystems))
	for _, f := range cfg.Filesystems {
		m := machineView{Host: f.Host, Installation: f.Installation, Filesystems: []filesystemView{}}
		if res := cfg.resources[f.Host]; res != nil {
			m.Name, m.Sleeps = res.Name, res.Sleeps
		}
		at, reading, err := s.store.latestResources(r.Context(), f, now)
		if err != nil {
			writeJSONError(w, 500, "could not read machines")
			return
		}
		if reading != nil {
			until := at.Add(f.checks[0].validForDur)
			m.State, m.MeasuredAt, m.ValidUntil = reading.State, &at, &until
			m.CPU, m.RAMUsed, m.RAMTotal, m.Uptime = reading.CPU, reading.RAMUsed, reading.RAMTotal, reading.Uptime
		}
		for _, spec := range f.checks {
			view := filesystemView{Mount: spec.mount}
			if st, ok := states[spec.ID]; ok && !st.LatestMeasuredAt.After(now) {
				measured := st.LatestMeasuredAt
				view.MeasuredAt, view.Usage = &measured, st.LatestFilesystem
			}
			m.Filesystems = append(m.Filesystems, view)
		}
		machines = append(machines, m)
	}
	writeJSON(w, 200, map[string]any{"now": now, "machines": machines})
}

func (s *Server) handleResources(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, 405, "method not allowed")
		return
	}
	if !s.canReadMetrics(r) {
		writeJSONError(w, 401, "authentication required")
		return
	}
	for _, f := range s.config().Filesystems {
		if f.Host != r.URL.Query().Get("host") {
			continue
		}
		history, err := s.store.resources(r.Context(), f, s.now().UTC())
		if err != nil {
			writeJSONError(w, 500, "could not read resource history")
			return
		}
		if history == nil {
			writeJSON(w, 200, struct{}{})
			return
		}
		writeJSON(w, 200, history)
		return
	}
	writeJSONError(w, 404, "unknown machine")
}

// Expire raw disk observations independently of the hourly sums. Use receipt
// time for the audit log so even a sender with a bad clock ages out.
func (s *Store) pruneResources(ctx context.Context, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cutoff := now.Add(-resourceRetention)
	if _, err = tx.ExecContext(ctx, `DELETE FROM resource_hourly WHERE hour <= ?`, cutoff.Unix()); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM resource_latest WHERE measured <= ?`, cutoff.UnixNano()); err != nil {
		return err
	}
	yesterday := formatTime(now.Add(-24 * time.Hour).Truncate(time.Second))
	if _, err = tx.ExecContext(ctx, `DELETE FROM observations WHERE id > (SELECT preserved FROM probe_history) AND source LIKE 'filesystem:%' AND received_at < ?`, yesterday); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM filesystem_measurements AS m WHERE NOT EXISTS (
 SELECT 1 FROM observations o WHERE o.check_id=m.check_id AND o.measured_at=m.measured_at)
 AND NOT EXISTS (SELECT 1 FROM check_state c WHERE c.check_id=m.check_id AND c.latest_measured_at=m.measured_at) `); err != nil {
		return err
	}
	return tx.Commit()
}
