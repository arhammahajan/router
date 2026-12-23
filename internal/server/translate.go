// The translated generation path.
//
// Every route whose client and upstream speak different dialects goes through
// serveTranslated: decode the client request into the shared IR, plan effort
// and losses, encode it for the upstream, then translate the answer back. No
// code here depends on which two dialects are involved: the wire formats live
// behind protocol.Codec and what the client side adds (error frames, response
// echoes, framing) behind clientSpoke in client_<dialect>.go.
package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/requestparams"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/transport"
)

// codecDialects maps each config dialect to its codec.
var codecDialects = map[string]protocol.Dialect{
	config.DialectOpenAIChat:      protocol.DialectChat,
	config.DialectOpenAIResponses: protocol.DialectResponses,
	config.DialectAnthropic:       protocol.DialectAnthropic,
	config.DialectGemini:          protocol.DialectGemini,
}

// needsTranslation reports whether a route crosses dialects. A destination
// without a codec is refused before any upstream I/O.
func needsTranslation(ingress, dest string) (bool, *protocol.RouterError) {
	if dest == ingress {
		return false, nil
	}
	if _, ok := codecDialects[dest]; !ok {
		return false, &protocol.RouterError{Status: 400, Code: "unsupported_route",
			Msg: fmt.Sprintf("Upstream dialect %q is not implemented for this ingress; use a same-protocol route", dest)}
	}
	return true, nil
}

// translation is one request on a translated route. The snapshot is the one
// pinned when the route was resolved, so route, provider and capability facts
// all come from the same state.
type translation struct {
	ingress string
	dest    string
	prov    *config.Provider
	model   *config.Model
	body    []byte
	sess    router.Session
	snap    *router.Snapshot

	// The rest is set only for clients that name the model and the framing
	// in the URL (Gemini).

	// urlModel is the public model name; empty means model.Name.
	urlModel  string
	urlStream bool
	// jsonArray streams one JSON array instead of SSE.
	jsonArray bool
	// effort is an effort chosen outside the request body.
	effort protocol.ReasoningIntent
}

func (t *translation) publicModel() string {
	if t.urlModel != "" {
		return t.urlModel
	}
	return t.model.Name
}

// serveTranslated answers one generation on a translated route. Nothing is
// sent upstream before the loss policy has been decided.
func (s *Server) serveTranslated(w http.ResponseWriter, r *http.Request, t translation) int {
	fail := func(rerr *protocol.RouterError) int {
		s.writeIngressError(w, t.ingress, *rerr)
		return rerr.Status
	}
	p, lim := t.prov, protocol.DefaultLimits()
	from, to := codecDialects[t.ingress], codecDialects[t.dest]

	gen, losses, rerr := protocol.CodecFor(from).DecodeRequest(t.body, protocol.RequestOptions{
		To: to, Limits: lim, Model: t.publicModel(), Stream: t.urlStream,
		StripClaudeBillingHeader: t.model.EffectiveStripClaudeBillingHeader(p),
	})
	if rerr != nil {
		return fail(rerr)
	}
	if t.effort.IsPresent() {
		if gen.Reasoning.IsPresent() {
			return fail(&protocol.RouterError{Status: 400, Code: protocol.CodeInvalidGeneration,
				Msg: "Router effort cannot be combined with Gemini thinking controls"})
		}
		gen.Reasoning = t.effort
	}
	if t.ingress == config.DialectOpenAIResponses {
		if rerr := refuseUnobservedReasoning(gen, p, t.dest); rerr != nil {
			return fail(rerr)
		}
	}
	planned, kept, report, rerr := planGeneration(gen, losses, p, t.model, t.dest, t.snap)
	if rerr != nil {
		return fail(rerr)
	}
	observeRequestParams(r.Context(), report)

	applySessionPromptCacheKey(gen, p, t.sess)
	body, hint, rerr := protocol.CodecFor(to).EncodeRequest(gen, planned, t.model.Upstream, promptCacheOptions(p, t.model, t.snap))
	if rerr != nil {
		return fail(rerr)
	}
	observePromptCacheHint(r.Context(), hint)
	url, rerr := transport.TranslatedEndpoint(p, t.dest, t.model.Upstream, gen.Stream)
	if rerr != nil {
		return fail(rerr)
	}
	// Client credentials never become upstream credentials; only the headers
	// the destination dialect allows cross.
	headers := transport.OutboundHeaders(r.Header, p, t.ingress, t.dest, t.sess.ID, t.sess.Has)
	res, rerr := s.up.Do(r.Context(), p, s.cfg.Retry, url, headers, body, gen.Stream, s.cfg.Server.MaxBodyBytes)
	if rerr != nil {
		if res != nil && res.Failed {
			forwardRetryHints(w, res.Header)
			rerr = upstreamErrorDetail(res)
		}
		return fail(rerr)
	}
	defer func() {
		if res.Stream != nil {
			res.Stream.Close()
		}
	}()

	loss := relaxUpstream(p, t.dest, res, kept, lim)
	defer loss.trailer(w)
	opts := protocol.ResponseOptions{
		PublicModel: t.publicModel(), Limits: lim, Plan: gen.ToolPlan, Lossy: p.IsLossy(),
		// Private thinking has no place in most client dialects. Leaving it
		// out is a declared omission, so strict routes can enable thinking.
		OmitThinking:               true,
		StripLlamaSwapLoadingState: p.Kind == provider.KindLlamaSwap,
		ClientArray:                t.jsonArray,
		IncludeUsage:               gen.StreamIncludeUsage,
	}
	client := newClientSpoke(&t, gen)
	if !gen.Stream {
		out, rerr := protocol.TranslateResponse(to, from, res.Body, opts)
		if rerr != nil {
			observeStreamRouterError(r.Context(), rerr)
			return fail(rerr)
		}
		return s.writeTranslated(w, client, out, loss, res.Header)
	}
	if opts.UpstreamArray, rerr = upstreamFraming(t.dest, res.Header); rerr != nil {
		return fail(rerr)
	}
	return s.copyTranslatedStream(w, r, res.Stream, res.Header, client, loss, func(c *streamCopy) *protocol.RouterError {
		return protocol.TranslateResponseStream(to, from, c.src, c.dst, c.flush, opts)
	})
}

