package grpc

import (
	"container/heap"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// TargetCircuitBreaker tracks consecutive failures and probe gating for a single downstream origin.
type TargetCircuitBreaker struct {
	TargetURL           string
	State               string
	ConsecutiveFailures int
	OpenedAt            *time.Time
	LastProbeAt         *time.Time
	LastProbeOK         bool
	probeInFlight       bool
}

// TargetBreakerRegistry manages isolated per-downstream-target circuit breakers.
type TargetBreakerRegistry struct {
	mu          sync.Mutex
	threshold   int
	openWindow  time.Duration
	probeWindow time.Duration
	probeFn     func(context.Context, string) error
	breakers    map[string]*TargetCircuitBreaker
}

// DeliveryFunc delivers a CloudEvent for rec to its downstream target.
type DeliveryFunc func(ctx context.Context, rec *StateRecord, event CloudEvent) (statusCode int, retryable bool, err error)

// DispatcherConfig configures a [ResilientDispatcher].
type DispatcherConfig struct {
	Deliver        DeliveryFunc
	Breakers       *TargetBreakerRegistry
	MaxRetries     int
	BaseBackoff    time.Duration
	MaxBackoff     time.Duration
	AttemptTimeout time.Duration
	FallbackBudget time.Duration
	OnUpdate       func(rec *StateRecord)
	Now            func() time.Time
}

// ResilientDispatcher performs deduplicated, circuit-protected CloudEvents delivery with offline fallback.
type ResilientDispatcher struct {
	deliver        DeliveryFunc
	breakers       *TargetBreakerRegistry
	maxRetries     int
	baseBackoff    time.Duration
	maxBackoff     time.Duration
	attemptTimeout time.Duration
	fallbackBudget time.Duration
	onUpdate       func(rec *StateRecord)
	now            func() time.Time

	dedupMu   sync.Mutex
	inFlight  map[string]struct{}
	delivered map[string]struct{}
}

// SchedulerConfig configures a [DurableScheduler].
type SchedulerConfig struct {
	WorkerCount   int
	MaxQueueDepth int
	Dispatcher    *ResilientDispatcher
	Breakers      *TargetBreakerRegistry
	OnDispatch    func(ctx context.Context, rec *StateRecord) error
	OnUpdate      func(rec *StateRecord)
	Now           func() time.Time
}

// DurableScheduler is a high-throughput min-heap scheduler with worker-pool dispatch.
type DurableScheduler struct {
	workerCount   int
	maxQueueDepth int
	dispatcher    *ResilientDispatcher
	breakers      *TargetBreakerRegistry
	onDispatch    func(ctx context.Context, rec *StateRecord) error
	onUpdate      func(rec *StateRecord)
	now           func() time.Time

	mu       sync.Mutex
	pq       scheduleHeap
	byID     map[string]*scheduledItem
	nextSeq  uint64
	started  bool
	stopped  bool
	notifyCh chan struct{}
	readyCh  chan *scheduledItem
	stopCh   chan struct{}
	wg       sync.WaitGroup

	dispatched atomic.Uint64
}

type scheduledItem struct {
	record   *StateRecord
	dueAt    time.Time
	priority int
	seq      uint64
	index    int
}

type scheduleHeap []*scheduledItem

// NewTargetBreakerRegistry constructs a per-target circuit-breaker registry with SLA defaults.
func NewTargetBreakerRegistry(
	threshold int,
	openWindow, probeWindow time.Duration,
	probeFn func(context.Context, string) error,
) *TargetBreakerRegistry {
	if threshold <= 0 {
		threshold = CircuitBreakerFailureThreshold
	}
	if openWindow <= 0 {
		openWindow = CircuitBreakerOpenWindow
	}
	if probeWindow <= 0 {
		probeWindow = CircuitBreakerProbeWindow
	}

	return &TargetBreakerRegistry{
		threshold:   threshold,
		openWindow:  openWindow,
		probeWindow: probeWindow,
		probeFn:     probeFn,
		breakers:    make(map[string]*TargetCircuitBreaker),
	}
}

// Allow checks whether a request to targetURL is permitted at now and gates half-open probes.
func (r *TargetBreakerRegistry) Allow(
	targetURL, healthzURL string,
	now time.Time,
) (bool, time.Duration, bool) {
	key := canonicalTargetKey(targetURL)
	ts := now.UTC()

	r.mu.Lock()
	b := r.getOrCreateLocked(key)

	switch b.State {
	case CircuitStateClosed:
		r.mu.Unlock()
		return true, 0, false

	case CircuitStateOpen:
		if b.OpenedAt != nil {
			elapsed := ts.Sub(*b.OpenedAt)
			if elapsed < r.openWindow {
				remaining := r.openWindow - elapsed
				r.mu.Unlock()
				return false, remaining, false
			}
		}
		b.State = CircuitStateHalfOpen
		b.probeInFlight = false
	}

	if b.probeInFlight {
		r.mu.Unlock()
		return false, r.probeWindow, false
	}
	if b.LastProbeAt != nil && !b.LastProbeOK {
		elapsed := ts.Sub(*b.LastProbeAt)
		if elapsed < r.probeWindow {
			remaining := r.probeWindow - elapsed
			r.mu.Unlock()
			return false, remaining, false
		}
	}

	b.probeInFlight = true
	probeTime := ts
	b.LastProbeAt = &probeTime
	probeFn := r.probeFn
	r.mu.Unlock()

	if probeFn != nil && strings.TrimSpace(healthzURL) != "" {
		probeCtx, cancel := context.WithTimeout(context.Background(), ConnectTimeout)
		probeErr := probeFn(probeCtx, healthzURL)
		cancel()

		r.mu.Lock()
		defer r.mu.Unlock()
		b = r.getOrCreateLocked(key)
		if probeErr != nil {
			b.probeInFlight = false
			b.LastProbeOK = false
			b.State = CircuitStateOpen
			opened := ts
			b.OpenedAt = &opened
			return false, r.openWindow, false
		}
		b.LastProbeOK = true
		return true, 0, true
	}

	return true, 0, true
}

// ReleaseHalfOpen clears an in-flight half-open probe lock if delivery aborted without recording outcome.
func (r *TargetBreakerRegistry) ReleaseHalfOpen(targetURL string) {
	key := canonicalTargetKey(targetURL)

	r.mu.Lock()
	defer r.mu.Unlock()

	if b, ok := r.breakers[key]; ok && b.State == CircuitStateHalfOpen {
		b.probeInFlight = false
	}
}

// RecordSuccess resets the circuit breaker for targetURL to closed.
func (r *TargetBreakerRegistry) RecordSuccess(targetURL string) {
	key := canonicalTargetKey(targetURL)

	r.mu.Lock()
	defer r.mu.Unlock()

	b := r.getOrCreateLocked(key)
	b.State = CircuitStateClosed
	b.ConsecutiveFailures = 0
	b.OpenedAt = nil
	b.probeInFlight = false
	b.LastProbeOK = true
}

// RecordFailure records a downstream failure for targetURL and opens the circuit on threshold breach.
func (r *TargetBreakerRegistry) RecordFailure(targetURL string, now time.Time) {
	key := canonicalTargetKey(targetURL)
	ts := now.UTC()

	r.mu.Lock()
	defer r.mu.Unlock()

	b := r.getOrCreateLocked(key)
	b.ConsecutiveFailures++
	b.probeInFlight = false
	b.LastProbeOK = false

	if b.State == CircuitStateHalfOpen || b.ConsecutiveFailures >= r.threshold {
		b.State = CircuitStateOpen
		opened := ts
		b.OpenedAt = &opened
	}
}

// State returns the effective circuit breaker state for targetURL at now.
func (r *TargetBreakerRegistry) State(targetURL string, now time.Time) string {
	key := canonicalTargetKey(targetURL)
	ts := now.UTC()

	r.mu.Lock()
	defer r.mu.Unlock()

	b, ok := r.breakers[key]
	if !ok {
		return CircuitStateClosed
	}
	return r.effectiveStateLocked(b, ts)
}

// Snapshots returns a sorted point-in-time status slice for all tracked downstream targets.
func (r *TargetBreakerRegistry) Snapshots(now time.Time) []TargetCircuitStatus {
	ts := now.UTC()

	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]TargetCircuitStatus, 0, len(r.breakers))
	for _, b := range r.breakers {
		state := r.effectiveStateLocked(b, ts)
		retryAfterSec := 0
		if state == CircuitStateOpen && b.OpenedAt != nil {
			if rem := r.openWindow - ts.Sub(*b.OpenedAt); rem > 0 {
				retryAfterSec = int(math.Ceil(rem.Seconds()))
			}
		}

		status := TargetCircuitStatus{
			TargetURL:           b.TargetURL,
			State:               state,
			ConsecutiveFailures: b.ConsecutiveFailures,
			LastProbeOK:         b.LastProbeOK,
			RetryAfterSeconds:   retryAfterSec,
		}
		if b.OpenedAt != nil {
			t := *b.OpenedAt
			status.OpenedAt = &t
		}
		if b.LastProbeAt != nil {
			t := *b.LastProbeAt
			status.LastProbeAt = &t
		}
		out = append(out, status)
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].TargetURL < out[j].TargetURL
	})
	return out
}

