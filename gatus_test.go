package main

import (
	"testing"
	"time"
)

const feed = "https://monitor.example.org/api/v1/endpoints/statuses"

var webBinding = GatusBinding{
	Key: "apps_web", CheckID: "web",
	Target:   Target{Host: "edge-01", Installation: "edge-01-a", Service: "web", Check: "readiness"},
	ValidFor: time.Minute,
}

func TestGatusSnapshot(t *testing.T) {
	received := time.Date(2026, 1, 1, 12, 0, 10, 0, time.UTC)
	disks := GatusBinding{Key: "hosts_storage", CheckID: "storage", Target: Target{Host: "db-01", Installation: "db-01-b", Service: "storage", Check: "disks"}, ValidFor: time.Minute}
	readings, err := ReadGatus([]byte(`[
 {"key":"hosts_storage","results":[{"timestamp":"2026-01-01T12:00:02Z","success":false}]},
 {"key":"apps_web","name":"web","results":[
 {"timestamp":"2026-01-01T13:00:00+01:00","success":true,"status":200,"duration":123},
 {"timestamp":"2026-01-01T11:59:55Z","success":false,"status":503}]}
 ]`), feed, received, []GatusBinding{webBinding, disks})
	if err != nil || len(readings) != 2 {
		t.Fatalf("readings %v, error %v", readings, err)
	}
	web, disk := readings[0].Sample, readings[1].Sample
	if web == nil || web.Target != webBinding.Target || web.Source != feed || web.CheckID != "web" || web.Status != 200 || web.Outcome != "ok" || !web.MeasuredAt.Equal(received.Add(-10*time.Second)) || !web.ReceivedAt.Equal(received) {
		t.Fatalf("web: %+v", web)
	}
	if disk == nil || disk.Target != disks.Target || disk.Outcome != "gatus_failed" || disk.Status != 0 {
		t.Fatalf("storage without details: %+v", disk)
	}
}

func TestGatusGaps(t *testing.T) {
	for _, tc := range []struct{ name, data, gap string }{
		{"empty", `[]`, "missing_endpoint"},
		{"different key", `[{"name":"web","key":"other_web"}]`, "missing_endpoint"},
		{"loaded", `[{"key":"apps_web"}]`, "no_results"},
		{"empty history", `[{"key":"apps_web","results":[]}]`, "no_results"},
		{"missing time", `[{"key":"apps_web","results":[{"success":true}]}]`, "invalid_result"},
		{"missing verdict", `[{"key":"apps_web","results":[{"timestamp":"2026-01-01T12:00:00Z","errors":["partial"]}]}]`, "invalid_result"},
		{"conflict", `[{"key":"apps_web","results":[{"timestamp":"2026-01-01T12:00:00Z","success":true},{"timestamp":"2026-01-01T12:00:00Z","success":false}]}]`, "ambiguous_result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadGatus([]byte(tc.data), feed, time.Now(), []GatusBinding{webBinding})
			if err != nil || len(got) != 1 || got[0].Sample != nil || got[0].Gap != tc.gap || got[0].Binding != webBinding {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestGatusInvalidFeedOrMapping(t *testing.T) {
	for _, data := range []string{"", "null", "{}", `[{"key":"apps_web"},{"key":"apps_web"}]`} {
		if _, err := ReadGatus([]byte(data), feed, time.Now(), []GatusBinding{webBinding}); err == nil {
			t.Errorf("accepted %q", data)
		}
	}
	other := webBinding
	other.Target.Host = "edge-02"
	other.CheckID = "alternate"
	if _, err := ReadGatus([]byte("[]"), feed, time.Now(), []GatusBinding{webBinding, other}); err == nil {
		t.Error("one key mapped to two checks")
	}
	other.Key = "apps_other"
	other.Target = webBinding.Target
	if _, err := ReadGatus([]byte("[]"), feed, time.Now(), []GatusBinding{webBinding, other}); err == nil {
		t.Error("two keys mapped to one target")
	}
	other.Target.Host = "edge-02"
	other.CheckID = webBinding.CheckID
	if _, err := ReadGatus([]byte("[]"), feed, time.Now(), []GatusBinding{webBinding, other}); err == nil {
		t.Error("two keys mapped to one check")
	}
}

func TestGatusStore(t *testing.T) {
	db, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	received := time.Date(2026, 1, 1, 12, 0, 10, 0, time.UTC)
	record := func(result, reason string) CheckState {
		t.Helper()
		got, err := ReadGatus([]byte(`[{"key":"apps_web","results":[`+result+`]}]`), feed, received, []GatusBinding{webBinding})
		if err != nil || len(got) != 1 || got[0].Sample == nil {
			t.Fatalf("%v %v", got, err)
		}
		r, err := db.RecordSample(ctx, *got[0].Sample)
		if err != nil || r.Accepted != (reason == "") || r.RejectReason != reason {
			t.Fatalf("%+v %v", r, err)
		}
		states, err := db.AllStates(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return states["web"]
	}
	record(`{"timestamp":"2026-01-01T11:57:00Z","success":false}`, "")
	const old = `{"timestamp":"2026-01-01T11:58:00Z","success":true}`
	stale := record(old, "")
	if !stale.ProblemOpen || stale.ProblemOutcome != "gatus_failed" || !stale.LatestValidUntil.Equal(received.Add(-70*time.Second)) {
		t.Fatalf("stale: %+v", stale)
	}
	received = received.Add(time.Second)
	if record(old, "duplicate_sample") != stale {
		t.Fatal("refetch refreshed state")
	}
	fresh := record(`{"timestamp":"2026-01-01T12:00:00Z","success":true}`, "")
	if fresh.ProblemOpen || fresh.LatestOutcome != "ok" {
		t.Fatalf("fresh: %+v", fresh)
	}
	if record(`{"timestamp":"2026-01-01T11:59:59Z","success":false}`, "late_sample") != fresh {
		t.Fatal("late failure replaced current state")
	}
}
