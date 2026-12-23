// Cross-provider fallback execution for all four generation ingress dialects.
//
// Invariants:
//   - Single-target routes (no fallbacks, no context_window_fallbacks, and
//     default "ordered" strategy) bypass this file completely and behave
//     identically to the pre-fallback path.
//   - A fallback NEVER runs once any HTTP response header or body byte has
//     been committed to the client, nor after an ambiguous post-send failure
//     (timeout, stream_idle_timeout, truncated body, or failed translation of
//     an upstream 200).
//   - Each target is planned and encoded independently from the original
//     unmutated ingress body, applying its own destination dialect, capability
//     contract, strict/lossy loss policy, request params (defaults/force),
//     session affinity policy, and anthropic-beta header filtering.
//   - Same-target retries under [retry] run first inside transport.Client.Do;
//     the overall [retry] deadline applies across all targets.
//   - X-Model-Router-Attempts carries strictly sanitized metadata (route names,
//     HTTP statuses, closed error classes, skip reasons, and optional numeric
//     quota scores) — never upstream error text or secrets.
package server

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
	"github.com/arhammahajan/router/internal/transport"
	"github.com/arhammahajan/router/internal/upstreamerr"
)

const (
	// AttemptsHeaderName reports metadata-only target attempt outcomes on
	// responses from routes configured with fallbacks or quota selection.
	AttemptsHeaderName = "X-Model-Router-Attempts"

	// maxCapturedErrBytes caps buffered pre-commit error bodies inside
	// attemptResponseWriter (upstream error bodies are already bounded at
	// 64 KiB by transport.Client).
	maxCapturedErrBytes = 256 * 1024
)

type fallbackAction int

const (
	fallbackStop fallbackAction = iota
	fallbackNext
	fallbackContextWindow
	fallbackSkipStrict
)

type attemptRecord struct {
	Route    string
	Status   int
	Class    string
	Skipped  string
	HasScore bool
	Score    string
	Sticky   bool
}

type fallbackCandidate struct {
	name     string
	model    *config.Model
	prov     *config.Provider
	resolved bool
	healthy  bool
	hasScore bool
	score    string
	sticky   bool
}

// attemptResponseWriter sits between a generation handler and the real
// downstream ResponseWriter during a fallback attempt:
//   - 2xx responses commit IMMEDIATELY and stream directly to dst with zero
//     buffering, invoking onCommit right before dst.WriteHeader so
//     X-Model-Router-Attempts is included on both JSON and SSE responses.
//   - Non-2xx responses are captured in memory without touching dst so the
//     fallback loop can either discard them and try the next target, or
//     replay the final attempt's exact status, headers, and body to dst.
type attemptResponseWriter struct {
	dst               http.ResponseWriter
	hdr               http.Header
	onCommit          func(status int, dstHdr http.Header)
	probe             *telemetry.RequestProbe
	committed         bool
	capturing         bool
	status            int
	errBuf            bytes.Buffer
	lastRouterErrCode string
}

func newAttemptResponseWriter(dst http.ResponseWriter, onCommit func(status int, dstHdr http.Header)) *attemptResponseWriter {
	return &attemptResponseWriter{
		dst:      dst,
		hdr:      make(http.Header),
		onCommit: onCommit,
	}
}

func (a *attemptResponseWriter) Header() http.Header {
	if a.committed {
		return a.dst.Header()
	}
	return a.hdr
}

func (a *attemptResponseWriter) WriteHeader(code int) {
	// Interim statuses are dropped: this attempt may still be discarded.
	if a.committed || a.capturing || isInterimStatus(code) {
		return
	}
	if code >= 200 && code < 300 {
		dstHdr := a.dst.Header()
		for k, vals := range a.hdr {
			cp := make([]string, len(vals))
			copy(cp, vals)
			dstHdr[k] = cp
		}
		if a.onCommit != nil {
			a.onCommit(code, dstHdr)
		}
		a.committed = true
		a.dst.WriteHeader(code)
		return
	}
	a.capturing = true
	a.status = code
}

func (a *attemptResponseWriter) Write(p []byte) (int, error) {
	if !a.committed && !a.capturing {
		a.WriteHeader(http.StatusOK)
	}
	if a.committed {
		return a.dst.Write(p)
	}
	rem := maxCapturedErrBytes - a.errBuf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = a.errBuf.Write(p)
		} else {
			_, _ = a.errBuf.Write(p[:rem])
		}
	}
	return len(p), nil
}