func (r *TargetBreakerRegistry) getOrCreateLocked(key string) *TargetCircuitBreaker {
	b, ok := r.breakers[key]
	if !ok {
		b = &TargetCircuitBreaker{
			TargetURL: key,
			State:     CircuitStateClosed,
		}
		r.breakers[key] = b
	}
	return b
}

func (r *TargetBreakerRegistry) effectiveStateLocked(b *TargetCircuitBreaker, now time.Time) string {
	if b.State == CircuitStateOpen && b.OpenedAt != nil && now.Sub(*b.OpenedAt) >= r.openWindow {
		return CircuitStateHalfOpen
	}
	return b.State
}

// NewResilientDispatcher creates a dispatcher with single-side-effect deduplication and fallback support.
func NewResilientDispatcher(cfg DispatcherConfig) *ResilientDispatcher {
	if cfg.Breakers == nil {
		cfg.Breakers = NewTargetBreakerRegistry(
			CircuitBreakerFailureThreshold,
			CircuitBreakerOpenWindow,
			CircuitBreakerProbeWindow,
			nil,
		)
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = MaxRetries
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = RetryBaseBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = RetryMaxBackoff
	}
	if cfg.AttemptTimeout <= 0 {
		cfg.AttemptTimeout = AttemptTimeout
	}
	if cfg.FallbackBudget <= 0 {
		cfg.FallbackBudget = OfflineFallbackBudget
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	return &ResilientDispatcher{
		deliver:        cfg.Deliver,
		breakers:       cfg.Breakers,
		maxRetries:     cfg.MaxRetries,
		baseBackoff:    cfg.BaseBackoff,
		maxBackoff:     cfg.MaxBackoff,
		attemptTimeout: cfg.AttemptTimeout,
		fallbackBudget: cfg.FallbackBudget,
		onUpdate:       cfg.OnUpdate,
		now:            cfg.Now,
		inFlight:       make(map[string]struct{}),
		delivered:      make(map[string]struct{}),
	}
}

// Breakers returns the underlying per-target circuit breaker registry.
func (d *ResilientDispatcher) Breakers() *TargetBreakerRegistry {
	return d.breakers
}

// HasDelivered reports whether a tenant and idempotency key have already completed live delivery.
func (d *ResilientDispatcher) HasDelivered(tenantID, idempotencyKey string) bool {
	if idempotencyKey == "" {
		return false
	}
	key := dedupKey(tenantID, idempotencyKey, "")
	d.dedupMu.Lock()
	defer d.dedupMu.Unlock()
	_, ok := d.delivered[key]
	return ok
}

// BuildOfflineReceipt generates a deterministic SHA-256 checksummed offline fallback receipt.
func BuildOfflineReceipt(
	rec *StateRecord,
	reason string,
	issuedAt time.Time,
	latency time.Duration,
) *OfflineReceipt {
	ts := issuedAt.UTC()
	h := sha256.New()
	_, _ = fmt.Fprintf(
		h,
		"offline|%s|%s|%s|%s|%s|%s",
		rec.ID,
		rec.TenantID,
		rec.TargetURL,
		rec.PayloadSHA256,
		reason,
		ts.Format(time.RFC3339Nano),
	)
	checksum := hex.EncodeToString(h.Sum(nil))
	receiptID := "rcpt_" + checksum[:16]

	return &OfflineReceipt{
		ReceiptID:     receiptID,
		JobID:         rec.ID,
		TenantID:      rec.TenantID,
		TargetURL:     rec.TargetURL,
		PayloadSHA256: rec.PayloadSHA256,
		Checksum:      checksum,
		IssuedAt:      ts,
		Reason:        reason,
		LatencyUs:     latency.Microseconds(),
	}
}

// Dispatch delivers rec with idempotent deduplication, retries, circuit isolation, and offline fallback.
func (d *ResilientDispatcher) Dispatch(ctx context.Context, rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("%w: state record is nil", ErrValidation)
	}

	start := d.now().UTC()
	key := dedupKey(rec.TenantID, rec.IdempotencyKey, rec.ID)

	acquired, alreadyDelivered := d.tryAcquireDedup(key)
	if alreadyDelivered {
		return nil
	}
	if !acquired {
		return nil
	}
	defer d.releaseInFlight(key)

	if rec.Status != JobStatusDispatching {
		if err := TransitionState(rec, JobStatusDispatching, "dispatch started", start); err != nil {
			return fmt.Errorf("transition to dispatching: %w", err)
		}
	}

	if rec.ForceFallback {
		return d.applyOfflineFallback(rec, "forced_fallback", start)
	}
	if d.deliver == nil {
		return d.applyOfflineFallback(rec, "delivery_transport_unconfigured", start)
	}

	event := buildCloudEvent(rec, start)
	var lastErr error

	for attempt := 1; attempt <= d.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return d.applyOfflineFallback(rec, "context_canceled", start)
		}

		attemptStart := d.now().UTC()
		allowed, _, halfOpen := d.breakers.Allow(rec.TargetURL, rec.HealthzURL, attemptStart)
		if !allowed {
			rec.Attempts = append(rec.Attempts, DeliveryAttempt{
				Attempt:      attempt,
				TargetURL:    rec.TargetURL,
				DurationMs:   d.now().UTC().Sub(attemptStart).Milliseconds(),
				Error:        ErrCircuitOpen.Error(),
				Timestamp:    attemptStart,
				CircuitState: CircuitStateOpen,
			})
			rec.LastError = ErrCircuitOpen.Error()
			return d.applyOfflineFallback(rec, "circuit_open", start)
		}

		statusCode, retryable, err := d.runAttempt(ctx, rec, event, halfOpen)
		attemptEnd := d.now().UTC()
		circuitState := d.breakers.State(rec.TargetURL, attemptEnd)

		attemptEntry := DeliveryAttempt{
			Attempt:      attempt,
			TargetURL:    rec.TargetURL,
			StatusCode:   statusCode,
			DurationMs:   attemptEnd.Sub(attemptStart).Milliseconds(),
			Timestamp:    attemptStart,
			CircuitState: circuitState,
		}
		if err != nil {
			attemptEntry.Error = err.Error()
		}
		rec.Attempts = append(rec.Attempts, attemptEntry)

		if err == nil && statusCode >= 200 && statusCode < 300 {
			d.breakers.RecordSuccess(rec.TargetURL)
			d.markDelivered(key)
			rec.DeliveryCount++
			rec.LastError = ""
			if tErr := TransitionState(rec, JobStatusDelivered, fmt.Sprintf("delivered with status %d", statusCode), attemptEnd); tErr != nil {
				return fmt.Errorf("transition to delivered: %w", tErr)
			}
			d.notifyUpdate(rec)
			return nil
		}

		if err == nil {
			err = fmt.Errorf("%w: downstream returned HTTP %d", ErrProviderUnavailable, statusCode)
		}
		lastErr = err
		rec.LastError = err.Error()

		isTransient := retryable || statusCode == 429 || statusCode >= 500 || statusCode == 0
		if isTransient {
			d.breakers.RecordFailure(rec.TargetURL, attemptEnd)
		} else {
			if tErr := TransitionState(rec, JobStatusDeadLettered, fmt.Sprintf("permanent delivery failure: %s", err.Error()), attemptEnd); tErr != nil {
				return fmt.Errorf("transition to dead_lettered: %w", tErr)
			}
			d.notifyUpdate(rec)
			return err
		}

		if attempt < d.maxRetries {
			backoff := d.jitteredBackoff(attempt)
			if err := sleepWithContext(ctx, backoff); err != nil {
				return d.applyOfflineFallback(rec, "retry_canceled", start)
			}
		}
	}

	reason := "provider_unavailable_after_retries"
	if lastErr != nil && errors.Is(lastErr, ErrCircuitOpen) {
		reason = "circuit_open"
	}
	return d.applyOfflineFallback(rec, reason, start)
}

