package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	eventInterval  = 5 * time.Second
	eventRetention = 90 * 24 * time.Hour
	maxEventDelay  = 10 * time.Minute
)

// EventsSpec sends every event to one webhook. The address can carry a secret,
// so it stays in a file like the key that signs the body.
type EventsSpec struct {
	URLFile    string `json:"url_file"`
	SecretFile string `json:"secret_file,omitempty"`
}

// Event says that a proposal or the followed machine has a new state. A
// repeated delivery carries the same ID.
type Event struct {
	ID       string        `json:"id"`
	Type     string        `json:"type"` // proposal or machine
	At       time.Time     `json:"at"`
	Proposal *proposal     `json:"proposal,omitempty"`
	Machine  *followStatus `json:"machine,omitempty"`
}

const eventSchemaSQL = `
CREATE TABLE IF NOT EXISTS events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	subject TEXT NOT NULL,
	state TEXT NOT NULL,
	at TEXT NOT NULL,
	body TEXT NOT NULL,
	pending INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_events_subject ON events(subject, seq);
`

// recordEvent saves an event only when the state of its subject has changed.
func (s *Store) recordEvent(ctx context.Context, subject, state string, e Event, pending bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var last string
	err = tx.QueryRowContext(ctx, `SELECT state FROM events WHERE subject = ? ORDER BY seq DESC LIMIT 1`, subject).Scan(&last)
	if err == nil && last == state {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if e.ID, err = generateOperationID(); err != nil {
		return err
	}
	body, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO events (subject, state, at, body, pending) VALUES (?, ?, ?, ?, ?)`,
		subject, state, formatTime(e.At), string(body), pending); err != nil {
		return err
	}
	// The newest event of a subject is also its last known state.
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE at < ? AND seq NOT IN (SELECT max(seq) FROM events GROUP BY subject)`,
		formatTime(e.At.Add(-eventRetention))); err != nil {
		return err
	}
	return tx.Commit()
}

// events returns the oldest events after a position and the position to go on from.
func (s *Store) events(ctx context.Context, after int64, limit int, pendingOnly bool) ([]json.RawMessage, int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT seq, body FROM events WHERE seq > ? AND (pending OR NOT ?) ORDER BY seq LIMIT ?`, after, pendingOnly, limit)
	if err != nil {
		return nil, after, err
	}
	defer rows.Close()
	list := []json.RawMessage{}
	for rows.Next() {
		var body string
		if err := rows.Scan(&after, &body); err != nil {
			return nil, after, err
		}
		list = append(list, json.RawMessage(body))
	}
	return list, after, rows.Err()
}

type eventWatcher struct {
	spec   *DeclarationSpec
	hook   *EventsSpec // nil when agents only read the list
	store  *Store
	dir    string // state of khnum follow
	logger *log.Logger
	now    func() time.Time

	seen    string
	retryAt time.Time
	delay   time.Duration
}

func (w *eventWatcher) Run(ctx context.Context) {
	ticker := time.NewTicker(eventInterval)
	defer ticker.Stop()
	for {
		if err := w.once(ctx); err != nil && ctx.Err() == nil {
			w.logger.Printf("events: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *eventWatcher) once(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return errors.Join(w.observe(ctx), w.deliver(ctx))
}

func (w *eventWatcher) observe(ctx context.Context) error {
	refs, err := w.spec.git(ctx, nil, "", "for-each-ref", "--format=%(objectname) %(refname)", w.spec.ref(), w.spec.pullPrefix(), "refs/notes/khnum-review")
	if err != nil {
		return err
	}
	machine := w.spec.followed(w.dir)
	state := machine.eventState()
	if refs+state == w.seen {
		return nil
	}
	at := w.now().UTC()
	tip, err := w.spec.tip(ctx)
	if err != nil {
		return err
	}
	pulls, err := w.spec.pulls(ctx, -1)
	if err != nil {
		return err
	}
	slices.Reverse(pulls) // oldest first
	for _, pull := range pulls {
		p := proposal{declarationPull: pull}
		if p.InBranch, err = w.spec.contains(ctx, tip, pull.Revision); err != nil {
			return err
		}
		if err := w.store.recordEvent(ctx, "proposal "+p.Revision, fmt.Sprintf("%s %t", p.Review, p.InBranch),
			Event{Type: "proposal", At: at, Proposal: &p}, w.hook != nil); err != nil {
			return err
		}
	}
	if state != "" {
		if err := w.store.recordEvent(ctx, "machine "+machine.Machine, state, Event{Type: "machine", At: at, Machine: machine}, w.hook != nil); err != nil {
			return err
		}
	}
	w.seen = refs + state
	return nil
}

// eventState leaves out what changes without a new result, such as the time of
// the last look. It is empty while a change is being applied.
func (s *followStatus) eventState() string {
	if s == nil {
		return ""
	}
	if s.Problem != "" {
		return "problem " + s.Problem
	}
	var b strings.Builder
	for _, r := range s.Roles {
		if r.State == "pending" {
			return ""
		}
		scope := r.Scope
		if r.State == "in_place" {
			scope = ""
		}
		fmt.Fprintf(&b, "%q\n", []string{r.Role, r.State, r.Health, r.Attempt, scope, strings.Join(r.Reasons, "\n")})
	}
	return b.String()
}

// deliver sends events in order and marks each one after the receiver took it,
// so a lost answer repeats an event and never skips one.
func (w *eventWatcher) deliver(ctx context.Context) error {
	if w.hook == nil || w.now().Before(w.retryAt) {
		return nil
	}
	for {
		list, seq, err := w.store.events(ctx, 0, 1, true)
		if err != nil || len(list) == 0 {
			return err
		}
		if err := w.hook.send(ctx, list[0]); err != nil {
			w.delay = min(max(2*w.delay, eventInterval), maxEventDelay)
			w.retryAt = w.now().Add(w.delay)
			return fmt.Errorf("send: %w, next attempt in %s", err, w.delay)
		}
		w.delay, w.retryAt = 0, time.Time{}
		if _, err := w.store.db.ExecContext(ctx, `UPDATE events SET pending = 0 WHERE seq = ?`, seq); err != nil {
			return err
		}
	}
}

func (e *EventsSpec) send(ctx context.Context, body []byte) error {
	address, err := loadCLIToken(e.URLFile)
	if err != nil {
		return errors.New("cannot read url_file")
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname())) {
		return errors.New("url_file must hold an https address or a loopback http address")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return errors.New("url_file holds an invalid address")
	}
	req.Header.Set("Content-Type", "application/json")
	if e.SecretFile != "" {
		secret, err := os.ReadFile(e.SecretFile)
		if err != nil || len(bytes.TrimSpace(secret)) == 0 {
			return errors.New("cannot read secret_file")
		}
		mac := hmac.New(sha256.New, bytes.TrimSpace(secret))
		mac.Write(body)
		req.Header.Set("X-Khnum-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		// The outer error repeats the address.
		var outer *url.Error
		if errors.As(err, &outer) {
			err = outer.Err
		}
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the receiver answered HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := s.authenticate(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	after, limit := int64(0), 100
	for key, values := range r.URL.Query() {
		n, err := strconv.ParseInt(values[0], 10, 64)
		switch {
		case err == nil && key == "after" && n >= 0:
			after = n
		case err == nil && key == "limit" && n >= 1 && n <= 100:
			limit = int(n)
		default:
			writeJSONError(w, http.StatusBadRequest, "expected after as a position and limit between 1 and 100")
			return
		}
	}
	list, next, err := s.store.events(r.Context(), after, limit, false)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not read events")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": list, "next": next})
}