// FlushError satisfies http.ResponseController.Flush without exposing Unwrap
// (so ResponseController can never flush dst before commit).
func (a *attemptResponseWriter) FlushError() error {
	if !a.committed {
		return nil
	}
	return http.NewResponseController(a.dst).Flush()
}

// Flush implements http.Flusher safely.
func (a *attemptResponseWriter) Flush() {
	_ = a.FlushError()
}

// SetWriteDeadline satisfies http.ResponseController.SetWriteDeadline only
// after commit; pre-commit writes go to memory and the final replay sets and
// resets dst's write deadline itself.
func (a *attemptResponseWriter) SetWriteDeadline(t time.Time) error {
	if !a.committed {
		return nil
	}
	return http.NewResponseController(a.dst).SetWriteDeadline(t)
}

func (a *attemptResponseWriter) replayTo(dst http.ResponseWriter, writeTimeout time.Duration, attemptsHeader string) {
	dstHdr := dst.Header()
	for k, vals := range a.hdr {
		cp := make([]string, len(vals))
		copy(cp, vals)
		dstHdr[k] = cp
	}
	if attemptsHeader != "" {
		dstHdr.Set(AttemptsHeaderName, attemptsHeader)
	}
	rc := http.NewResponseController(dst)
	if writeTimeout > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		defer rc.SetWriteDeadline(time.Time{})
	}
	status := a.status
	if status == 0 {
		status = http.StatusBadGateway
	}
	dst.WriteHeader(status)
	_, _ = dst.Write(a.errBuf.Bytes())
}

// noteAttemptRouterError records the typed RouterError.Code on an active
// attemptResponseWriter (so the fallback loop detects pre-I/O strict
// translation_loss across all ingress envelopes) and on the active telemetry
// RequestProbe (so telemetry classifies by typed RouterError.Code before
// falling back to HTTP status). Stops at attemptResponseWriter so failed
// fallback attempts never pollute the outer request probe.
func noteAttemptRouterError(w http.ResponseWriter, code string) {
	for w != nil {
		if a, ok := w.(*attemptResponseWriter); ok {
			a.lastRouterErrCode = code
			if a.probe != nil {
				a.probe.SetRouterErrorCode(code)
			}
			return
		}
		if c, ok := w.(*responseCapture); ok {
			if c.probe != nil {
				c.probe.SetRouterErrorCode(code)
			}
			return
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// classifyFallbackAction implements the documented pre-commit failure-class
// fallback table. It is only called when aw.committed == false.
func classifyFallbackAction(ctx context.Context, out transport.AttemptOutcome, routerErrCode string, allowFirstByteTimeout bool) (fallbackAction, string) {
	if ctx != nil && ctx.Err() != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fallbackStop, "deadline_exceeded"
		}
		return fallbackStop, "client_canceled"
	}
	if !out.RanTransport {
		if routerErrCode == protocol.CodeTranslationLoss {
			return fallbackSkipStrict, "translation_loss"
		}
		if routerErrCode != "" {
			return fallbackStop, sanitizeHeaderToken(routerErrCode)
		}
		return fallbackStop, "invalid_request"
	}
	if out.SucceededOnce {
		// Upstream already returned HTTP 200 and produced output (e.g. failed
		// response translation or mid-workflow failure); never replay.
		return fallbackStop, "upstream_response_error"
	}
	if out.StreamIdleStall {
		// Upstream already sent at least one byte before stalling; never replay.
		return fallbackStop, "stream_idle_timeout"
	}
	if out.FirstByteStall {
		if allowFirstByteTimeout {
			return fallbackNext, "first_byte_timeout"
		}
		return fallbackStop, "first_byte_timeout"
	}
	if out.RetryAfterExceeded {
		// Retry-After / backoff could not fit within the remaining deadline,
		// while the overall request deadline itself has not yet expired.
		// Fall through to evaluate the underlying error that triggered retry.
		if out.PreSend {
			return fallbackNext, "connect_error"
		}
		if out.HTTPFailed {
			return classifyHTTPFailure(out.Status, out.Classification)
		}
		return fallbackStop, "deadline_exceeded"
	}
	if out.DeadlineExceeded {
		return fallbackStop, "timeout"
	}
	if out.PreSend {
		return fallbackNext, "connect_error"
	}
	if out.EmptyStream {
		return fallbackStop, "empty_stream"
	}
	if out.HTTPFailed {
		return classifyHTTPFailure(out.Status, out.Classification)
	}
	return fallbackStop, "upstream_error"
}

func classifyHTTPFailure(status int, cls upstreamerr.Classification) (fallbackAction, string) {
	switch cls.Class {
	case upstreamerr.ClassContextOverflow:
		return fallbackContextWindow, string(upstreamerr.ClassContextOverflow)
	case upstreamerr.ClassContentFilter:
		return fallbackStop, string(upstreamerr.ClassContentFilter)
	case upstreamerr.ClassQuotaExhausted:
		return fallbackNext, string(upstreamerr.ClassQuotaExhausted)
	case upstreamerr.ClassRateLimit:
		return fallbackNext, string(upstreamerr.ClassRateLimit)
	case upstreamerr.ClassOverloaded:
		return fallbackNext, string(upstreamerr.ClassOverloaded)
	case upstreamerr.ClassAuth:
		// Upstream provider credential/entitlement failure; client ingress auth
		// was already verified before routing and the upstream did not execute
		// or bill the generation.
		return fallbackNext, string(upstreamerr.ClassAuth)
	default:
		if status >= 500 && status <= 599 && status != http.StatusGatewayTimeout {
			return fallbackNext, "server_error"
		}
		if status == http.StatusGatewayTimeout {
			return fallbackStop, "upstream_timeout"
		}
		return fallbackStop, "client_error"
	}
}

func formatAttemptsHeader(records []attemptRecord) string {
	if len(records) == 0 {
		return ""
	}
	parts := make([]string, 0, len(records))
	for _, rec := range records {
		var b strings.Builder
		b.WriteString(sanitizeHeaderToken(rec.Route))
		if rec.Skipped != "" && rec.Status == 0 {
			b.WriteString(";skipped=")
			b.WriteString(sanitizeHeaderToken(rec.Skipped))
		} else {
			b.WriteString(";status=")
			b.WriteString(strconv.Itoa(rec.Status))
			if rec.Class != "" {
				b.WriteString(";class=")
				b.WriteString(sanitizeHeaderToken(rec.Class))
			}
			if rec.Skipped != "" {
				b.WriteString(";skipped=")
				b.WriteString(sanitizeHeaderToken(rec.Skipped))
			}
		}
		if rec.HasScore && rec.Score != "" {
			b.WriteString(";score=")
			b.WriteString(sanitizeHeaderToken(rec.Score))
		}
		if rec.Sticky {
			b.WriteString(";sticky=1")
		}
		parts = append(parts, b.String())
	}
	return strings.Join(parts, ", ")
}

func sanitizeHeaderToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	return strings.Map(func(r rune) rune {
		if r < 0x21 || r > 0x7e {
			return '_'
		}
		if r == ',' || r == ';' || r == '=' {
			return '_'
		}
		return r
	}, s)
}

