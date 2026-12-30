package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

const defaultBackupOverdue = 26 * time.Hour

// BackupsSpec declares one read-only list of required backup copies to poll.
type BackupsSpec struct {
	URL          string            `json:"url"`
	TokenFile    string            `json:"token_file,omitempty"`
	Timeout      string            `json:"timeout"`
	Interval     string            `json:"interval"`
	AllowedCIDRs []string          `json:"allowed_cidrs,omitempty"`
	OverdueAfter string            `json:"overdue_after,omitempty"`
	Names        map[string]string `json:"names,omitempty"`
	Email        *EmailSpec        `json:"email,omitempty"`

	timeoutDur  time.Duration
	intervalDur time.Duration
	overdueDur  time.Duration
	allowedNets []netip.Prefix
}

func (b *BackupsSpec) validate() error {
	u, err := url.Parse(b.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("expected an HTTP(S) URL without credentials, query or fragment")
	}
	if b.TokenFile != "" && u.Scheme != "https" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("token_file needs an HTTPS or loopback URL")
	}
	b.timeoutDur, _ = time.ParseDuration(b.Timeout)
	b.intervalDur, _ = time.ParseDuration(b.Interval)
	if b.timeoutDur <= 0 || b.intervalDur <= 0 {
		return fmt.Errorf("timeout and interval must be positive durations")
	}
	b.overdueDur = defaultBackupOverdue
	if b.OverdueAfter != "" {
		if b.overdueDur, _ = time.ParseDuration(b.OverdueAfter); b.overdueDur <= 0 {
			return fmt.Errorf("overdue_after must be a positive duration")
		}
	}
	if b.allowedNets, err = parseCIDRList(b.AllowedCIDRs); err != nil {
		return err
	}
	if b.Email != nil {
		if err := b.Email.validate(); err != nil {
			return fmt.Errorf("email: %w", err)
		}
	}
	return nil
}

// BackupCopy is one required copy: a source of data and one destination.
// Application data names its deployment, unit and backup, platform data its source.
type BackupCopy struct {
	Target      string `json:"target"`
	Deployment  string `json:"deployment"`
	Unit        string `json:"unit"`
	Backup      string `json:"backup"`
	Source      string `json:"source"`
	Destination string `json:"destination"`

	Outcome             string    `json:"outcome"`
	CompletedAt         time.Time `json:"completed_at"`
	LastSuccessAt       time.Time `json:"last_success_at"`
	LastVerifiedAt      time.Time `json:"last_verified_at"`
	LastReadbackAt      time.Time `json:"last_readback_at"`
	LastReadbackOutcome string    `json:"last_readback_outcome"`

	FirstSeenAt time.Time `json:"-"`
	NotifiedAt  time.Time `json:"-"`
}

func (c BackupCopy) id() string {
	return strings.Join([]string{c.Target, c.Deployment, c.Unit, c.Backup, c.Source, c.Destination}, "\x1f")
}

// BackupFeedState is what Khnum knows about reading the list itself.
type BackupFeedState struct {
	FirstTriedAt time.Time
	ReadAt       time.Time // when the list was last read
	ObservedAt   time.Time // when its source last produced it
	Error        string    // why the latest read failed
	NotifiedAt   time.Time
}

