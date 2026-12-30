package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type reportFixture struct {
	t      *testing.T
	dir    string
	cfg    *PanelConfig
	store  *Store
	server *Server
	now    time.Time
}

func newReportFixture(t *testing.T) *reportFixture {
	t.Helper()
	f := &reportFixture{t: t, dir: t.TempDir(), now: time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)}
	f.token("a", "token-a")
	f.token("b", "token-b")
	raw := strings.ReplaceAll(`{
		"scopes": [{"id": "main", "name": "Main", "checks": ["a/a-1:/", "a/a-1:/srv"]}],
		"checks": [],
		"filesystems": [
			{"host": "a", "installation": "a-1", "token_file": "DIR/a", "valid_for": "5m", "mounts": ["/", "/srv"]},
			{"host": "b", "installation": "b-1", "token_file": "DIR/b", "valid_for": "5m", "mounts": ["/"]}
		]}`, "DIR", f.dir)
	var err error
	if f.cfg, err = ParsePanelConfig([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	if f.store, err = OpenStore(filepath.Join(f.dir, "khnum.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.Close() })
	if f.server, err = NewServer(f.cfg, f.store, "session-token", func() time.Time { return f.now }); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *reportFixture) token(host, value string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, host), []byte(value+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func mountJSON(mount, outcome string) string {
	if outcome != mountOK {
		return `{"mount":"` + mount + `","outcome":"` + outcome + `"}`
	}
	return `{"mount":"` + mount + `","outcome":"ok","usage":{"total_bytes":1000,"free_bytes":300,"available_bytes":250,"inodes_total":10,"inodes_free":4}}`
}

func reportJSON(host, installation string, at time.Time, mounts ...string) string {
	return `{"host":"` + host + `","installation":"` + installation + `","measured_at":"` + at.Format(time.RFC3339Nano) + `","new_field":1,"filesystems":[` + strings.Join(mounts, ",") + `]}`
}

func (f *reportFixture) send(token, body string) (int, string) {
	r := httptest.NewRequest(http.MethodPost, "https://panel.example.org"+filesystemReportPath, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func (f *reportFixture) overview() (ScopeOverview, map[string]CheckView) {
	f.t.Helper()
	states, err := f.store.AllStates(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	o, err := EvaluateScope(f.cfg, "main", states, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	byMount := map[string]CheckView{}
	for _, ch := range o.Checks {
		byMount[ch.Mount] = ch
	}
	return o, byMount
}

// Catches: a machine that reports for another one, or a report token that opens
// anything else.
func TestSenderReportsOnlyForItself(t *testing.T) {
	f := newReportFixture(t)
	mine := reportJSON("a", "a-1", f.now, mountJSON("/", mountOK), mountJSON("/srv", mountOK))
	for name, c := range map[string]struct {
		token, body string
		want        int
	}{
		"other machine":      {"token-b", mine, 403},
		"other installation": {"token-a", reportJSON("a", "a-2", f.now, mountJSON("/", mountOK)), 403},
		"no token":           {"", mine, 401},
		"session token":      {"session-token", mine, 401},
	} {
		if code, body := f.send(c.token, c.body); code != c.want {
			t.Errorf("%s: got %d %s", name, code, body)
		}
	}
	if o, _ := f.overview(); o.Verdict != "incomplete" || o.Counts.Current != 0 {
		t.Fatalf("a refused report was recorded: %+v", o.Counts)
	}
	for _, path := range []string{"/api/overview", "/api/rechecks"} {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
		r.Header.Set("Authorization", "Bearer token-a")
		w := httptest.NewRecorder()
		f.server.Handler().ServeHTTP(w, r)
		if w.Code != 401 {
			t.Errorf("%s with a report token: %d", path, w.Code)
		}
	}

	if code, body := f.send("token-a", mine); code != 200 {
		t.Fatalf("own report: %d %s", code, body)
	}
	f.token("b", "token-a")
	if code, _ := f.send("token-a", mine); code != 401 {
		t.Errorf("a token shared by two machines: %d", code)
	}
	f.token("b", "token-b")
	if err := os.Remove(filepath.Join(f.dir, "a")); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.send("token-a", mine); code != 401 {
		t.Errorf("a revoked token: %d", code)
	}
}

// Catches: a missing, old or repeated reading that looks like free space.
func TestOnlyAFreshReadingShowsFreeSpace(t *testing.T) {
	f := newReportFixture(t)
	start := f.now
	good := reportJSON("a", "a-1", start, mountJSON("/", mountOK), mountJSON("/srv", mountOK))
	send := func(body string) {
		t.Helper()
		if code, answer := f.send("token-a", body); code != 200 {
			t.Fatalf("%d %s", code, answer)
		}
	}
	check := func(when, verdict, gap, outcome string, numbers bool) {
		t.Helper()
		o, mounts := f.overview()
		srv := mounts["/srv"]
		gotGap := ""
		if srv.Gap != nil {
			gotGap = *srv.Gap
		}
		if o.Verdict != verdict || gotGap != gap || srv.Latest.Outcome != outcome || (srv.Latest.Filesystem != nil) != numbers {
			t.Errorf("%s: verdict=%s gap=%q latest=%+v", when, o.Verdict, gotGap, srv.Latest)
		}
	}
	send(good)
	check("fresh", "healthy", "", mountOK, true)
	_, mounts := f.overview()
	if u := *mounts["/"].Latest.Filesystem; u != (FilesystemUsage{TotalBytes: 1000, FreeBytes: 300, AvailableBytes: 250, InodesTotal: 10, InodesFree: 4}) {
		t.Errorf("numbers: %+v", u)
	}

	f.now = start.Add(4 * time.Minute)
	if _, answer := f.send("token-a", good); !strings.Contains(answer, "duplicate_sample") {
		t.Errorf("repeated: %s", answer)
	}
	f.now = start.Add(6 * time.Minute)
	check("a repeated reading must not prolong itself", "incomplete", "stale", mountOK, true)

	send(reportJSON("a", "a-1", f.now, mountJSON("/", mountOK), mountJSON("/srv", mountNotMounted)))
	check("unmounted", "degraded", "", mountNotMounted, false)
	if _, answer := f.send("token-a", reportJSON("a", "a-1", start.Add(5*time.Minute), mountJSON("/", mountOK), mountJSON("/srv", mountOK))); !strings.Contains(answer, "late_sample") {
		t.Errorf("late: %s", answer)
	}
	check("a late reading must not hide it", "degraded", "", mountNotMounted, false)

	f.now = f.now.Add(time.Minute)
	send(reportJSON("a", "a-1", f.now, mountJSON("/", mountOK)))
	check("left out", "degraded", "unreachable", mountUnmeasured, false)

	// A clock slightly ahead must not keep a repaired mount failing.
	f.now = f.now.Add(time.Minute)
	send(reportJSON("a", "a-1", f.now.Add(2*time.Second), mountJSON("/", mountOK), mountJSON("/srv", mountOK)))
	check("mounted again", "healthy", "", mountOK, true)

	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	if f.store, err = OpenStore(filepath.Join(f.dir, "khnum.db")); err != nil {
		t.Fatal(err)
	}
	check("after a restart", "healthy", "", mountOK, true)
}

func TestReportWithWrongReadingsIsRefusedWhole(t *testing.T) {
	f := newReportFixture(t)
	root := mountJSON("/", mountOK)
	for name, mounts := range map[string][]string{
		"duplicate":           {root, root},
		"undeclared":          {root, mountJSON("/other", mountOK)},
		"more free than size": {strings.Replace(root, `"available_bytes":250`, `"available_bytes":2000`, 1)},
		"no size":             {strings.Replace(root, `"total_bytes":1000`, `"total_bytes":0`, 1)},
		"ok without numbers":  {`{"mount":"/","outcome":"ok"}`},
		"numbers when gone":   {strings.Replace(root, `"ok"`, `"not_mounted"`, 1)},
		"unknown outcome":     {mountJSON("/", "fine")},
	} {
		if code, body := f.send("token-a", reportJSON("a", "a-1", f.now, mounts...)); code != 400 {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if _, mounts := f.overview(); mounts["/"].Latest != nil {
		t.Error("part of a refused report was recorded")
	}
}

func TestExampleDiskConfigMatchesExamplePanel(t *testing.T) {
	read := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join("examples", name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	disk, err := parseDiskConfig(read("disk.json"))
	if err != nil {
		t.Fatal(err)
	}
	panel, err := ParsePanelConfig(read("panel.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := panel.Filesystems[0]
	a, _ := json.Marshal([]any{disk.Host, disk.Installation, disk.TokenFile, disk.Mounts})
	b, _ := json.Marshal([]any{want.Host, want.Installation, want.TokenFile, want.Mounts})
	if string(a) != string(b) {
		t.Fatalf("%s\n%s", a, b)
	}
	for _, server := range []string{"http://panel.example.org", "https://panel.example.org/path", "https://user@panel.example.org"} {
		if _, err := parseDiskConfig([]byte(`{"host":"h","installation":"i","mounts":["/"],"server":"` + server + `"}`)); err == nil {
			t.Errorf("accepted server %s", server)
		}
	}
	for _, mounts := range []string{`[]`, `["/","/"]`, `["srv"]`, `["/srv/"]`} {
		if _, err := parseDiskConfig([]byte(`{"host":"h","installation":"i","mounts":` + mounts + `}`)); err == nil {
			t.Errorf("accepted mounts %s", mounts)
		}
	}
}
