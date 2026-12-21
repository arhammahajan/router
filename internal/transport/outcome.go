package transport

import (
	"context"
	"sync"

	"github.com/arhammahajan/router/internal/upstreamerr"
)

type outcomeCtxKey struct{}

// AttemptOutcome is a pure value snapshot of the authoritative transport-level
// result of one Client.Do execution on a single target.
type AttemptOutcome struct {
	RanTransport       bool
	SucceededOnce      bool
	PreSend            bool
	FirstByteStall     bool
	StreamIdleStall    bool
	EmptyStream        bool
	HTTPFailed         bool
	RetryAfterExceeded bool
	DeadlineExceeded   bool
	Status             int
	Attempts           int
	Classification     upstreamerr.Classification
}

// AttemptObserver collects an AttemptOutcome across concurrent transport hooks
// safely and is attached via WithAttemptObserver.
type AttemptObserver struct {
	mu  sync.Mutex
	out AttemptOutcome
}

// WithAttemptObserver attaches obs to ctx for observation by Client.Do.
func WithAttemptObserver(ctx context.Context, obs *AttemptObserver) context.Context {
	if obs == nil {
		return ctx
	}
	return context.WithValue(ctx, outcomeCtxKey{}, obs)
}

func outcomeFromContext(ctx context.Context) *AttemptObserver {
	if ctx == nil {
		return nil
	}
	obs, _ := ctx.Value(outcomeCtxKey{}).(*AttemptObserver)
	return obs
}

// Snapshot returns a thread-safe value copy of the recorded outcome.
func (o *AttemptObserver) Snapshot() AttemptOutcome {
	if o == nil {
		return AttemptOutcome{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.out
}

func (o *AttemptObserver) record(fn func(*AttemptOutcome)) {
	if o == nil {
		return
	}
	o.mu.Lock()
	fn(&o.out)
	o.mu.Unlock()
}

type attemptDetail struct {
	preSend          bool
	firstByteStall   bool
	streamIdleStall  bool
	emptyStream      bool
	httpFailed       bool
	deadlineExceeded bool
}
