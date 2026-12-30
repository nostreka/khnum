package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type probeList struct {
	Version  int         `json:"version"`
	Runner   string      `json:"runner"`
	Revision string      `json:"revision"`
	Checks   []CheckSpec `json:"checks"`
}

func readProbeList(path string) (*probeList, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var l probeList
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&l) != nil || d.Decode(new(any)) != io.EOF || l.Version != 1 || l.Checks == nil || len(l.Checks) > 1024 {
		return nil, errors.New("expected a v1 probe list with at most 1024 checks")
	}
	for _, v := range []string{l.Runner, l.Revision} {
		if v == "" || len(v) > 128 || strings.TrimSpace(v) != v {
			return nil, errors.New("runner and revision must be nonempty and trimmed")
		}
	}
	for _, c := range l.Checks {
		for _, field := range c.ResponseFields {
			if len(field) > 256 {
				return nil, errors.New("response field names cannot exceed 256 bytes")
			}
		}
		if c.ID == "" || len(c.ID) > 256 || c.ID != strings.TrimSpace(c.ID) {
			return nil, errors.New("each probe needs a stable id")
		}
	}
	return &l, nil
}

func panelWithRunner(data []byte, path, tokenPath string) (*PanelConfig, *probeReceiver, error) {
	if path == "" && tokenPath == "" {
		cfg, err := ParsePanelConfig(data)
		return cfg, nil, err
	}
	if path == "" || tokenPath == "" {
		return nil, nil, errors.New("both -probe-list and -probe-token-file are required")
	}
	token, err := loadCLIToken(tokenPath)
	if err != nil {
		return nil, nil, err
	}
	list, err := readProbeList(path)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := parsePanelConfig(data, list)
	if err != nil {
		return nil, nil, err
	}
	return cfg, &probeReceiver{cfg, token, list.Runner, list.Revision}, nil
}

func runRunner(args []string) int {
	fs := flag.NewFlagSet("runner", flag.ContinueOnError)
	alertsPath := fs.String("alerts", "", "optional local alert rules file")
	path := fs.String("list", "", "trusted probe list to watch")
	db := fs.String("db", "runner.db", "dedicated runner database")
	origin := fs.String("panel", "", "optional HTTPS panel origin or loopback HTTP origin")
	tokenFile := fs.String("token-file", "", "runner token file (required with -panel)")
	allowed := fs.String("allow", "", "comma-separated allowed destination CIDRs")
	if fs.Parse(args) != nil || fs.NArg() != 0 || *path == "" || *allowed == "" || *db == "" || (*origin == "") != (*tokenFile == "") {
		fs.Usage()
		return 2
	}
	var token string
	if *origin != "" {
		u, err := url.Parse(*origin)
		if !httpsOrigin(*origin) && !(err == nil && u.Scheme == "http" && isLoopbackHost(u.Hostname()) && *origin == "http://"+u.Host) {
			log.Print("invalid panel origin")
			return 2
		}
		token, err = loadCLIToken(*tokenFile)
		if err != nil {
			log.Print(err)
			return 2
		}
	}
	networks, err := parseCIDRList(strings.Split(*allowed, ","))
	if err != nil {
		log.Print(err)
		return 2
	}
	store, err := OpenStore(*db)
	if err != nil {
		log.Print(err)
		return 2
	}
	defer store.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r := runner{source: *path, loaded: *db + ".loaded.json", store: store, origin: *origin, token: token, allowed: networks}
	if *alertsPath != "" {
		r.alerts, err = readAlerts(*alertsPath, store)
		if err != nil {
			log.Print(err)
			return 2
		}
	}
	if err := r.run(ctx, 2*time.Second); err != nil {
		log.Print(err)
		return 1
	}
	return 0
}

type runner struct {
	alerts                        *alerts
	source, loaded, origin, token string
	allowed                       []netip.Prefix
	store                         *Store
}

