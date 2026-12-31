package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// A rule ID identifies one incident stream across list revisions.
type alertRule struct {
	ID                string     `json:"id"`
	Description       string     `json:"description,omitempty"` // what a message says about it
	Check             string     `json:"check,omitempty"`
	SignalFile        string     `json:"signal_token_file,omitempty"`
	Silence           string     `json:"silence,omitempty"`
	Failures          int        `json:"failures"`
	Successes         int        `json:"successes"`
	Reminder          string     `json:"reminder,omitempty"`
	Resolve           bool       `json:"resolve,omitempty"`
	Paused            bool       `json:"paused,omitempty"`
	Gate              string     `json:"gate,omitempty"`
	When              *condition `json:"when,omitempty"`
	Require           *condition `json:"require,omitempty"`
	silence, reminder time.Duration
}

type alertState struct {
	Started, Last, Sent time.Time
	Bad, Good           int
	Open, Blocked       bool
	Reason              string
	Detail              string // response fields behind the reason
	Reported            string // outcome of the signal at Last, empty before it was kept
}

type alerts struct {
	Email  *EmailSpec        `json:"email,omitempty"`
	Listen string            `json:"listen,omitempty"`
	Rules  []alertRule       `json:"rules"`
	Auth   map[string]string `json:"bearer_files,omitempty"`
	db     *sql.DB
	store  *Store
	cfg    atomic.Pointer[PanelConfig] // checks of the loaded list
	tokens map[string]string
	now    func() time.Time
	send   func(context.Context, EmailSpec, string, string) error

	// Only the delivery loop touches the shared SMTP retry timer.
	retryAt    time.Time
	retryDelay time.Duration
}

const recovered = "recovered"

const alertSchema = `
CREATE TABLE IF NOT EXISTS alert_state (rule TEXT PRIMARY KEY, state TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS alert_queue (
 id INTEGER PRIMARY KEY AUTOINCREMENT, rule TEXT NOT NULL, kind TEXT NOT NULL, at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS alert_pending ON alert_queue(rule,id);`

func initAlertStorage(db *sql.DB) error {
	if _, err := db.Exec(alertSchema); err != nil {
		return err
	}
	return addColumn(db, "alert_queue", "detail", "TEXT NOT NULL DEFAULT ''")
}

func (a *alerts) key(r alertRule) string {
	if a.Email == nil {
		return "compare/" + r.ID
	}
	return "mail/" + r.ID
}

