package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func readAlerts(path string, store *Store) (*alerts, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	a := &alerts{db: store.db, store: store, now: time.Now, send: sendEmail, tokens: map[string]string{}}
	if d.Decode(a) != nil || d.Decode(new(any)) != io.EOF || len(a.Rules) == 0 {
		return nil, fmt.Errorf("expected an alert configuration with rules")
	}
	if a.Email != nil {
		if err := a.Email.validate(); err != nil {
			return nil, err
		}
	}
	ids := map[string]bool{}
	for i := range a.Rules {
		r := &a.Rules[i]
		if r.ID == "" || strings.ContainsAny(r.ID, "/\r\n") || r.ID == "." || r.ID == ".." || ids[r.ID] || r.Failures < 1 || r.Successes < 1 {
			return nil, fmt.Errorf("rule %d requires a unique id and positive thresholds", i)
		}
		ids[r.ID] = true
		if r.Reminder != "" {
			r.reminder, err = time.ParseDuration(r.Reminder)
			if err != nil || r.reminder <= 0 {
				return nil, fmt.Errorf("invalid reminder for %q", r.ID)
			}
		}
		if r.SignalFile != "" {
			r.silence, err = time.ParseDuration(r.Silence)
			if err != nil || r.silence <= 0 || r.Check != "" || r.Gate != "" || r.When != nil || r.Require != nil {
				return nil, fmt.Errorf("signal %q needs a positive silence and no probe", r.ID)
			}
			token, err := loadCLIToken(r.SignalFile)
			if err != nil {
				return nil, err
			}
			for _, v := range a.tokens {
				if token == v {
					return nil, fmt.Errorf("signals require distinct tokens")
				}
			}
			a.tokens[r.ID] = token
		} else if r.Check == "" || r.Silence != "" || r.Gate == r.Check {
			return nil, fmt.Errorf("invalid probe rule %q", r.ID)
		}
	}
	if len(a.tokens) > 0 {
		if err := validateLoopbackAddr(a.Listen); err != nil {
			return nil, err
		}
	}
	if err = initAlertStorage(a.db); err != nil {
		return nil, err
	}
	// Wait for this run's gate before retrying or reminding a dependent.
	for _, r := range a.Rules {
		if r.Gate != "" || r.When != nil {
			if err := a.update(context.Background(), r, func(s *alertState) (string, error) { s.Blocked = true; return "", nil }); err != nil {
				return nil, err
			}
		}
	}
	return a, nil
}

// A group runs at the root check's cadence. A dependent belongs to exactly
// one group so it cannot also run outside its gate.
func (a *alerts) validate(cfg *PanelConfig) error {
	for _, c := range cfg.Checks {
		if id, ok := strings.CutPrefix(c.URL, "signal:"); ok && a.tokens[id] == "" {
			return fmt.Errorf("check %q shows an unknown signal %q", c.ID, id)
		}
	}
	parents := map[string]string{}
	for _, r := range a.Rules {
		if r.Check == "" {
			continue
		}
		c, ok := cfg.Check(r.Check)
		if !ok {
			return fmt.Errorf("unknown alert check %q", r.Check)
		}
		if isSignal(c.URL) {
			return fmt.Errorf("rule %q needs signal_token_file for a signal", r.ID)
		}
		if prev, seen := parents[r.Check]; seen && prev != r.Gate {
			return fmt.Errorf("inconsistent gates for %q", r.Check)
		}
		parents[r.Check] = r.Gate
		if isTCP(c.URL) && (r.Require != nil || r.When != nil && r.Gate == "") {
			return fmt.Errorf("JSON conditions require HTTP")
		}
		if r.Gate != "" {
			g, ok := cfg.Check(r.Gate)
			if !ok || g.intervalDur != c.intervalDur || r.When != nil && isTCP(g.URL) {
				return fmt.Errorf("gate %q must exist and match interval", r.Gate)
			}
		}
	}
	for _, gate := range parents {
		if parents[gate] != "" {
			return fmt.Errorf("nested alert gates are not supported")
		}
	}
	for url, path := range a.Auth {
		if !strings.HasPrefix(url, "https://") || path == "" {
			return fmt.Errorf("bearer_files requires exact HTTPS URLs and token paths")
		}
	}
	return nil
}

func (a *alerts) run(ctx context.Context) error {
	var stopped chan error
	if len(a.tokens) > 0 {
		ln, err := net.Listen("tcp", a.Listen)
		if err != nil {
			return err
		}
		srv := &http.Server{Handler: signalHandler(a.tokens, a.now, a.signal), ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 8192}
		defer srv.Close()
		stopped = make(chan error, 1)
		go func() { stopped <- srv.Serve(ln) }()
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		for _, r := range a.Rules {
			if ctx.Err() != nil {
				return nil
			}
			if err := a.tick(ctx, r); err != nil {
				log.Printf("alert %q: %v", r.ID, err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-stopped:
			return err
		case <-ticker.C:
		}
	}
}
