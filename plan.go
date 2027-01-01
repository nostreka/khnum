package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
)

type machinePlan struct {
	basis    planBasis
	skipHTTP bool             // leave out requests to declared listeners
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
	var basisPath string
	if len(args) == 3 && args[0] == "--basis" {
		basisPath = args[1]
		args = args[2:]
		if basisPath == "" {
			return 2
		}
	}
	if len(args) != 1 || runtime.GOOS != "linux" {
		fmt.Fprintln(stderr, "Usage: khnum plan [--basis STATE.json] FILE (local Linux host)")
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
	p := machinePlan{Machine: host}
	if basisPath != "" {
		p.basis, err = readBasis(basisPath, host)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	for i := range roles {
		roles[i].location = args[0] + ":" + roles[i].location
	}
	if !p.read(roles) {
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
func (p *machinePlan) read(roles []declaredRole) bool {
	p.Evidence, p.Changes, p.Missing, p.Problems = []observation{}, []difference{}, []string{}, []string{}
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
		}
	}
	return found
}