func (d *ResilientDispatcher) runAttempt(
	ctx context.Context,
	rec *StateRecord,
	event CloudEvent,
	halfOpen bool,
) (int, bool, error) {
	if halfOpen {
		defer d.breakers.ReleaseHalfOpen(rec.TargetURL)
	}

	attemptCtx, cancel := context.WithTimeout(ctx, d.attemptTimeout)
	defer cancel()

	return d.deliver(attemptCtx, rec, event)
}

func (d *ResilientDispatcher) applyOfflineFallback(
	rec *StateRecord,
	reason string,
	startedAt time.Time,
) error {
	now := d.now().UTC()
	latency := max(now.Sub(startedAt), 0)

	rec.FallbackUsed = true
	rec.OfflineReceipt = BuildOfflineReceipt(rec, reason, now, latency)
	if err := TransitionState(rec, JobStatusDegradedFallback, "offline fallback: "+reason, now); err != nil {
		return fmt.Errorf("transition to degraded_fallback: %w", err)
	}
	d.notifyUpdate(rec)
	return nil
}

func (d *ResilientDispatcher) tryAcquireDedup(key string) (acquired, alreadyDelivered bool) {
	d.dedupMu.Lock()
	defer d.dedupMu.Unlock()

	if _, ok := d.delivered[key]; ok {
		return false, true
	}
	if _, ok := d.inFlight[key]; ok {
		return false, false
	}
	d.inFlight[key] = struct{}{}
	return true, false
}

