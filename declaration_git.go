package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

const maxDeclaration = 1 << 20

// DeclarationSpec names the machine declaration the panel opens and edits. The
// branch of a local bare repository is the only copy, so people can push to it
// while somebody edits in the panel.
type DeclarationSpec struct {
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Path       string `json:"path"`
	// Basis is the list of last verified values, as in khnum plan --basis.
	Basis string `json:"basis,omitempty"`
	// Policy is the active host policy, as in khnum plan --policy.
	Policy string `json:"policy,omitempty"`

	owner *syscall.Credential
}

var branchName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
var commitID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func (s *DeclarationSpec) validate() error {
	if !filepath.IsAbs(s.Repository) || s.Basis != "" && !filepath.IsAbs(s.Basis) || s.Policy != "" && !filepath.IsAbs(s.Policy) {
		return errors.New("repository, basis and policy must be absolute paths")
	}
	if !branchName.MatchString(s.Branch) {
		return errors.New("branch must name a branch")
	}
	if s.Path == "" || path.IsAbs(s.Path) || path.Clean(s.Path) != s.Path || strings.HasPrefix(s.Path, "..") {
		return errors.New("path must be relative to the top of the repository")
	}
	return nil
}

func (s *DeclarationSpec) ref() string { return "refs/heads/" + s.Branch }

func (s *DeclarationSpec) git(ctx context.Context, env []string, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir=" + s.Repository}, args...)...)
	// A replace ref would change what an accepted commit says.
	cmd.Env = append(append(os.Environ(), "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1"), env...)
	if s.owner != nil {
		cmd.Dir = s.Repository
		cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null")
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: s.owner}
	}
	cmd.Stdin = strings.NewReader(input)
	var msg bytes.Buffer
	cmd.Stderr = &msg
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(msg.String()))
	}
	return string(out), nil
}

// The configuration of a repository can name programs to run. Root reads one
// that belongs to somebody else with the rights of that person.
func (s *DeclarationSpec) readAsOwner() error {
	info, err := os.Stat(s.Repository)
	if err != nil {
		return err
	}
	if stat := info.Sys().(*syscall.Stat_t); os.Geteuid() == 0 && stat.Uid != 0 {
		s.owner = &syscall.Credential{Uid: stat.Uid, Gid: stat.Gid}
	}
	return nil
}

func (s *DeclarationSpec) tip(ctx context.Context) (string, error) {
	out, err := s.git(ctx, nil, "", "rev-parse", "--verify", s.ref()+"^{commit}")
	return strings.TrimSpace(out), err
}

func (s *DeclarationSpec) text(ctx context.Context, commit string) (string, error) {
	text, err := s.git(ctx, nil, "", "cat-file", "blob", commit+":"+s.Path)
	if err == nil && len(text) > maxDeclaration {
		err = fmt.Errorf("%s exceeds 1 MiB", s.Path)
	}
	return text, err
}

func (s *DeclarationSpec) read(ctx context.Context, commit string) (*editableDeclaration, error) {
	text, err := s.text(ctx, commit)
	if err != nil {
		return nil, err
	}
	d, err := readEditable(text)
	if err != nil {
		return nil, invalidDeclaration{fmt.Errorf("%s:%w", s.Path, err)}
	}
	return d, nil
}

// invalidDeclaration is a fault in the file that its author can correct.
type invalidDeclaration struct{ error }

var errBranchMoved = errors.New("the branch has changed since the preview")

