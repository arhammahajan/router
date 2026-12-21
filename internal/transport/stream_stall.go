package transport

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arhammahajan/router/internal/protocol"
)

// ErrStreamStalled marks an upstream stream that failed to produce its first
// byte within first_byte_timeout or went silent during a Read after the first
// byte for longer than stream_idle_timeout.
var ErrStreamStalled = errors.New("upstream stream stalled")

const (
	// CodeUpstreamStreamStalled is the machine error code for pre-commit 504
	// responses caused by a stalled upstream stream.
	CodeUpstreamStreamStalled = "upstream_stream_stalled"
	// MsgUpstreamStreamStalled is the fixed sanitized error message for
	// pre-commit 504 responses caused by a stalled upstream stream.
	MsgUpstreamStreamStalled = "Upstream stream stalled; no data received within the configured timeout."
)

// StreamStalledError returns the pre-commit 504 RouterError for a stalled
// upstream stream.
func StreamStalledError() protocol.RouterError {
	return protocol.RouterError{
		Status: 504,
		Code:   CodeUpstreamStreamStalled,
		Msg:    MsgUpstreamStreamStalled,
	}
}

// firstByteWatch enforces first_byte_timeout from request dispatch across
// response headers and the wait for the first byte of the stream body.
// On expiry it closes the attached stream body (if any) and cancels the
// attempt context so the blocked RoundTrip or Read unblocks promptly.
type firstByteWatch struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	body    io.Closer
	timer   *time.Timer
	stopped bool
	stalled atomic.Bool
	onStall func()
}

func newFirstByteWatch(ctx context.Context, cancel context.CancelFunc, timeout time.Duration, onStall func()) *firstByteWatch {
	w := &firstByteWatch{
		ctx:     ctx,
		cancel:  cancel,
		onStall: onStall,
	}
	w.timer = time.AfterFunc(timeout, w.fire)
	return w
}

func (w *firstByteWatch) fire() {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	w.stopped = true
	if w.ctx != nil && w.ctx.Err() != nil {
		w.mu.Unlock()
		return
	}
	w.stalled.Store(true)
	body := w.body
	cancel := w.cancel
	onStall := w.onStall
	w.mu.Unlock()

	if onStall != nil {
		onStall()
	}
	if body != nil {
		_ = body.Close()
	}
	if cancel != nil {
		cancel()
	}
}

// attachBody links the stream body once headers arrive so a subsequent
// first-byte expiry closes the body promptly. Returns false if the watch
// already fired as stalled.
func (w *firstByteWatch) attachBody(body io.Closer) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stalled.Load() {
		return false
	}
	if !w.stopped {
		w.body = body
	}
	return true
}

// stop disarms the first-byte timer. Safe to call multiple times and
// concurrently with fire.
func (w *firstByteWatch) stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if !w.stopped {
		w.stopped = true
		if w.timer != nil {
			w.timer.Stop()
		}
	}
	w.mu.Unlock()
}

// Stalled reports whether the first-byte watch fired due to a stall.
func (w *firstByteWatch) Stalled() bool {
	return w != nil && w.stalled.Load()
}

// streamStallBody is a self-contained io.ReadCloser wrapper that enforces:
//   - optional first_byte_timeout (via an already-running firstByteWatch
//     disarmed as soon as the first byte arrives), and
//   - optional stream_idle_timeout (armed ONLY during Read after the first
//     byte has been received, so slow downstream consumers and long pre-token
//     reasoning pauses never trip it).
//
// On a stall it closes the underlying body promptly so the upstream connection
// is released and returns ErrStreamStalled.
type streamStallBody struct {
	rc          io.ReadCloser
	ctx         context.Context
	idleTimeout time.Duration
	fb          *firstByteWatch // immutable after construction; nil if disabled
	onStall     func()

	started bool // owned by the single reading goroutine

	mu        sync.Mutex
	idleTimer *time.Timer
	waiting   bool
	gen       uint64
	closed    bool
	stalled   atomic.Bool
}

func wrapStreamStall(rc io.ReadCloser, ctx context.Context, idleTimeout time.Duration, fb *firstByteWatch, onStall func()) io.ReadCloser {
	if rc == nil || (idleTimeout <= 0 && fb == nil) {
		return rc
	}
	return &streamStallBody{
		rc:          rc,
		ctx:         ctx,
		idleTimeout: idleTimeout,
		fb:          fb,
		onStall:     onStall,
	}
}

func (b *streamStallBody) Read(p []byte) (int, error) {
	if b.stalled.Load() || b.fb.Stalled() {
		return 0, ErrStreamStalled
	}
	started := b.started
	if started && b.idleTimeout > 0 {
		b.startIdleWait()
	}
	n, err := b.rc.Read(p)
	if started && b.idleTimeout > 0 {
		b.stopIdleWait()
	}
	if !started && n > 0 {
		b.fb.stop()
		b.started = true
	} else if err != nil {
		b.fb.stop()
	}
	if b.stalled.Load() || b.fb.Stalled() {
		return n, ErrStreamStalled
	}
	return n, err
}

func (b *streamStallBody) startIdleWait() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.waiting = true
	if b.idleTimer == nil {
		gen := b.gen
		b.idleTimer = time.AfterFunc(b.idleTimeout, func() { b.fireIdle(gen) })
		return
	}
	b.idleTimer.Reset(b.idleTimeout)
}

func (b *streamStallBody) stopIdleWait() {
	b.mu.Lock()
	b.waiting = false
	if b.idleTimer != nil {
		if !b.idleTimer.Stop() {
			// A prior AfterFunc goroutine may already be racing to acquire
			// b.mu; bump gen and drop the timer so the stale goroutine exits
			// as a no-op and the next wait gets a fresh timer.
			b.gen++
			b.idleTimer = nil
		}
	}
	b.mu.Unlock()
}

func (b *streamStallBody) fireIdle(gen uint64) {
	b.mu.Lock()
	if b.closed || !b.waiting || b.gen != gen {
		b.mu.Unlock()
		return
	}
	b.waiting = false
	if b.ctx != nil && b.ctx.Err() != nil {
		b.mu.Unlock()
		return
	}
	b.stalled.Store(true)
	onStall := b.onStall
	b.mu.Unlock()

	if onStall != nil {
		onStall()
	}
	_ = b.rc.Close()
}

func (b *streamStallBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.waiting = false
	b.gen++
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
	b.mu.Unlock()
	b.fb.stop()
	return b.rc.Close()
}

// streamStalled reports whether rc (as returned by wrapStreamStall) or the
// first-byte watch observed a stall.
func streamStalled(rc io.ReadCloser, fb *firstByteWatch) bool {
	if fb.Stalled() {
		return true
	}
	b, ok := rc.(*streamStallBody)
	return ok && b.stalled.Load()
}
