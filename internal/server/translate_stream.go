package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/telemetry"
	"github.com/arhammahajan/router/internal/transport"
)

// streamCopy is what a stream translator reads from and writes to.
type streamCopy struct {
	src   io.Reader
	dst   io.Writer
	flush func()
}

// copyTranslatedStream runs translate from the upstream stream to the client
// and closes the stream. It never buffers the whole generation, repairs or
// retries.
//
// No response headers are sent before the translator's first write, so an
// upstream that fails early is an ordinary HTTP error. After that the status
// is fixed: the client gets at most one error event in its own dialect and
// never a success marker the upstream did not send.
func (s *Server) copyTranslatedStream(w http.ResponseWriter, r *http.Request, stream io.ReadCloser, upstream http.Header, client clientSpoke, loss *lossReport, translate func(*streamCopy) *protocol.RouterError) int {
	defer stream.Close()
	c := &streamCommitter{
		w: w, rc: http.NewResponseController(w),
		timeout: time.Duration(s.cfg.Server.WriteTimeout * float64(time.Second)),
		client:  client, loss: loss, retryHeader: upstream,
		probe: telemetry.ProbeFromContext(r.Context()),
	}
	// The write deadline always resets for keep-alive reuse.
	if c.timeout > 0 {
		defer c.rc.SetWriteDeadline(time.Time{})
	}
	tracker := &streamReadTracker{src: stream}
	rerr := translate(&streamCopy{src: tracker, dst: c, flush: func() {
		c.extendDeadline()
		if err := c.rc.Flush(); err != nil {
			// The client is gone. Closing the upstream here unblocks a
			// pending read instead of waiting for the provider deadline.
			c.failed = true
			tracker.Close()
			return
		}
		c.extendDeadline()
	}})
	if rerr == nil && !c.failed {
		return 200
	}
	observeStreamFailure(r.Context(), tracker, rerr, c.failed)
	if !c.committed {
		out := *rerrOrUpstream(rerr)
		if timeout, ok := precommitStreamTimeoutError(tracker, r.Context()); ok {
			out = timeout
		}
		s.writeIngressError(w, client.dialect(), out)
		return out.Status
	}
	// A client that stopped reading gets no further write: it could stall.
	if !c.failed {
		if frame := client.failureFrame(streamErrOrStalled(tracker, rerr)); frame != nil {
			c.extendDeadline()
			_, _ = c.w.Write(frame)
			_ = c.rc.Flush()
		}
	}
	return 200
}

// streamCommitter sends the response headers with the first translated frame
// and bounds every write by the downstream write timeout. A failed write is
// sticky. The translator writes one complete frame at a time.
type streamCommitter struct {
	w           http.ResponseWriter
	rc          *http.ResponseController
	timeout     time.Duration
	client      clientSpoke
	loss        *lossReport
	retryHeader http.Header
	probe       *telemetry.RequestProbe
	committed   bool
	failed      bool
}

func (c *streamCommitter) ObserveStreamUsage(u protocol.ResponseUsage) {
	observeStreamUsageProbe(c.probe, u)
}

func (c *streamCommitter) extendDeadline() {
	if c.timeout > 0 {
		c.rc.SetWriteDeadline(time.Now().Add(c.timeout))
	}
}

func (c *streamCommitter) Write(p []byte) (int, error) {
	if c.failed {
		return 0, fmt.Errorf("downstream write failed")
	}
	frame, err := c.client.frame(p)
	if err != nil {
		return 0, err
	}
	if !c.committed {
		c.w.Header().Set("Content-Type", c.client.contentType())
		c.w.Header().Set("Cache-Control", "no-cache")
		c.loss.set(c.w)
		forwardRetryHints(c.w, c.retryHeader)
		c.w.WriteHeader(200)
		c.committed = true
	}
	c.extendDeadline()
	if _, err := c.w.Write(frame); err != nil {
		c.failed = true
		return 0, err
	}
	c.client.sent(frame)
	return len(p), nil
}

// streamReadTracker records the first upstream read error with its type. The
// translator reports read errors as a plain 502, so this is how a deadline or
// a stall is told apart from a truncated or invalid body.
type streamReadTracker struct {
	src      io.ReadCloser
	firstErr error
}

func (t *streamReadTracker) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	if err != nil && err != io.EOF && t.firstErr == nil {
		t.firstErr = err
	}
	return n, err
}

func (t *streamReadTracker) Close() error { return t.src.Close() }

func (t *streamReadTracker) stalled() bool {
	return errors.Is(t.firstErr, transport.ErrStreamStalled)
}

// timedOut reports a deadline expiry. A client that went away is not one.
func (t *streamReadTracker) timedOut(ctx context.Context) bool {
	if ctx.Err() == context.DeadlineExceeded || errors.Is(t.firstErr, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(t.firstErr, &ne) && ne.Timeout() || os.IsTimeout(t.firstErr)
}

var (
	errStreamStalled = protocol.RouterError{Status: 504,
		Code: protocol.CodeUpstreamStreamStalled, Msg: protocol.MsgUpstreamStreamStalled}
	errStreamDeadline = protocol.RouterError{Status: 504, Code: "request_deadline_exceeded",
		Msg: "Overall upstream request deadline exceeded; generation may have been accepted and billed."}
)

// precommitStreamTimeoutError returns the 504 for a stream that stalled or ran
// out of time before the first frame, or false for an ordinary failure.
func precommitStreamTimeoutError(t *streamReadTracker, ctx context.Context) (protocol.RouterError, bool) {
	if t.stalled() {
		return transport.StreamStalledError(), true
	}
	return errStreamDeadline, t.timedOut(ctx)
}

// observeStreamFailure records a failed stream on the telemetry probe. A
// client that disconnected is not an upstream failure.
func observeStreamFailure(ctx context.Context, t *streamReadTracker, rerr *protocol.RouterError, clientGone bool) {
	if clientGone || ctx.Err() == context.Canceled {
		return
	}
	switch {
	case t.stalled():
		rerr = &errStreamStalled
	case t.timedOut(ctx):
		rerr = &errStreamDeadline
	}
	observeStreamRouterError(ctx, rerrOrUpstream(rerr))
}

func streamErrOrStalled(t *streamReadTracker, rerr *protocol.RouterError) *protocol.RouterError {
	if t.stalled() {
		return &errStreamStalled
	}
	return rerr
}

func rerrOrUpstream(rerr *protocol.RouterError) *protocol.RouterError {
	if rerr != nil {
		return rerr
	}
	return &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad, Msg: "Upstream stream failed"}
}
