package server

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/requestparams"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/transport"
)

// handleResponses serves POST /v1/responses (and the /responses alias) by
// natively forwarding to an openai-responses upstream. Stateful generation
// fields (previous_response_id, conversation, background, store, ...) pass
// through untouched, except an ID issued by the router's own optional store
// (see responseStore), which is expanded. Routes to another dialect are
// translated.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	status := 0
	var wait queueWait
	defer func() {
		logRouteDuration("responses", status, time.Since(start).Milliseconds(), wait)
	}()
	var p *preamble
	var code int
	p, code, wait = s.startPreamble(w, r, config.DialectOpenAIResponses, true)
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

	dest := p.provider.ResolveDialect(config.DialectOpenAIResponses, p.model.Dialect)
	if !p.model.HasFallbackConfig() {
		translated, rerr := needsTranslation(config.DialectOpenAIResponses, dest)
		if rerr != nil {
			status = rerr.Status
			s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
			return
		}
		sess, effBody, serr := prepareSession(p.provider, r.Header, p.body, translated, router.NoCompatFallback())
		if serr != nil {
			status = serr.Status
			s.writeIngressError(w, config.DialectOpenAIResponses, *serr)
			return
		}
		// Usage accounting hook, mirroring handleChat: one wrap per ingress,
		// finished after the dispatch returns with the downstream bytes
		// Responses-shaped on every exit of this ingress.
		if s.tel != nil {
			var probe map[string]json.RawMessage
			_ = json.Unmarshal(effBody, &probe)
			var wantStream bool
			_ = json.Unmarshal(probe["stream"], &wantStream)
			var reqModel string
			_ = json.Unmarshal(probe["model"], &reqModel)
			effort, tier := extractRequestHints(probe, r.Header)
			var finishTelemetry func(int)
			w, r, finishTelemetry = s.beginTelemetry(w, r, config.DialectOpenAIResponses, dest, telemetryModelID(p.model), reqModel, p.provider, wantStream, effort, tier, start)
			observeMatchedRule(r.Context(), p.matchedRule)
			s.observeSession(r.Context(), p.provider.Name, sess)
			defer func() {
				if ka != nil {
					ka.Close()
				}
				finishTelemetry(status)
			}()
		}
		status = s.dispatchResponsesPrepared(w, r, p.model, p.provider, dest, translated, effBody, sess, p.snap)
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
		w, r, finishTelemetry = s.beginTelemetry(w, r, config.DialectOpenAIResponses, dest, telemetryModelID(p.model), reqModel, p.provider, wantStream, effort, tier, start)
		observeMatchedRule(r.Context(), p.matchedRule)
		defer func() {
			if ka != nil {
				ka.Close()
			}
			finishTelemetry(status)
		}()
	}
	stickySess := router.StickySession(p.provider, r.Header, p.body, router.NoCompatFallback())
	status = s.runWithFallback(w, r, config.DialectOpenAIResponses, p.snap, p.model, p.provider, stickySess,
		func(aw http.ResponseWriter, req *http.Request, m *config.Model, prov *config.Provider) int {
			tdest := prov.ResolveDialect(config.DialectOpenAIResponses, m.Dialect)
			translated, rerr := needsTranslation(config.DialectOpenAIResponses, tdest)
			if rerr != nil {
				s.writeIngressError(aw, config.DialectOpenAIResponses, *rerr)
				return rerr.Status
			}
			sess, effBody, serr := prepareSession(prov, req.Header, p.body, translated, router.NoCompatFallback())
			if serr != nil {
				s.writeIngressError(aw, config.DialectOpenAIResponses, *serr)
				return serr.Status
			}
			s.observeSession(req.Context(), prov.Name, sess)
			return s.dispatchResponsesPrepared(aw, req, m, prov, tdest, translated, effBody, sess, p.snap)
		})
}

func (s *Server) dispatchResponsesPrepared(w http.ResponseWriter, r *http.Request, model *config.Model, prov *config.Provider, dest string, translated bool, effBody []byte, sess router.Session, snap *router.Snapshot) int {
	if translated {
		var keep func()
		var serr *protocol.RouterError
		if w, effBody, keep, serr = s.responses.record(w, r, effBody); serr != nil {
			s.writeIngressError(w, config.DialectOpenAIResponses, *serr)
			return serr.Status
		}
		defer keep()
	}
	effBody, vfApplied, vfErr := s.applyVisionFallback(r.Context(), config.DialectOpenAIResponses, snap, model, prov, effBody)
	if vfErr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *vfErr)
		return vfErr.Status
	}
	if vfApplied {
		w = newVisionLossResponseWriter(w)
	}
	if translated {
		if dest == config.DialectOpenAIChat {
			if handled, status := s.maybeServeResponsesSearch(w, r, prov, model, effBody, sess, snap); handled {
				return status
			}
		}
		return s.serveTranslated(w, r, translation{ingress: config.DialectOpenAIResponses, dest: dest,
			prov: prov, model: model, body: effBody, sess: sess, snap: snap})
	}
	upstreamBody, rerr := rewriteModelAlias(effBody, model.Upstream)
	if rerr != nil {
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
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
			s.writeIngressError(w, config.DialectOpenAIResponses, *perr)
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
		s.writeIngressError(w, config.DialectOpenAIResponses, *rerr)
		return rerr.Status
	}
	return s.serveNativeForward(w, r, prov, upstreamBody, wantStream, true, url, config.DialectOpenAIResponses, dest, sess, lossHeader)
}

// handleResponsesSubresource relays stored-response calls (retrieve, delete,
// cancel, input_items), after looking at the router's own optional store.
func (s *Server) handleResponsesSubresource(w http.ResponseWriter, r *http.Request) {
	if !s.serveStoredResponse(w, r) {
		s.relayAccount(w, r, transport.FamilyOpenAI)
	}
}