// ReadBackupList decodes a list of required copies. An incomplete list yields
// nothing, so it can neither hide a required copy nor invent a fresh one.
func ReadBackupList(data []byte) (time.Time, []BackupCopy, error) {
	var doc struct {
		ObservedAt time.Time    `json:"observed_at"`
		Copies     []BackupCopy `json:"backup_coverage"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return time.Time{}, nil, fmt.Errorf("invalid backup list")
	}
	if doc.ObservedAt.IsZero() || len(doc.Copies) == 0 {
		return time.Time{}, nil, fmt.Errorf("backup list has no observed_at or no required copies")
	}
	seen := make(map[string]bool, len(doc.Copies))
	for _, c := range doc.Copies {
		application := c.Deployment != "" && c.Unit != "" && c.Backup != "" && c.Source == ""
		platform := c.Source != "" && c.Deployment == "" && c.Unit == "" && c.Backup == ""
		if c.Target == "" || c.Destination == "" || application == platform || seen[c.id()] {
			return time.Time{}, nil, fmt.Errorf("incomplete or duplicate required copy")
		}
		seen[c.id()] = true
	}
	return doc.ObservedAt.UTC(), doc.Copies, nil
}

func fetchBackupList(ctx context.Context, spec BackupsSpec) ([]byte, string) {
	token := ""
	if spec.TokenFile != "" {
		raw, err := os.ReadFile(spec.TokenFile)
		if token = strings.TrimSpace(string(raw)); err != nil || token == "" {
			return nil, "no_token"
		}
	}
	return fetchFeed(ctx, spec.URL, token, spec.timeoutDur, spec.allowedNets, defaultGatusMaxBody)
}

// Copy states. "missing" and "overdue" need attention. A failed run beside a
// copy that is still fresh does not, and neither does a missing restore proof.
const (
	copyOK      = "ok"
	copyFailed  = "failed"  // the latest run failed, the previous copy is still fresh
	copyWaiting = "waiting" // newly required, the first copy is not late yet
	copyOverdue = "overdue"
	copyMissing = "missing" // never copied
)

func (b *BackupsSpec) copyState(c BackupCopy, asOf time.Time) string {
	switch {
	case c.LastSuccessAt.IsZero() && asOf.Sub(c.FirstSeenAt) > b.overdueDur:
		return copyMissing
	case c.LastSuccessAt.IsZero():
		return copyWaiting
	case asOf.Sub(c.LastSuccessAt) > b.overdueDur:
		return copyOverdue
	case c.Outcome == "failed":
		return copyFailed
	default:
		return copyOK
	}
}

func copyNeedsAttention(state string) bool { return state == copyOverdue || state == copyMissing }

// name returns the first declared name for the given keys, or the last key.
func (b *BackupsSpec) name(keys ...string) string {
	for _, key := range keys {
		if name := b.Names[key]; name != "" {
			return name
		}
	}
	return keys[len(keys)-1]
}

func (b *BackupsSpec) serviceName(c BackupCopy) string {
	if c.Source != "" {
		return b.name(c.Source)
	}
	return b.name(c.Deployment+"/"+c.Unit, c.Deployment)
}

// BackupsView answers which data really has a copy, for the panel and the API.
type BackupsView struct {
	ReadAt     *time.Time          `json:"read_at"`
	ObservedAt *time.Time          `json:"observed_at"`
	Unknown    bool                `json:"unknown"` // the latest read failed or the list is old
	Error      string              `json:"error,omitempty"`
	Counts     BackupCounts        `json:"counts"`
	Services   []BackupServiceView `json:"services"`
}

type BackupCounts struct {
	Copies    int `json:"copies"`
	Fresh     int `json:"fresh"`
	Attention int `json:"attention"`
	Unproven  int `json:"unproven"` // no restore test ever succeeded
}

type BackupServiceView struct {
	Name    string             `json:"name"`
	Machine string             `json:"machine"`
	ID      string             `json:"id"`
	State   string             `json:"state"` // "ok", "failed", "waiting", "partial", "none"
	Sources []BackupSourceView `json:"sources"`
}

type BackupSourceView struct {
	Name   string           `json:"name"`
	Copies []BackupCopyView `json:"copies"`
}

type BackupCopyView struct {
	Destination   string     `json:"destination"`
	State         string     `json:"state"`
	LastSuccessAt *time.Time `json:"last_success_at"`
	LastFailedAt  *time.Time `json:"last_failed_at"` // set only while the latest run failed
	ProvenAt      *time.Time `json:"proven_at"`
	// RestoreFailedAt is set only while no later restore succeeded.
	RestoreFailedAt *time.Time `json:"restore_failed_at"`
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

// unknownAfter is how long one good reading of the list may stand.
func (b *BackupsSpec) unknownAfter() time.Duration { return 3 * b.intervalDur }

// EvaluateBackups judges every copy at the moment the source produced the last
// list. Later copies are unknown, so a lost source never turns a fresh copy overdue.
func (b *BackupsSpec) EvaluateBackups(feed BackupFeedState, copies []BackupCopy, now time.Time) *BackupsView {
	view := &BackupsView{ReadAt: timePtr(feed.ReadAt), ObservedAt: timePtr(feed.ObservedAt), Error: feed.Error, Services: []BackupServiceView{}}
	view.Unknown = feed.Error != "" || now.Sub(feed.ObservedAt) > b.unknownAfter()
	services := map[string]*BackupServiceView{}
	sources := map[string]map[string]*BackupSourceView{}
	for _, c := range copies {
		id := strings.Join([]string{c.Target, c.Deployment, c.Unit, c.Source}, "/")
		service := services[id]
		if service == nil {
			service = &BackupServiceView{ID: id, Name: b.serviceName(c), Machine: b.name(c.Target)}
			services[id], sources[id] = service, map[string]*BackupSourceView{}
		}
		source := sources[id][c.Backup]
		if source == nil {
			source = &BackupSourceView{Name: c.Source}
			if c.Backup != "" {
				source.Name = b.name(c.Deployment+"/"+c.Backup, c.Backup)
			}
			sources[id][c.Backup] = source
		}
		row := BackupCopyView{Destination: b.name(c.Destination), State: b.copyState(c, feed.ObservedAt),
			LastSuccessAt: timePtr(c.LastSuccessAt), ProvenAt: timePtr(c.LastVerifiedAt)}
		if c.Outcome == "failed" {
			row.LastFailedAt = timePtr(c.CompletedAt)
		}
		if c.LastReadbackOutcome == "failed" && c.LastReadbackAt.After(c.LastVerifiedAt) {
			row.RestoreFailedAt = timePtr(c.LastReadbackAt)
		}
		source.Copies = append(source.Copies, row)

		view.Counts.Copies++
		switch {
		case copyNeedsAttention(row.State):
			view.Counts.Attention++
		case row.State != copyWaiting:
			view.Counts.Fresh++
		}
		if row.ProvenAt == nil {
			view.Counts.Unproven++
		}
	}
	for id, service := range services {
		for _, source := range sources[id] {
			sort.Slice(source.Copies, func(i, j int) bool { return source.Copies[i].Destination < source.Copies[j].Destination })
			service.Sources = append(service.Sources, *source)
		}
		sort.Slice(service.Sources, func(i, j int) bool { return service.Sources[i].Name < service.Sources[j].Name })
		service.State = serviceState(service.Sources)
		view.Services = append(view.Services, *service)
	}
	sort.Slice(view.Services, func(i, j int) bool {
		a, b := view.Services[i], view.Services[j]
		if stateRank[a.State] != stateRank[b.State] {
			return stateRank[a.State] < stateRank[b.State]
		}
		if x, y := strings.ToLower(a.Name), strings.ToLower(b.Name); x != y {
			return x < y
		}
		return a.ID < b.ID
	})
	return view
}

var stateRank = map[string]int{"none": 0, "partial": 1, copyFailed: 2, copyWaiting: 3, copyOK: 4}

// serviceState is "none" when some of the data has no fresh copy anywhere and
// "partial" when all of it still has one, but not in every required place.
func serviceState(sources []BackupSourceView) string {
	state := copyOK
	worsen := func(to string) {
		if stateRank[to] < stateRank[state] {
			state = to
		}
	}
	for _, source := range sources {
		late, fresh := 0, 0
		for _, c := range source.Copies {
			switch {
			case copyNeedsAttention(c.State):
				late++
			case c.State == copyWaiting:
				worsen(copyWaiting)
			default:
				fresh++
				worsen(c.State)
			}
		}
		if late > 0 && fresh > 0 {
			worsen("partial")
		} else if late > 0 {
			worsen("none")
		}
	}
	return state
}

// addBackups puts the backup answer beside the scope's checks. The panel must
// not say that all is well while data lacks a copy or nobody knows.
func (o *ScopeOverview) addBackups(view *BackupsView) {
	o.Backups = view
	switch {
	case view.Counts.Attention > 0:
		o.Verdict, o.Healthy = "degraded", false
	case view.Unknown && o.Verdict != "degraded":
		o.Verdict, o.Healthy = "incomplete", false
	}
}