// planGeneration applies the configured parameter defaults and forces, plans
// reasoning effort for the destination and enforces the provider's loss
// policy. Generation and token counting share it, so a count always describes
// the request a generation would send.
func planGeneration(gen *protocol.Generation, losses []protocol.Loss, p *config.Provider, model *config.Model, dest string, snap *router.Snapshot) (protocol.PlannedEffort, []protocol.Loss, requestparams.ApplyReport, *protocol.RouterError) {
	contract := snap.RequestCapability(model, p)
	report := requestparams.ApplyGeneration(gen, &losses, effectiveRequestParams(p, model), contract, dest)
	scope := provider.ForKind(p.Kind).EffortScope(dest)
	if dest == config.DialectAnthropic {
		// Anthropic thinking budgets depend on this request's max_tokens.
		scope = protocol.OrdinaryAnthropicRoute(gen.MaxTokens, p.IsLossy())
	}
	planned, planLosses := protocol.PlanEffort(gen.Reasoning, capability.ReasoningFor(contract), scope)
	requestparams.ReconcilePlannedEffort(&report, planned, planLosses)
	kept, rerr := protocol.EnforcePolicy(append(losses, planLosses...), p.IsLossy())
	return planned, kept, report, rerr
}

// upstreamFraming reports whether a streamed answer is a JSON array rather
// than SSE. Only Gemini answers that way; the framing comes from the declared
// content type, never from looking at the body.
func upstreamFraming(dest string, header http.Header) (array bool, rerr *protocol.RouterError) {
	if dest != config.DialectGemini {
		return false, nil
	}
	switch upstreamMediaType(header.Get("Content-Type")) {
	case "text/event-stream":
		return false, nil
	case "application/json":
		return true, nil
	}
	return false, &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad,
		Msg: "Upstream response encoding is not supported"}
}

// upstreamMediaType returns the lowercased media type of a Content-Type
// header value without parameters.
func upstreamMediaType(contentType string) string {
	media, _, _ := strings.Cut(contentType, ";")
	return strings.ToLower(strings.TrimSpace(media))
}

// writeTranslated sends one complete translated response.
func (s *Server) writeTranslated(w http.ResponseWriter, client clientSpoke, out []byte, loss *lossReport, upstream http.Header) int {
	out, rerr := client.finish(out)
	if rerr == nil && int64(len(out)) > s.cfg.Server.MaxBodyBytes {
		rerr = &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad,
			Msg: "Upstream response exceeds the size bound"}
	}
	if rerr != nil {
		s.writeIngressError(w, client.dialect(), *rerr)
		return rerr.Status
	}
	forwardRetryHints(w, upstream)
	w.Header().Set("Content-Type", "application/json")
	loss.set(w)
	s.writeJSON(w, 200, out)
	return 200
}
