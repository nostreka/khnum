package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	errUnknownCheck        = errors.New("unknown check")
	errCheckNotRecheckable = errors.New("check does not support on-demand recheck")
	errTooManyRechecks     = errors.New("too many concurrent rechecks")
)

type inFlightRecheck struct {
	op RecheckOperation
}

// RecheckManager executes bounded, deduplicated on-demand checks and persists
// every operation in SQLite so results survive browser tab closure.
type RecheckManager struct {
	cfg      *PanelConfig
	store    *Store
	probe    func(ctx context.Context, spec CheckSpec) Observation
	now      func() time.Time
	baseCtx  context.Context
	sem      chan struct{}
	mu       sync.Mutex
	inFlight map[string]*inFlightRecheck
	wg       sync.WaitGroup
}

func NewRecheckManager(baseCtx context.Context, cfg *PanelConfig, store *Store, now func() time.Time) *RecheckManager {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	maxConc := cfg.EffectiveMaxConcurrentRechecks()
	m := &RecheckManager{
		cfg:      cfg,
		store:    store,
		now:      now,
		baseCtx:  baseCtx,
		sem:      make(chan struct{}, maxConc),
		inFlight: make(map[string]*inFlightRecheck),
	}
	m.probe = func(ctx context.Context, spec CheckSpec) Observation {
		policy := cfg.ProbePolicyFor(spec)
		return observeWithPolicy(ctx, Config{
			Target:   spec.Target,
			URL:      spec.URL,
			Expect:   spec.Expect,
			Timeout:  spec.Timeout,
			ValidFor: spec.ValidFor,
		}, spec.validForDur, policy)
	}
	return m
}

func generateOperationID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Trigger starts one fresh measurement for checkID or joins an already-running
// operation for the same checkID (deduplicating double clicks and concurrent requests).
// The probe runs in the server lifecycle context so closing the caller's tab or
// HTTP connection does not cancel the operation.
func (m *RecheckManager) Trigger(checkID, initiator string, authorize func(context.Context) bool) (RecheckOperation, bool, error) {
	spec, ok := m.cfg.Check(checkID)
	if !ok {
		return RecheckOperation{}, false, fmt.Errorf("%w %q", errUnknownCheck, checkID)
	}
	if spec.fromGatus {
		return RecheckOperation{}, false, fmt.Errorf("%w %q", errCheckNotRecheckable, checkID)
	}
	if initiator == "" {
		return RecheckOperation{}, false, fmt.Errorf("initiator is required")
	}

	m.mu.Lock()
	if active, exists := m.inFlight[spec.ID]; exists {
		op := active.op
		m.mu.Unlock()
		return op, true, nil
	}
	select {
	case m.sem <- struct{}{}:
	default:
		m.mu.Unlock()
		return RecheckOperation{}, false, errTooManyRechecks
	}

	opID, err := generateOperationID()
	if err != nil {
		<-m.sem
		m.mu.Unlock()
		return RecheckOperation{}, false, fmt.Errorf("generate operation id: %w", err)
	}
	op := RecheckOperation{
		ID:          opID,
		CheckID:     spec.ID,
		Target:      spec.Target,
		Source:      spec.URL,
		Revision:    spec.revision,
		Initiator:   initiator,
		Status:      "running",
		RequestedAt: m.now().UTC(),
	}
	if err := m.store.CreateRecheckOperation(m.baseCtx, op); err != nil {
		<-m.sem
		m.mu.Unlock()
		return RecheckOperation{}, false, fmt.Errorf("create recheck operation: %w", err)
	}
	m.inFlight[spec.ID] = &inFlightRecheck{op: op}
	m.wg.Add(1)
	m.mu.Unlock()

	go m.run(spec, op, authorize)
	return op, false, nil
}

func (m *RecheckManager) run(spec CheckSpec, op RecheckOperation, authorize func(context.Context) bool) {
	defer func() {
		m.mu.Lock()
		delete(m.inFlight, spec.ID)
		m.mu.Unlock()
		<-m.sem
		m.wg.Done()
	}()

	if authorize != nil && !authorize(m.baseCtx) {
		finished := m.now().UTC()
		op.Status = "interrupted"
		op.RejectReason = "authorization_failed"
		op.FinishedAt = &finished
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.store.CompleteRecheckOperation(ctx, op)
		return
	}
	timeout := m.cfg.ProbePolicyFor(spec).Timeout
	probeCtx, cancel := context.WithTimeout(m.baseCtx, timeout)
	defer cancel()

	obs := m.probe(probeCtx, spec)

	saveCtx, saveCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer saveCancel()

	if m.baseCtx.Err() != nil {
		finished := m.now().UTC()
		op.Status = "interrupted"
		op.FinishedAt = &finished
		_ = m.store.CompleteRecheckOperation(saveCtx, op)
		return
	}

	measuredAt := obs.Started.UTC()
	if measuredAt.IsZero() {
		measuredAt = m.now().UTC()
	}
	receivedAt := obs.Received.UTC()
	if receivedAt.IsZero() {
		receivedAt = m.now().UTC()
	}
	validUntil := measuredAt.Add(spec.validForDur)

	recRes, recErr := m.store.RecordSample(saveCtx, Sample{
		CheckID:    spec.ID,
		Target:     spec.Target,
		Source:     spec.URL,
		Revision:   spec.revision,
		MeasuredAt: measuredAt,
		ReceivedAt: receivedAt,
		ValidFor:   spec.validForDur,
		Status:     obs.Status,
		Outcome:    obs.Outcome,
	})

	finished := m.now().UTC()
	op.Status = "completed"
	op.FinishedAt = &finished
	op.MeasuredAt = &measuredAt
	op.ReceivedAt = &receivedAt
	op.ValidUntil = &validUntil
	op.HTTPStatus = obs.Status
	op.Outcome = obs.Outcome
	op.Fields = obs.Fields
	if recErr == nil {
		acc := recRes.Accepted
		op.Accepted = &acc
		op.RejectReason = recRes.RejectReason
	} else {
		acc := false
		op.Accepted = &acc
		op.RejectReason = "store_error"
	}
	_ = m.store.CompleteRecheckOperation(saveCtx, op)
}

// Wait blocks until all in-flight on-demand rechecks finish.
func (m *RecheckManager) Wait() {
	m.wg.Wait()
}