type generation struct {
	list *probeList
	cfg  *PanelConfig
	data []byte
}

func (r *runner) load(path string) (*generation, error) {
	list, err := readProbeList(path)
	if err != nil {
		return nil, err
	}
	cfg, err := parsePanelConfig([]byte(`{}`), list)
	if err != nil {
		return nil, err
	}
	for i := range cfg.Checks {
		c := &cfg.Checks[i]
		c.external = false // Execute here. Only the panel treats these as remote.
		if len(c.allowedNets) == 0 {
			c.allowedNets = r.allowed
		}
		u, _ := url.Parse(c.URL)
		if ip, err := netip.ParseAddr(u.Hostname()); err == nil && validateResolvedIP(ip, c.allowedNets) != nil {
			return nil, fmt.Errorf("check %q has a forbidden address", c.ID)
		}
		cfg.checkIndex[c.ID] = *c
		for _, sub := range c.allowedNets {
			ok := false
			for _, p := range r.allowed {
				if p.Bits() <= sub.Bits() && p.Contains(sub.Addr()) {
					ok = true
					break
				}
			}
			if !ok {
				return nil, fmt.Errorf("check %q exceeds runner allowlist", c.ID)
			}
		}
	}
	if r.alerts != nil {
		if err := r.alerts.validate(cfg); err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(list)
	return &generation{list, cfg, data}, err
}

func (r *runner) run(ctx context.Context, period time.Duration) error {
	active, cacheErr := r.load(r.loaded)
	if cacheErr != nil && !os.IsNotExist(cacheErr) {
		log.Printf("cannot load saved list: %v", cacheErr)
	}
	var alertErr chan error
	var stop func()
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	var lastError string
	for {
		next, err := r.load(r.source)
		if err == nil && active != nil && next.list.Runner != active.list.Runner {
			err = errors.New("a different runner needs a separate database")
		}
		if err == nil && active != nil && next.list.Revision == active.list.Revision && !bytes.Equal(active.data, next.data) {
			err = errors.New("changed probes require a different revision")
		}
		if err == nil && (active == nil || !bytes.Equal(active.data, next.data)) {
			if err = writeFileWithMode(r.loaded, next.data, 0o640); err == nil {
				if stop != nil {
					stop()
					stop = nil
				}
				active = next
			}
		}
		if err != nil {
			if active == nil {
				return fmt.Errorf("no usable probe list: %w", err)
			}
			if lastError != err.Error() {
				log.Printf("keeping loaded revision %q: %v", active.list.Revision, err)
				lastError = err.Error()
			}
		} else {
			lastError = ""
		}
		if r.alerts != nil && alertErr == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			alertErr = make(chan error, 1)
			go func() { alertErr <- r.alerts.run(ctx); close(alertErr) }()
			defer func() { cancel(); <-alertErr }()
		}
		if stop == nil {
			stop = r.start(ctx, active, period)
			log.Printf("loaded runner %q revision %q (%d checks)", active.list.Runner, active.list.Revision, len(active.cfg.Checks))
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-alertErr:
			return err
		case <-ticker.C:
		}
	}
}

func (r *runner) start(ctx context.Context, g *generation, period time.Duration) func() {
	child, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); r.serveGeneration(child, g, period) }()
	return func() { cancel(); <-done }
}

func (r *runner) serveGeneration(ctx context.Context, g *generation, period time.Duration) {
	done := make(chan struct{})
	s := NewScheduler(g.cfg, r.store, nil)
	s.alerts = r.alerts
	go func() { defer close(done); s.Run(ctx) }()
	defer func() { <-done }()
	if r.origin == "" {
		<-ctx.Done()
		return
	}
	for ctx.Err() == nil {
		more, err := r.forward(ctx, g)
		if err != nil && ctx.Err() == nil {
			log.Printf("forward results: %v", err)
		}
		if more && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(period):
		}
	}
}
