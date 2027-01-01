package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const editedYAML = `# Lab machines
version: 1
owner: "platform team" # not known to Khnum
machines:
  lab-01:
    policy: {drift: observe}   # keep   the spacing
    roles:
      disk_health:
        arrays: [md0]
        drives:
          - /dev/sda # first bay
          - '/dev/sdb'
      caddy:
        routes:
          # public site
          - listen: '127.0.0.1:8080' # main
            upstream: 127.0.0.1:9001
          - upstream: "127.0.0.1:9002"
            listen: "127.0.0.1:8081"
  lab-02:
    roles:
      etcd: {port: 2379}
      future_role: {enabled: true}
      caddy: {routes: [{listen: '127.0.0.1:8080', upstream: '127.0.0.1:9000'}]}
`

// Catches: an edit that reformats the file, loses a comment or an unknown
// entry, or puts the new value somewhere else.
func TestEditKeepsTheRestOfTheFile(t *testing.T) {
	const pretty = "{\n  \"version\": 1,\n  \"machines\": {\"m\": {\"roles\": {\n    \"disk_health\": {\"arrays\": [], \"drives\": [\"/dev/sda\"]},\n    \"caddy\": {\"routes\": [\n      {\"listen\": \"127.0.0.1:1\", \"upstream\": \"127.0.0.1:2\"},\n      {\"listen\": \"127.0.0.1:3\", \"upstream\": \"127.0.0.1:4\"}\n    ]}\n  }}}\n}"
	for _, tc := range []struct {
		name, text, machine string
		change              func(*machineParams)
		replace             []string // pairs of old and new text
	}{
		{"values", editedYAML, "lab-01", func(m *machineParams) {
			m.Caddy.Routes[0].Listen = "127.0.0.1:8090"
			m.Caddy.Routes[0].Upstream = "[::1]:9001"
			m.Caddy.Routes[1].Upstream = "127.0.0.1:9003"
			m.Disks.Drives[1] = "/dev/sdc"
		}, []string{"'127.0.0.1:8080' # main", "'127.0.0.1:8090' # main", "127.0.0.1:9001", "'[::1]:9001'", "9002", "9003", "/dev/sdb", "/dev/sdc"}},
		{"swapped listeners", editedYAML, "lab-01", func(m *machineParams) {
			m.Caddy.Routes[0].Listen, m.Caddy.Routes[1].Listen = m.Caddy.Routes[1].Listen, m.Caddy.Routes[0].Listen
		}, []string{"'127.0.0.1:8080' # main", "'127.0.0.1:8081' # main", `"127.0.0.1:8081"`, `"127.0.0.1:8080"`}},
		{"added", editedYAML, "lab-01", func(m *machineParams) {
			m.Disks.Arrays = append(m.Disks.Arrays, "md1")
			m.Disks.Drives = append(m.Disks.Drives, "/dev/sdc")
			m.Caddy.Routes = append(m.Caddy.Routes, routeParam{Listen: "127.0.0.1:8082", Upstream: "127.0.0.1:9004"})
		}, []string{"[md0]", "[md0, md1]", "'/dev/sdb'\n", "'/dev/sdb'\n          - '/dev/sdc'\n",
			"listen: \"127.0.0.1:8081\"\n", "listen: \"127.0.0.1:8081\"\n          - listen: \"127.0.0.1:8082\"\n            upstream: \"127.0.0.1:9004\"\n"}},
		{"removed", editedYAML, "lab-01", func(m *machineParams) {
			m.Disks.Drives = []string{}
			m.Caddy.Routes = m.Caddy.Routes[1:]
		}, []string{"drives:\n          - /dev/sda # first bay\n          - '/dev/sdb'\n", "drives: []\n",
			"          - listen: '127.0.0.1:8080' # main\n            upstream: 127.0.0.1:9001\n", ""}},
		{"flow style", editedYAML, "lab-02", func(m *machineParams) {
			m.Caddy.Routes = append(m.Caddy.Routes, routeParam{Listen: "127.0.0.1:81", Upstream: "127.0.0.1:82"})
		}, []string{"9000'}]", "9000'}, {listen: '127.0.0.1:81', upstream: '127.0.0.1:82'}]"}},
		{"only route replaced, flow style", editedYAML, "lab-02", func(m *machineParams) {
			m.Caddy.Routes = []routeParam{{Listen: "127.0.0.1:81", Upstream: "127.0.0.1:82"}}
		}, []string{"{listen: '127.0.0.1:8080', upstream: '127.0.0.1:9000'}", "{listen: '127.0.0.1:81', upstream: '127.0.0.1:82'}"}},
		{"all routes replaced, block style", editedYAML, "lab-01", func(m *machineParams) {
			m.Caddy.Routes = []routeParam{{Listen: "127.0.0.1:81", Upstream: "127.0.0.1:82"}}
		}, []string{"          - listen: '127.0.0.1:8080' # main\n            upstream: 127.0.0.1:9001\n          - upstream: \"127.0.0.1:9002\"\n            listen: \"127.0.0.1:8081\"\n",
			"          - listen: \"127.0.0.1:81\"\n            upstream: \"127.0.0.1:82\"\n"}},
		{"Windows line endings", strings.ReplaceAll(editedYAML, "\n", "\r\n"), "lab-01", func(m *machineParams) {
			m.Disks.Drives = append(m.Disks.Drives, "/dev/sdc")
		}, []string{"'/dev/sdb'\r\n", "'/dev/sdb'\r\n          - '/dev/sdc'\r\n"}},
		{"JSON", pretty, "m", func(m *machineParams) {
			m.Disks.Arrays = []string{"md0"}
			m.Caddy.Routes[1] = routeParam{Listen: "127.0.0.1:5", Upstream: "127.0.0.1:6"}
		}, []string{`"arrays": []`, `"arrays": ["md0"]`, `{"listen": "127.0.0.1:3", "upstream": "127.0.0.1:4"}`, `{"listen": "127.0.0.1:5", "upstream": "127.0.0.1:6"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := readEditable(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			mine := copyParams(t, base.machine(tc.machine))
			tc.change(&mine)
			after, conflicts, err := mergeEdit(base, base, mine)
			if err != nil || len(conflicts) > 0 {
				t.Fatal(conflicts, err)
			}
			want := tc.text
			for i := 0; i < len(tc.replace); i += 2 {
				if strings.Count(want, tc.replace[i]) != 1 {
					t.Fatalf("%q is not unique in the test", tc.replace[i])
				}
				want = strings.Replace(want, tc.replace[i], tc.replace[i+1], 1)
			}
			if after.text != want {
				t.Fatalf("got\n%s\nwant\n%s", after.text, want)
			}
		})
	}
}

// Catches: an edit under an anchor that also changes the unknown entry, such as
// a policy, that refers to it.
func TestEditRefusesAnchors(t *testing.T) {
	const text = `version: 1
machines:
  m:
    roles:
      disk_health: {arrays: [md0], drives: []}
      caddy: {routes: [{listen: '127.0.0.1:1', upstream: '127.0.0.1:2'}]}
    policy: {ignore: *a}
`
	for _, at := range []string{"roles:", "disk_health: ", "arrays: ", "caddy: ", "routes: ", "routes: [", "listen: "} {
		anchored := strings.Replace(text, at, at+" &a ", 1)
		base, err := readEditable(anchored)
		if err != nil {
			t.Fatal(at, err)
		}
		mine := copyParams(t, base.machine("m"))
		mine.Disks.Arrays = append(mine.Disks.Arrays, "md1")
		mine.Caddy.Routes[0].Listen = "127.0.0.1:3"
		if after, _, err := mergeEdit(base, base, mine); err != errUnsafeEdit {
			t.Errorf("%q: got %v, %+v", at, err, after)
		}
	}
}

func copyParams(t *testing.T, m *machineParams) machineParams {
	t.Helper()
	data, err := json.Marshal(m)
	var c machineParams
	if err != nil || json.Unmarshal(data, &c) != nil {
		t.Fatal(err)
	}
	return c
}

// Catches: a change from Git overwritten by the panel, and a conflict settled
// without the person.
func TestEditMergesWithGit(t *testing.T) {
	base, err := readEditable(editedYAML)
	if err != nil {
		t.Fatal(err)
	}
	const upstream, listen = "upstream: 127.0.0.1:9001", "'127.0.0.1:8080' # main"
	setUpstream := func(m *machineParams) { m.Caddy.Routes[0].Upstream = "127.0.0.1:7000" }
	removeFirst := func(m *machineParams) { m.Caddy.Routes = m.Caddy.Routes[1:] }
	for _, tc := range []struct {
		name, old, new string // the change in Git
		change         func(*machineParams)
		want           []string // nil for a conflict
	}{
		{"another field of the route", listen, "'127.0.0.1:8088' # moved", func(m *machineParams) { m.Caddy.Routes[1].Upstream = "127.0.0.1:7000" }, []string{"8088' # moved", `"127.0.0.1:7000"`}},
		{"listener here, upstream in Git", upstream, "upstream: 127.0.0.1:9100", func(m *machineParams) { m.Caddy.Routes[0].Listen = "127.0.0.1:8088" }, []string{"'127.0.0.1:8088' # main", "127.0.0.1:9100"}},
		{"route added above", "          # public site\n", "          - {listen: '127.0.0.1:1', upstream: '127.0.0.1:2'}\n", setUpstream, []string{"'127.0.0.1:1'", "main\n            upstream: 127.0.0.1:7000"}},
		{"unknown entry", "drift: observe", "drift: ignore", setUpstream, []string{"drift: ignore", "127.0.0.1:7000"}},
		{"same value on both sides", upstream, "upstream: 127.0.0.1:7000", setUpstream, []string{"upstream: 127.0.0.1:7000"}},
		{"same upstream", upstream, "upstream: 127.0.0.1:9100", setUpstream, nil},
		{"route moved in Git", listen, "'127.0.0.1:8088'", setUpstream, nil},
		{"removed here, changed in Git", upstream, "upstream: 127.0.0.1:9100", removeFirst, nil},
		{"same device list", "[md0]", "[md0, md1]", func(m *machineParams) { m.Disks.Arrays = []string{"md2"} }, nil},
		{"same new listener", "          # public site\n", "          - {listen: '127.0.0.1:1', upstream: '127.0.0.1:2'}\n", func(m *machineParams) {
			m.Caddy.Routes = append(m.Caddy.Routes, routeParam{Listen: "127.0.0.1:1", Upstream: "127.0.0.1:3"})
		}, nil},
		{"machine removed in Git", "  lab-01:", "  lab-09:", setUpstream, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tip, err := readEditable(strings.Replace(editedYAML, tc.old, tc.new, 1))
			if err != nil || tip.text == base.text {
				t.Fatal("no change in Git", err)
			}
			mine := copyParams(t, base.machine("lab-01"))
			tc.change(&mine)
			after, conflicts, err := mergeEdit(base, tip, mine)
			if err != nil || (len(conflicts) > 0) != (tc.want == nil) {
				t.Fatal(conflicts, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(after.text, want) {
					t.Errorf("%q is missing in\n%s", want, after.text)
				}
			}
		})
	}
}

// Catches: a conflict or a lost race that still writes to Git, a push lost
// under the edit, and a request that reaches beyond the supported fields.
func TestDeclarationAPI(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	dir := t.TempDir()
	repo, work := filepath.Join(dir, "repo.git"), filepath.Join(dir, "work")
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-c", "user.name=Ann", "-c", "user.email=ann@example.org"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "--bare", "-b", "main", repo)
	git("init", "-q", "-b", "main", work)
	push := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, "machines.yaml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		git("-C", work, "add", ".")
		git("-C", work, "commit", "-q", "-m", "Edit by hand")
		git("-C", work, "push", "-q", repo, "main")
	}
	push("version: 1\nmachines:\n  lab-01:\n    roles:\n      etcd: {port: 2379}\n")
	file := func() string { return git("--git-dir="+repo, "show", "main:machines.yaml") }

	cfg, err := ParsePanelConfig(fmt.Appendf(nil, `{"scopes":[{"id":"s","name":"S","checks":[]}],"checks":[],"declaration":{"repository":%q,"branch":"main","path":"machines.yaml"}}`, repo))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(dir, "khnum.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	server, err := NewServer(cfg, store, "editor", nil)
	if err != nil {
		t.Fatal(err)
	}
	server.SetReadOnlyToken("reader")
	call := func(token, method, body string, want int, into any) {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1/api/declaration", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d, want %d: %s", w.Code, want, w.Body)
		}
		if into != nil && json.NewDecoder(bytes.NewReader(w.Body.Bytes())).Decode(into) != nil {
			t.Fatal(w.Body)
		}
	}
	var serviceOnly declarationView
	call("editor", http.MethodGet, "", 200, &serviceOnly)
	if serviceOnly.Machines == nil || len(serviceOnly.Machines) != 0 {
		t.Fatalf("expected an empty machines array, got %#v", serviceOnly.Machines)
	}

	push(editedYAML)
	var view declarationView
	call("editor", http.MethodGet, "", 200, &view)
	if view.Text != editedYAML || !view.CanEdit || strings.Join(view.Unknown, " ") != "owner machines.lab-01.policy machines.lab-02.roles.future_role" {
		t.Fatalf("%+v", view)
	}
	request := func(saveOn string, change func(*machineParams)) string {
		m := copyParams(t, &view.Machines[0])
		change(&m)
		data, _ := json.Marshal(struct {
			Base string `json:"base"`
			machineParams
			SaveOn string `json:"save_on,omitempty"`
		}{view.Revision, m, saveOn})
		return string(data)
	}
	port := func(m *machineParams) { m.Caddy.Routes[0].Listen = "127.0.0.1:8090" }

	call("reader", http.MethodGet, "", 200, nil)
	call("reader", http.MethodPost, request("", port), 403, nil)
	valid := request(view.Revision, port)
	for _, extra := range []string{`"policy":{"drift":"ignore"},`, `"version":2,`, `"resources":[],`} {
		call("editor", http.MethodPost, "{"+extra+valid[1:], 400, nil)
	}
	call("editor", http.MethodPost, request(view.Revision, func(m *machineParams) { m.Disks = nil }), 400, nil)
	call("editor", http.MethodPost, request(view.Revision, func(m *machineParams) { m.Caddy.Routes[0].Upstream = "127.0.0.1:1'\nx: y" }), 400, nil)

	// A review request has its own ref. Drop the first reply and retry
	// after a fresh server starts, even after a verdict has arrived.
	proposal := `{"review":true,` + valid[1:]
	agent := func(body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/declaration", strings.NewReader(body))
		server.editDeclaration(t.Context(), w, req, cfg.Declaration, Principal{Actor: "agent", CanEdit: true})
		if w.Code != want {
			t.Fatalf("got %d, want %d: %s", w.Code, want, w.Body)
		}
	}
	agent(valid, 403)
	agent(proposal, 200)
	server, err = NewServer(cfg, store, "editor", nil)
	if err != nil {
		t.Fatal(err)
	}
	server.SetReadOnlyToken("reader")
	var reviewed declarationView
	call("editor", "GET", "", 200, &reviewed)
	if !reviewed.CanCommit || len(reviewed.Pulls) != 1 {
		t.Fatalf("%+v", reviewed)
	}
	pr := reviewed.Pulls[0]
	if pr.Base != view.Revision || pr.Actor != "agent" || pr.Review != "pending" || !strings.Contains(git("--git-dir="+repo, "show", pr.Revision+":machines.yaml"), "127.0.0.1:8090") {
		t.Fatalf("%+v", pr)
	}
	// Make the candidate commit differ even on a fast test run.
	t.Setenv("GIT_COMMITTER_DATE", "2001-01-01T00:00:00Z")
	for _, state := range []string{"approved", "rejected"} {
		git("--git-dir="+repo, "notes", "--ref=khnum-review", "add", "-f", "-m", state, pr.Revision)
		agent(valid, 403)
		agent(proposal, 200)
		call("editor", "GET", "", 200, &reviewed)
		if len(reviewed.Pulls) != 1 || reviewed.Pulls[0].Revision != pr.Revision || reviewed.Pulls[0].Review != state || reviewed.Revision != view.Revision || file() != strings.TrimSpace(editedYAML) {
			t.Fatalf("%+v", reviewed)
		}
	}
	var preview declarationPreview
	call("editor", http.MethodPost, request("", port), 200, &preview)
	if preview.Merged || !strings.Contains(preview.Diff, "+          - listen: '127.0.0.1:8090' # main") || len(preview.Effects) != 4 || preview.Live != nil {
		t.Fatalf("%+v", preview)
	}
	if file() != strings.TrimSpace(editedYAML) {
		t.Fatal("the preview changed the file")
	}

	// Git moves between the preview and the save, then the edit is merged.
	push(strings.Replace(editedYAML, "127.0.0.1:9001", "127.0.0.1:9100", 1))
	var refused struct {
		Moved     bool            `json:"moved"`
		Conflicts []fieldConflict `json:"conflicts"`
	}
	call("editor", http.MethodPost, request(preview.Revision, port), 409, &refused)
	if !refused.Moved {
		t.Fatalf("%+v", refused)
	}
	call("editor", http.MethodPost, request("", port), 200, &preview)
	if !preview.Merged {
		t.Fatalf("%+v", preview)
	}
	// The branch can still move after the last check, so the push decides.
	if _, err := cfg.Declaration.commit(t.Context(), view.Revision, "lost", "ann", "late", false); err != errBranchMoved {
		t.Fatal(err)
	}
	var saved struct{ Revision string }
	call("editor", http.MethodPost, request(preview.Revision, port), 200, &saved)
	want := strings.NewReplacer("127.0.0.1:9001", "127.0.0.1:9100", "'127.0.0.1:8080' # main", "'127.0.0.1:8090' # main").Replace(editedYAML)
	if file() != strings.TrimSpace(want) || git("--git-dir="+repo, "log", "-1", "--format=%H %an", "main") != saved.Revision+" local-token" {
		t.Fatalf("saved:\n%s", file())
	}

	// The form still has the first revision, where the upstream was 9001.
	call("editor", http.MethodPost, request("", func(m *machineParams) { m.Caddy.Routes[0].Upstream = "127.0.0.1:7000" }), 409, &refused)
	if len(refused.Conflicts) != 1 || git("--git-dir="+repo, "rev-parse", "main") != saved.Revision {
		t.Fatalf("%+v", refused)
	}
}

func TestMergeEditRespectsServicePorts(t *testing.T) {
	text := strings.Replace(editedYAML, "port: 2379", "port: 2379, future: x", 1)
	base, err := readEditable(text)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(base.unknown, "machines.lab-02.roles.etcd.future") {
		t.Fatalf("missing unknown service field: %v", base.unknown)
	}
	for _, port := range []string{"2379", "2380", "8082"} {
		mine := copyParams(t, base.machine("lab-02"))
		mine.Caddy.Routes[0].Listen = "127.0.0.1:" + port
		after, conflicts, err := mergeEdit(base, base, mine)
		if port != "8082" {
			if err == nil || !strings.Contains(err.Error(), "listener conflicts with service") {
				t.Errorf("port %s: expected service conflict, got %v", port, err)
			}
			continue
		}
		if err != nil || len(conflicts) != 0 {
			t.Fatal(conflicts, err)
		}
		want := strings.Replace(text, "8080', upstream:", "8082', upstream:", 1)
		if after.text != want {
			t.Fatalf("unexpected edit:\n%s", after.text)
		}
	}
}
