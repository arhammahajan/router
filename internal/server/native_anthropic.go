package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/requestparams"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/transport"
)

// handleMessages serves POST /v1/messages (and the /messages alias). Native
// Anthropic routes forward opaquely; Anthropic->Chat, Anthropic->Responses
// and Anthropic->Gemini routes translate via serveAnthropicTranslated,
// serveAnthropicToResponses and serveAnthropicToGemini. Other cross-dialect
// routes are refused before upstream I/O via
// dispatchNativeOrTranslated.
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	status := 0
	var wait queueWait
	defer func() {
		logRouteDuration("anthropic", status, time.Since(start).Milliseconds(), wait)
	}()
	var p *preamble
	var code int
	p, code, wait = s.startPreamble(w, r, config.DialectAnthropic, true)
	if p == nil {
		status = code
		return
	}
	defer p.cancel()
	r = r.WithContext(p.ctx)

	var ka *sseKeepaliveWriter
	if s.cfg.Server.StreamKeepaliveInterval > 0 {
		if ka = s.newSSEKeepaliveWriter(w); ka != nil {
			w = ka
			defer ka.Close()
		}
	}

	dest := p.provider.ResolveDialect(config.DialectAnthropic, p.model.Dialect)
	if !p.model.HasFallbackConfig() {
		mode, rerr := dispatchNativeOrTranslated(config.DialectAnthropic, dest)
		if rerr != nil {
			status = rerr.Status
			s.writeIngressError(w, config.DialectAnthropic, *rerr)
			return
		}
		sess, effBody, serr := prepareSession(p.provider, r.Header, p.body, mode != "native", router.NoCompatFallback())
		if serr != nil {
			status = serr.Status
			s.writeIngressError(w, config.DialectAnthropic, *serr)
			return
		}
		// Usage accounting hook, mirroring handleChat: one wrap per ingress,
		// finished after the dispatch returns with the downstream bytes
		// Anthropic-shaped on every exit of this ingress.
		if s.tel != nil {
			var probe map[string]json.RawMessage
			_ = json.Unmarshal(effBody, &probe)
			var wantStream bool
			_ = json.Unmarshal(probe["stream"], &wantStream)
			var reqModel string
			_ = json.Unmarshal(probe["model"], &reqModel)
			effort, tier := extractRequestHints(probe, r.Header)
			var finishTelemetry func(int)
			w, r, finishTelemetry = s.beginTelemetry(w, r, config.DialectAnthropic, dest, telemetryModelID(p.model), reqModel, p.provider, wantStream, effort, tier, start)
			observeMatchedRule(r.Context(), p.matchedRule)
			s.observeSession(r.Context(), p.provider.Name, sess)
			defer func() {
				if ka != nil {
					ka.Close()
				}
				finishTelemetry(status)
			}()
		}
		status = s.dispatchMessagesPrepared(w, r, p.model, p.provider, dest, mode, effBody, sess, p.snap)
		return
	}
	if s.tel != nil {
		var probe map[string]json.RawMessage
		_ = json.Unmarshal(p.body, &probe)
		var wantStream bool
		_ = json.Unmarshal(probe["stream"], &wantStream)
		var reqModel string
		_ = json.Unmarshal(probe["model"], &reqModel)
		effort, tier := extractRequestHints(probe, r.Header)
		var finishTelemetry func(int)
		w, r, finishTelemetry = s.beginTelemetry(w, r, config.DialectAnthropic, dest, telemetryModelID(p.model), reqModel, p.provider, wantStream, effort, tier, start)
		observeMatchedRule(r.Context(), p.matchedRule)
		defer func() {
			if ka != nil {
				ka.Close()
			}
			finishTelemetry(status)
		}()
	}
	stickySess := router.StickySession(p.provider, r.Header, p.body, router.NoCompatFallback())
	status = s.runWithFallback(w, r, config.DialectAnthropic, p.snap, p.model, p.provider, stickySess,
		func(aw http.ResponseWriter, req *http.Request, m *config.Model, prov *config.Provider) int {
			tdest := prov.ResolveDialect(config.DialectAnthropic, m.Dialect)
			mode, rerr := dispatchNativeOrTranslated(config.DialectAnthropic, tdest)
			if rerr != nil {
				s.writeIngressError(aw, config.DialectAnthropic, *rerr)
				return rerr.Status
			}
			sess, effBody, serr := prepareSession(prov, req.Header, p.body, mode != "native", router.NoCompatFallback())
			if serr != nil {
				s.writeIngressError(aw, config.DialectAnthropic, *serr)
				return serr.Status
			}
			s.observeSession(req.Context(), prov.Name, sess)
			return s.dispatchMessagesPrepared(aw, req, m, prov, tdest, mode, effBody, sess, p.snap)
		})
}

