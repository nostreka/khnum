package main

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (f *reportFixture) measure(at time.Time, metrics string) {
	f.t.Helper()
	mount := strings.Replace(mountJSON("/", mountOK), `"total_bytes"`, `"shared_space":"APFS disk3","total_bytes"`, 1)
	body := reportJSON("a", "a-1", at, mount, mountJSON("/srv", mountUnmeasured))
	if strings.Contains(metrics, `"state"`) {
		body = reportJSON("a", "a-1", at)
	}
	code, msg := f.send("token-a", strings.Replace(body, `"new_field":1`, `"resources":`+metrics, 1))
	if code != 200 {
		f.t.Fatal(code, msg)
	}
}

func (f *reportFixture) history() resourceView {
	f.t.Helper()
	req := httptest.NewRequest("GET", "http://127.0.0.1/api/resources?host=a", nil)
	req.Header.Set("Authorization", "Bearer session-token")
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, req)
	var v resourceView
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil {
		f.t.Fatal(w.Code, w.Body.String())
	}
	return v
}

func TestResourceHistory(t *testing.T) {
	f := newReportFixture(t)
	start := f.now
	first := `{"boot":"one","cpu_percent":0,"received_bytes":200,"sent_bytes":700}`
	f.measure(start, first)
	if _, ok := f.history().Values["rx"]; ok {
		t.Fatal("rate without baseline")
	}
	f.now = start.Add(time.Minute)
	f.measure(f.now, `{"boot":"one","cpu_percent":60,"received_bytes":320,"sent_bytes":700}`)
	f.measure(start.Add(time.Second), first)
	f.measure(f.now, first)
	v := f.history()
	if len(v.Hourly) != 1 || v.Hourly[0].Values["cpu"] != 30 || v.Values["rx"] != 2 || v.Values["cpu"] != 60 || v.Values["/"] != 250 {
		t.Fatalf("bad aggregation: %+v", v)
	}
	if tx, ok := v.Values["tx"]; !ok || tx != 0 {
		t.Fatal("lost real idle interval")
	}
	if _, ok := v.Values["/srv"]; ok {
		t.Fatal("missing disk became zero")
	}
	if _, checks := f.overview(); checks["/"].Latest.Filesystem.SharedSpace != "APFS disk3" {
		t.Fatal("lost shared space")
	}
	f.now = f.now.Add(time.Minute)
	f.measure(f.now, first)
	if _, ok := f.history().Values["rx"]; ok {
		t.Fatal("rate across counter reset")
	}
	f.now = f.now.Add(time.Minute)
	f.measure(f.now, `{"boot":"two","received_bytes":500}`)
	if _, ok := f.history().Values["rx"]; ok {
		t.Fatal("rate across reboot")
	}
	f.now = f.now.Add(3 * time.Hour)
	f.measure(f.now, `{"boot":"two","received_bytes":600,"ram_total_bytes":100,"ram_used_bytes":50}`)
	v = f.history()
	if _, ok := v.Values["rx"]; ok || len(v.Hourly) != 2 || v.Values["ram"] != 50 {
		t.Fatalf("gap filled: %+v", v)
	}
	f.now = f.now.Add(25 * time.Hour)
	if err := f.store.pruneResources(t.Context(), f.now); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM observations`).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if got := f.history(); len(got.Hourly) != 2 || got.Hourly[0].Values["cpu"] != 20 || got.Hourly[0].Values["rx"] != 2 || got.ValidUntil.After(f.now) || got.State != "running" {
		t.Fatalf("expiry changed the result: %+v", got)
	}
	f.now = f.now.Add(resourceRetention)
	if err := f.store.pruneResources(t.Context(), f.now); err != nil {
		t.Fatal(err)
	}
	if !f.history().MeasuredAt.IsZero() {
		t.Fatal("expired reading visible")
	}
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM resource_hourly`).Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestResourceLifecycle(t *testing.T) {
	f := newReportFixture(t)
	f.cfg.resources["a"].Sleeps = "Lid closed"
	for _, state := range []string{"sleeping", "stopped"} {
		f.now = f.now.Add(time.Minute)
		f.measure(f.now, `{"state":"`+state+`"}`)
		_, checks := f.overview()
		if ch := checks["/"]; ch.Latest.Outcome != state || (ch.Expected != nil) != (state == "sleeping") {
			t.Fatal(ch)
		}
		if v := f.history(); v.State != state || len(v.Values) != 0 || len(v.Hourly) != 0 {
			t.Fatal(v)
		}
	}
	f.now = f.now.Add(time.Minute)
	f.measure(f.now, `{"cpu_percent":20}`)
	if f.history().State != "running" {
		t.Fatal("did not resume")
	}
	f.now = f.now.Add(time.Minute)
	f.measure(f.now, `{"state":"sleeping"}`)
	f.now = f.now.Add(time.Minute)
	if code, msg := f.send("token-a", reportJSON("a", "a-1", f.now, mountJSON("/", mountOK), mountJSON("/srv", mountOK))); code != 200 {
		t.Fatal(code, msg)
	}
	if v := f.history(); v.State != "running" || v.Values["/"] != 250 {
		t.Fatal(v)
	}
	f.now = f.now.Add(time.Hour)
	if _, checks := f.overview(); checks["/"].Expected == nil || checks["/"].Expected.Kind != "sleep" {
		t.Fatal("expired disk reading did not respect expected sleep")
	}
	f.cfg.Filesystems[0].Installation = "a-2"
	if !f.history().MeasuredAt.IsZero() {
		t.Fatal("inherited old installation")
	}
	req := httptest.NewRequest("GET", "http://127.0.0.1/api/resources?host=a", nil)
	req.Header.Set("Authorization", "Bearer token-a")
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatal("report token read history")
	}
}

