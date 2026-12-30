package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

// DeploymentsSpec declares one read-only list of deployed units to poll.
type DeploymentsSpec struct {
	FeedSpec
	Names map[string]string `json:"names,omitempty"`
}

// DeployedUnit is what the deployer says about one active unit: the version it
// was told to run, the version it started and what it last saw of the containers.
type DeployedUnit struct {
	Deployment string    `json:"deployment"`
	Unit       string    `json:"unit"`
	Target     string    `json:"target"`
	ChosenSHA  string    `json:"chosen_sha"`
	ChosenAt   time.Time `json:"chosen_at"` // zero for a frozen unit, whose choice has no known time
	RunningSHA string    `json:"running_sha"`
	Pending    bool      `json:"pending"` // the chosen version changes this unit and does not run yet
	Frozen     bool      `json:"frozen"`
	Failed     bool      `json:"failed"` // the latest operation on the unit failed
	Health     string    `json:"health"`
	HealthAt   time.Time `json:"health_at"`
}

func (u DeployedUnit) id() string { return u.Deployment + "/" + u.Unit }

// ReadDeploymentList decodes the list. An incomplete one yields nothing, so it
// can neither hide a unit nor make one look healthy.
func ReadDeploymentList(data []byte) (time.Time, []DeployedUnit, error) {
	var doc struct {
		ObservedAt  time.Time `json:"observed_at"`
		Deployments []struct {
			Deployment string    `json:"deployment"`
			DesiredAt  time.Time `json:"desired_at"`
			Units      []struct {
				Unit          string `json:"unit"`
				Target        string `json:"target"`
				State         string `json:"state"`
				DesiredSHA    string `json:"desired_sha"`
				LiveSHA       string `json:"live_sha"`
				RevisionDrift bool   `json:"revision_drift"`
				Frozen        bool   `json:"frozen"`
				CurrentHealth struct {
					Status     string    `json:"status"`
					ObservedAt time.Time `json:"observed_at"`
				} `json:"current_health"`
			} `json:"units"`
		} `json:"deployments"`
		Problems []struct {
			Code       string `json:"code"`
			Deployment string `json:"deployment"`
			Resource   string `json:"resource"`
		} `json:"problems"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return time.Time{}, nil, fmt.Errorf("invalid deployment list")
	}
	failed := map[string]bool{}
	for _, p := range doc.Problems {
		if unit, ok := strings.CutPrefix(p.Resource, "unit/"); ok && p.Code == "operation_failed" {
			failed[p.Deployment+"/"+unit] = true
		}
	}
	seen := map[string]bool{}
	var units []DeployedUnit
	for _, d := range doc.Deployments {
		for _, row := range d.Units {
			if row.State == "retired" {
				continue
			}
			u := DeployedUnit{Deployment: d.Deployment, Unit: row.Unit, Target: row.Target,
				ChosenSHA: row.DesiredSHA, ChosenAt: d.DesiredAt, RunningSHA: row.LiveSHA,
				Pending: row.RevisionDrift || row.LiveSHA == "", Frozen: row.Frozen,
				Health: row.CurrentHealth.Status, HealthAt: row.CurrentHealth.ObservedAt}
			if u.Frozen {
				u.ChosenAt = time.Time{}
			}
			u.Failed = failed[u.id()]
			if u.Deployment == "" || u.Unit == "" || u.Target == "" || row.State == "" || seen[u.id()] {
				return time.Time{}, nil, fmt.Errorf("incomplete or duplicate unit")
			}
			seen[u.id()] = true
			units = append(units, u)
		}
	}
	if doc.ObservedAt.IsZero() || len(units) == 0 {
		return time.Time{}, nil, fmt.Errorf("deployment list has no observed_at or no units")
	}
	return doc.ObservedAt.UTC(), units, nil
}

// Unit states. "degraded" needs attention and "unknown" is a gap. A failed or
// unfinished delivery is no outage while the previous version works.
const (
	unitDegraded = "degraded"
	unitUnknown  = "unknown"
	unitFailed   = "failed"
	unitPending  = "pending"
	unitOK       = "ok"
)

var unitRank = map[string]int{unitDegraded: 0, unitUnknown: 1, unitFailed: 2, unitPending: 3, unitOK: 4}

func (u DeployedUnit) state() string {
	switch {
	case u.RunningSHA != "" && u.Health == "degraded":
		return unitDegraded
	case u.RunningSHA != "" && u.Health != "healthy":
		return unitUnknown
	case u.Failed:
		return unitFailed
	case u.Pending:
		return unitPending
	default:
		return unitOK
	}
}

// DeploymentsView keeps the chosen version, the started version and the state
// of the containers apart. Whether people can use the service is what the
// checks of Resource say, never this list.
type DeploymentsView struct {
	ReadAt     *time.Time           `json:"read_at"`
	ObservedAt *time.Time           `json:"observed_at"`
	Unknown    bool                 `json:"unknown"` // the latest read failed or the list is old
	Error      string               `json:"error,omitempty"`
	Units      []DeploymentUnitView `json:"units"`
}

type DeploymentUnitView struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Machine         string     `json:"machine"`
	Resource        string     `json:"resource,omitempty"`
	Host            string     `json:"host,omitempty"` // id of the machine, unlike Machine
	State           string     `json:"state"`
	ChosenRevision  string     `json:"chosen_revision"`
	ChosenAt        *time.Time `json:"chosen_at"`
	Frozen          bool       `json:"frozen"`
	RunningRevision string     `json:"running_revision"`
	Pending         bool       `json:"pending"`
	Failed          bool       `json:"failed"`
	Health          string     `json:"health"`
	HealthAt        *time.Time `json:"health_at"`
}

// EvaluateDeployments builds the view of the last list.
func (c *PanelConfig) EvaluateDeployments(feed DeploymentFeedState, now time.Time) *DeploymentsView {
	spec := c.Deployments
	view := &DeploymentsView{ReadAt: timePtr(feed.ReadAt), ObservedAt: timePtr(feed.ObservedAt), Error: feed.Error, Units: []DeploymentUnitView{}}
	view.Unknown = feed.Error != "" || now.Sub(feed.ObservedAt) > spec.unknownAfter()
	perDeployment := map[string]int{}
	for _, u := range feed.Units {
		perDeployment[u.Deployment]++
	}
	for _, u := range feed.Units {
		name := firstName(spec.Names, u.id(), u.Deployment)
		if perDeployment[u.Deployment] > 1 && spec.Names[u.id()] == "" {
			name += " (" + u.Unit + ")"
		}
		resource, host := c.locate(u.id(), u.Target)
		view.Units = append(view.Units, DeploymentUnitView{ID: u.id(), Name: name, Machine: firstName(spec.Names, u.Target),
			Resource: resource, Host: host, State: u.state(), ChosenRevision: u.ChosenSHA, ChosenAt: timePtr(u.ChosenAt), Frozen: u.Frozen,
			RunningRevision: u.RunningSHA, Pending: u.Pending, Failed: u.Failed, Health: u.Health, HealthAt: timePtr(u.HealthAt)})
	}
	sort.Slice(view.Units, func(i, j int) bool {
		a, b := view.Units[i], view.Units[j]
		if unitRank[a.State] != unitRank[b.State] {
			return unitRank[a.State] < unitRank[b.State]
		}
		if x, y := strings.ToLower(a.Name), strings.ToLower(b.Name); x != y {
			return x < y
		}
		return a.ID < b.ID
	})
	return view
}

// addDeployments puts the deployer's answer beside the scope's checks.
func (o *ScopeOverview) addDeployments(view *DeploymentsView) {
	o.Deployments = view
	degraded, unknown := false, view.Unknown
	for _, u := range view.Units {
		degraded = degraded || u.State == unitDegraded
		unknown = unknown || u.State == unitUnknown
	}
	switch {
	case degraded:
		o.Verdict, o.Healthy = "degraded", false
	case unknown && o.Verdict != "degraded":
		o.Verdict, o.Healthy = "incomplete", false
	}
}

const deploymentSchemaSQL = `
CREATE TABLE IF NOT EXISTS deployment_feed (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	read_at TEXT NOT NULL DEFAULT '',
	observed_at TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	units_json TEXT NOT NULL DEFAULT '[]'
);
`

// DeploymentFeedState is the last known list and how reading it went.
type DeploymentFeedState struct {
	ReadAt     time.Time
	ObservedAt time.Time
	Error      string
	Units      []DeployedUnit
}

// RecordDeploymentFailure notes that the list could not be read and keeps the last one.
func (s *Store) RecordDeploymentFailure(ctx context.Context, reason string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO deployment_feed (id, error) VALUES (1, ?)
		ON CONFLICT(id) DO UPDATE SET error = excluded.error`, reason)
	return err
}

