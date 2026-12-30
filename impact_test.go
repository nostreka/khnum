package main

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

var impactNow = time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)

func impactConfig(t *testing.T, extra string, checks ...string) *PanelConfig {
	t.Helper()
	var specs, ids []string
	for _, c := range checks {
		host, service, _ := strings.Cut(c, "/")
		specs = append(specs, fmt.Sprintf(`{"id":%q,"host":%q,"installation":"main","service":%q,"check":"up","url":"http://127.0.0.1/","expect":"ok","timeout":"1s","interval":"5s","valid_for":"30s"}`, c, host, service))
		ids = append(ids, fmt.Sprintf("%q", c))
	}
	cfg, err := ParsePanelConfig([]byte(fmt.Sprintf(`{"scopes":[{"id":"all","name":"All","checks":[%s]}],"checks":[%s]%s}`,
		strings.Join(ids, ","), strings.Join(specs, ","), extra)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// overviewAt evaluates the first scope with one sample per check taken a second earlier.
func overviewAt(t *testing.T, cfg *PanelConfig, now time.Time, outcomes map[string]string, opened map[string]time.Time) ScopeOverview {
	t.Helper()
	states := make(map[string]CheckState)
	for id, outcome := range outcomes {
		spec, _ := cfg.Check(id)
		at := now.Add(-time.Second)
		st := CheckState{CheckID: id, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
			LatestMeasuredAt: at, LatestReceivedAt: at, LatestValidUntil: at.Add(spec.validForDur), LatestOutcome: outcome}
		if o, ok := opened[id]; ok {
			st.ProblemOpen, st.ProblemOutcome, st.ProblemOpenedAt, st.ProblemLastSeenAt = true, "unexpected_status", o, at
		}
		states[id] = st
	}
	o, err := EvaluateScope(cfg, "", states, now)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestHostFailureGroupsAffectedServicesInACycle(t *testing.T) {
	cfg := impactConfig(t, `,"resources":[
		{"host":"app-01","service":"api","depends_on":["auth-01/main/auth"]},
		{"host":"auth-01","service":"auth","depends_on":["app-01/main/api"]},
		{"host":"web-01","service":"site","depends_on":["auth-01/main/auth"]}]`,
		"app-01/", "app-01/api", "auth-01/auth", "other-01/", "other-01/mail")
	failed := map[string]time.Time{"app-01/": impactNow.Add(-time.Minute), "app-01/api": impactNow.Add(-time.Hour)}
	outcomes := map[string]string{"app-01/": "unexpected_status", "app-01/api": "unexpected_status", "auth-01/auth": "ok", "other-01/": "ok", "other-01/mail": "ok"}
	o := overviewAt(t, cfg, impactNow, outcomes, failed)

	want := []IncidentView{{Resource: "app-01", InScope: true, ExpectedUpstream: []string{}, Affected: []AffectedView{
		{ID: "app-01/main/api", Via: "app-01"}, {ID: "auth-01/main/auth", Via: "app-01/main/api"}, {ID: "web-01/site", Via: "auth-01/main/auth"}}}}
	if !reflect.DeepEqual(o.Incidents, want) {
		t.Fatalf("incidents = %+v", o.Incidents)
	}
	states := make(map[string]string)
	for _, r := range o.Resources {
		states[r.ID] = r.State
	}
	if states["app-01/main/api"] != "failing" || states["auth-01/main/auth"] != "ok" || states["web-01/site"] != "unmonitored" {
		t.Fatalf("states = %v", states)
	}

	// A failure inside the cycle alone still gives exactly one group.
	delete(failed, "app-01/")
	outcomes["app-01/"], outcomes["auth-01/auth"] = "ok", "timeout"
	o = overviewAt(t, cfg, impactNow, outcomes, failed)
	if len(o.Incidents) != 1 || o.Incidents[0].Resource != "app-01/main/api" || len(o.Incidents[0].Affected) != 2 {
		t.Fatalf("cycle incidents = %+v", o.Incidents)
	}
}

func TestSleepingLaptopNeedsNoAttention(t *testing.T) {
	cfg := impactConfig(t, `,"resources":[{"host":"laptop-01","sleeps":"Lid closed"}]`, "laptop-01/sync", "laptop-01/files", "app-01/api")
	asleep := map[string]string{"laptop-01/sync": "timeout", "laptop-01/files": "read_error", "app-01/api": "ok"}
	o := overviewAt(t, cfg, impactNow, asleep, nil)
	if o.Verdict != "expected" || o.Healthy || o.Counts.Expected != 2 || o.Counts.Gaps != 0 || len(o.Incidents) != 0 {
		t.Fatalf("asleep: %s %+v %+v", o.Verdict, o.Counts, o.Incidents)
	}

	for name, tc := range map[string]struct {
		id, outcome string
		opened      map[string]time.Time
		verdict     string
	}{
		"awake machine with a silent service": {"laptop-01/sync", "ok", nil, "incomplete"},
		"address refused by Khnum":            {"laptop-01/sync", "disallowed_address", nil, "incomplete"},
		"silent machine that does not sleep":  {"app-01/api", "timeout", nil, "incomplete"},
		"problem confirmed before sleep":      {"laptop-01/sync", "timeout", map[string]time.Time{"laptop-01/sync": impactNow.Add(-time.Hour)}, "degraded"},
	} {
		outcomes := map[string]string{}
		for k, v := range asleep {
			outcomes[k] = v
		}
		outcomes[tc.id] = tc.outcome
		if o := overviewAt(t, cfg, impactNow, outcomes, tc.opened); o.Verdict != tc.verdict || len(o.Incidents) != 1 {
			t.Errorf("%s: %s %+v", name, o.Verdict, o.Incidents)
		}
	}
}

func TestMaintenanceExplainsOutageOnlyUntilItEnds(t *testing.T) {
	cfg := impactConfig(t, `,"resources":[{"host":"app-01","service":"api","depends_on":["db-01/main/db"]}],
		"maintenance":[{"reason":"New disk","starts":"2030-01-10T12:00:00+01:00","ends":"2030-01-10T14:00:00+01:00","resources":["db-01"]}]`,
		"db-01/db", "app-01/api")
	start, end := impactNow.Add(-time.Hour), impactNow.Add(time.Hour)
	silent := map[string]string{"db-01/db": "timeout", "app-01/api": "ok"}

	o := overviewAt(t, cfg, impactNow, silent, nil)
	if o.Verdict != "expected" || !o.Checks[0].Expected.Until.Equal(end) || !o.Maintenance[0].Active || o.Maintenance[0].Affected[0].ID != "app-01/main/api" {
		t.Fatalf("during: %s %+v %+v", o.Verdict, o.Checks[0].Expected, o.Maintenance)
	}
	if o = overviewAt(t, cfg, end, silent, nil); o.Verdict != "incomplete" || len(o.Incidents) != 1 || len(o.Maintenance) != 0 {
		t.Fatalf("after: %s %+v", o.Verdict, o.Incidents)
	}
	if o = overviewAt(t, cfg, start.Add(-time.Second), silent, nil); o.Verdict != "incomplete" || len(o.Maintenance) != 1 || o.Maintenance[0].Active {
		t.Fatalf("before: %s %+v", o.Verdict, o.Maintenance)
	}

	broken := map[string]string{"db-01/db": "unexpected_status", "app-01/api": "ok"}
	if o = overviewAt(t, cfg, impactNow, broken, map[string]time.Time{"db-01/db": start}); o.Verdict != "expected" {
		t.Fatalf("problem opened in the window: %s", o.Verdict)
	}
	if o = overviewAt(t, cfg, impactNow, broken, map[string]time.Time{"db-01/db": start.Add(-time.Second)}); o.Verdict != "degraded" {
		t.Fatalf("problem opened before the window: %s", o.Verdict)
	}

	// A dependent outside the window still needs attention and shows the planned outage.
	o = overviewAt(t, cfg, impactNow, map[string]string{"db-01/db": "timeout", "app-01/api": "timeout"}, nil)
	if o.Verdict != "incomplete" || len(o.Incidents) != 1 || !reflect.DeepEqual(o.Incidents[0].ExpectedUpstream, []string{"db-01/main/db"}) {
		t.Fatalf("dependent: %s %+v", o.Verdict, o.Incidents)
	}
}

func TestIncidentOutsideScopeIsShownWithoutChangingTheVerdict(t *testing.T) {
	cfg := impactConfig(t, "", "app-01/api", "app-01/")
	cfg.Scopes[0].Checks = []string{"app-01/api"}
	o := overviewAt(t, cfg, impactNow, map[string]string{"app-01/": "unexpected_status", "app-01/api": "ok"}, map[string]time.Time{"app-01/": impactNow})
	if o.Verdict != "healthy" || len(o.Incidents) != 1 || o.Incidents[0].InScope {
		t.Fatalf("%s %+v", o.Verdict, o.Incidents)
	}
}

// Catches: placement that changes health, and links missing outside the scope.
func TestParentAndPinnedAreDescriptive(t *testing.T) {
	cfg := impactConfig(t, `,"resources":[
		{"host":"vm-01","parent":"big-01","pinned":true},
		{"host":"vm-01","service":"api","pinned":true}]`, "vm-01/api", "big-01/")
	cfg.Scopes[0].Checks = []string{"vm-01/api"}
	o := overviewAt(t, cfg, impactNow, map[string]string{"vm-01/api": "ok", "big-01/": "unexpected_status"}, map[string]time.Time{"big-01/": impactNow})
	got := make(map[string]ResourceView)
	for _, r := range o.Resources {
		got[r.ID] = r
	}
	vm, big := got["vm-01"], got["big-01"]
	if vm.Parent != "big-01" || !vm.Pinned || !got["vm-01/main/api"].Pinned || big.Parent != "" || big.Pinned || big.InScope {
		t.Fatalf("resources = %+v", got)
	}
	if o.Verdict != "healthy" || len(o.Incidents) != 0 || len(vm.DependsOn) != 0 || len(big.Affected) != 0 {
		t.Fatalf("parent changed health: %s %+v", o.Verdict, o.Incidents)
	}
}

// Catches: a backup or unit linked by its displayed name, or not at all.
func TestListsLinkToDeclaredResources(t *testing.T) {
	cfg := impactConfig(t, `,"backups":{"url":"https://lists.example.org/","timeout":"5s","interval":"1m"},
		"deployments":{"url":"https://lists.example.org/","timeout":"5s","interval":"1m"},
		"resources":[{"host":"id-1","name":"Server","target":"server"},{"host":"id-1","service":"api","deployment":"api/main"}]`, "id-1/api")
	links := make(map[string][2]string)
	backups := cfg.Backups.EvaluateBackups(BackupFeedState{}, []BackupCopy{
		{Target: "server", Deployment: "api", Unit: "main", Backup: "data", Destination: "far"},
		{Target: "server", Source: "platform", Destination: "far"},
		{Target: "Server", Source: "other", Destination: "far"},
	}, impactNow)
	cfg.linkBackups(backups)
	for _, s := range backups.Services {
		links[s.ID] = [2]string{s.Resource, s.Host}
	}
	for _, u := range cfg.EvaluateDeployments(DeploymentFeedState{Units: []DeployedUnit{
		{Deployment: "api", Unit: "main", Target: "server"},
		{Deployment: "db", Unit: "main", Target: "server"},
		{Deployment: "far", Unit: "main", Target: "elsewhere"},
	}}, impactNow).Units {
		links[u.ID] = [2]string{u.Resource, u.Host}
	}
	want := map[string][2]string{
		"server/api/main/": {"id-1/main/api", "id-1"}, "server///platform": {"", "id-1"}, "Server///other": {},
		"api/main": {"id-1/main/api", "id-1"}, "db/main": {"", "id-1"}, "far/main": {},
	}
	if !reflect.DeepEqual(links, want) {
		t.Fatalf("links = %v", links)
	}
}

func TestInvalidResources(t *testing.T) {
	const lists = `"backups":{"url":"https://lists.example.org/","timeout":"5s","interval":"1m"},`
	for name, extra := range map[string]string{
		"unknown parent":      `"resources":[{"host":"a","parent":"missing"}]`,
		"own parent":          `"resources":[{"host":"a","parent":"a"}]`,
		"parent loop":         `"resources":[{"host":"a","parent":"b"},{"host":"b","parent":"c"},{"host":"c","parent":"b"}]`,
		"service as parent":   `"resources":[{"host":"a","parent":"b/s"},{"host":"b","service":"s"}]`,
		"parent of a service": `"resources":[{"host":"a","service":"s","parent":"b"},{"host":"b"}]`,
		"target without list": `"resources":[{"host":"a","target":"x"}]`,
		"target of a service": lists + `"resources":[{"host":"a","service":"s","target":"x"}]`,
		"shared target":       lists + `"resources":[{"host":"a","target":"x"},{"host":"b","target":"x"}]`,
		"unknown dependency":  `"resources":[{"host":"a","depends_on":["missing"]}]`,
		"own dependency":      `"resources":[{"host":"a","depends_on":["a"]}]`,
		"declared twice":      `"resources":[{"host":"a"},{"host":"a"}]`,
		"ambiguous id":        `"resources":[{"host":"a","service":"b"},{"host":"a/b"}]`,
		"sleeping service":    `"resources":[{"host":"a","service":"b","sleeps":"x"}]`,
		"script diagnostics":  `"resources":[{"host":"a","diagnostics":[{"label":"x","url":"javascript:alert(1)"}]}]`,
		"unknown maintenance": `"maintenance":[{"reason":"x","starts":"2030-01-01T00:00:00Z","ends":"2030-01-02T00:00:00Z","resources":["a"]}]`,
		"reversed window":     `"resources":[{"host":"a"}],"maintenance":[{"reason":"x","starts":"2030-01-02T00:00:00Z","ends":"2030-01-01T00:00:00Z","resources":["a"]}]`,
		"time without offset": `"resources":[{"host":"a"}],"maintenance":[{"reason":"x","starts":"2030-01-01T00:00:00","ends":"2030-01-02T00:00:00","resources":["a"]}]`,
	} {
		if _, err := ParsePanelConfig([]byte(`{"scopes":[{"id":"s","name":"S","checks":[]}],"checks":[],` + extra + `}`)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestResourceNamesAreShownBesideStableIDs(t *testing.T) {
	cfg := impactConfig(t, `,"language":"pl","resources":[
		{"host":"app-01","name":"Zeus"},
		{"host":"app-01","service":"api","name":"Poczta","description":"Webmail"}]`, "app-01/api", "db-01/db")
	views := make(map[string]ResourceView)
	for _, r := range overviewAt(t, cfg, impactNow, map[string]string{"app-01/api": "ok"}, nil).Resources {
		views[r.ID] = r
	}
	if views["app-01"].Name != "Zeus" || views["app-01/main/api"].Name != "Poczta" || views["app-01/main/api"].Description != "Webmail" || views["db-01/main/db"].Name != "" {
		t.Fatalf("resources = %+v", views)
	}
	if _, err := ParsePanelConfig([]byte(`{"language":"xx","scopes":[{"id":"a","name":"A","checks":[]}],"checks":[]}`)); err == nil {
		t.Fatal("unknown language was accepted")
	}
}
