package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func (l *followLab) schedule(s schedule) {
	l.Helper()
	l.schedulePath = filepath.Join(l.state.dir, "schedule.json")
	data, err := json.Marshal(s)
	must(l.T, err)
	must(l.T, os.WriteFile(l.schedulePath, data, 0600))
}

func openInterval() interval {
	now := time.Now()
	return interval{now.Add(-time.Hour), now.Add(time.Hour)}
}

func TestFollowWindow(t *testing.T) {
	l := newFollowLab(t)
	l.policy.RequireWindow = true
	l.push("one", "first")
	scope := l.follow("waiting", "", 0).Scope
	s := schedule{Machine: "lab", Windows: []interval{openInterval()}}
	for _, action := range []string{"hold", "reject", "cancel"} {
		s.Decisions = map[string]scheduledDecision{scope: {Action: action}}
		l.schedule(s)
		if r := l.follow("waiting", "", 0); r.Reasons[0] != action {
			t.Fatal(r)
		}
	}
	s.Decisions = nil
	l.schedule(s)
	// The window closes while the final plan is being read.
	plans := 0
	l.planned = func() {
		plans++
		if plans == 2 {
			l.schedule(schedule{Machine: "lab"})
		}
	}
	l.follow("waiting", "", 0)
	if plans < 2 {
		t.Fatal("did not recheck")
	}
	l.schedule(s)
	l.follow("in_place", "one", 1)
}

func TestFollowWindowZone(t *testing.T) {
	l := newFollowLab(t)
	l.schedulePath = filepath.Join(l.state.dir, "schedule.json")
	for _, bad := range []string{
		`{"machine":"lab","windows":[{"from":"2026-03-01T10:00:00","until":"2026-03-01T11:00:00Z"}]}`,
		`{"machine":"lab","windows":[{"from":"2026-03-01T10:00:00Z","until":"2026-03-01T11:00:00+02:00"}]}`,
		`{"machine":"other"}`, `{"machine":"lab","decision":{}}`,
	} {
		must(t, os.WriteFile(l.schedulePath, []byte(bad), 0600))
		if _, err := l.readSchedule("lab"); err == nil {
			t.Fatal(bad)
		}
	}
	must(t, os.WriteFile(l.schedulePath, []byte(`{"machine":"lab","windows":[{"from":"2026-03-01T10:00:00+02:00","until":"2026-03-01T11:00:00+02:00"}]}`), 0600))
	s, err := l.readSchedule("lab")
	must(t, err)
	for hour, want := range map[int]bool{7: false, 8: true, 9: false} {
		_, reasons := s.permission(nil, scopePolicy{Window: true}, &attempt{}, nil, time.Date(2026, 3, 1, hour, 0, 0, 0, time.UTC))
		if (len(reasons) == 0) != want {
			t.Fatal(hour, reasons)
		}
	}
}

func TestFollowApproval(t *testing.T) {
	l := newFollowLab(t)
	l.policy.RequireWindow, l.policy.RequireApproval = true, true
	revision := l.push("one", "first")
	scope := l.follow("waiting", "", 0).Scope
	d := scheduledDecision{Action: "approve", Actor: "ann", Grant: "v1", ID: "once", Revision: revision, interval: openInterval()}
	s := schedule{Machine: "lab", Approvers: map[string]string{"ann": "v1"}, Decisions: map[string]scheduledDecision{scope: d}}
	l.schedule(s)
	if r := l.follow("waiting", "", 0); len(r.Reasons) != 1 || r.Reasons[0] != "window" {
		t.Fatal(r)
	}
	d.Action = "apply_now"
	s.Decisions[scope] = d
	l.schedule(s)
	plans := 0
	l.planned = func() {
		plans++
		if plans == 2 {
			s.Approvers["ann"] = "v2"
			l.schedule(s)
		}
	}
	if r := l.follow("waiting", "", 0); r.Reasons[0] != "approval_revoked" {
		t.Fatal(r)
	}
	d.Grant = "v2"
	s.Decisions[scope] = d
	l.schedule(s)
	l.push("two", "different plan")
	l.follow("waiting", "", 0)
	latest := l.push("one", "same effect")
	l.check = func(string) error { return errors.New("validation failed") }
	r := l.follow("waiting", "", 1)
	if r.Reasons[0] != "approval_used" {
		t.Fatal(r)
	}
	a, err := readAttempt(l.state.dir, "once")
	must(t, err)
	if !a.Now || a.Actor != "ann" || a.ApprovedRevision != revision || a.Revision != latest || a.Effect != "not_written" {
		t.Fatal(a)
	}
	// Reopen the journal as a new process would.
	l.state.close()
	l.state, err = lockTarget(l.state.dir)
	must(t, err)
	defer l.state.close()
	l.status = followStatus{}
	l.check = nil
	l.follow("waiting", "", 1)
	d.ID = "second"
	s.Decisions[scope] = d
	l.schedule(s)
	l.follow("in_place", "one", 2)
}

// A still-open window must not override a cancellation at the last check.
func TestFollowCancellationBeforeStart(t *testing.T) {
	l := newFollowLab(t)
	l.policy.RequireWindow = true
	l.push("one", "first")
	scope := l.follow("waiting", "", 0).Scope
	s := schedule{Machine: "lab", Windows: []interval{openInterval()}}
	l.schedule(s)
	plans := 0
	l.planned = func() {
		plans++
		if plans == 2 {
			s.Decisions = map[string]scheduledDecision{scope: {Action: "cancel"}}
			l.schedule(s)
		}
	}
	if r := l.follow("waiting", "", 0); r.Reasons[0] != "cancel" {
		t.Fatal(r)
	}
}

func TestFollowInterruptedApproval(t *testing.T) {
	l := newFollowLab(t)
	l.policy.RequireApproval = true
	revision := l.push("one", "first")
	scope := l.follow("waiting", "", 0).Scope
	d := scheduledDecision{Action: "approve", Actor: "ann", Grant: "v1", ID: "once", Revision: revision, interval: openInterval()}
	d.Until = time.Now().Add(-time.Minute)
	s := schedule{Machine: "lab", Approvers: map[string]string{"ann": "v1"}, Decisions: map[string]scheduledDecision{scope: d}}
	l.schedule(s)
	if r := l.follow("waiting", "", 0); r.Reasons[0] != "approval_outside_interval" {
		t.Fatal(r)
	}
	d.interval = openInterval()
	s.Decisions[scope] = d
	l.schedule(s)
	// Simulate a crash after the durable claim but before any write.
	a := attempt{ID: d.ID, Actor: d.Actor, Revision: revision, Installation: "one", Machine: "lab", Role: "test_file", Scope: scope, Left: []string{l.file}}
	must(t, l.state.begin(&a))
	if r := l.follow("waiting", "", 1); r.Reasons[0] != "approval_used" || r.Effect != "not_written" {
		t.Fatal(r)
	}
}