func (d *ResilientDispatcher) releaseInFlight(key string) {
	d.dedupMu.Lock()
	defer d.dedupMu.Unlock()
	delete(d.inFlight, key)
}

func (d *ResilientDispatcher) markDelivered(key string) {
	d.dedupMu.Lock()
	defer d.dedupMu.Unlock()
	d.delivered[key] = struct{}{}
}

func (d *ResilientDispatcher) notifyUpdate(rec *StateRecord) {
	if d.onUpdate != nil {
		d.onUpdate(rec)
	}
}

func (d *ResilientDispatcher) jitteredBackoff(attempt int) time.Duration {
	shift := max(attempt-1, 0)
	if shift > 10 {
		shift = 10
	}

	backoff := d.baseBackoff << shift
	if backoff > d.maxBackoff || backoff <= 0 {
		backoff = d.maxBackoff
	}

	half := backoff / 2
	if half <= 0 {
		return backoff
	}

	n, err := rand.Int(rand.Reader, big.NewInt(int64(half)+1))
	if err != nil {
		return backoff
	}
	return half + time.Duration(n.Int64())
}

// NewDurableScheduler initializes a min-heap priority and time-wheel scheduler.
func NewDurableScheduler(cfg SchedulerConfig) *DurableScheduler {
	if cfg.WorkerCount <= 0 {
		cfg.WorkerCount = MaxConcurrentDispatchesDefault
	}
	if cfg.MaxQueueDepth <= 0 {
		cfg.MaxQueueDepth = MaxQueueDepthDefault
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	breakers := cfg.Breakers
	if breakers == nil && cfg.Dispatcher != nil {
		breakers = cfg.Dispatcher.Breakers()
	}
	if breakers == nil {
		breakers = NewTargetBreakerRegistry(
			CircuitBreakerFailureThreshold,
			CircuitBreakerOpenWindow,
			CircuitBreakerProbeWindow,
			nil,
		)
	}

	readyBuf := max(cfg.WorkerCount*4, 256)

	return &DurableScheduler{
		workerCount:   cfg.WorkerCount,
		maxQueueDepth: cfg.MaxQueueDepth,
		dispatcher:    cfg.Dispatcher,
		breakers:      breakers,
		onDispatch:    cfg.OnDispatch,
		onUpdate:      cfg.OnUpdate,
		now:           cfg.Now,
		byID:          make(map[string]*scheduledItem),
		notifyCh:      make(chan struct{}, 1),
		readyCh:       make(chan *scheduledItem, readyBuf),
		stopCh:        make(chan struct{}),
	}
}

// Start launches the scheduler coordinator and worker pool goroutines.
func (s *DurableScheduler) Start() {
	s.mu.Lock()
	if s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()

	s.wg.Add(1)
	go s.runCoordinator()

	for range s.workerCount {
		s.wg.Add(1)
		go s.runWorker()
	}
}

// Stop halts the coordinator and waits for in-flight workers until completion or ctx expiry.
func (s *DurableScheduler) Stop(ctx context.Context) error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	wasStarted := s.started
	s.stopped = true
	close(s.stopCh)
	s.mu.Unlock()

	if !wasStarted {
		return nil
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stop scheduler: %w", ctx.Err())
	}
}

