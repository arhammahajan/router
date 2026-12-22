package telemetry

import (
	"context"
	"sync"
	"time"
)

const (
	recorderQueueSize    = 4096
	recorderBatchSize    = 64
	recorderFlushPeriod  = 50 * time.Millisecond
	liveWindowDuration   = 60 * time.Second
	maxLiveSamples       = 10000
	subscriberBufferSize = 64
)

// LiveStats reports real-time rolling 60-second throughput.
type LiveStats struct {
	RPM          float64 `json:"rpm"`
	TPM          float64 `json:"tpm"`
	ActiveWindow int     `json:"window_seconds"`
	RecentErrors int     `json:"recent_errors"`
}

type liveSample struct {
	ts     int64
	tokens int64
	isErr  bool
}

type attrUpdate struct {
	id        string
	accountID string
}

// Recorder accepts completed RequestRecords from the HTTP hot path without
// blocking, enriches them with cost, fans out live events to SSE subscribers,
// tracks rolling RPM/TPM, and persists batches to SQLite in the background.
//
// A nil Recorder is safe to use: every method is a no-op.
type Recorder struct {
	store      *Store
	pricer     *Pricer
	attributor *AccountAttributor

	ch      chan RequestRecord
	attrCh  chan attrUpdate
	flushCh chan chan struct{}
	done    chan struct{}
	once    sync.Once

	liveMu  sync.Mutex
	samples []liveSample

	subMu sync.RWMutex
	subs  map[chan RequestRecord]struct{}

	rlMu       sync.RWMutex
	rateLimits map[string]RateLimitObservation

	deltaMu      sync.RWMutex
	budgetDeltas map[string]ProviderUsageDelta
}

// NewRecorder starts the background batch writer on store. Call Close(ctx) on
// daemon shutdown to flush buffered records cleanly.
func NewRecorder(store *Store, pricer *Pricer) *Recorder {
	if store == nil {
		return nil
	}
	if pricer == nil {
		pricer = NewPricer(nil)
	}
	r := &Recorder{
		store:        store,
		pricer:       pricer,
		attributor:   NewAccountAttributor(15*time.Second, 256),
		ch:           make(chan RequestRecord, recorderQueueSize),
		attrCh:       make(chan attrUpdate, recorderQueueSize),
		flushCh:      make(chan chan struct{}, 16),
		done:         make(chan struct{}),
		subs:         map[chan RequestRecord]struct{}{},
		rateLimits:   map[string]RateLimitObservation{},
		budgetDeltas: map[string]ProviderUsageDelta{},
	}
	go r.loop()
	return r
}

// Store returns the underlying SQLite store (may be nil).
func (r *Recorder) Store() *Store {
	if r == nil {
		return nil
	}
	return r.store
}

// Pricer returns the pricing engine (may be nil).
func (r *Recorder) Pricer() *Pricer {
	if r == nil {
		return nil
	}
	return r.pricer
}

// Record enqueues one completed generation. Non-blocking and fail-open: if the
// queue is full or the recorder is closed, the record is dropped so telemetry
// can never slow down or fail a request.
func (r *Recorder) Record(rec RequestRecord) {
	if r == nil {
		return
	}
	if rec.TS == 0 {
		rec.TS = time.Now().UTC().UnixMilli()
	}
	if rec.ID == "" {
		rec.ID = NewRequestID(time.UnixMilli(rec.TS))
	}
	if rec.AccountID == "" {
		rec.AccountID = rec.Provider
	}
	if rec.Provider != "" && r.attributor != nil && (rec.AccountID == "" || rec.AccountID == rec.Provider) {
		if attrID, ok := r.attributor.ClaimForRecord(rec.ID, rec.Provider, rec.Model, rec.RequestedModel, time.UnixMilli(rec.TS)); ok {
			rec.AccountID = attrID
		}
	}
	if rec.CostUSD == 0 && r.pricer != nil {
		rec.CostUSD = r.pricer.ComputeCost(rec)
	}
	if rec.Provider != "" {
		r.deltaMu.Lock()
		d := r.budgetDeltas[rec.Provider]
		d.Requests++
		d.Tokens += rec.TotalTokens()
		d.CostUSD += rec.CostUSD
		r.budgetDeltas[rec.Provider] = d
		r.deltaMu.Unlock()
	}
	r.recordLive(rec)
	r.publish(rec)
	select {
	case <-r.done:
		return
	default:
	}
	select {
	case r.ch <- rec:
	default:
		// Queue saturated: drop rather than block generation path.
	}
}

// AttributeAccount correlates an asynchronous upstream account/credential ID
// with a completed generation for provider (either matching a pending record
// retroactively or queuing for the imminent Record call). Provider-invariant:
// any embedded or external provider hook may call this.
func (r *Recorder) AttributeAccount(provider, model, alias, accountID string, completedAt time.Time) {
	if r == nil || r.attributor == nil || provider == "" || accountID == "" {
		return
	}
	if completedAt.IsZero() {
		completedAt = time.Now().UTC()
	}
	if recID, ok := r.attributor.OfferAttribution(provider, model, alias, accountID, completedAt); ok {
		select {
		case <-r.done:
			return
		default:
		}
		select {
		case r.attrCh <- attrUpdate{id: recID, accountID: accountID}:
		default:
		}
	}
}

// ObserveRateLimit records passive rate-limit response headers observed on a
// provider's upstream reply. Provider-invariant: works for any HTTP upstream.
func (r *Recorder) ObserveRateLimit(obs RateLimitObservation) {
	if r == nil || obs.Provider == "" {
		return
	}
	if obs.ObservedAt.IsZero() {
		obs.ObservedAt = time.Now().UTC()
	}
	r.rlMu.Lock()
	r.rateLimits[obs.Provider] = obs
	r.rlMu.Unlock()
}