type capturedAttempt struct {
	aw     *attemptResponseWriter
	model  *config.Model
	prov   *config.Provider
	probe  *telemetry.RequestProbe
	status int
}

// buildFallbackCandidates resolves candidate target names against the pinned
// snapshot and applies the route's ordering strategy (ordered vs quota) plus
// optional sticky-session promotion when the pinned target is healthy.
func (s *Server) buildFallbackCandidates(
	snap *router.Snapshot,
	primaryModel *config.Model,
	primaryProv *config.Provider,
	names []string,
	strategy string,
	stickyTarget string,
) (active []fallbackCandidate, skipped []attemptRecord) {
	resolved := make([]fallbackCandidate, 0, len(names))
	for _, name := range names {
		if primaryModel != nil && name == primaryModel.Name && primaryProv != nil {
			resolved = append(resolved, fallbackCandidate{
				name:     primaryModel.Name,
				model:    primaryModel,
				prov:     primaryProv,
				resolved: true,
				healthy:  !snap.IsUnreachable(primaryProv.Name),
			})
			continue
		}
		m, p, fault := snap.Resolve(name)
		if fault != router.Found || m == nil || p == nil {
			skipped = append(skipped, attemptRecord{Route: name, Skipped: "not_found"})
			continue
		}
		resolved = append(resolved, fallbackCandidate{
			name:     m.Name,
			model:    m,
			prov:     p,
			resolved: true,
			healthy:  !snap.IsUnreachable(p.Name),
		})
	}
	if len(resolved) == 0 {
		return nil, skipped
	}

	if strategy == config.FallbackStrategyQuota {
		resolved, skipped = s.orderCandidatesByQuota(snap, resolved, skipped)
	}

	// Sticky session precedence: if a sticky pin exists and points to a
	// healthy (non-skipped, reachable) candidate in the active list, promote
	// it to index 0 while preserving the strategy order of remaining targets.
	if stickyTarget != "" {
		for idx, cand := range resolved {
			if cand.name == stickyTarget && cand.healthy {
				cand.sticky = true
				if idx > 0 {
					reordered := make([]fallbackCandidate, 0, len(resolved))
					reordered = append(reordered, cand)
					reordered = append(reordered, resolved[:idx]...)
					reordered = append(reordered, resolved[idx+1:]...)
					resolved = reordered
				} else {
					resolved[0] = cand
				}
				break
			}
		}
	}

	return resolved, skipped
}

