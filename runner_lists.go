package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RunnerSpec declares a runner that sends its own probe list to the panel.
// The panel shows its results and never runs its probes.
type RunnerSpec struct {
	Name      string `json:"name"`
	Label     string `json:"label,omitempty"` // name of its scope in the panel
	TokenFile string `json:"token_file"`
}

const (
	maxProbeRequest     = 4 << 20
	runnerListSchemaSQL = `CREATE TABLE IF NOT EXISTS runner_lists (runner TEXT PRIMARY KEY, list TEXT NOT NULL);`
)

// probeInbox receives lists and results from runners. A new list rebuilds the
// panel configuration and replaces it as a whole.
type probeInbox struct {
	data   []byte            // the trusted panel configuration
	fixed  *probeList        // list from -probe-list, which no runner can replace
	tokens map[string]string // by runner

	mu    sync.Mutex
	lists map[string]*probeList // sent by runners
	srv   *Server
}

func newProbeInbox(data []byte, listPath, tokenPath string) (*probeInbox, *PanelConfig, error) {
	if (listPath == "") != (tokenPath == "") {
		return nil, nil, errors.New("both -probe-list and -probe-token-file are required")
	}
	in := &probeInbox{data: data, tokens: map[string]string{}, lists: map[string]*probeList{}}
	files := map[string]string{}
	if listPath != "" {
		var err error
		if in.fixed, err = readProbeList(listPath); err != nil {
			return nil, nil, err
		}
		files[in.fixed.Runner] = tokenPath
	}
	cfg, err := in.build(nil)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range cfg.Runners {
		if files[r.Name] != "" {
			return nil, nil, fmt.Errorf("runner %q has a list from -probe-list and cannot send one", r.Name)
		}
		files[r.Name] = r.TokenFile
	}
	for name, path := range files {
		token, err := loadCLIToken(path)
		if err != nil {
			return nil, nil, err
		}
		for _, other := range in.tokens {
			if token == other {
				return nil, nil, errors.New("runners require distinct tokens")
			}
		}
		in.tokens[name] = token
	}
	return in, cfg, nil
}

// build parses the configuration with every known list, taking changed instead
// of the current list of the same runner.
func (in *probeInbox) build(changed *probeList) (*PanelConfig, error) {
	var lists []*probeList
	if in.fixed != nil {
		lists = append(lists, in.fixed)
	}
	for name, list := range in.lists {
		if changed == nil || name != changed.Runner {
			lists = append(lists, list)
		}
	}
	if changed != nil {
		lists = append(lists, changed)
	}
	return parsePanelConfig(in.data, lists...)
}

// restore brings back the lists received before a restart. One that no longer
// fits the configuration is left out until its runner sends it again.
func (in *probeInbox) restore(ctx context.Context, store *Store, cfg *PanelConfig) (*PanelConfig, error) {
	for _, r := range cfg.Runners {
		data, err := store.runnerList(ctx, r.Name)
		if err != nil {
			return nil, err
		}
		if data == nil {
			continue
		}
		list, err := parseProbeList(data)
		if err == nil {
			var next *PanelConfig
			if next, err = in.build(list); err == nil {
				in.lists[r.Name], cfg = list, next
			}
		}
		if err != nil {
			log.Printf("saved list of runner %q: %v", r.Name, err)
		}
	}
	return cfg, nil
}

func (in *probeInbox) attach(srv *Server) {
	if len(in.tokens) == 0 {
		return
	}
	in.srv = srv
	srv.mux.HandleFunc("POST /api/probes/v1", in.handleResults)
	srv.mux.HandleFunc("PUT /api/probes/v1/list", in.handleList)
}

func (in *probeInbox) sender(r *http.Request) string {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	for name, want := range in.tokens {
		if tokenEqual(token, want) {
			return name
		}
	}
	return ""
}

func (in *probeInbox) handleList(w http.ResponseWriter, r *http.Request) {
	name := in.sender(r)
	if name == "" {
		writeJSONError(w, 401, "runner token required")
		return
	}
	if in.fixed != nil && name == in.fixed.Runner {
		writeJSONError(w, 403, "the panel reads the list of this runner from a file")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxProbeRequest))
	if err != nil {
		writeJSONError(w, 400, "invalid probe list")
		return
	}
	list, err := parseProbeList(data)
	if err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}
	if list.Runner != name {
		writeJSONError(w, 403, "the token belongs to another runner")
		return
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	cfg, err := in.build(list)
	if err != nil {
		writeJSONError(w, 422, err.Error())
		return
	}
	if err := in.srv.store.saveRunnerList(r.Context(), name, data); err != nil {
		writeJSONError(w, 500, "cannot save the list")
		return
	}
	in.lists[name] = list
	in.srv.cfg.Store(cfg)
	w.WriteHeader(http.StatusNoContent)
}

func (in *probeInbox) handleResults(w http.ResponseWriter, r *http.Request) {
	name := in.sender(r)
	if name == "" {
		writeJSONError(w, 401, "runner token required")
		return
	}
	var batch probeBatch
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxProbeRequest))
	d.DisallowUnknownFields()
	if d.Decode(&batch) != nil || d.Decode(new(any)) != io.EOF || len(batch.Results) == 0 || len(batch.Results) > batchLimit {
		writeJSONError(w, 400, "invalid result batch")
		return
	}
	cfg := in.srv.config()
	revision, known := cfg.runnerRevisions[name]
	if batch.Runner != name || !known || batch.Revision != revision {
		writeJSONError(w, 409, "runner or revision mismatch")
		return
	}
	received := in.srv.now().UTC()
	var samples []Sample
	for _, item := range batch.Results {
		spec, ok := cfg.Check(item.ID)
		if !ok || spec.runner != name || spec.revision != item.Definition || !item.valid(spec, received) {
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
		if _, err := in.srv.store.RecordSample(r.Context(), s); err != nil {
			writeJSONError(w, 500, "cannot record result")
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Store) saveRunnerList(ctx context.Context, runner string, data []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO runner_lists VALUES (?,?)`, runner, string(data))
	return err
}

func (s *Store) runnerList(ctx context.Context, runner string) ([]byte, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT list FROM runner_lists WHERE runner=?`, runner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var data []byte
	if rows.Next() {
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
	}
	return data, rows.Err()
}

// errPanelMismatch means that the panel has another list than the runner.
var errPanelMismatch = errors.New("the panel has another probe list")

// post sends one request to the panel and returns the status of its answer.
func (r *runner) post(ctx context.Context, method, path string, data []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.origin+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", r.origin)
	client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// sendList offers the loaded list to the panel. A panel that keeps its own copy
// of the list, or predates this request, refuses it for good.
func (r *runner) sendList(ctx context.Context, g *generation) error {
	status, err := r.post(ctx, http.MethodPut, "/api/probes/v1/list", g.data)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusNoContent, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
		return nil
	}
	return fmt.Errorf("send probe list: panel returned HTTP %d", status)
}
