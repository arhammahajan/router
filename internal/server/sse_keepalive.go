package server

import (
	"errors"
	"net/http"
	"sync"
	"time"
)

var sseKeepaliveBytes = []byte(": keepalive\n\n")

// sseKeepaliveWriter wraps a downstream http.ResponseWriter to emit standard
// WHATWG SSE keepalive comments (": keepalive\n\n") during long silence pauses
// on committed 2xx text/event-stream responses.
//
// Safety invariants:
//   - Never commits HTTP 200 early: the timer is armed only after WriteHeader
//     (or an implicit 200 Write) commits a 2xx text/event-stream response.
//   - Non-SSE responses (application/json, Gemini JSON arrays, non-2xx errors)
//     never arm the timer and pass through unmodified.
//   - Frame-boundary safe: native streams can split chunks mid-line or
//     mid-event (between event: and data:); keepalives are emitted only right
//     after WriteHeader (before any body bytes) or when the trailing bytes end
//     at a complete SSE event boundary (\n\n, \r\n\r\n, \n\r\n, or \r\r).
//   - Zero-race: does NOT expose Unwrap(), so http.NewResponseController calls
//     go through FlushError and SetWriteDeadline under the same mutex as the
//     keepalive timer goroutine.
//   - Placed outside responseCapture (telemetry) and attemptResponseWriter
//     (fallback), so keepalives never pollute telemetry buffers, skew TTFT, or
//     interfere with pre-commit fallback buffering.
type sseKeepaliveWriter struct {
	inner        http.ResponseWriter
	interval     time.Duration
	writeTimeout time.Duration

	mu              sync.Mutex
	headerSent      bool
	sse             bool
	closed          bool
	failed          bool
	wroteBytes      bool
	deadlineTouched bool
	tail            [4]byte
	tailLen         int
	timer           *time.Timer
	gen             uint64
}

func newSSEKeepaliveWriter(w http.ResponseWriter, interval, writeTimeout time.Duration) *sseKeepaliveWriter {
	if w == nil || interval <= 0 {
		return nil
	}
	return &sseKeepaliveWriter{
		inner:        w,
		interval:     interval,
		writeTimeout: writeTimeout,
	}
}

func (s *Server) newSSEKeepaliveWriter(w http.ResponseWriter) *sseKeepaliveWriter {
	if s.cfg.Server.StreamKeepaliveInterval <= 0 {
		return nil
	}
	interval := time.Duration(s.cfg.Server.StreamKeepaliveInterval * float64(time.Second))
	if interval <= 0 {
		return nil
	}
	writeTimeout := time.Duration(s.cfg.Server.WriteTimeout * float64(time.Second))
	return newSSEKeepaliveWriter(w, interval, writeTimeout)
}

func (k *sseKeepaliveWriter) Header() http.Header {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.inner.Header()
}

// isInterimStatus reports a 1xx that a final status still follows. 101 is final.
func isInterimStatus(code int) bool {
	return code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols
}

func (k *sseKeepaliveWriter) WriteHeader(code int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if isInterimStatus(code) {
		k.inner.WriteHeader(code)
		return
	}
	if k.headerSent {
		return
	}
	k.headerSent = true
	if code >= 200 && code < 300 && upstreamMediaType(k.inner.Header().Get("Content-Type")) == "text/event-stream" {
		k.sse = true
	}
	k.inner.WriteHeader(code)
	if k.sse && !k.closed && !k.failed {
		k.resetTimerLocked()
	}
}

func (k *sseKeepaliveWriter) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	justCommitted := false
	if !k.headerSent {
		k.headerSent = true
		justCommitted = true
		if upstreamMediaType(k.inner.Header().Get("Content-Type")) == "text/event-stream" {
			k.sse = true
		}
	}
	n, err := k.inner.Write(p)
	if n > 0 {
		k.recordTrailingLocked(p[:n])
	}
	if err != nil {
		k.failed = true
		k.stopTimerLocked()
		return n, err
	}
	if (n > 0 || justCommitted) && k.sse && !k.closed && !k.failed {
		k.resetTimerLocked()
	}
	return n, nil
}