func TestInvalidResourcesRejectWholeReport(t *testing.T) {
	f := newReportFixture(t)
	for _, bad := range []string{`{"cpu_percent":101}`, `{"ram_used_bytes":5,"ram_total_bytes":4}`, `{"state":"sleeping","cpu_percent":0}`} {
		body := reportJSON("a", "a-1", f.now, mountJSON("/", mountOK))
		if code, _ := f.send("token-a", strings.Replace(body, `"new_field":1`, `"resources":`+bad, 1)); code != 400 {
			t.Fatal(code, bad)
		}
	}
	if o, _ := f.overview(); o.Counts.Current != 0 {
		t.Fatal(o)
	}
}

func TestResourceClockRecovery(t *testing.T) {
	for _, scenario := range []string{"disk sender ahead", "panel clock corrected"} {
		t.Run(scenario, func(t *testing.T) {
			f := newReportFixture(t)
			now := f.now
			future := now.Add(48 * time.Hour)
			if scenario == "disk sender ahead" {
				if code, msg := f.send("token-a", reportJSON("a", "a-1", future, mountJSON("/", mountOK))); code != 200 {
					t.Fatal(code, msg)
				}
				var count int
				if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM resource_hourly`).Scan(&count); err != nil || count != 0 {
					t.Errorf("future disk buckets: %d, %v", count, err)
				}
			} else {
				f.now = future
				f.measure(f.now, `{"boot":"one","cpu_percent":90,"received_bytes":10,"sent_bytes":20}`)
				f.now = now
			}
			if !f.history().MeasuredAt.IsZero() {
				t.Error("future measurement visible")
			}
			f.now = now.Add(time.Minute)
			f.measure(f.now, `{"boot":"one","cpu_percent":25,"received_bytes":100,"sent_bytes":200}`)
			v := f.history()
			if !v.MeasuredAt.Equal(f.now) || v.Values["cpu"] != 25 || len(v.Hourly) != 1 || !v.Hourly[0].At.Equal(now.Truncate(time.Hour)) || v.Hourly[0].Values["cpu"] != 25 {
				t.Fatalf("history after correction: %+v", v)
			}
			for _, key := range []string{"rx", "tx"} {
				if _, ok := v.Values[key]; ok {
					t.Fatalf("unexpected %s after clock correction", key)
				}
			}
			f.now = f.now.Add(time.Minute)
			f.measure(f.now, `{"boot":"one","cpu_percent":35,"received_bytes":220,"sent_bytes":380}`)
			if got := f.history(); got.Values["rx"] != 2 || got.Values["tx"] != 3 || got.Hourly[0].Values["cpu"] != 30 {
				t.Fatalf("second sample: %+v", got)
			}
		})
	}
}

// Catches: a dashboard token that opens the rest of the panel, a token that
// works after it was withdrawn, and a silent machine that looks measured.
func TestMetricsToken(t *testing.T) {
	f := newReportFixture(t)
	f.token("metrics", "metrics-token")
	f.cfg.MetricsTokenFile = filepath.Join(f.dir, "metrics")
	f.cfg.resources["a"].Name = "Alpha"
	f.measure(f.now, `{"boot":"one","cpu_percent":12.5,"ram_used_bytes":25,"ram_total_bytes":100}`)
	get := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "http://127.0.0.1"+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		f.server.Handler().ServeHTTP(w, req)
		return w
	}
	f.now = f.now.Add(time.Minute)
	w := get("/api/machines", "metrics-token")
	var v struct {
		Now      time.Time
		Machines []machineView
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || len(v.Machines) != 2 {
		t.Fatal(w.Code, w.Body.String())
	}
	a, b := v.Machines[0], v.Machines[1]
	if a.Name != "Alpha" || a.State != "running" || *a.CPU != 12.5 || *a.RAMTotal != 100 || !a.ValidUntil.Equal(a.MeasuredAt.Add(5*time.Minute)) {
		t.Fatalf("bad reading: %+v", a)
	}
	if len(a.Filesystems) != 2 || a.Filesystems[0].Usage.FreeBytes != 300 || a.Filesystems[1].Usage != nil {
		t.Fatalf("bad disks: %+v", a.Filesystems)
	}
	if b.MeasuredAt != nil || b.CPU != nil || b.State != "" || b.Filesystems[0].MeasuredAt != nil {
		t.Fatalf("silent machine looks measured: %+v", b)
	}
	for path, want := range map[string]int{"/api/resources?host=a": 200, "/api/overview?scope=main": 401, "/api/rechecks": 401, "/api/checks": 401} {
		if got := get(path, "metrics-token").Code; got != want {
			t.Errorf("%s: got %d, want %d", path, got, want)
		}
	}
	if code, _ := f.send("metrics-token", reportJSON("a", "a-1", f.now, mountJSON("/", mountOK))); code != 401 {
		t.Error("the metrics token can report:", code)
	}
	if get("/api/machines", "token-a").Code != 401 || get("/api/machines", "").Code != 401 {
		t.Error("machines open without the metrics token")
	}
	f.token("metrics", "")
	if get("/api/machines", "metrics-token").Code != 401 || get("/api/machines", "").Code != 401 {
		t.Error("withdrawn token still works")
	}
}
