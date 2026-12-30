package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

const historyLimit = 100_000
const batchLimit = 64

// Keep pre-upgrade history intact. The runner uses its dedicated observations
// table as a bounded outbox, with one durable high-water mark.
func initProbeStorage(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var installed int
	if err = tx.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='probe_history'`).Scan(&installed); err != nil {
		return err
	}
	if installed == 0 {
		_, err = tx.Exec(`
 ALTER TABLE observations ADD COLUMN fields_json TEXT NOT NULL DEFAULT 'null';
 ALTER TABLE check_state ADD COLUMN fields_json TEXT NOT NULL DEFAULT 'null';
 CREATE TABLE probe_history (preserved INTEGER NOT NULL, delivered INTEGER NOT NULL);
 INSERT INTO probe_history SELECT COALESCE(MAX(id),0),0 FROM observations;`)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

type probeBatch struct {
	Runner   string        `json:"runner"`
	Revision string        `json:"revision"`
	Results  []probeResult `json:"results"`
}

type probeResult struct {
	ID         string            `json:"id"`
	Definition string            `json:"definition"`
	Measured   time.Time         `json:"measured_at"`
	Outcome    string            `json:"outcome"`
	Status     int               `json:"http_status,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
}

func (r *runner) forward(ctx context.Context, g *generation) (bool, error) {
	rows, err := r.store.db.QueryContext(ctx, `
 SELECT id, check_id, revision, measured_at, outcome, http_status, fields_json
 FROM observations WHERE id > (SELECT delivered FROM probe_history) AND accepted=1
 ORDER BY id LIMIT ?`, batchLimit)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	batch := probeBatch{Runner: g.list.Runner, Revision: g.list.Revision}
	var last int64
	count := 0
	for rows.Next() {
		count++
		var item probeResult
		var measured, fields string
		if err := rows.Scan(&last, &item.ID, &item.Definition, &measured, &item.Outcome, &item.Status, &fields); err != nil {
			return false, err
		}
		// Retired targets stay in local history, never send them as new probes.
		if spec, ok := g.cfg.Check(item.ID); !ok || spec.revision != item.Definition {
			continue
		}
		item.Measured, err = parseTime(measured)
		if err != nil {
			return false, err
		}
		// After a clock correction, keep future readings local so the panel
		// can accept the rest of the batch and the cursor can advance.
		if item.Measured.After(time.Now()) {
			continue
		}
		if err = json.Unmarshal([]byte(fields), &item.Fields); err != nil {
			return false, err
		}
		batch.Results = append(batch.Results, item)
	}
	if err = rows.Err(); err != nil || count == 0 {
		return false, err
	}
	if len(batch.Results) > 0 {
		data, err := json.Marshal(batch)
		if err != nil {
			return false, err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", r.origin+"/api/probes/v1", bytes.NewReader(data))
		if err != nil {
			return false, err
		}
		req.Header.Set("Authorization", "Bearer "+r.token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", r.origin)
		client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err != nil {
			return false, err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return false, fmt.Errorf("panel returned HTTP %d", resp.StatusCode)
		}
	}
	_, err = r.store.db.ExecContext(ctx, `UPDATE probe_history SET delivered=?`, last)
	return count == batchLimit, err
}

type probeReceiver struct {
	cfg                     *PanelConfig
	token, runner, revision string
}

func (p *probeReceiver) handle(store *Store, now func() time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !tokenEqual(r.Header.Get("Authorization"), "Bearer "+p.token) {
			writeJSONError(w, 401, "runner token required")
			return
		}
		var batch probeBatch
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
		d.DisallowUnknownFields()
		if d.Decode(&batch) != nil || d.Decode(new(any)) != io.EOF || len(batch.Results) == 0 || len(batch.Results) > batchLimit {
			writeJSONError(w, 400, "invalid result batch")
			return
		}
		if batch.Runner != p.runner || batch.Revision != p.revision {
			writeJSONError(w, 409, "runner or revision mismatch")
			return
		}
		received := now().UTC()
		var samples []Sample
		for _, item := range batch.Results {
			spec, ok := p.cfg.Check(item.ID)
			if !ok || spec.runner != p.runner || spec.revision != item.Definition || !item.valid(spec, received) {
				writeJSONError(w, 409, "unexpected probe or result")
				return
			}
			samples = append(samples, Sample{
				CheckID: spec.ID, Target: spec.Target, Revision: spec.revision, Source: spec.URL,
				ValidFor: spec.validForDur, MeasuredAt: item.Measured, ReceivedAt: received,
				Outcome: item.Outcome, Status: item.Status, Fields: item.Fields,
			})
		}
		for _, s := range samples {
			if _, err := store.RecordSample(r.Context(), s); err != nil {
				writeJSONError(w, 500, "cannot record result")
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (i probeResult) valid(c CheckSpec, now time.Time) bool {
	if i.Measured.IsZero() || i.Measured.After(now) {
		return false
	}
	for key, v := range i.Fields {
		if !slices.Contains(c.ResponseFields, key) || len(v) > maxFieldValueLength {
			return false
		}
	}
	tcp := isTCP(c.URL)
	if i.Status != 0 && (tcp || i.Status < 100 || i.Status > 999) {
		return false
	}
	switch i.Outcome {
	case "ok":
		return tcp || statusAccepted(c.Statuses, i.Status)
	case "unexpected_status":
		return i.Status != 0 && !statusAccepted(c.Statuses, i.Status)
	case "unexpected_body", "body_too_large":
		return !tcp && statusAccepted(c.Statuses, i.Status)
	case "timeout", "read_error", "disallowed_address":
		return true
	}
	return false
}
