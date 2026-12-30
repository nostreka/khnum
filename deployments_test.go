package main

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const deploymentConfig = `{
	"scopes": [{"id": "main", "name": "Main", "checks": ["mail"]}],
	"checks": [{"id": "mail", "host": "h", "installation": "i", "service": "mail", "check": "http", "url": "http://127.0.0.1:1/", "expect": "ok", "timeout": "1s", "interval": "1m", "valid_for": "3m"}],
	"deployments": {"url": "https://deployer.example.org/fleet", "timeout": "5s", "interval": "1m", "names": {"mail": "Mail", "app-01": "Server"}},
	"resources": [{"host": "h", "installation": "i", "service": "mail", "deployment": "mail/main"}]
}`

func unitJSON(unit, extra string) string {
	return `{"unit":"` + unit + `","target":"app-01","state":"active","desired_sha":"new","live_sha":"new",
		"current_health":{"status":"healthy","observed_at":"2030-01-10T11:59:00Z"}` + extra + `}`
}

func fleetJSON(units ...string) []byte {
	return []byte(`{"observed_at":"2030-01-10T12:00:00Z","deployments":[{"deployment":"mail","desired_at":"2030-01-10T11:00:00Z","units":[` +
		strings.Join(units, ",") + `]}],"problems":[
		{"code":"operation_failed","deployment":"mail","resource":"unit/failed"},
		{"code":"operation_failed","deployment":"other","resource":"unit/main"},
		{"code":"operation_failed","deployment":"mail","resource":"installation/main"}]}`)
}

// Catches: one fact about a deployment standing in for another, and a delivery
// in progress reported as an outage.
func TestDeploymentFactsStayApart(t *testing.T) {
	cfg, err := ParsePanelConfig([]byte(deploymentConfig))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 1, 10, 12, 0, 30, 0, time.UTC)
	observedAt, units, err := ReadDeploymentList(fleetJSON(
		unitJSON("main", ""),
		unitJSON("docs-only", `,"live_sha":"old"`), // differs, but changes nothing here
		unitJSON("waiting", `,"live_sha":"old","revision_drift":true`),
		unitJSON("new", `,"live_sha":"","current_health":{"status":"","observed_at":null}`),
		unitJSON("held", `,"frozen":true`),
		unitJSON("failed", ""),
		unitJSON("sick", `,"revision_drift":true,"current_health":{"status":"degraded"}`),
		unitJSON("gone", `,"current_health":{"status":"unreachable","observed_at":"2030-01-08T00:00:00Z"}`),
		unitJSON("retired", `,"state":"retired"`),
	))
	if err != nil {
		t.Fatal(err)
	}
	view := cfg.EvaluateDeployments(DeploymentFeedState{ReadAt: now, ObservedAt: observedAt, Units: units}, now)
	got := map[string]DeploymentUnitView{}
	for _, u := range view.Units {
		got[strings.TrimPrefix(u.ID, "mail/")] = u
	}
	want := map[string]string{"main": unitOK, "docs-only": unitOK, "waiting": unitPending, "new": unitPending, "held": unitOK,
		"failed": unitFailed, "sick": unitDegraded, "gone": unitUnknown}
	if len(got) != len(want) {
		t.Fatalf("units: %+v", got)
	}
	for unit, state := range want {
		if got[unit].State != state {
			t.Errorf("%s: got %q, want %q", unit, got[unit].State, state)
		}
	}
	if view.Units[0].ID != "mail/sick" || view.Units[1].ID != "mail/gone" {
		t.Errorf("what needs attention must come first: %+v", view.Units[:2])
	}
	if got["main"].Resource != "h/i/mail" || got["sick"].Resource != "" || got["main"].Name != "Mail (main)" || got["main"].Machine != "Server" {
		t.Errorf("main: %+v", got["main"])
	}
	if got["held"].ChosenAt != nil || got["main"].ChosenAt == nil || !got["gone"].HealthAt.Equal(time.Date(2030, 1, 8, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("times must be those of the source: %+v", got)
	}

	verdict := func(state, before string) string {
		o := ScopeOverview{Verdict: before, Healthy: before == "healthy"}
		o.addDeployments(&DeploymentsView{Units: []DeploymentUnitView{{State: state}}})
		if o.Healthy != (o.Verdict == "healthy") {
			t.Errorf("%s: healthy=%v with %q", state, o.Healthy, o.Verdict)
		}
		return o.Verdict
	}
	for state, want := range map[string]string{unitOK: "healthy", unitPending: "healthy", unitFailed: "healthy", unitUnknown: "incomplete", unitDegraded: "degraded"} {
		if got := verdict(state, "healthy"); got != want {
			t.Errorf("verdict with %s: got %q, want %q", state, got, want)
		}
	}
	// Healthy containers never hide a service that people cannot use.
	if verdict(unitOK, "degraded") != "degraded" || verdict(unitUnknown, "degraded") != "degraded" {
		t.Error("the deployer's answer improved the verdict of the checks")
	}
}

