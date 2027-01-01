package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const declarationSample = `version: 1
machines:
  lab-01:
    roles:
      disk_health:
        arrays: [md0]
        drives: [/dev/nvme0n1]
      caddy:
        routes:
          - listen: 127.0.0.1:8080
            upstream: 127.0.0.1:9000
`

func TestDeclarationParameters(t *testing.T) {
	input := declarationSample + `  lab-02:
    roles:
      caddy:
        routes: [{listen: '[::1]:8080', upstream: '127.0.0.1:9000'}]
`
	roles, err := readDeclaration(strings.NewReader(input), builtInResources)
	if err != nil {
		t.Fatal(err)
	}
	if len(roles) != 3 || roles[0].arrays[0] != "md0" || roles[0].drives[0] != "/dev/nvme0n1" || roles[1].routes[0].listen.Port() != 8080 || roles[2].machine != "lab-02" || roles[2].routes[0].upstream.Port() != 9000 {
		t.Fatalf("roles: %+v", roles)
	}
}

func TestDeclarationConflictingRoles(t *testing.T) {
	for _, id := range builtInResources["caddy"] {
		resources := map[string][]roleResource{"disk_health": {id}, "caddy": {id}}
		roles, err := readDeclaration(strings.NewReader(declarationSample), resources)
		if err == nil || roles != nil {
			t.Fatalf("accepted shared %v", id)
		}
		for _, want := range []string{"lab-01", id.kind, id.name, "disk_health", "5:7", "caddy", "8:7"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("missing %q in %v", want, err)
			}
		}
	}
}

func TestDeclarationRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct{ old, new, want string }{
		{"version: 1", "version: 2", "1:10: unsupported version"},
		{"version: 1", "version: '1'", "unsupported version"},
		{"version: 1", "version: 1\nversion: 1", "duplicate"},
		{"lab-01", "../test", "invalid machine"},
		{"disk_health", "custom", "unknown role"},
		{"md0", "md0, md0", "duplicate device"},
		{"/dev/nvme0n1", "/dev/../etc", "invalid"},
		{"arrays: [md0]", "files: []", "unknown field"},
		{"routes:", "command: whoami\n        routes:", "9:9: unknown field"},
		{"listen:", "validate: whoami\n            listen:", "unknown field"},
		{"8080", "8081; whoami", "literal IP"},
		{"8080", "65536", "literal IP"},
		{"9000", "0", "literal IP"},
		{"127.0.0.1:9000", "'[fe80::1%bad]:9000'", "literal IP"},
		{"upstream:", "listen: 127.0.0.1:8081\n            upstream:", "duplicate"},
		{"9000", "9000\n          - {listen: '127.0.0.1:8080', upstream: '127.0.0.1:9001'}", "duplicate listener"},
		{"9000", "9000\n---\nversion: 1", "second document"},
		{"arrays: [md0]\n        drives: [/dev/nvme0n1]", "arrays: &a [md0]\n        drives: *a", "device list"},
	} {
		input := strings.Replace(declarationSample, tc.old, tc.new, 1)
		roles, err := readDeclaration(strings.NewReader(input), builtInResources)
		if err == nil || roles != nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("replacement %q: got %v, want %q and no roles", tc.new, err, tc.want)
		}
	}
}

func TestValidateCLI(t *testing.T) {
	var out, stderr bytes.Buffer
	if code := runValidate([]string{"examples/declaration.json"}, &out, &stderr); code != 0 || !strings.Contains(out.String(), "lab-01 file /etc/caddy/Caddyfile owned by caddy") || !strings.Contains(out.String(), "owned by disk_health") {
		t.Fatalf("exit %d: %s %s", code, out.String(), stderr.String())
	}
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "bad.yaml")
	input := strings.Replace(declarationSample, "version: 1", "version: 99", 1)
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := runValidate([]string{path}, &out, &stderr); code != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), path+":1:10") {
		t.Fatalf("exit %d: %s %s", code, out.String(), stderr.String())
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != input {
		t.Fatal("input changed", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatal("unexpected output files", entries, err)
	}
}

func TestDiskListenerConflict(t *testing.T) {
	const disk = "      disk_health: {arrays: [md0], drives: []}\n"
	for _, addr := range []string{"127.0.0.1:9000", "0.0.0.0:9000", "[::ffff:127.0.0.1]:9000", "127.0.0.1:8080"} {
		proxy := "      caddy: {routes: [{listen: '" + addr + "', upstream: '127.0.0.1:9000'}]}\n"
		for _, roles := range []string{disk + proxy, proxy + disk} {
			input := "version: 1\nmachines:\n  lab-01:\n    roles:\n" + roles
			got, err := readDeclaration(strings.NewReader(input), builtInResources)
			if addr == "127.0.0.1:8080" {
				if err != nil {
					t.Fatal(err)
				}
				continue
			}
			if got != nil || err == nil || !strings.Contains(err.Error(), "disk_health") || !strings.Contains(err.Error(), "caddy") {
				t.Errorf("accepted conflict or missing diagnostic for %s: %v", roles, err)
			}
		}
	}
}
