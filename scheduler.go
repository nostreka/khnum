package main

import (
	"context"
	"log"
	"sync"
	"time"
)

// Scheduler periodically executes trusted local checks and records their samples in SQLite.
type Scheduler struct {
	cfg    *PanelConfig
	store  *Store
	probe  func(ctx context.Context, spec CheckSpec) Sample
	logger *log.Logger
}

func NewScheduler(cfg *PanelConfig, store *Store, logger *log.Logger) *Scheduler {
	if logger == nil {
		logger = log.Default()
	}
	return &Scheduler{
		cfg:    cfg,
		store:  store,
		logger: logger,
		probe: func(ctx context.Context, spec CheckSpec) Sample {
			obs := observeWithPolicy(ctx, Config{
				Target:   spec.Target,
				URL:      spec.URL,
				Expect:   spec.Expect,
				Timeout:  spec.Timeout,
				ValidFor: spec.ValidFor,
			}, spec.validForDur, cfg.ProbePolicyFor(spec))
			return Sample{
				CheckID:    spec.ID,
				Target:     spec.Target,
				Source:     spec.URL,
				Revision:   spec.revision,
				MeasuredAt: obs.Started,
				ReceivedAt: obs.Received,
				ValidFor:   spec.validForDur,
				Status:     obs.Status,
				Outcome:    obs.Outcome,
			}
		},
	}
}

// Run starts one polling loop per declared check and blocks until ctx is canceled.
func (s *Scheduler) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, spec := range s.cfg.Checks {
		spec := spec
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runCheckLoop(ctx, spec)
		}()
	}
	wg.Wait()
}

func (s *Scheduler) runCheckLoop(ctx context.Context, spec CheckSpec) {
	s.runOnce(ctx, spec)
	ticker := time.NewTicker(spec.intervalDur)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runOnce(ctx, spec)
		}
	}
}

func (s *Scheduler) runOnce(ctx context.Context, spec CheckSpec) {
	sample := s.probe(ctx, spec)
	if ctx.Err() != nil {
		return
	}
	if _, err := s.store.RecordSample(ctx, sample); err != nil {
		s.logger.Printf("record sample %s: %v", spec.ID, err)
	}
}