func (s *Server) dispatchMessagesPrepared(w http.ResponseWriter, r *http.Request, model *config.Model, prov *config.Provider, dest, mode string, effBody []byte, sess router.Session, snap *router.Snapshot) int {
	if mode != "native" && mode != "anthropic_to_chat" && mode != "anthropic_to_responses" && mode != "anthropic_to_gemini" {
		s.writeIngressError(w, config.DialectAnthropic, protocol.RouterError{Status: 400,
			Code: "unsupported_route",
			Msg:  fmt.Sprintf("Upstream dialect %q is not implemented for this ingress; use a same-protocol route", dest)})
		return 400
	}
	effBody, vfApplied, vfErr := s.applyVisionFallback(r.Context(), config.DialectAnthropic, snap, model, prov, effBody)
	if vfErr != nil {
		s.writeIngressError(w, config.DialectAnthropic, *vfErr)
		return vfErr.Status
	}
	if vfApplied {
		w = newVisionLossResponseWriter(w)
	}
	if mode == "anthropic_to_chat" {
		return s.serveAnthropicTranslated(w, r, prov, model, effBody, sess, snap)
	}
	if mode == "anthropic_to_responses" {
		return s.serveAnthropicToResponses(w, r, prov, model, effBody, sess, snap)
	}
	if mode == "anthropic_to_gemini" {
		return s.serveAnthropicToGemini(w, r, prov, model, effBody, sess, snap)
	}
	upstreamBody, rerr := rewriteModelAlias(effBody, model.Upstream)
	if rerr != nil {
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return rerr.Status
	}
	var lossHeader string
	if effParams := effectiveRequestParams(prov, model); !effParams.IsZero() {
		contract := snap.RequestCapability(model, prov)
		scope := provider.ForKind(prov.Kind).EffortScope(dest)
		var kept []protocol.Loss
		var report requestparams.ApplyReport
		var perr *protocol.RouterError
		upstreamBody, kept, report, perr = requestparams.ApplyNative(dest, upstreamBody, effParams, contract, scope, prov.IsLossy())
		if perr != nil {
			s.writeIngressError(w, config.DialectAnthropic, *perr)
			return perr.Status
		}
		observeRequestParams(r.Context(), report)
		lossHeader = protocol.EncodeLosses(kept)
	}
	upstreamBody, _ = provider.ForKind(prov.Kind).PrepareNativeBody(dest, upstreamBody)
	var probe map[string]json.RawMessage
	_ = json.Unmarshal(effBody, &probe)
	var wantStream bool
	_ = json.Unmarshal(probe["stream"], &wantStream)
	url, rerr := transport.GenerationEndpoint(prov, dest)
	if rerr != nil {
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return rerr.Status
	}
	return s.serveNativeForward(w, r, prov, upstreamBody, wantStream, true, url, config.DialectAnthropic, dest, sess, lossHeader)
}

// handleMessagesSubresource relays the Message Batches API and answers every
// other path below /v1/messages/ with a 404 in the Anthropic shape.
func (s *Server) handleMessagesSubresource(w http.ResponseWriter, r *http.Request) {
	if rest, ok := resourcePath(r.URL.EscapedPath()); ok && (rest == "messages/batches" || strings.HasPrefix(rest, "messages/batches/")) {
		s.relayAccount(w, r, transport.FamilyAnthropic)
		return
	}
	s.logUnsupportedEndpoint(r, 404)
	s.writeAnthropicError(w, 404, "not_found_error", "Not implemented in this build")
}
