package main

import (
	"net/http"
	"strings"
	"time"
)

// checkReading is one check for programs that show or act on its result.
type checkReading struct {
	ID         string            `json:"id"`
	Name       string            `json:"name,omitempty"` // of the resource
	Resource   string            `json:"resource"`
	Runner     string            `json:"runner,omitempty"`
	Source     string            `json:"source"`
	State      string            `json:"state"` // "ok", "failing", "unknown" or "expected"
	Outcome    string            `json:"outcome,omitempty"`
	HTTPStatus int               `json:"http_status,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
	MeasuredAt *time.Time        `json:"measured_at,omitempty"`
	ValidUntil *time.Time        `json:"valid_until,omitempty"` // of the result behind the state
}

// readingState is "unknown" without a current result, whatever the last one
// said. A probe that got no answer for longer than its validity is failing.
func readingState(v *CheckView) string {
	switch {
	case v.Expected != nil && !v.NeedsAttention:
		return "expected"
	case v.Gap == nil && v.Problem == nil:
		return "ok"
	case v.Gap == nil:
		return "failing"
	case *v.Gap == "unreachable" && !strings.HasPrefix(v.Latest.Outcome, "gatus_"):
		return "failing"
	}
	return "unknown"
}

func (s *Server) handleChecks(w http.ResponseWriter, r *http.Request) {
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
		writeJSONError(w, 500, "could not read checks")
		return
	}
	cfg := s.config()
	views := cfg.views(states, now)
	checks := make([]checkReading, 0, len(cfg.Checks))
	for _, spec := range cfg.Checks {
		if spec.mount != "" { // machines carry their mounts
			continue
		}
		v := views[spec.ID]
		reading := checkReading{ID: spec.ID, Resource: spec.resource, Runner: spec.runner, Source: spec.URL,
			Name: cfg.resources[spec.resource].Name, State: readingState(v)}
		if v.Latest != nil {
			reading.Outcome, reading.HTTPStatus, reading.Fields = v.Latest.Outcome, v.Latest.HTTPStatus, v.Latest.Fields
			reading.MeasuredAt, reading.ValidUntil = &v.Latest.MeasuredAt, &v.Latest.ValidUntil
			if holdsThroughMiss(spec, states[spec.ID], now) {
				until := states[spec.ID].LastConfirmedValidUntil
				reading.ValidUntil = &until
			}
		}
		checks = append(checks, reading)
	}
	writeJSON(w, 200, map[string]any{"now": now, "checks": checks})
}
