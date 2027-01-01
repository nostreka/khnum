package main

import (
	"context"
	"log"
	"sync"
	"time"
)

// Scheduler periodically executes trusted local checks and Gatus feed polls, recording samples in SQLite.
type Scheduler struct {
	alerts     *alerts
	cfg        *PanelConfig
	store      *Store
	probe      func(ctx context.Context, spec CheckSpec) Sample
	fetchGatus func(ctx context.Context, feed GatusFeedSpec) ([]byte, string)
	logger     *log.Logger
}

func NewScheduler(cfg *PanelConfig, store *Store, logger *log.Logger) *Scheduler {
	if logger == nil {
		logger = log.Default()
	}
	return &Scheduler{
		cfg:        cfg,
		store:      store,
		logger:     logger,
		fetchGatus: fetchGatusFeed,
		probe: func(ctx context.Context, spec CheckSpec) Sample {
			return probeSample(ctx, spec, cfg.ProbePolicyFor(spec))
		},
	}
}

func probeSample(ctx context.Context, spec CheckSpec, policy ProbePolicy) Sample {
	obs := observeCheck(ctx, spec, policy)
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
		Fields:     obs.Fields,
	}
}

// Run starts one polling loop per declared local check and Gatus feed and blocks until ctx is canceled.
func (s *Scheduler) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			if err := s.store.pruneResources(ctx, time.Now()); err != nil && ctx.Err() == nil {
				s.logger.Printf("expire resource history: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	for _, spec := range s.cfg.Checks {
		if spec.external || isSignal(spec.URL) || s.alerts != nil && s.alerts.dependent(spec.ID) {
			continue
		}
		spec := spec
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runCheckLoop(ctx, spec)
		}()
	}
	for _, feed := range s.cfg.GatusFeeds {
		feed := feed
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runGatusLoop(ctx, feed)
		}()
	}
	if s.cfg.Updates != nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.store.updates.poll(ctx, s.cfg.Updates) }()
	}
	if s.cfg.Backups != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			NewBackupWatcher(s.cfg, s.store, s.logger).Run(ctx)
		}()
	}
	if s.cfg.Deployments != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pollDeployments(ctx, s.cfg.Deployments, s.store, s.logger)
		}()
	}
	if s.cfg.Operations != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pollOperations(ctx, s.cfg.Operations, s.store, s.logger)
		}()
	}
	if s.cfg.Declaration != nil && (len(s.cfg.Agents) > 0 || s.cfg.Events != nil) {
		wg.Go(func() {
			w := eventWatcher{spec: s.cfg.Declaration, hook: s.cfg.Events, store: s.store, dir: stateDir, logger: s.logger, now: time.Now}
			w.Run(ctx)
		})
	}
	wg.Wait()
}

func (s *Scheduler) runGatusLoop(ctx context.Context, feed GatusFeedSpec) {
	s.runGatusOnce(ctx, feed)
	ticker := time.NewTicker(feed.intervalDur)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runGatusOnce(ctx, feed)
		}
	}
}

func (s *Scheduler) runGatusOnce(ctx context.Context, feed GatusFeedSpec) {
	data, errOutcome := s.fetchGatus(ctx, feed)
	if ctx.Err() != nil {
		return
	}
	received := time.Now().UTC()
	recordGap := func(b GatusBinding, outcome string) {
		sample := Sample{
			CheckID:    b.CheckID,
			Target:     b.Target,
			Source:     feed.URL,
			Revision:   "gatus:" + b.Key,
			MeasuredAt: received,
			ReceivedAt: received,
			ValidFor:   b.ValidFor,
			Outcome:    outcome,
		}
		if _, err := s.store.RecordSample(ctx, sample); err != nil {
			s.logger.Printf("record gatus gap %s: %v", b.CheckID, err)
		}
	}
	if errOutcome != "" {
		for _, b := range feed.bindings {
			recordGap(b, errOutcome)
		}
		return
	}
	readings, err := ReadGatus(data, feed.URL, received, feed.bindings)
	if err != nil {
		s.logger.Printf("read gatus feed %s: %v", feed.URL, err)
		for _, b := range feed.bindings {
			recordGap(b, "read_error")
		}
		return
	}
	for _, r := range readings {
		if r.Sample != nil {
			if _, err := s.store.RecordSample(ctx, *r.Sample); err != nil {
				s.logger.Printf("record gatus sample %s: %v", r.Binding.CheckID, err)
			}
			continue
		}
		if r.Gap != "" {
			recordGap(r.Binding, "gatus_"+r.Gap)
		}
	}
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
	if s.alerts != nil {
		s.alerts.cycle(ctx, s, spec)
		return
	}
	sample := s.probe(ctx, spec)
	if ctx.Err() != nil {
		return
	}
	if _, err := s.store.RecordSample(ctx, sample); err != nil {
		s.logger.Printf("record sample %s: %v", spec.ID, err)
	}
}
