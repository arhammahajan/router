package server

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/transport"
)

// handleCountTokens serves POST /v1/messages/count_tokens (and the
// /messages/count_tokens alias). Anthropic routes forward natively when the
// provider declares count_tokens=true or matches the exact first-party
// https://api.anthropic.com host. OpenAI Responses and Gemini routes translate
// to /responses/input_tokens and :countTokens respectively when both the route
// destination and provider count_tokens policy allow counting. Every other
// route is refused before upstream I/O with an Anthropic-shape 400 and no
// local estimate. Counting holds no generation slot and never calls a
// generation endpoint.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	status := 0
	defer func() {
		log.Printf("route=count_tokens status=%d duration_ms=%d", status, time.Since(start).Milliseconds())
	}()
	if r.Method != http.MethodPost {
		status = 405
		s.writeIngressError(w, config.DialectAnthropic, protocol.RouterError{Status: 405,
			Code: protocol.CodeInvalidRequest, Msg: "Method not allowed"})
		return
	}
	if !s.authedQuery(r, false) {
		status = 401
		s.writeIngressError(w, config.DialectAnthropic, protocol.RouterError{Status: 401,
			Code: protocol.CodeUnauthorized, Msg: "Invalid API key"})
		return
	}
	// No generation slot: counting must not exhaust generation capacity.
	// Absolute deadline still bounds dispatch, attempts and body reads;
	// ingress body reads stay on the separate body_read_timeout.
	deadline := start.Add(time.Duration(s.cfg.Retry.Deadline * float64(time.Second)))
	reqCtx, reqCancel := context.WithDeadline(r.Context(), deadline)
	defer reqCancel()
	body, rerr := s.readBody(w, r.WithContext(reqCtx))
	if rerr != nil {
		status = rerr.Status
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		status = 400
		s.writeIngressError(w, config.DialectAnthropic, protocol.RouterError{Status: 400,
			Code: protocol.CodeInvalidRequest, Msg: "'body' must be a JSON object"})
		return
	}
	var modelName string
	_ = json.Unmarshal(probe["model"], &modelName)
	snap := s.reg.Current()
	noStream := false
	model, prov, ruleDec, merr := resolveRequestRoute(snap, router.RouteRequest{
		Ingress:     config.DialectAnthropic,
		Model:       modelName,
		Headers:     r.Header,
		Body:        body,
		Stream:      &noStream,
		AllowRefuse: false,
	})
	if merr != nil {
		status = merr.Status
		s.writeIngressError(w, config.DialectAnthropic, *merr)
		return
	}
	applyRouteHeader(w, ruleDec)
	dest := prov.ResolveDialect(config.DialectAnthropic, model.Dialect)
	if !transport.CountTokensAllowed(prov, dest) {
		status = 400
		s.writeIngressError(w, config.DialectAnthropic, protocol.RouterError{Status: 400,
			Code: "count_tokens_unsupported",
			Msg:  "Exact token counting is unavailable for this model. The router does not estimate token counts."})
		return
	}
	if dest == config.DialectOpenAIResponses || dest == config.DialectGemini {
		status = s.serveTranslatedCountTokens(w, r.WithContext(reqCtx), prov, model, dest, body, snap)
		return
	}
	upstreamBody, rerr := rewriteModelAlias(body, model.Upstream)
	if rerr != nil {
		status = rerr.Status
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return
	}
	url, rerr := transport.CountTokensEndpoint(prov, dest, model.Upstream)
	if rerr != nil {
		status = rerr.Status
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return
	}
	headers := transport.OutboundHeaders(r.Header, prov, config.DialectAnthropic, dest, "", false)
	res, rerr := s.up.Do(reqCtx, prov, s.cfg.Retry, url, headers, upstreamBody, false, MaxCountResponseBytes)
	if rerr != nil {
		if res != nil && res.Failed {
			// Error bodies are untrusted diagnostics: forward only retry
			// hints and a stable sanitized message, never raw bytes.
			forwardRetryHints(w, res.Header)
			status = res.Status
			typ := anthropicErrorTypes[res.Status]
			if typ == "" {
				typ = "api_error"
				if res.Status < 500 {
					typ = "invalid_request_error"
				}
			}
			s.writeAnthropicError(w, res.Status, typ, "Upstream returned an error")
			return
		}
		status = rerr.Status
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return
	}
	if tokens, ok := validCountTokens(res.Body); !ok {
		status = 502
		s.writeIngressError(w, config.DialectAnthropic, protocol.RouterError{Status: 502,
			Code: protocol.CodeUpstreamBad, Msg: "The upstream did not return a valid token count"})
		return
	} else {
		_ = tokens
	}
	for name, value := range filteredResponseHeaders(res.Header) {
		w.Header().Set(name, value)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	s.writeJSON(w, res.Status, res.Body)
	status = res.Status
}