// RateLimits returns a copy of the latest passive rate-limit observations per provider.
func (r *Recorder) RateLimits() map[string]RateLimitObservation {
	out := map[string]RateLimitObservation{}
	if r == nil {
		return out
	}
	r.rlMu.RLock()
	for k, v := range r.rateLimits {
		out[k] = v
	}
	r.rlMu.RUnlock()
	return out
}

// BudgetDeltas returns a copy of in-memory per-provider usage accumulated
// since the last ResetBudgetDeltas call.
func (r *Recorder) BudgetDeltas() map[string]ProviderUsageDelta {
	out := map[string]ProviderUsageDelta{}
	if r == nil {
		return out
	}
	r.deltaMu.RLock()
	for k, v := range r.budgetDeltas {
		out[k] = v
	}
	r.deltaMu.RUnlock()
	return out
}

// ResetBudgetDeltas clears in-memory per-provider budget deltas after a
// SQLite-backed TargetManager snapshot incorporates persisted usage.
func (r *Recorder) ResetBudgetDeltas() {
	if r == nil {
		return
	}
	r.deltaMu.Lock()
	clear(r.budgetDeltas)
	r.deltaMu.Unlock()
}

// Live returns rolling 60-second RPM and TPM metrics.
func (r *Recorder) Live(now time.Time) LiveStats {
	if r == nil {
		return LiveStats{ActiveWindow: int(liveWindowDuration.Seconds())}
	}
	cutoff := now.UTC().Add(-liveWindowDuration).UnixMilli()
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	kept := r.samples[:0]
	var totalTokens int64
	var errs int
	for _, s := range r.samples {
		if s.ts >= cutoff {
			kept = append(kept, s)
			totalTokens += s.tokens
			if s.isErr {
				errs++
			}
		}
	}
	r.samples = kept
	return LiveStats{
		RPM:          float64(len(kept)),
		TPM:          float64(totalTokens),
		ActiveWindow: int(liveWindowDuration.Seconds()),
		RecentErrors: errs,
	}
}

func (r *Recorder) recordLive(rec RequestRecord) {
	r.liveMu.Lock()
	if len(r.samples) >= maxLiveSamples {
		r.samples = r.samples[len(r.samples)/2:]
	}
	r.samples = append(r.samples, liveSample{
		ts:     rec.TS,
		tokens: rec.TotalTokens(),
		isErr:  rec.Status >= 400,
	})
	r.liveMu.Unlock()
}

// Subscribe registers a live SSE subscriber channel and returns an unsubscribe
// callback. Slow subscribers drop events rather than blocking the hot path.
func (r *Recorder) Subscribe() (<-chan RequestRecord, func()) {
	if r == nil {
		ch := make(chan RequestRecord)
		close(ch)
		return ch, func() {}
	}
	ch := make(chan RequestRecord, subscriberBufferSize)
	r.subMu.Lock()
	r.subs[ch] = struct{}{}
	r.subMu.Unlock()
	unsub := func() {
		r.subMu.Lock()
		if _, ok := r.subs[ch]; ok {
			delete(r.subs, ch)
			close(ch)
		}
		r.subMu.Unlock()
	}
	return ch, unsub
}

func (r *Recorder) publish(rec RequestRecord) {
	r.subMu.RLock()
	for ch := range r.subs {
		select {
		case ch <- rec:
		default:
		}
	}
	r.subMu.RUnlock()
}

// Flush waits until all currently queued records have been committed to SQLite.
func (r *Recorder) Flush(ctx context.Context) error {
	if r == nil {
		return nil
	}
	ack := make(chan struct{})
	select {
	case <-r.done:
		return nil
	case r.flushCh <- ack:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ack:
		return nil
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close flushes pending records bounded by ctx and stops the background writer.
func (r *Recorder) Close(ctx context.Context) {
	if r == nil {
		return
	}
	_ = r.Flush(ctx)
	r.once.Do(func() {
		close(r.done)
	})
}

func (r *Recorder) loop() {
	ticker := time.NewTicker(recorderFlushPeriod)
	defer ticker.Stop()

	var batch []RequestRecord
	var pendingAttrs []attrUpdate
	commit := func() {
		if len(batch) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = r.store.InsertBatch(ctx, batch)
			cancel()
			batch = batch[:0]
		}
		if len(pendingAttrs) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			for _, u := range pendingAttrs {
				_ = r.store.UpdateRequestAccountID(ctx, u.id, u.accountID)
			}
			cancel()
			pendingAttrs = pendingAttrs[:0]
		}
	}

	for {
		select {
		case rec := <-r.ch:
			batch = append(batch, rec)
			if len(batch) >= recorderBatchSize {
				commit()
			}
		case u := <-r.attrCh:
			pendingAttrs = append(pendingAttrs, u)
			if len(pendingAttrs) >= recorderBatchSize {
				commit()
			}
		case <-ticker.C:
			commit()
		case ack := <-r.flushCh:
			// Drain everything currently buffered before acknowledging.
		drain:
			for {
				select {
				case rec := <-r.ch:
					batch = append(batch, rec)
					if len(batch) >= recorderBatchSize {
						commit()
					}
				case u := <-r.attrCh:
					pendingAttrs = append(pendingAttrs, u)
				default:
					break drain
				}
			}
			commit()
			close(ack)
		case <-r.done:
			// Best-effort final drain.
		finalDrain:
			for {
				select {
				case rec := <-r.ch:
					batch = append(batch, rec)
				case u := <-r.attrCh:
					pendingAttrs = append(pendingAttrs, u)
				default:
					break finalDrain
				}
			}
			commit()
			return
		}
	}
}
