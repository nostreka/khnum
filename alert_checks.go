package main

import (
	"context"
	"log"
	"maps"
	"slices"
	"strings"
)

// Conditions inspect only the current response. Lists never enter samples,
// the database or the batch sent to the panel.
type condition struct {
	Status []string `json:"status,omitempty"`
	Lists  []string `json:"lists,omitempty"`
	Empty  []string `json:"empty,omitempty"`
}

func (c *condition) matches(doc map[string]any) bool {
	if c == nil {
		return true
	}
	if doc == nil {
		return false
	}
	if len(c.Status) > 0 {
		status, ok := doc["status"].(string)
		if !ok || !slices.Contains(c.Status, status) {
			return false
		}
	}
	for _, k := range c.Lists {
		if _, ok := doc[k].([]any); !ok {
			return false
		}
	}
	for _, k := range c.Empty {
		if items, ok := doc[k].([]any); !ok || len(items) > 0 {
			return false
		}
	}
	return true
}

func (r alertRule) group() string {
	if r.Gate != "" {
		return r.Gate
	}
	return r.Check
}

func (a *alerts) dependent(id string) bool {
	for _, r := range a.Rules {
		if r.Check == id && r.Gate != "" {
			return true
		}
	}
	return false
}

type reading struct {
	sample Sample
	doc    map[string]any
}

func (a *alerts) measure(ctx context.Context, s *Scheduler, c CheckSpec) reading {
	var v reading
	policy := s.cfg.ProbePolicyFor(c)
	policy.bearerFile = a.Auth[c.URL]
	for _, r := range a.Rules {
		if r.Check == c.ID && r.Require != nil || r.group() == c.ID && r.When != nil {
			policy.document = &v.doc
			break
		}
	}
	v.sample = probeSample(ctx, c, policy)
	if ctx.Err() == nil {
		if _, err := s.store.RecordSample(ctx, v.sample); err != nil {
			log.Printf("record sample %q: %v", c.ID, err)
		}
	}
	return v
}

func fieldsText(fields map[string]string) string {
	lines := make([]string, 0, len(fields))
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		lines = append(lines, key+": "+fields[key])
	}
	return strings.Join(lines, "\n")
}

func (a *alerts) cycle(ctx context.Context, s *Scheduler, root CheckSpec) {
	first := a.measure(ctx, s, root)
	results := map[string]reading{root.ID: first}
	for _, r := range a.Rules {
		if r.group() != root.ID {
			continue
		}
		blocked := r.Paused || (r.Gate != "" || r.When != nil) && (first.sample.Outcome != "ok" || !r.When.matches(first.doc))
		v, found := results[r.Check]
		if !blocked && !found {
			c, _ := s.cfg.Check(r.Check)
			v = a.measure(ctx, s, c)
			results[r.Check] = v
		}
		if ctx.Err() != nil {
			return
		}
		err := a.update(ctx, r, func(state *alertState) (string, error) {
			if blocked {
				state.Blocked = true
				return "", nil
			}
			state.Detail = fieldsText(v.sample.Fields)
			reason := v.sample.Outcome
			if reason == "ok" {
				reason = ""
				if !r.Require.matches(v.doc) {
					reason = "condition failed"
				}
			}
			return state.observe(r, v.sample.MeasuredAt, reason), nil
		})
		if err != nil {
			log.Printf("record alert %q: %v", r.ID, err)
		}
	}
}
