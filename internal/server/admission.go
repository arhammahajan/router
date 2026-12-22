package server

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/protocol"
)

const (
	// queueDeadlineExceededMsg is returned when ctx expires or is cancelled
	// before a generation slot is acquired. Unlike post-dispatch 504s,
	// upstream has never been contacted.
	queueDeadlineExceededMsg = "Request deadline exceeded while waiting for a generation slot; upstream was not contacted."
	overloadedMsg            = "Server is overloaded, try again later"
)

// queueWait records whether a request had to wait for a generation slot and
// for how long, so route journal lines only emit queued_ms when waiting
// actually occurred.
type queueWait struct {
	queued   bool
	queuedMs int64
}

func logRouteDuration(route string, status int, durationMs int64, wait queueWait) {
	if wait.queued {
		log.Printf("route=%s status=%d duration_ms=%d queued_ms=%d", route, status, durationMs, wait.queuedMs)
		return
	}
	log.Printf("route=%s status=%d duration_ms=%d", route, status, durationMs)
}

// admissionResult carries the outcome of acquiring a generation slot and
// reading the bounded request body.
//
// When err != nil, release is nil (any acquired slot has already been
// released). rejected distinguishes admission rejections (503 overloaded or
// 504 deadline/cancel while waiting) from body-read failures, and body is
// populated whenever the bounded body had already been read so callers can
// record telemetry at the rejection point.
type admissionResult struct {
	body     []byte
	release  func()
	wait     queueWait
	rejected bool
	err      *protocol.RouterError
}

// acquireGenerationAndReadBody acquires a generation slot and reads the
// bounded request body under one shared policy for chat, messages, responses,
// and gemini generation ingresses:
//   - Fast path: if a slot is free, take it first and then read the body.
//   - No slot and generation_queue_timeout <= 0: immediate 503 (or 504 if ctx
//     is already done) without reading the body.
//   - No slot and generation_queue_timeout > 0: read the bounded body FIRST,
//     then wait up to generation_queue_timeout (bounded by ctx) for a slot.
//     net/http does not detect a client disconnect while the request body is
//     unread, so waiting before reading would leave abandoned requests in the
//     queue and later send them upstream.
func (s *Server) acquireGenerationAndReadBody(ctx context.Context, w http.ResponseWriter, r *http.Request) admissionResult {
	var once sync.Once
	makeRelease := func() func() {
		return func() {
			once.Do(func() { <-s.gens })
		}
	}

	// Fast path: slot free -> take it, then read the body, as before.
	select {
	case <-ctx.Done():
		return admissionResult{
			rejected: true,
			err: &protocol.RouterError{
				Status: 504,
				Code:   "request_deadline_exceeded",
				Msg:    queueDeadlineExceededMsg,
			},
		}
	case s.gens <- struct{}{}:
		release := makeRelease()
		if ctx.Err() != nil {
			release()
			return admissionResult{
				rejected: true,
				err: &protocol.RouterError{
					Status: 504,
					Code:   "request_deadline_exceeded",
					Msg:    queueDeadlineExceededMsg,
				},
			}
		}
		body, rerr := s.readBody(w, r.WithContext(ctx))
		if rerr != nil {
			release()
			return admissionResult{err: rerr}
		}
		return admissionResult{body: body, release: release}
	default:
	}

	queueTimeout := time.Duration(s.cfg.Server.GenerationQueueTimeout * float64(time.Second))
	if queueTimeout <= 0 {
		if ctx.Err() != nil {
			return admissionResult{
				rejected: true,
				err: &protocol.RouterError{
					Status: 504,
					Code:   "request_deadline_exceeded",
					Msg:    queueDeadlineExceededMsg,
				},
			}
		}
		w.Header().Set("Retry-After", "1")
		return admissionResult{
			rejected: true,
			err: &protocol.RouterError{
				Status: 503,
				Code:   protocol.CodeOverloaded,
				Msg:    overloadedMsg,
			},
		}
	}

	// Read the bounded body FIRST before waiting for a generation slot.
	// net/http does not detect a client disconnect while the request body is
	// unread, so waiting before reading would leave abandoned requests in the
	// queue and later send them upstream.
	body, rerr := s.readBody(w, r.WithContext(ctx))
	if rerr != nil {
		return admissionResult{err: rerr}
	}

	if ctx.Err() != nil {
		return admissionResult{
			body:     body,
			rejected: true,
			err: &protocol.RouterError{
				Status: 504,
				Code:   "request_deadline_exceeded",
				Msg:    queueDeadlineExceededMsg,
			},
		}
	}

	// Re-try non-blocking in case a slot opened while reading the body.
	select {
	case s.gens <- struct{}{}:
		release := makeRelease()
		if ctx.Err() != nil {
			release()
			return admissionResult{
				body:     body,
				rejected: true,
				err: &protocol.RouterError{
					Status: 504,
					Code:   "request_deadline_exceeded",
					Msg:    queueDeadlineExceededMsg,
				},
			}
		}
		return admissionResult{body: body, release: release}
	default:
	}

	waitStart := time.Now()
	timer := time.NewTimer(queueTimeout)
	defer timer.Stop()

	if s.onQueueWait != nil {
		s.onQueueWait()
	}

	select {
	case s.gens <- struct{}{}:
		wait := queueWait{queued: true, queuedMs: time.Since(waitStart).Milliseconds()}
		release := makeRelease()
		// Go's select picks uniformly when both a slot and ctx.Done() are
		// ready; re-check so a cancelled request never proceeds upstream.
		if ctx.Err() != nil {
			release()
			return admissionResult{
				body:     body,
				wait:     wait,
				rejected: true,
				err: &protocol.RouterError{
					Status: 504,
					Code:   "request_deadline_exceeded",
					Msg:    queueDeadlineExceededMsg,
				},
			}
		}
		return admissionResult{
			body:    body,
			release: release,
			wait:    wait,
		}
	case <-timer.C:
		wait := queueWait{queued: true, queuedMs: time.Since(waitStart).Milliseconds()}
		w.Header().Set("Retry-After", "1")
		return admissionResult{
			body:     body,
			wait:     wait,
			rejected: true,
			err: &protocol.RouterError{
				Status: 503,
				Code:   protocol.CodeOverloaded,
				Msg:    overloadedMsg,
			},
		}
	case <-ctx.Done():
		wait := queueWait{queued: true, queuedMs: time.Since(waitStart).Milliseconds()}
		return admissionResult{
			body:     body,
			wait:     wait,
			rejected: true,
			err: &protocol.RouterError{
				Status: 504,
				Code:   "request_deadline_exceeded",
				Msg:    queueDeadlineExceededMsg,
			},
		}
	}
}