// Catches: a lost, broken or old source that wipes the list or looks healthy.
func TestLostDeploymentSourceIsUnknown(t *testing.T) {
	cfg, err := ParsePanelConfig([]byte(deploymentConfig))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "khnum.db")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, start := context.Background(), time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)
	read := func(data []byte, failure string, after time.Duration) *DeploymentsView {
		t.Helper()
		now := start.Add(after)
		if err := recordDeploymentReading(ctx, cfg.Deployments, store, log.New(io.Discard, "", 0), data, failure, now); err != nil {
			t.Fatal(err)
		}
		feed, err := store.Deployments(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.EvaluateDeployments(feed, now)
	}
	if view := read(nil, "timeout", 0); !view.Unknown || view.ReadAt != nil || len(view.Units) != 0 {
		t.Fatalf("never read: %+v", view)
	}
	good := fleetJSON(unitJSON("main", ""))
	if view := read(good, "", 0); view.Unknown || len(view.Units) != 1 {
		t.Fatalf("good reading: %+v", view)
	}
	for want, bad := range map[string][]byte{"invalid_list": []byte(`{"observed_at":"2030-01-10T12:00:00Z","deployments":[]}`), "timeout": nil} {
		failure := ""
		if bad == nil {
			failure = want
		}
		if view := read(bad, failure, time.Minute); !view.Unknown || view.Error != want || len(view.Units) != 1 {
			t.Fatalf("%s: %+v", want, view)
		}
	}
	if view := read(good, "", 10*time.Minute); view.Error != "old_list" || len(view.Units) != 1 {
		t.Fatalf("a repeated old list: %+v", view)
	}

	read(good, "", time.Minute)
	store.Close()
	if store, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	feed, err := store.Deployments(ctx)
	if err != nil || len(feed.Units) != 1 || feed.Units[0].RunningSHA != "new" {
		t.Fatalf("after a restart: %v %+v", err, feed)
	}
	if !cfg.EvaluateDeployments(feed, start.Add(4*time.Minute)).Unknown {
		t.Fatal("an old list still counts as current")
	}
}

func TestDeploymentListRejectsIncompleteUnits(t *testing.T) {
	for name, units := range map[string]string{
		"duplicate": unitJSON("main", "") + "," + unitJSON("main", ""),
		"no target": unitJSON("main", `,"target":""`),
		"no state":  unitJSON("main", `,"state":""`),
	} {
		if _, _, err := ReadDeploymentList(fleetJSON(units)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	twice := strings.Replace(deploymentConfig, `"resources": [`, `"resources": [{"host": "h", "service": "other", "deployment": "mail/main"}, `, 1)
	if _, err := ParsePanelConfig([]byte(twice)); err == nil {
		t.Error("one unit was given to two services")
	}
}
