package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

func TestUnsafeDiskProbeSkipsHTTP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe")
	must(t, os.WriteFile(path, []byte("test"), 0600))
	must(t, os.Chmod(path, 0777))
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unsafe probe activated") }))
	defer s.Close()
	var p machinePlan
	p.fileMode(declaredRole{name: "disk_health"}, path, "test", 0755, "use", "routine")
	p.askDisks(s.URL, safeProbe(path))
	if len(p.Changes) != 1 || !strings.HasSuffix(p.Changes[0].Actual, " 0777") || p.Changes[0].Desired != "0:0 0755" || len(p.Missing) != 1 {
		t.Fatalf("%+v", p)
	}
}

func TestDiskAnswerIsNotDrift(t *testing.T) {
	for _, tc := range []struct {
		body              string
		problems, missing int
	}{
		{`{"raid":"ok","smart":"ok"}`, 0, 0},
		{`{"raid":"md0 degraded","smart":"ok"}`, 1, 0},
		{`{"smart":"ok"}`, 0, 0},
		{`{}`, 0, 1},
		{`<html>`, 0, 1},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(tc.body)) }))
		var p machinePlan
		p.askDisks(s.URL, true)
		s.Close()
		if len(p.Problems) != tc.problems || len(p.Missing) != tc.missing || len(p.Changes) != 0 {
			t.Errorf("%s: %+v", tc.body, p)
		}
	}
}

// Only the kernel paths and smartctl are replaced. The rest is the installed program.
func TestDiskProbe(t *testing.T) {
	dir := t.TempDir()
	member := func(array, degraded, state string) {
		md := filepath.Join(dir, array, "md")
		must(t, os.MkdirAll(filepath.Join(md, "dev-a"), 0o755))
		for name, value := range map[string]string{"array_state": "clean", "level": "raid1", "degraded": degraded, "dev-a/state": state} {
			must(t, os.WriteFile(filepath.Join(md, name), []byte(value+"\n"), 0o644))
		}
	}
	member("md0", "0", "in_sync")
	member("md1", "1", "in_sync")
	member("md2", "0", "faulty")
	smartctl := filepath.Join(dir, "smartctl")
	must(t, os.WriteFile(smartctl, []byte(`#!/bin/sh
case "$4" in
/dev/sda) echo '{"smart_status":{"passed":true},"ata_smart_attributes":{"table":[{"id":197,"raw":{"value":0}}]}}' ;;
/dev/sdb) echo '{"smart_status":{"passed":true},"ata_smart_attributes":{"table":[{"id":197,"raw":{"value":2}}]}}' ;;
/dev/nvme0n1) echo '{"smart_status":{"passed":true},"nvme_smart_health_information_log":{"critical_warning":0,"media_errors":0,"percentage_used":95}}' ;;
/dev/nvme1n1) echo '{"smart_status":{"passed":false}}' ;;
esac
`), 0o755))
	script := filepath.Join(dir, "probe.py")
	source := strings.NewReplacer(`"/sys/block"`, `"`+dir+`"`, "/usr/sbin/smartctl", smartctl).Replace(diskProbe)
	must(t, os.WriteFile(script, []byte(source), 0o644))
	config := filepath.Join(dir, "config.json")
	for _, tc := range []struct{ method, config, want string }{
		{"GET", `{"arrays":["md0"],"drives":["/dev/sda"]}`, `{"raid": "ok", "smart": "ok"}`},
		{"GET", `{"arrays":["md0","md1","md2","md3"],"drives":[]}`, `{"raid": "md1 degraded, md2 faulty member, md3 missing"}`},
		{"GET", `{"arrays":[],"drives":["/dev/sdb","/dev/nvme0n1","/dev/nvme1n1","/dev/sdc"]}`,
			`{"smart": "sdb 2 pending sectors, nvme0n1 95% worn, nvme1n1 failing, sdc unreadable"}`},
		{"HEAD", `{"arrays":["md1"],"drives":[]}`, ""},
	} {
		must(t, os.WriteFile(config, []byte(tc.config), 0o644))
		cmd := exec.Command("python3", "-I", script, config)
		cmd.Stdin = strings.NewReader(tc.method + " / HTTP/1.1\r\nHost: lab\r\n\r\n")
		out, err := cmd.Output()
		must(t, err)
		head, body, _ := strings.Cut(string(out), "\r\n\r\n")
		if !strings.HasPrefix(head, "HTTP/1.1 200 OK\r\n") || strings.TrimSpace(body) != tc.want {
			t.Errorf("%s: %q", tc.config, out)
		}
	}
}

func TestSimulatedInstall(t *testing.T) {
	const alone = "Reading package lists...\nInst smartmontools (7.4-2build1 Ubuntu:24.04/noble [amd64])\nConf smartmontools (7.4-2build1 Ubuntu:24.04/noble [amd64])\n"
	for _, tc := range []struct{ out, version, others string }{
		{alone, "7.4-2build1", ""},
		{"Inst libc6 [2.39-0ubuntu8] (2.39-0ubuntu9 Ubuntu:24.04/noble [amd64])\n" + alone, "7.4-2build1", "libc6"},
		{"Remv monitor [1.0]\n" + alone, "7.4-2build1", "monitor"},
		{"Conf broken (1.0 local [all])\n" + alone, "7.4-2build1", "broken"},
		{"0 upgraded, 0 newly installed\n", "", ""},
	} {
		version, others := simulatedInstall(tc.out, "smartmontools")
		if version != tc.version || strings.Join(others, " ") != tc.others {
			t.Errorf("%q: %q %q", tc.out, version, others)
		}
	}
}