// Enqueue inserts rec into the min-heap scheduler ordered by ScheduledFor, Priority, and FIFO sequence.
func (s *DurableScheduler) Enqueue(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("%w: state record is nil", ErrValidation)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.canEnqueueLocked(); err != nil {
		return err
	}
	s.enqueueLocked(rec)
	return nil
}

// The service holds this lock through the durable write. A rejected
// request therefore leaves neither a queue item nor an idempotency record.
func (s *DurableScheduler) canEnqueueLocked() error {
	if s.stopped {
		return fmt.Errorf("%w: scheduler is stopped", ErrInvalidTransition)
	}
	if len(s.pq) >= s.maxQueueDepth {
		return fmt.Errorf("%w: depth limit %d reached", ErrQueueFull, s.maxQueueDepth)
	}
	return nil
}

func (s *DurableScheduler) enqueueLocked(rec *StateRecord) {
	dueAt := s.now().UTC()
	if rec.ScheduledFor != nil {
		dueAt = rec.ScheduledFor.UTC()
	}
	s.nextSeq++
	item := &scheduledItem{record: rec, dueAt: dueAt, priority: rec.Priority, seq: s.nextSeq}
	heap.Push(&s.pq, item)
	if rec.ID != "" {
		s.byID[rec.ID] = item
	}
	if item.index == 0 {
		s.signalCoordinator()
	}
}

