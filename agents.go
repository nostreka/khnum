package main

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
)

// AgentSpec gives one program its own access. Every agent can read what a
// signed-in person can. None can commit to the accepted branch, sign in as
// somebody or reach the configuration of Khnum.
type AgentSpec struct {
	ID        string `json:"id"`
	TokenFile string `json:"token_file"`
	Recheck   bool   `json:"recheck,omitempty"`
	// Propose lists the machines whose changes the agent may send for review.
	Propose []string `json:"propose,omitempty"`
}

var agentID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func (c *PanelConfig) validateAgents() error {
	seen := map[string]bool{}
	for i, a := range c.Agents {
		if !agentID.MatchString(a.ID) || a.TokenFile == "" {
			return fmt.Errorf("agents[%d]: token_file and an id of lowercase letters, digits and dashes are required", i)
		}
		if seen[a.ID] {
			return fmt.Errorf("agents[%d]: id %q is listed more than once", i, a.ID)
		}
		seen[a.ID] = true
		if len(a.Propose) > 0 && c.Declaration == nil {
			return fmt.Errorf("agents[%d]: propose needs a declaration", i)
		}
	}
	return nil
}

// agent finds who a token belongs to. Files are read each time, so removing or
// replacing one works at once. A token shared by two agents identifies neither.
func (s *Server) agent(r *http.Request) *AgentSpec {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	agents := s.config().Agents
	var found *AgentSpec
	for i := range agents {
		raw, err := os.ReadFile(agents[i].TokenFile)
		if err != nil || !tokenEqual(token, strings.TrimSpace(string(raw))) {
			continue
		}
		if found != nil {
			return nil
		}
		found = &agents[i]
	}
	return found
}

func (a *AgentSpec) principal() Principal {
	return Principal{Actor: "agent:" + a.ID, CanRecheck: a.Recheck, CanEdit: len(a.Propose) > 0, agent: a}
}

func (p Principal) canEdit(machine string) bool {
	return p.CanEdit && (p.agent == nil || slices.Contains(p.agent.Propose, machine))
}