// serveTranslatedCountTokens translates an Anthropic count_tokens request to
// an OpenAI Responses (/responses/input_tokens) or Gemini (:countTokens)
// upstream using the same IR decode, reasoning planner, strict/lossy policy,
// header isolation, and sanitized error handling as generation.
func (s *Server) serveTranslatedCountTokens(
	w http.ResponseWriter, r *http.Request,
	p *config.Provider, model *config.Model, dest string,
	body []byte, snap *router.Snapshot,
) int {
	lim := protocol.DefaultLimits()
	var (
		gen    *protocol.Generation
		losses []protocol.Loss
		rerr   *protocol.RouterError
	)
	decodeOpts := anthropicDecodeOptions(p, model)
	switch dest {
	case config.DialectOpenAIResponses:
		gen, losses, rerr = protocol.DecodeAnthropicCountTokensForResponsesWithOptions(body, lim, decodeOpts)
	case config.DialectGemini:
		gen, losses, rerr = protocol.DecodeAnthropicCountTokensForGeminiWithOptions(body, lim, decodeOpts)
	default:
		rerr = &protocol.RouterError{Status: 400,
			Code: "count_tokens_unsupported",
			Msg:  "Exact token counting is unavailable for this model. The router does not estimate token counts."}
	}
	if rerr != nil {
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return rerr.Status
	}
	contract := snap.RequestCapability(model, p)
	caps := capability.ReasoningFor(contract)
	scope := provider.ForKind(p.Kind).EffortScope(dest)
	planned, planLosses := protocol.PlanEffort(gen.Reasoning, caps, scope)
	losses = append(losses, planLosses...)
	kept, rerr := protocol.EnforcePolicy(losses, p.IsLossy())
	if rerr != nil {
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return rerr.Status
	}
	var upstreamBody []byte
	switch dest {
	case config.DialectOpenAIResponses:
		upstreamBody, rerr = protocol.EncodeResponsesCountTokensRequest(gen, planned, model.Upstream)
	case config.DialectGemini:
		upstreamBody, rerr = protocol.EncodeGeminiCountTokensRequest(gen, planned, model.Upstream)
	}
	if rerr != nil {
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return rerr.Status
	}
	url, rerr := transport.CountTokensEndpoint(p, dest, model.Upstream)
	if rerr != nil {
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return rerr.Status
	}
	headers := transport.OutboundHeaders(r.Header, p, "count_tokens", dest, "", false)
	res, rerr := s.up.Do(r.Context(), p, s.cfg.Retry, url, headers, upstreamBody, false, MaxCountResponseBytes)
	if rerr != nil {
		if res != nil && res.Failed {
			forwardRetryHints(w, res.Header)
			rerr = upstreamErrorDetail(res)
		}
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return rerr.Status
	}
	var translated []byte
	switch dest {
	case config.DialectOpenAIResponses:
		translated, rerr = protocol.TranslateResponsesCountTokensJSON(res.Body)
	case config.DialectGemini:
		translated, rerr = protocol.TranslateGeminiCountTokensJSON(res.Body)
	}
	if rerr != nil {
		s.writeIngressError(w, config.DialectAnthropic, *rerr)
		return rerr.Status
	}
	forwardRetryHints(w, res.Header)
	w.Header().Set("Content-Type", "application/json")
	if lossHeader := protocol.EncodeLosses(kept); lossHeader != "" {
		w.Header().Set("X-Model-Router-Loss", lossHeader)
	}
	s.writeJSON(w, 200, translated)
	return 200
}

// validCountTokens accepts only the documented success shape
// {"input_tokens": n} with a non-negative integer n. Bool, float, string,
// missing and negative values are all invalid; there is no local estimate.
func validCountTokens(data []byte) (int64, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return 0, false
	}
	raw, ok := obj["input_tokens"]
	if !ok {
		return 0, false
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0, false
	}
	// Plain non-negative integer literal only: no quotes, fraction,
	// exponent or sign. Bool/float spellings fail here.
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	if len(s) > 1 && s[0] == '0' {
		// Leading zeros are not canonical JSON numbers; the baseline only
		// documents plain counts, so refuse them rather than guessing.
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