func (s *Store) RecordDeployments(ctx context.Context, at, observedAt time.Time, units []DeployedUnit) error {
	raw, err := json.Marshal(units)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO deployment_feed (id, read_at, observed_at, units_json) VALUES (1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET read_at = excluded.read_at, observed_at = excluded.observed_at, error = '', units_json = excluded.units_json`,
		formatTime(at), formatTime(observedAt), string(raw))
	return err
}

func (s *Store) Deployments(ctx context.Context) (DeploymentFeedState, error) {
	var feed DeploymentFeedState
	var read, observed, units string
	err := s.db.QueryRowContext(ctx, `SELECT read_at, observed_at, error, units_json FROM deployment_feed WHERE id = 1`).
		Scan(&read, &observed, &feed.Error, &units)
	if errors.Is(err, sql.ErrNoRows) {
		return feed, nil
	}
	if err != nil {
		return feed, err
	}
	if feed.ReadAt, err = parseTime(read); err != nil {
		return feed, err
	}
	if feed.ObservedAt, err = parseTime(observed); err != nil {
		return feed, err
	}
	return feed, json.Unmarshal([]byte(units), &feed.Units)
}

func pollDeployments(ctx context.Context, spec *DeploymentsSpec, store *Store, logger *log.Logger) {
	ticker := time.NewTicker(spec.intervalDur)
	defer ticker.Stop()
	for {
		data, failure := spec.fetch(ctx)
		if ctx.Err() != nil {
			return
		}
		if err := recordDeploymentReading(ctx, spec, store, logger, data, failure, time.Now().UTC()); err != nil && ctx.Err() == nil {
			logger.Printf("deployments: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func recordDeploymentReading(ctx context.Context, spec *DeploymentsSpec, store *Store, logger *log.Logger, data []byte, failure string, now time.Time) error {
	if failure != "" {
		return store.RecordDeploymentFailure(ctx, failure)
	}
	observedAt, units, err := ReadDeploymentList(data)
	if err != nil {
		logger.Printf("deployments: %v", err)
		return store.RecordDeploymentFailure(ctx, "invalid_list")
	}
	if now.Sub(observedAt) > spec.unknownAfter() {
		return store.RecordDeploymentFailure(ctx, "old_list")
	}
	return store.RecordDeployments(ctx, now, observedAt, units)
}
