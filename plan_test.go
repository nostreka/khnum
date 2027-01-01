package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanRunningConfig(t *testing.T) {
	r := declaredRole{name: "caddy", location: "test:4:3"}
	want := []byte("{\"apps\":{\"upstream\":9000,\"port\":8080}}")
	for _, tc := range []struct {
		data             string
		changes, missing int
	}{
		{"{\"apps\":{\"port\":8080,\"upstream\":9000}}", 0, 0},
		{"{\"apps\":{\"upstream\":9001,\"port\":8080}}", 1, 0},
		{"not JSON", 0, 1},
		{"null", 0, 1},
	} {
		var p machinePlan
		p.compareRunning(r, "admin", []byte(tc.data), want)
		if len(p.Changes) != tc.changes || len(p.Missing) != tc.missing {
			t.Fatalf("%s: %+v", tc.data, p)
		}
		if tc.changes > 0 {
			d := p.Changes[0]
			if d.Location != r.location || !strings.Contains(d.Effect, "reload") || d.Risk != "disruptive" {
				t.Fatal(d)
			}
		}
	}
}

func TestPlanFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	check := func() machinePlan {
		var p machinePlan
		p.file(declaredRole{}, path, "desired", "reload", "disruptive")
		return p
	}
	if p := check(); len(p.Changes) != 1 || p.Changes[0].Actual != "absent" {
		t.Fatal(p)
	}
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	p := check()
	if len(p.Changes) != 2 || p.Changes[1].Actual != digest("original") || p.Changes[1].Desired != digest("desired") {
		t.Fatal(p)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
		t.Fatal("file changed")
	}
	path2 := path + ".link"
	if err := os.Symlink(path, path2); err != nil {
		t.Fatal(err)
	}
	path = path2
	if p := check(); len(p.Missing) != 1 || len(p.Changes) != 0 {
		t.Fatal(p)
	}
}

func TestPlanHTTPFailureIsNotDrift(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "HEAD" || r.URL.Path != "/" {
			t.Error("unexpected request")
		}
		http.Redirect(w, r, "/other", 302)
	}))
	defer s.Close()
	var p machinePlan
	p.probe(s.URL, true)
	if len(p.Problems) != 1 || len(p.Changes) != 0 || len(p.Missing) != 0 {
		t.Fatal(p)
	}
}

func TestPlanValidatesBeforeReading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid")
	if err := os.WriteFile(path, []byte("version: 0"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if runPlan([]string{path}, &out, &stderr) != 2 || out.Len() != 0 || stderr.Len() == 0 {
		t.Fatal(out.String(), stderr.String())
	}
}

func TestWritableDiskProbeSkipsHTTP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(path, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0777); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unsafe probe activated") }))
	defer s.Close()
	var p machinePlan
	allowed := p.checkDiskProbe(declaredRole{name: "disk_health"}, path)
	p.probe(s.URL, allowed)
	if allowed || len(p.Changes) != 1 || !strings.HasSuffix(p.Changes[0].Actual, " 0777") || p.Changes[0].Desired != "0:0 0755" || len(p.Missing) != 1 {
		t.Fatalf("%+v", p)
	}
}