// Cancel removes a pending job by ID from the scheduler heap if it has not been dispatched yet.
func (s *DurableScheduler) Cancel(jobID string) bool {
	if jobID == "" {
		return false
	}

	s.mu.Lock()
	item, ok := s.byID[jobID]
	if !ok {
		s.mu.Unlock()
		return false
	}
	delete(s.byID, jobID)
	wasRoot := item.index == 0
	if item.index >= 0 && item.index < len(s.pq) {
		heap.Remove(&s.pq, item.index)
	}
	s.mu.Unlock()

	if wasRoot {
		s.signalCoordinator()
	}

	return true
}

// PendingCount returns the number of jobs currently waiting in the scheduler heap.
func (s *DurableScheduler) PendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pq)
}

// DispatchedCount returns the total number of jobs handed off to workers for dispatch.
func (s *DurableScheduler) DispatchedCount() uint64 {
	return s.dispatched.Load()
}

// Breakers returns the scheduler's per-target circuit breaker registry.
func (s *DurableScheduler) Breakers() *TargetBreakerRegistry {
	return s.breakers
}

func (s *DurableScheduler) signalCoordinator() {
	select {
	case s.notifyCh <- struct{}{}:
	default:
	}
}

func (s *DurableScheduler) runCoordinator() {
	defer s.wg.Done()
	defer close(s.readyCh)

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	for {
		dueItems, waitDur, hasNext := s.popDueOrWait()

		for _, item := range dueItems {
			select {
			case s.readyCh <- item:
			case <-s.stopCh:
				return
			}
		}

		if len(dueItems) > 0 {
			continue
		}

		if !hasNext {
			select {
			case <-s.notifyCh:
			case <-s.stopCh:
				return
			}
			continue
		}

		resetTimer(timer, waitDur)
		select {
		case <-timer.C:
		case <-s.notifyCh:
		case <-s.stopCh:
			return
		}
	}
}

