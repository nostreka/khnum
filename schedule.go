package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"time"
)

var scopeDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Trusted local input, independent of the branch and its writers.
type schedule struct {
	Machine   string                       `json:"machine"`
	Windows   []interval                   `json:"windows"`
	Approvers map[string]string            `json:"approvers"` // actor -> current grant ID
	Decisions map[string]scheduledDecision `json:"decisions"` // by full scope digest
}

type interval struct {
	From  time.Time `json:"from"`
	Until time.Time `json:"until"`
}

type scheduledDecision struct {
	Action   string `json:"action"`
	ID       string `json:"id"`
	Actor    string `json:"actor"`
	Grant    string `json:"grant"`
	Revision string `json:"revision"`
	interval
}

func (i interval) valid() bool { return !i.From.IsZero() && i.From.Before(i.Until) }

func (f *follower) readSchedule(machine string) (schedule, error) {
	var s schedule
	if f.schedulePath == "" {
		return s, nil
	}
	file, err := os.Open(f.schedulePath)
	if err != nil {
		return s, err
	}
	defer file.Close()
	dec := json.NewDecoder(file)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	if s.Machine != machine || dec.Decode(new(any)) != io.EOF {
		return s, fmt.Errorf("expected one schedule for %q", machine)
	}
	for _, w := range s.Windows {
		if !w.valid() {
			return s, fmt.Errorf("invalid maintenance window for %q", machine)
		}
	}
	for scope, d := range s.Decisions {
		if !scopeDigest.MatchString(scope) {
			return s, fmt.Errorf("invalid decision scope %q", scope)
		}
		switch d.Action {
		case "hold", "reject", "cancel":
		case "approve", "apply_now":
			if !attemptID.MatchString(d.ID) || d.Actor == "" || d.Grant == "" || d.Revision == "" || !d.valid() {
				return s, fmt.Errorf("incomplete approval for %s", scope)
			}
		default:
			return s, fmt.Errorf("unknown decision for %s", scope)
		}
	}
	return s, nil
}

type startPermission struct {
	now      time.Time
	inWindow bool
	grant    string
	approval *planApproval
}

func (s schedule) permission(p *machinePlan, d scopePolicy, a *attempt, attempts []attempt, now time.Time) (startPermission, []string) {
	auth := startPermission{now: now, grant: "root", inWindow: slices.ContainsFunc(s.Windows, func(w interval) bool { return !now.Before(w.From) && now.Before(w.Until) })}
	decision, ok := s.Decisions[d.Scope]
	if ok {
		switch decision.Action {
		case "hold", "reject", "cancel":
			return auth, []string{decision.Action}
		}
		auth.grant = s.Approvers[decision.Actor]
		if auth.grant != decision.Grant {
			return auth, []string{"approval_revoked"}
		}
		if slices.ContainsFunc(attempts, func(old attempt) bool { return old.ID == decision.ID }) {
			return auth, []string{"approval_used"}
		}
		if now.Before(decision.From) || !now.Before(decision.Until) {
			return auth, []string{"approval_outside_interval"}
		}
		a.ApprovedRevision = decision.Revision
		a.Actor, a.ID, a.Now = decision.Actor, decision.ID, decision.Action == "apply_now"
		auth.approval = &planApproval{
			Context:     operationContext{Operation: decision.ID, Installation: p.Installation, TargetID: d.Role, Actor: decision.Actor, Permissions: decision.Grant},
			ScopeDigest: d.Scope, Revision: decision.Revision, From: decision.From, Until: decision.Until, ApplyNow: a.Now,
		}
	}
	var reasons []string
	if d.Window && !auth.inWindow && !a.Now {
		reasons = append(reasons, "window")
	}
	if d.Approval && !ok {
		reasons = append(reasons, "approval")
	}
	return auth, reasons
}
