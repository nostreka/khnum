package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"runtime"
	"strings"
)

type machinePlan struct {
	basis        planBasis
	drift        map[string]string // policy for local edits, by target
	waiting      []string          // ignored units with a definition systemd has not loaded
	roles        []declaredRole
	files        map[string]plannedFile // by path
	packages     map[string]string      // exact version to install, by name
	listening    []netip.AddrPort       // of the running Caddy
	fromFile     bool                   // the running Caddy config comes from the applied file
	Installation string                 `json:"installation"`
	skipHTTP     bool                   // leave out requests to declared listeners
	Policy       []scopePolicy          `json:"policy"`
	Observe      []observedTarget       `json:"observe"`
	Machine      string                 `json:"machine"`
	Evidence     []observation          `json:"evidence"`
	Changes      []difference           `json:"changes"`
	Missing      []string               `json:"missing_checks"`
	Problems     []string               `json:"problems"`
}

type plannedFile struct {
	content string
	mode    os.FileMode
	check   func(content string) error // runs before the file is replaced
}

type observation struct {
	Source string `json:"source"`
	Value  string `json:"value"`
}

type difference struct {
	Role     string `json:"role"`
	Location string `json:"declaration"`
	Resource string `json:"resource"`
	Actual   string `json:"actual"`
	Desired  string `json:"desired"`
	Effect   string `json:"effect"`
	Risk     string `json:"risk"`
}

func (p *machinePlan) compare(r declaredRole, resource, actual, desired, effect, risk string) {
	if actual != desired {
		p.Changes = append(p.Changes, difference{r.name, r.location, resource, actual, desired, effect, risk})
	}
}

func runPlan(args []string, out, stderr io.Writer) int {
	var basisPath, policyPath, proposedPath string
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&basisPath, "basis", "", "trusted state")
	flags.StringVar(&policyPath, "policy", "", "active host policy")
	flags.StringVar(&proposedPath, "proposed-policy", "", "proposed host policy")
	if flags.Parse(args) != nil {
		return 2
	}
	invalid := false
	flags.Visit(func(f *flag.Flag) {
		if f.Value.String() == "" {
			invalid = true
		}
	})
	args = flags.Args()
	if invalid || proposedPath != "" && policyPath == "" || len(args) != 1 || runtime.GOOS != "linux" {
		fmt.Fprintln(stderr, "Usage: khnum plan [--basis STATE.json] [--policy POLICY.json [--proposed-policy NEW.json]] FILE (local Linux host)")
		return 2
	}
	p, _, err := localPlan(args[0], basisPath, policyPath, proposedPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if err := json.NewEncoder(out).Encode(p); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if len(p.Changes)+len(p.Missing)+len(p.Problems) > 0 {
		return 1
	}
	return 0
}

// Planning and execution share this reading so they cannot disagree on a scope.
func localPlan(path, basisPath, policyPath, proposedPath string) (machinePlan, hostPolicy, error) {
	f, err := os.Open(path)
	if err != nil {
		return machinePlan{}, hostPolicy{}, err
	}
	defer f.Close()
	return readPlan(f, path, basisPath, policyPath, proposedPath, false)
}

// The path only names the declaration in messages.
func readPlan(declaration io.Reader, path, basisPath, policyPath, proposedPath string, skipHTTP bool) (machinePlan, hostPolicy, error) {
	fail := func(err error) (machinePlan, hostPolicy, error) { return machinePlan{}, hostPolicy{}, err }
	roles, err := readDeclaration(declaration, builtInResources)
	if err != nil {
		return fail(fmt.Errorf("%s:%w", path, err))
	}
	host, err := os.Hostname()
	if err != nil {
		return fail(err)
	}
	policy := hostPolicy{Machine: host}
	if policyPath != "" {
		policy, err = readPolicy(policyPath, host)
		if err != nil {
			return fail(err)
		}
	}
	p := machinePlan{Machine: host, skipHTTP: skipHTTP, Policy: []scopePolicy{}, Evidence: []observation{}, Changes: []difference{}, Missing: []string{}, Problems: []string{}}
	p.Installation, err = installationID("/etc/machine-id")
	if err != nil {
		p.unknown("/etc/machine-id", "cannot identify this installation")
	}
	if basisPath != "" {
		p.basis, err = readBasis(basisPath, host)
		if err != nil {
			return fail(err)
		}
	}
	if proposedPath != "" {
		proposed, err := readPolicy(proposedPath, host)
		if err != nil {
			return fail(err)
		}
		p.comparePolicy(policy, proposed, proposedPath)
	}
	for i := range roles {
		roles[i].location = path + ":" + roles[i].location
	}
	if !p.read(roles, policy) {
		return fail(fmt.Errorf("no declaration for local host %q", host))
	}
	return p, policy, nil
}

// A replacement machine can reuse the hostname. Publish only a digest since
// the systemd machine ID is meant to stay on the host.
func installationID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if !machineID.MatchString(id) {
		return "", fmt.Errorf("%s: no machine ID", path)
	}
	return digest("khnum installation " + id), nil
}

var machineID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// read compares the roles declared for p.Machine with the local state. It
// returns false when there are none.
func (p *machinePlan) read(roles []declaredRole, policy hostPolicy) bool {
	p.drift = policy.Drift
	p.waiting = waitingUnits(p.drift)
	// Even a proxy listed before disk_health can activate the root service.
	allowProbes := true
	for _, r := range roles {
		if r.machine == p.Machine && r.name == "disk_health" {
			allowProbes = safeProbe(diskProbePath)
		}
	}
	found := false
	for _, r := range roles {
		if r.machine == p.Machine {
			found = true
			p.roles = append(p.roles, r)
			p.inspect(r, allowProbes)
			scope := p.scope(policy, r.name)
			if len(scope.Actions) > 0 {
				p.Policy = append(p.Policy, scope.evaluate())
			}
		}
	}
	return found
}