// Flush implements http.Flusher under mutex.
func (k *sseKeepaliveWriter) Flush() {
	_ = k.FlushError()
}

// FlushError satisfies http.ResponseController.Flush under mutex without
// exposing Unwrap().
func (k *sseKeepaliveWriter) FlushError() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	err := http.NewResponseController(k.inner).Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		k.failed = true
		k.stopTimerLocked()
	}
	return err
}

// SetWriteDeadline satisfies http.ResponseController.SetWriteDeadline under
// mutex without exposing Unwrap().
func (k *sseKeepaliveWriter) SetWriteDeadline(t time.Time) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if t.IsZero() {
		k.deadlineTouched = false
	}
	return http.NewResponseController(k.inner).SetWriteDeadline(t)
}

// Close marks the writer closed and stops the keepalive timer synchronously
// so no background goroutine can ever touch the underlying ResponseWriter
// after the HTTP handler returns. Safe to call multiple times.
func (k *sseKeepaliveWriter) Close() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return
	}
	k.closed = true
	k.stopTimerLocked()
	if k.deadlineTouched {
		k.deadlineTouched = false
		_ = http.NewResponseController(k.inner).SetWriteDeadline(time.Time{})
	}
}

func (k *sseKeepaliveWriter) fire(gen uint64) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed || k.failed || !k.sse || k.gen != gen {
		return
	}
	if !k.atBoundaryLocked() {
		k.timer = nil
		return
	}
	rc := http.NewResponseController(k.inner)
	if k.writeTimeout > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(k.writeTimeout))
		k.deadlineTouched = true
	}
	n, err := k.inner.Write(sseKeepaliveBytes)
	if n > 0 {
		k.recordTrailingLocked(sseKeepaliveBytes[:n])
	}
	if err != nil {
		k.failed = true
		k.stopTimerLocked()
		return
	}
	if ferr := rc.Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) {
		k.failed = true
		k.stopTimerLocked()
		return
	}
	if k.writeTimeout > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(k.writeTimeout))
	}
	if k.timer != nil {
		k.timer.Reset(k.interval)
	} else {
		k.resetTimerLocked()
	}
}

func (k *sseKeepaliveWriter) resetTimerLocked() {
	if k.closed || k.failed || !k.sse {
		return
	}
	if k.timer != nil && k.timer.Stop() {
		k.timer.Reset(k.interval)
		return
	}
	k.gen++
	gen := k.gen
	k.timer = time.AfterFunc(k.interval, func() { k.fire(gen) })
}

func (k *sseKeepaliveWriter) stopTimerLocked() {
	k.gen++
	if k.timer != nil {
		k.timer.Stop()
		k.timer = nil
	}
}

func (k *sseKeepaliveWriter) recordTrailingLocked(p []byte) {
	if len(p) == 0 {
		return
	}
	k.wroteBytes = true
	if len(p) >= len(k.tail) {
		copy(k.tail[:], p[len(p)-len(k.tail):])
		k.tailLen = len(k.tail)
		return
	}
	total := k.tailLen + len(p)
	if total <= len(k.tail) {
		copy(k.tail[k.tailLen:], p)
		k.tailLen = total
		return
	}
	drop := total - len(k.tail)
	copy(k.tail[:], k.tail[drop:k.tailLen])
	copy(k.tail[k.tailLen-drop:], p)
	k.tailLen = len(k.tail)
}

func (k *sseKeepaliveWriter) atBoundaryLocked() bool {
	if !k.wroteBytes {
		return true
	}
	t := k.tail[:k.tailLen]
	n := len(t)
	if n >= 2 && t[n-2] == '\n' && t[n-1] == '\n' {
		return true
	}
	if n >= 4 && t[n-4] == '\r' && t[n-3] == '\n' && t[n-2] == '\r' && t[n-1] == '\n' {
		return true
	}
	if n >= 3 && t[n-3] == '\n' && t[n-2] == '\r' && t[n-1] == '\n' {
		return true
	}
	if n >= 2 && t[n-2] == '\r' && t[n-1] == '\r' {
		return true
	}
	return false
}