// Persist the counters, replay watermark and pending mail in one transaction.
// Never hold the database connection while talking to SMTP.
func (a *alerts) update(ctx context.Context, r alertRule, change func(*alertState) (string, error)) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	key := a.key(r)
	var data []byte
	var s alertState
	err = tx.QueryRowContext(ctx, "SELECT state FROM alert_state WHERE rule=?", key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		s.Started = a.now()
	} else if err != nil {
		return err
	} else if err = json.Unmarshal(data, &s); err != nil {
		return err
	}
	before := s
	// Both modes consume the same signal stream. A mode switch must not
	// make an old request valid again or restart the silence clock.
	if r.silence > 0 {
		var other alertState
		otherKey := "compare/" + r.ID
		if a.Email == nil {
			otherKey = "mail/" + r.ID
		}
		var raw []byte
		err = tx.QueryRowContext(ctx, "SELECT state FROM alert_state WHERE rule=?", otherKey).Scan(&raw)
		if err == nil {
			if err = json.Unmarshal(raw, &other); err != nil {
				return err
			}
			if other.Last.After(s.Last) {
				s.Last, s.Reported = other.Last, other.Reported
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	// A new signal can win the race with the timer after a long restart.
	overdue := s.expire(r, a.now())
	kind, err := change(&s)
	if err != nil {
		return err
	}
	for _, event := range []string{overdue, kind} {
		if event == "" {
			continue
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO alert_queue(rule,kind,at,detail) VALUES (?,?,?,?)", key, event, a.now().UTC().Format(time.RFC3339Nano), s.Detail); err != nil {
			return err
		}
	}
	if data == nil || s != before {
		data, err = json.Marshal(s)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO alert_state VALUES (?,?)", key, string(data)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *alertState) expire(r alertRule, now time.Time) string {
	if r.silence == 0 || r.Paused {
		return ""
	}
	since := s.Last
	if since.IsZero() {
		since = s.Started
	}
	if now.Sub(since) < r.silence {
		return ""
	}
	s.Good = 0
	s.Reason = "no signal"
	if s.Open {
		return ""
	}
	s.Open = true
	s.Sent = time.Time{}
	return s.Reason
}

func (s *alertState) observe(r alertRule, at time.Time, reason string) string {
	s.Last = at
	s.Blocked = false
	if r.Paused {
		return ""
	}
	if reason != "" {
		s.Reason = reason
		s.Good = 0
		s.Bad++
		if s.Bad >= r.Failures && !s.Open {
			s.Open = true
			s.Sent = time.Time{}
			return reason
		}
	} else {
		s.Bad = 0
		s.Good++
		if s.Open && s.Good >= r.Successes {
			s.Open = false
			if r.Resolve {
				return recovered
			}
		}
	}
	return ""
}

func (a *alerts) signal(ctx context.Context, id string, at time.Time, success bool) error {
	for _, r := range a.Rules {
		if r.ID == id && r.SignalFile != "" {
			// First, so a sender repeats a report that could not be kept. A replay
			// is no newer than the last one and changes nothing.
			if err := a.recordSignal(ctx, id, at, signalOutcome(success)); err != nil {
				return err
			}
			return a.update(ctx, r, func(s *alertState) (string, error) {
				if !at.After(s.Last) || a.now().Sub(at) >= r.silence {
					return "", errSignalReplay
				}
				s.Reported = signalOutcome(success)
				reason := "failed"
				if success {
					reason = ""
				}
				return s.observe(r, at, reason), nil
			})
		}
	}
	return errSignalReplay
}

func signalOutcome(success bool) string {
	if success {
		return "ok"
	}
	return "job_failed"
}

// recordSignal keeps a job's report as the result of the check that shows it.
func (a *alerts) recordSignal(ctx context.Context, id string, at time.Time, outcome string) error {
	cfg := a.cfg.Load()
	if cfg == nil {
		return nil
	}
	for _, c := range cfg.Checks {
		if c.URL != "signal:"+id {
			continue
		}
		if _, err := a.store.RecordSample(ctx, Sample{CheckID: c.ID, Target: c.Target, Source: c.URL, Revision: c.revision,
			MeasuredAt: at, ReceivedAt: a.now(), ValidFor: c.validForDur, Outcome: outcome}); err != nil {
			return err
		}
	}
	return nil
}

// follow shows signals under the checks of a newly loaded list, starting with
// the last report of each job.
func (a *alerts) follow(ctx context.Context, cfg *PanelConfig) error {
	a.cfg.Store(cfg)
	for _, r := range a.Rules {
		if r.SignalFile == "" {
			continue
		}
		var last alertState
		if err := a.update(ctx, r, func(s *alertState) (string, error) { last = *s; return "", nil }); err != nil {
			return err
		}
		if last.Reported != "" {
			if err := a.recordSignal(ctx, r.ID, last.Last, last.Reported); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *alerts) tick(ctx context.Context, r alertRule) error {
	now := a.now()
	key := a.key(r)
	var blocked bool
	var reminder, detail string
	err := a.update(ctx, r, func(s *alertState) (string, error) {
		detail = s.Detail
		blocked = s.Blocked || r.Paused
		if blocked {
			return "", nil
		}
		if r.reminder > 0 && s.Open && !s.Sent.IsZero() && now.Sub(s.Sent) >= r.reminder {
			reminder = "reminder: " + s.Reason
		}
		return "", nil
	})
	if err != nil || blocked {
		return err
	}
	if a.Email != nil && now.Before(a.retryAt) {
		return nil
	}
	var id int64
	var kind, at string
	err = a.db.QueryRowContext(ctx, "SELECT id,kind,at,detail FROM alert_queue WHERE rule=? ORDER BY id LIMIT 1", key).Scan(&id, &kind, &at, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		if reminder == "" {
			return nil
		}
		kind = reminder
		at = now.UTC().Format(time.RFC3339Nano)
	} else if err != nil {
		return err
	}
	subject := fmt.Sprintf("Khnum: %s (%s)", r.ID, kind)
	if a.Email != nil {
		if err = a.send(ctx, *a.Email, subject, r.message(kind, subject, at, detail)); err != nil {
			a.retryDelay = min(30*time.Minute, max(time.Minute, 2*a.retryDelay))
			a.retryAt = a.now().Add(a.retryDelay)
			return fmt.Errorf("retry mail in %s: %w", a.retryDelay, err)
		}
		a.retryAt = time.Time{}
		a.retryDelay = 0
	} else {
		log.Printf("comparison %q at %s", subject, at)
	}
	return a.ack(context.WithoutCancel(ctx), key, id)
}

func (r alertRule) message(kind, subject, at, detail string) string {
	body := subject + "\n" + at + "\n"
	if detail != "" {
		body += "\n" + detail + "\n"
	}
	if r.Description != "" && kind != recovered {
		body += "\n" + r.Description + "\n"
	}
	return body
}

func (a *alerts) ack(ctx context.Context, key string, id int64) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM alert_queue WHERE id=? AND rule=?", id, key); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE alert_state SET state=json_set(state,'$.Sent',?) WHERE rule=?`, a.now().UTC().Format(time.RFC3339Nano), key); err != nil {
		return err
	}
	return tx.Commit()
}
