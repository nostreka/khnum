package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const operationsConfig = `{
	"scopes": [{"id": "main", "name": "Main", "checks": ["web"]}],
	"checks": [{"id": "web", "host": "h1", "installation": "i", "check": "http", "url": "http://127.0.0.1:1/", "expect": "ok", "timeout": "1s", "interval": "1m", "valid_for": "3m"}],
	"operations": {"url": "https://runner.example.org/operations", "run_url": "https://runner.example.org/run?tab=run", "timeout": "5s", "interval": "5m", "machines": {"app-01": "h1"}},
	"resources": [{"host": "h1", "name": "Server one"}]
}`

const operationsDocument = `{"catalog_at": "2030-01-10T12:00:00Z", "revision": "abc", "operations": [
	{"name": "disk-probe", "summary": "Install the disk probe", "target": "disk_nodes", "hosts": ["app-01", "app-02"], "risk": "low", "executor": "ansible", "sources": ["probe.yml", "shared.yml"],
	 "steps": [{"mode": "check", "inputs": []}, {"mode": "apply", "blocked": "Uses credentials", "reason": "local_credentials"}, {"mode": "verify", "inputs": []}]},
	{"name": "other", "summary": "Shares a playbook", "target": "one host", "risk": "low", "executor": "ansible", "sources": ["shared.yml"],
	 "steps": [{"mode": "check", "inputs": [{"host": true, "hosts": ["app-01"]}]}]}],
	"procedures": [{"name": "restore", "summary": "Restore by hand", "target": "one service", "risk": "high", "executor": "manual", "steps": [{"mode": "apply", "blocked": "By hand", "reason": "manual"}]}],
	"latest_runs": [
	{"playbook": "shared.yml", "mode": "check", "started": "2030-01-10T11:00:00Z", "finished": "2030-01-10T11:01:00Z", "status": "failed", "hosts": ["app-02"]},
	{"playbook": "probe.yml", "mode": "apply", "started": "2030-01-09T11:00:00Z", "finished": "2030-01-09T11:01:00Z", "status": "succeeded", "hosts": ["app-01"]},
	{"name": "disk-probe", "mode": "check", "started": "2030-01-08T11:00:00Z", "finished": "2030-01-08T11:01:00Z", "status": "succeeded", "hosts": []}]}`

// Catches: an installation standing in for a check of the result, a group shown
// as less than it is, a forbidden or outdated step that can be opened, and a
// run of a shared playbook credited to one operation.
func TestOperationFactsStayApart(t *testing.T) {
	cfg, err := ParsePanelConfig([]byte(operationsConfig))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePanelConfig([]byte(strings.Replace(operationsConfig, `"app-01": "h1"`, `"app-01": "missing"`, 1))); err == nil {
		t.Error("an unknown machine was accepted")
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "khnum.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2030, 1, 10, 12, 1, 0, 0, time.UTC)
	server, err := NewServer(cfg, store, "session-token", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	read := func(token string, want int) OperationsView {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/operations", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		var view OperationsView
		if w.Code != want || want == http.StatusOK && json.Unmarshal(w.Body.Bytes(), &view) != nil {
			t.Fatalf("got %d: %s", w.Code, w.Body)
		}
		return view
	}
	record := func(data, failure string) error {
		return recordOperationReading(context.Background(), store, []byte(data), failure, now)
	}
	read("wrong", http.StatusUnauthorized)
	if view := read("session-token", http.StatusOK); !view.Unknown || len(view.Operations) != 0 {
		t.Fatalf("catalog before the first read: %+v", view)
	}
	if err := record(operationsDocument, ""); err != nil {
		t.Fatal(err)
	}
	view := read("session-token", http.StatusOK)
	probe, other, restore := view.Operations[0], view.Operations[1], view.Operations[2]
	if view.Unknown || len(probe.Hosts) != 2 || probe.Hosts[0] != (OperationHost{"app-01", "Server one", "h1"}) || probe.Hosts[1].Name != "app-02" {
		t.Fatalf("scope: %+v", view)
	}
	if want := time.Date(2030, 1, 10, 12, 15, 0, 0, time.UTC); view.ValidUntil == nil || !view.ValidUntil.Equal(want) {
		t.Errorf("valid until %v, want %v", view.ValidUntil, want)
	}
	check, apply, verify := probe.Steps[0], probe.Steps[1], probe.Steps[2]
	if check.URL != "https://runner.example.org/run?mode=check&select=disk-probe&tab=run" || check.Last.Status != "succeeded" || check.Last.SharedWith != nil {
		t.Errorf("check: %+v %+v", check, check.Last)
	}
	if apply.URL != "" || apply.Reason != "local_credentials" || apply.Last == nil || len(apply.Last.Hosts) != 1 {
		t.Errorf("apply: %+v", apply)
	}
	if verify.Last != nil || verify.URL == "" {
		t.Errorf("the installation counts as a check of the result: %+v", verify)
	}
	if last := other.Steps[0].Last; last == nil || len(last.SharedWith) != 1 || last.SharedWith[0] != "disk-probe" || len(other.Steps[0].Choices) != 1 {
		t.Errorf("shared playbook: %+v", other.Steps[0])
	}
	if !restore.Procedure || restore.Steps[0].URL != "" || restore.Steps[0].Reason != "manual" {
		t.Errorf("procedure: %+v", restore)
	}

	closed := func(name string) {
		t.Helper()
		view := read("session-token", http.StatusOK)
		if !view.Unknown || len(view.Operations) != 3 || view.Operations[0].Steps[0].URL != "" || view.Operations[0].Steps[0].Last == nil {
			t.Errorf("%s: %+v", name, view)
		}
	}
	unblocked := strings.Replace(operationsDocument, `"blocked": "By hand", `, "", 1)
	if record(unblocked, "") == nil {
		t.Error("a procedure that can run was accepted")
	}
	closed("invalid catalog")
	if err := record("", "timeout"); err != nil {
		t.Fatal(err)
	}
	closed("failed read")
	now = now.Add(20 * time.Minute)
	if err := record(operationsDocument, ""); err != nil {
		t.Fatal(err)
	}
	closed("old catalog")
}