func (s *DurableScheduler) popDueOrWait() ([]*scheduledItem, time.Duration, bool) {
	now := s.now().UTC()

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.pq) == 0 {
		return nil, 0, false
	}

	var due []*scheduledItem
	for len(s.pq) > 0 && !s.pq[0].dueAt.After(now) {
		item := heap.Pop(&s.pq).(*scheduledItem)
		if item.record.ID != "" {
			delete(s.byID, item.record.ID)
		}
		due = append(due, item)
	}
	if len(due) > 0 {
		return due, 0, true
	}

	waitDur := max(s.pq[0].dueAt.Sub(now), 0)
	return nil, waitDur, true
}

func (s *DurableScheduler) runWorker() {
	defer s.wg.Done()

	for item := range s.readyCh {
		now := s.now().UTC()
		dispatchedAt := now
		item.record.DispatchedAt = &dispatchedAt
		lag := max(now.Sub(item.dueAt).Milliseconds(), 0)
		item.record.DispatchLagMs = lag
		s.dispatched.Add(1)

		ctx := context.Background()
		if s.onDispatch != nil {
			_ = s.onDispatch(ctx, item.record)
		} else if s.dispatcher != nil {
			_ = s.dispatcher.Dispatch(ctx, item.record)
		}

		if s.onUpdate != nil {
			s.onUpdate(item.record)
		}
	}
}

func (h scheduleHeap) Len() int {
	return len(h)
}

func (h scheduleHeap) Less(i, j int) bool {
	if !h[i].dueAt.Equal(h[j].dueAt) {
		return h[i].dueAt.Before(h[j].dueAt)
	}
	if h[i].priority != h[j].priority {
		return h[i].priority > h[j].priority
	}
	return h[i].seq < h[j].seq
}

func (h scheduleHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *scheduleHeap) Push(x any) {
	item := x.(*scheduledItem)
	item.index = len(*h)
	*h = append(*h, item)
}

func (h *scheduleHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	old[n-1] = nil
	item.index = -1
	*h = old[:n-1]
	return item
}

func canonicalTargetKey(targetURL string) string {
	trimmed := strings.TrimSpace(targetURL)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return strings.ToLower(trimmed)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme == "" {
		scheme = "https"
	}
	return scheme + "://" + strings.ToLower(parsed.Host)
}

func dedupKey(tenantID, idempotencyKey, jobID string) string {
	if idempotencyKey != "" {
		return tenantID + "\x00idem\x00" + idempotencyKey
	}
	return tenantID + "\x00job\x00" + jobID
}

func buildCloudEvent(rec *StateRecord, now time.Time) CloudEvent {
	// Redelivery after a restart must preserve the original event time.
	if !rec.CreatedAt.IsZero() {
		now = rec.CreatedAt
	}
	var parsedPayload any
	if rec.PayloadJSON != "" {
		_ = decodePayloadJSON([]byte(rec.PayloadJSON), &parsedPayload)
	}

	return CloudEvent{
		SpecVersion:     CloudEventsSpecVersion,
		ID:              rec.ID,
		Source:          CloudEventSource,
		Type:            CloudEventType,
		Subject:         rec.StreamTopic,
		DataContentType: "application/json",
		Time:            now.UTC(),
		Data: map[string]any{
			"job_id":         rec.ID,
			"tenant_id":      rec.TenantID,
			"stream_topic":   rec.StreamTopic,
			"schema_version": rec.SchemaVersion,
			"payload_sha256": rec.PayloadSHA256,
			"payload":        parsedPayload,
		},
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func resetTimer(timer *time.Timer, d time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
}
