package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
)

type machinePlan struct {
	basis    planBasis
	skipHTTP bool             // leave out requests to declared listeners
	Policy   []scopePolicy    `json:"policy"`
	Observe  []observedTarget `json:"observe"`
	Machine  string           `json:"machine"`
	Evidence []observation    `json:"evidence"`
	Changes  []difference     `json:"changes"`
	Missing  []string         `json:"missing_checks"`
	Problems []string         `json:"problems"`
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
	f, err := os.Open(args[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	defer f.Close()
	roles, err := readDeclaration(f, builtInResources)
	if err != nil {
		fmt.Fprintf(stderr, "%s:%v\n", args[0], err)
		return 2
	}
	host, err := os.Hostname()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	policy := hostPolicy{Machine: host}
	if policyPath != "" {
		policy, err = readPolicy(policyPath, host)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	p := machinePlan{Machine: host, Policy: []scopePolicy{}, Evidence: []observation{}, Changes: []difference{}, Missing: []string{}, Problems: []string{}}
	if basisPath != "" {
		p.basis, err = readBasis(basisPath, host)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	if proposedPath != "" {
		proposed, err := readPolicy(proposedPath, host)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		p.comparePolicy(policy, proposed, proposedPath)
	}
	for i := range roles {
		roles[i].location = args[0] + ":" + roles[i].location
	}
	if !p.read(roles, policy) {
		fmt.Fprintf(stderr, "no declaration for local host %q\n", host)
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

// read compares the roles declared for p.Machine with the local state. It
// returns false when there are none.
func (p *machinePlan) read(roles []declaredRole, policy hostPolicy) bool {
	// Even a proxy listed before disk_health can activate the root service.
	allowProbes := true
	for _, r := range roles {
		if r.machine == p.Machine && r.name == "disk_health" {
			allowProbes = p.checkDiskProbe(r, diskProbePath)
		}
	}
	found := false
	for _, r := range roles {
		if r.machine == p.Machine {
			found = true
			p.inspect(r, allowProbes)
			scope := p.scope(policy, r.name)
			if len(scope.Actions) > 0 {
				p.Policy = append(p.Policy, scope.evaluate())
			}
		}
	}
	return found
}