// Both paths go through receive hooks. Only a direct save can advance the branch.
func (s *DeclarationSpec) commit(ctx context.Context, parent, text, actor, message string, review bool) (string, error) {
	entry, err := s.git(ctx, nil, "", "ls-tree", parent, "--", s.Path)
	if err != nil {
		return "", err
	}
	mode, _, _ := strings.Cut(entry, " ")
	if mode != "100644" && mode != "100755" {
		return "", fmt.Errorf("%s is not a regular file in Git", s.Path)
	}
	dir, err := os.MkdirTemp("", "khnum-edit-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	env := []string{
		"GIT_INDEX_FILE=" + filepath.Join(dir, "index"),
		"GIT_AUTHOR_NAME=" + actor, "GIT_AUTHOR_EMAIL=khnum@localhost",
		"GIT_COMMITTER_NAME=Khnum", "GIT_COMMITTER_EMAIL=khnum@localhost",
	}
	var out string
	run := func(input string, args ...string) string {
		if err == nil {
			out, err = s.git(ctx, env, input, args...)
		}
		return strings.TrimSpace(out)
	}
	blob := run(text, "hash-object", "-w", "--stdin")
	run("", "read-tree", parent)
	run("", "update-index", "--cacheinfo", mode+","+blob+","+s.Path)
	tree := run("", "write-tree")
	id := run(message+"\n", "commit-tree", tree, "-p", parent)
	if err != nil {
		return "", err
	}
	if review {
		// Publish once, including across simultaneous requests and a lost reply.
		// Commit IDs include the time, so key the request by the actual edit.
		ref := s.pullPrefix() + fmt.Sprintf("%x", sha256.Sum256([]byte(parent+"\x00"+actor+"\x00"+tree)))
		_, pushErr := s.git(ctx, nil, "", "push", "--quiet", "--force-with-lease="+ref+":", s.Repository, id+":"+ref)
		if pushErr == nil {
			return id, nil
		}
		// Another submission may have won. Never move an existing review ref.
		found, err := s.git(context.WithoutCancel(ctx), nil, "", "show", "-s", "--format=%H %P %T %an", ref)
		existing, details, ok := strings.Cut(strings.TrimSuffix(found, "\n"), " ")
		if err == nil && ok && details == parent+" "+tree+" "+actor {
			return existing, nil
		}
		return "", pushErr
	}
	_, pushErr := s.git(ctx, nil, "", "push", "--quiet", "--force-with-lease="+s.ref()+":"+parent, s.Repository, id+":"+s.ref())
	// The branch itself tells what happened, also after a lost answer.
	now, err := s.tip(context.WithoutCancel(ctx))
	switch {
	case err != nil:
		return "", errors.Join(pushErr, err)
	case now == id || pushErr == nil:
		return id, nil
	case now != parent:
		return "", errBranchMoved
	}
	return "", pushErr
}

// textDiff returns the changed lines with their surroundings.
func (s *DeclarationSpec) textDiff(ctx context.Context, before, after string) (string, error) {
	if before == after {
		return "", nil
	}
	dir, err := os.MkdirTemp("", "khnum-diff-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := errors.Join(os.WriteFile(a, []byte(before), 0o600), os.WriteFile(b, []byte(after), 0o600)); err != nil {
		return "", err
	}
	// Exit status 1 only says that the files differ.
	out, err := s.git(ctx, nil, "", "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--no-color", "--text", "--", a, b)
	at := strings.Index(out, "\n@@")
	if at < 0 {
		return "", errors.Join(errors.New("git shows no difference"), err)
	}
	return out[at+1:], nil
}

// A pull request is a fetchable ref in the bare repository. An external
// workflow records its verdict as a Git note on the exact proposed commit.
func (s *DeclarationSpec) pullPrefix() string {
	return fmt.Sprintf("refs/khnum/pulls/%s/%x/", s.Branch, sha256.Sum256([]byte(s.Path)))
}

type declarationPull struct {
	Revision string `json:"revision"`
	Base     string `json:"base"`
	Actor    string `json:"actor"`
	Subject  string `json:"subject"`
	Review   string `json:"review"`
}

// pulls returns the newest pull requests first, all of them for a limit of -1.
func (s *DeclarationSpec) pulls(ctx context.Context, limit int) ([]declarationPull, error) {
	// --no-walk must follow the limit, which otherwise re-enables ancestry.
	out, err := s.git(ctx, nil, "", "log", fmt.Sprintf("--max-count=%d", limit), "--no-walk", "--glob="+s.pullPrefix()+"*",
		"--no-notes", "--notes=khnum-review", "-z", "--format=%H%x00%P%x00%an%x00%s%x00%N")
	if err != nil {
		return nil, err
	}
	var pulls []declarationPull
	for out != "" {
		var p declarationPull
		for _, f := range []*string{&p.Revision, &p.Base, &p.Actor, &p.Subject, &p.Review} {
			var ok bool
			*f, out, ok = strings.Cut(out, "\x00")
			if !ok {
				return nil, errors.New("malformed pull request")
			}
		}
		p.Review = strings.TrimSpace(p.Review)
		switch p.Review {
		case "":
			p.Review = "pending"
		case "approved", "rejected", "merged":
		default:
			p.Review = "unknown"
		}
		pulls = append(pulls, p)
	}
	return pulls, nil
}