// runWithFallback executes a multi-target generation request across the
// primary route, its configured fallbacks, and (on context_overflow only) its
// context_window_fallbacks.
func (s *Server) runWithFallback(
	w http.ResponseWriter,
	r *http.Request,
	ingress string,
	snap *router.Snapshot,
	primaryModel *config.Model,
	primaryProv *config.Provider,
	stickySess router.Session,
	tryTarget func(aw http.ResponseWriter, req *http.Request, model *config.Model, prov *config.Provider) int,
) int {
	strategy := primaryModel.EffectiveFallbackStrategy()
	sessionID := stickySess.ID
	stickyTarget := ""
	if primaryModel.StickySession && sessionID != "" && s.sticky != nil {
		if pinned, ok := s.sticky.Get(primaryModel.Name, sessionID); ok {
			stickyTarget = pinned
		}
	}

	primaryNames := make([]string, 0, 1+len(primaryModel.Fallbacks))
	primaryNames = append(primaryNames, primaryModel.Name)
	primaryNames = append(primaryNames, primaryModel.Fallbacks...)

	queue, initialSkipped := s.buildFallbackCandidates(snap, primaryModel, primaryProv, primaryNames, strategy, stickyTarget)
	records := append([]attemptRecord(nil), initialSkipped...)

	tried := make(map[string]bool, len(primaryNames)+len(primaryModel.ContextWindowFallbacks))
	inContextWindowPool := false
	actualAttempts := 0
	var totalConnectMS int64
	var totalRetries int
	override := telemetryOverrideFromContext(r.Context())

	var lastError *capturedAttempt
	var lastUpstreamError *capturedAttempt

	for i := 0; i < len(queue); i++ {
		cand := queue[i]
		if tried[cand.name] {
			continue
		}
		tried[cand.name] = true

		if r.Context().Err() != nil {
			break
		}

		outcome := &transport.AttemptObserver{}
		attemptCtx := transport.WithAttemptObserver(r.Context(), outcome)
		var attemptProbe *telemetry.RequestProbe
		if s.tel != nil {
			attemptProbe = &telemetry.RequestProbe{}
			attemptCtx = telemetry.WithProbe(attemptCtx, attemptProbe)
		}

		var commitHeader string
		aw := newAttemptResponseWriter(w, func(code int, dstHdr http.Header) {
			winRec := attemptRecord{
				Route:    cand.model.Name,
				Status:   code,
				HasScore: cand.hasScore,
				Score:    cand.score,
				Sticky:   cand.sticky,
			}
			withWin := append(append([]attemptRecord(nil), records...), winRec)
			commitHeader = formatAttemptsHeader(withWin)
			if commitHeader != "" {
				dstHdr.Set(AttemptsHeaderName, commitHeader)
			}
		})
		aw.probe = attemptProbe

		status := tryTarget(aw, r.WithContext(attemptCtx), cand.model, cand.prov)
		actualAttempts++

		if s.tel != nil && attemptProbe != nil {
			connectMS, retries, rl := attemptProbe.Snapshot()
			if rl != nil {
				s.tel.ObserveRateLimit(*rl)
			}
			totalConnectMS += connectMS
			totalRetries += retries
		}

		if aw.committed {
			if primaryModel.StickySession && sessionID != "" && !inContextWindowPool && status >= 200 && status < 300 && s.sticky != nil {
				ttl := time.Duration(primaryModel.EffectiveStickySessionTTL() * float64(time.Second))
				s.sticky.Pin(primaryModel.Name, sessionID, cand.model.Name, ttl)
			}
			if primaryModel.StickySession && stickySess.Has && attemptProbe != nil {
				if k, _ := attemptProbe.SessionMeta(); k == "" {
					s.observeSession(attemptCtx, cand.prov.Name, stickySess)
				}
			}
			if override != nil {
				dest := cand.model.EgressDialect(cand.prov, ingress)
				fbFrom := ""
				if cand.model.Name != primaryModel.Name {
					fbFrom = primaryModel.Name
				}
				var ownConnect int64
				var ownRetries int
				if attemptProbe != nil {
					ownConnect, ownRetries, _ = attemptProbe.Snapshot()
				}
				override.setFinal(telemetryModelID(cand.model), cand.prov.Name, cand.prov.Kind, dest, actualAttempts, fbFrom, commitHeader, attemptProbe, totalConnectMS-ownConnect, totalRetries-ownRetries)
			}
			return status
		}

		out := outcome.Snapshot()
		action, class := classifyFallbackAction(r.Context(), out, aw.lastRouterErrCode, primaryModel.FallbackOnFirstByteTimeout)

		recStatus := aw.status
		if recStatus == 0 {
			recStatus = status
		}
		if out.RetryAfterExceeded && out.Status > 0 {
			recStatus = out.Status
		}
		rec := attemptRecord{
			Route:    cand.model.Name,
			Status:   recStatus,
			Class:    class,
			HasScore: cand.hasScore,
			Score:    cand.score,
			Sticky:   cand.sticky,
		}
		if action == fallbackSkipStrict {
			rec.Skipped = "strict"
		}
		records = append(records, rec)

		capAttempt := &capturedAttempt{
			aw:     aw,
			model:  cand.model,
			prov:   cand.prov,
			probe:  attemptProbe,
			status: aw.status,
		}
		lastError = capAttempt
		if action != fallbackSkipStrict {
			lastUpstreamError = capAttempt
		}

		switch action {
		case fallbackStop:
			i = len(queue) // exit loop
		case fallbackContextWindow:
			if !inContextWindowPool && len(primaryModel.ContextWindowFallbacks) > 0 {
				cwQueue, cwSkipped := s.buildFallbackCandidates(snap, nil, nil, primaryModel.ContextWindowFallbacks, strategy, "")
				records = append(records, cwSkipped...)
				queue = cwQueue
				i = -1 // incremented to 0 on next iteration
				inContextWindowPool = true
			} else {
				i = len(queue) // exit loop
			}
		case fallbackNext, fallbackSkipStrict:
			// Advance to next candidate in queue.
		}
	}

	final := lastUpstreamError
	if final == nil {
		final = lastError
	}
	attemptsHeader := formatAttemptsHeader(records)
	writeTimeout := time.Duration(s.cfg.Server.WriteTimeout * float64(time.Second))
	if final != nil {
		if primaryModel.StickySession && stickySess.Has && final.probe != nil {
			if k, _ := final.probe.SessionMeta(); k == "" {
				s.observeSession(telemetry.WithProbe(r.Context(), final.probe), final.prov.Name, stickySess)
			}
		}
		if override != nil {
			dest := final.model.EgressDialect(final.prov, ingress)
			fbFrom := ""
			if final.model.Name != primaryModel.Name {
				fbFrom = primaryModel.Name
			}
			var ownConnect int64
			var ownRetries int
			if final.probe != nil {
				ownConnect, ownRetries, _ = final.probe.Snapshot()
			}
			override.setFinal(telemetryModelID(final.model), final.prov.Name, final.prov.Kind, dest, actualAttempts, fbFrom, attemptsHeader, final.probe, totalConnectMS-ownConnect, totalRetries-ownRetries)
		}
		final.aw.replayTo(w, writeTimeout, attemptsHeader)
		if final.status != 0 {
			return final.status
		}
		return http.StatusBadGateway
	}

	if attemptsHeader != "" {
		w.Header().Set(AttemptsHeaderName, attemptsHeader)
	}
	rerr := protocol.RouterError{
		Status: http.StatusBadGateway,
		Code:   protocol.CodeUpstreamBad,
		Msg:    "No fallback target was available for this route",
	}
	if r.Context().Err() == context.DeadlineExceeded {
		rerr = protocol.RouterError{
			Status: http.StatusGatewayTimeout,
			Code:   "request_deadline_exceeded",
			Msg:    "Overall upstream request deadline exceeded; generation may have been accepted and billed.",
		}
	}
	s.writeIngressError(w, ingress, rerr)
	return rerr.Status
}
