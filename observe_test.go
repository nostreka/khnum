package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestObserveWholeFile(t *testing.T) {
	r := declaredRole{name: "caddy"}
	path := filepath.Join(t.TempDir(), "Caddyfile")
	const old = "http://127.0.0.1:8080 {}\n"
	const want = "http://127.0.0.1:8081 {}\n"
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	p := machinePlan{Machine: "lab"}
	check := func(decision string) observedTarget {
		t.Helper()
		p.Observe = nil
		p.file(r, path, want, "reload", "disruptive")
		x := p.Observe[0]
		if x.Decision != decision {
			t.Fatalf("want %s, got %+v", decision, x)
		}
		return x
	}
	check("create")
	write(old)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	original := check("adoption_required")
	p.basis = planBasis{{Machine: "lab", Role: r.name, Target: path, Adopt: original.Live}}
	check("update")
	write(old + "# manual fix\n")
	check("adoption_mismatch")
	p.basis[0].Adopt = ""
	p.basis[0].Applied = original.Live
	x := check("drift")
	if x.Base != original.Live || x.Live == x.Base || x.Desired == x.Base || x.Desired == x.Live {
		t.Fatal(x)
	}
	p.file(declaredRole{name: "disk_health"}, path+".independent", "{}", "use", "disruptive")
	if x.allowsWrite() || !p.Observe[1].allowsWrite() || p.observation("unknown").allowsWrite() {
		t.Fatal(p.Observe)
	}
	write(old)
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	check("drift")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check("drift")
	if err := os.Symlink(path+".missing", path); err != nil {
		t.Fatal(err)
	}
	check("unknown")
	p.basis[0].Role = "disk_health"
	check("owner_unknown")
}

func TestObservePartialExecution(t *testing.T) {
	r := declaredRole{name: "caddy"}
	p := machinePlan{Machine: "lab", basis: planBasis{
		{Machine: "lab", Role: r.name, Target: "file", Applied: "old"},
		{Machine: "lab", Role: r.name, Target: "running config", Applied: "old"},
	}}
	p.observe(r, "file", "old", "new")
	p.observe(r, "running config", "old", "new")
	after := machinePlan{Machine: p.Machine, basis: p.basis}
	after.observe(r, "file", "new", "new")
	after.observe(r, "running config", "old", "new")
	if !p.recordVerified("file", &after) || p.recordVerified("running config", &after) || p.basis[0].Applied != "new" || p.basis[1].Applied != "old" {
		t.Fatal(p.basis)
	}
	after.Observe = nil
	after.observe(r, "running config", "", "new")
	if p.recordVerified("running config", &after) {
		t.Fatal("unknown advanced")
	}
	after.Observe = nil
	after.observe(r, "running config", "new", "new")
	after.Machine = "other"
	if p.recordVerified("running config", &after) {
		t.Fatal("wrong machine advanced")
	}
}

func TestReadBasis(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	const entry = `{"machine":"lab","role":"caddy","target":"file","applied":"old"}`
	for _, input := range []string{
		"[" + entry + "]",
		"[" + entry + "," + entry + "]",
		`[{"machine":"lab","role":"caddy","target":"file","adopt":"absent"}]`,
		`[{"machine":"lab","role":"caddy","role":"other","target":"file","adopt":"a"}]`,
		`[{"machine":"lab","role":"caddy","target":"file","adopt":"a","applied":"b"}]`,
		"null",
		"[]\n---\n[]",
	} {
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := readBasis(path, "lab")
		if (err == nil) != (input == "["+entry+"]") {
			t.Fatalf("%s: %v", input, err)
		}
		if _, err := readBasis(path, "other"); err == nil {
			t.Fatal("accepted foreign state")
		}
	}
}

func TestObserveInterruptedActivation(t *testing.T) {
	r := declaredRole{name: "disk_health", resources: builtInResources["disk_health"]}
	const unit, file, active = "unit khnum-disk-health.socket", unitDir + "khnum-disk-health.socket", "loaded current enabled active"
	written := basisEntry{Machine: "lab", Role: r.name, Target: file, Applied: "content"}
	activated := basisEntry{Machine: "lab", Role: r.name, Target: unit, Applied: active}
	for _, tc := range []struct {
		basis planBasis
		live  string
		want  string
	}{
		{nil, "loaded current disabled inactive", "adoption_required"},
		{planBasis{written}, "loaded current disabled inactive", "update"},
		{planBasis{written, activated}, "loaded stale enabled active", "update"},
		{planBasis{written, activated}, "loaded current disabled active", "drift"},
		{planBasis{activated}, "loaded stale enabled active", "drift"},
	} {
		p := machinePlan{Machine: "lab", basis: tc.basis}
		p.observe(r, unit, tc.live, active)
		if got := p.Observe[0].Decision; got != tc.want {
			t.Errorf("%+v: got %s, want %s", tc, got, tc.want)
		}
	}
}
