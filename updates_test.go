package main

import (
	"strings"
	"testing"
	"time"
)

func TestMachineUpdates(t *testing.T) {
	const config = `{
        "scopes": [{"id":"main","name":"Main","checks":["mail"]}],
        "checks": [{"id":"mail","host":"h","installation":"i","service":"mail","check":"http",
                    "url":"http://127.0.0.1:1/","expect":"ok","timeout":"1s","interval":"1m","valid_for":"3m"}],
        "updates": {"url":"https://example.org/hosts","timeout":"3s","interval":"5m"},
        "resources": [{"host":"h","update_host":"server"}]
    }`
	cfg, err := ParsePanelConfig([]byte(config))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	const report = `{"staleAfterHours":1,"checksPaused":false,"hosts":[{"host":"server","checks":[{"name":"packages","observedAt":"2030-01-01T11:05:00Z","gap":null}],"updates":[],"rebootRequired":false}]}`
	var cache updateCache
	read := func(at time.Time) *UpdateView {
		overview, err := EvaluateScope(cfg, "main", nil, at)
		if err != nil {
			t.Fatal(err)
		}
		cache.apply(cfg, overview.Resources, at)
		var result *UpdateView
		for _, r := range overview.Resources {
			if r.ID == "h" {
				result = r.Updates
			} else if r.Updates != nil {
				t.Fatal("scan leaked to service")
			}
		}
		if result == nil {
			t.Fatal("missing host view")
		}
		return result
	}
	cache.record([]byte(report), now)
	if v := read(now); v.Unknown || v.RebootRequired == nil || *v.RebootRequired || v.CheckedAt == nil || v.CheckedAt.Minute() != 5 {
		t.Fatalf("complete scan: %+v", v)
	}
	if v := read(now.Add(6 * time.Minute)); !v.Unknown || v.Checks[0].Gap != "stale" || v.RebootRequired != nil {
		t.Fatalf("expired scan: %+v", v)
	}
	if v := read(now.Add(16 * time.Minute)); !v.Unknown || v.Host != "" {
		t.Fatal("expired feed")
	}
	pending := strings.Replace(strings.Replace(report, `"updates":[]`, `"updates":[{"component":"lib","installed":"1","candidate":"2"}]`, 1), `"rebootRequired":false`, `"rebootRequired":true`, 1)
	cache.record([]byte(strings.Replace(report, `"rebootRequired":false`, `"rebootRequired":true`, 1)), now)
	if v := read(now); v.Unknown || len(v.Updates) != 0 || v.RebootRequired == nil || !*v.RebootRequired {
		t.Fatal("restart without packages")
	}
	cache.record([]byte(strings.Replace(pending, `"rebootRequired":true`, `"rebootRequired":false`, 1)), now)
	if v := read(now); v.Unknown || len(v.Updates) != 1 || v.RebootRequired == nil || *v.RebootRequired {
		t.Fatal("packages without restart")
	}
	for _, gap := range []string{"null", `"failed"`} {
		cache.record([]byte(strings.Replace(pending, "null", gap, 1)), now)
		if v := read(now); v.Unknown != (gap != "null") || len(v.Updates) != 1 || v.Updates[0].Candidate != "2" || v.RebootRequired == nil || !*v.RebootRequired {
			t.Fatalf("combined: %+v", v)
		}
	}
	for _, data := range []string{
		"", `{}`,
		strings.Replace(report, `"server"`, `"other"`, 1),
		strings.Replace(report, "false", "true", 1),
		strings.Replace(report, `"updates":[]`, `"updates":null`, 1),
		strings.Replace(report, "null", `"incomplete"`, 1),
		strings.Replace(report, `"2030-01-01T11:05:00Z"`, "null", 1),
		strings.Replace(report, `{"name":"packages","observedAt":"2030-01-01T11:05:00Z","gap":null}`, "", 1),
	} {
		cache.record([]byte(data), now)
		if v := read(now); !v.Unknown || v.RebootRequired != nil {
			t.Errorf("false all clear for %s", data)
		}
	}
}