// contains tells whether a proposal reached a commit, also as a squashed or
// rebased copy with the same difference.
func (s *DeclarationSpec) contains(ctx context.Context, commit, proposal string) (bool, error) {
	out, err := s.git(ctx, nil, "", "cherry", commit, proposal)
	return err == nil && !strings.Contains(out, "+ "+proposal), err
}

type proposal struct {
	declarationPull
	InBranch bool `json:"in_branch"`
}

// changeView follows one proposal to the machine.
type changeView struct {
	proposal
	// OnMachine is true once khnum follow has read a commit with the proposal.
	// What it did with it is in the roles of Followed.
	OnMachine bool          `json:"on_machine"`
	Followed  *followStatus `json:"followed,omitempty"`
}

const changePath = "/api/declaration/changes/"

func (s *Server) handleChange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := s.authenticate(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	spec := s.config().Declaration
	if spec == nil {
		writeJSONError(w, http.StatusNotFound, "no declaration configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	// Read before the branch, so a machine is never ahead of it.
	view := changeView{Followed: spec.followed(stateDir)}
	pulls, err := spec.pulls(ctx, -1)
	if err != nil {
		declarationError(w, err)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, changePath)
	i := slices.IndexFunc(pulls, func(p declarationPull) bool { return p.Revision == id })
	if i < 0 {
		writeJSONError(w, http.StatusNotFound, "no proposal with this revision")
		return
	}
	view.declarationPull = pulls[i]
	tip, err := spec.tip(ctx)
	if err == nil {
		view.InBranch, err = spec.contains(ctx, tip, id)
	}
	if err == nil && view.Followed != nil && view.Followed.Revision != "" {
		view.OnMachine, err = spec.contains(ctx, view.Followed.Revision, id)
	}
	if err != nil {
		declarationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// declarationEdit is the body of an edit, also for khnum change and MCP.
type declarationEdit struct {
	Base string `json:"base"` // revision the form was opened on
	machineParams
	// SaveOn is the revision of the preview. Without it nothing is saved.
	SaveOn string `json:"save_on,omitempty"`
	Review bool   `json:"review,omitempty"`
}

type declarationView struct {
	CanCommit bool              `json:"can_commit"`
	Pulls     []declarationPull `json:"pulls,omitempty"`
	Revision  string            `json:"revision"`
	Branch    string            `json:"branch"`
	Path      string            `json:"path"`
	Text      string            `json:"text"`
	Machines  []machineParams   `json:"machines"`
	Unknown   []string          `json:"unknown"`
	CanEdit   bool              `json:"can_edit"`
	// Followed is what khnum follow did with the branch on this machine.
	Followed *followStatus `json:"followed,omitempty"`
}

type declarationPreview struct {
	Revision string       `json:"revision"` // what the preview was made on
	Merged   bool         `json:"merged"`   // Git has changed since the form was opened
	Diff     string       `json:"diff"`
	Effects  []editEffect `json:"effects"`
	// Live is the comparison with this machine, left out for other machines.
	Live []observedTarget `json:"live,omitempty"`
}

func (s *Server) handleDeclaration(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	principal, ok := s.authenticate(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	spec := s.config().Declaration
	if spec == nil {
		writeJSONError(w, http.StatusNotFound, "no declaration configured")
		return
	}
	if len(r.URL.Query()) > 0 {
		writeJSONError(w, http.StatusBadRequest, "query parameters are not supported")
		return
	}
	// Reading the machine can take longer than the server's usual limit.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if r.Method == http.MethodPost {
		if !principal.CanEdit {
			writeJSONError(w, http.StatusForbidden, "edit permission required")
			return
		}
		s.editDeclaration(ctx, w, r, spec, principal)
		return
	}
	tip, err := spec.tip(ctx)
	if err != nil {
		declarationError(w, err)
		return
	}
	d, err := spec.read(ctx, tip)
	if err != nil {
		declarationError(w, err)
		return
	}
	pulls, err := spec.pulls(ctx, 20)
	if err != nil {
		declarationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, declarationView{Revision: tip, Branch: spec.Branch, Path: spec.Path, Text: d.text, Machines: d.machines, Unknown: d.unknown, CanEdit: principal.CanEdit, CanCommit: principal.CanEdit && principal.CanCommit, Pulls: pulls, Followed: spec.followed(stateDir)})
}

// followed is nil unless khnum follow runs here for the same declaration.
func (s *DeclarationSpec) followed(dir string) *followStatus {
	status, err := readFollow(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		log.Printf("khnum: declaration: %v", err)
		return &followStatus{Branch: s.Branch, Path: s.Path, Problem: "cannot read what this machine applied, see the log of Khnum"}
	}
	if !status.follows(s) {
		return nil
	}
	status.Repository = ""
	return &status
}

// declarationError shows faults in the file and keeps those of the server in its log.
func declarationError(w http.ResponseWriter, err error) {
	var invalid invalidDeclaration
	if errors.As(err, &invalid) {
		writeJSONError(w, http.StatusUnprocessableEntity, invalid.Error())
		return
	}
	log.Printf("khnum: declaration: %v", err)
	writeJSONError(w, http.StatusBadGateway, "could not use the Git repository, see the log of Khnum")
}

func (s *Server) editDeclaration(ctx context.Context, w http.ResponseWriter, r *http.Request, spec *DeclarationSpec, principal Principal) {
	var body declarationEdit
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || !commitID.MatchString(body.Base) {
		writeJSONError(w, http.StatusBadRequest, "expected one JSON object with base, machine and the parameters of its roles")
		return
	}
	if !principal.canEdit(body.Machine) {
		writeJSONError(w, http.StatusForbidden, "this agent may not propose changes of this machine")
		return
	}
	if body.SaveOn != "" && !body.Review && !principal.CanCommit {
		writeJSONError(w, http.StatusForbidden, "direct commit permission required")
		return
	}
	tip, err := spec.tip(ctx)
	if err != nil {
		declarationError(w, err)
		return
	}
	moved := func() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": errBranchMoved.Error(), "moved": true})
	}
	if body.SaveOn != "" && body.SaveOn != tip {
		moved()
		return
	}
	if _, err := spec.git(ctx, nil, "", "merge-base", "--is-ancestor", body.Base, tip); err != nil {
		writeJSONError(w, http.StatusConflict, "the opened revision is no longer part of the branch, open the declaration again")
		return
	}
	base, err := spec.read(ctx, body.Base)
	if err != nil {
		declarationError(w, err)
		return
	}
	now, err := spec.read(ctx, tip)
	if err != nil {
		declarationError(w, err)
		return
	}
	after, conflicts, err := mergeEdit(base, now, body.machineParams)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(conflicts) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "the same field was changed in Git", "conflicts": conflicts})
		return
	}
	if body.SaveOn != "" {
		if after.text == now.text {
			writeJSONError(w, http.StatusBadRequest, "nothing to save")
			return
		}
		message := "Edit " + body.Machine + " in the panel"
		if principal.agent != nil {
			message = "Edit " + body.Machine
		}
		id, err := spec.commit(ctx, tip, after.text, principal.Actor, message, body.Review)
		if errors.Is(err, errBranchMoved) {
			moved()
		} else if err != nil {
			declarationError(w, err)
		} else {
			writeJSON(w, http.StatusOK, map[string]string{"revision": id})
		}
		return
	}
	view := declarationPreview{Revision: tip, Merged: tip != body.Base, Effects: []editEffect{}}
	if after.text != now.text {
		if view.Diff, err = spec.textDiff(ctx, now.text, after.text); err != nil {
			declarationError(w, err)
			return
		}
		view.Effects = editEffects(now.machine(body.Machine), after.machine(body.Machine))
		if view.Live, err = spec.live(after.roles, body.Machine); err != nil {
			declarationError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, view)
}

// live compares the edited declaration with the machine Khnum runs on. It
// sends no requests to the declared listeners, since nobody accepted them yet.
func (s *DeclarationSpec) live(roles []declaredRole, machine string) ([]observedTarget, error) {
	host, err := os.Hostname()
	if err != nil || host != machine || runtime.GOOS != "linux" {
		return nil, nil
	}
	p := machinePlan{Machine: host, skipHTTP: true}
	if s.Basis != "" {
		if p.basis, err = readBasis(s.Basis, host); err != nil {
			return nil, err
		}
	}
	policy := hostPolicy{Machine: host}
	if s.Policy != "" {
		if policy, err = readPolicy(s.Policy, host); err != nil {
			return nil, err
		}
	}
	p.read(roles, policy)
	return p.Observe, nil
}
