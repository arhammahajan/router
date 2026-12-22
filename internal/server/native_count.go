package server

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/requestparams"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/transport"
)

var countTokensUnsupported = protocol.RouterError{Status: 400, Code: "count_tokens_unsupported",
	Msg: "Exact token counting is unavailable for this model. The router does not estimate token counts."}

// protocolDialect maps a config dialect to its codec dialect.
func protocolDialect(dialect string) protocol.Dialect {
	switch dialect {
	case config.DialectOpenAIResponses:
		return protocol.DialectResponses
	case config.DialectAnthropic:
		return protocol.DialectAnthropic
	case config.DialectGemini:
		return protocol.DialectGemini
	}
	return protocol.DialectChat
}

// handleCountTokens serves POST /v1/messages/count_tokens.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	s.serveCountTokens(w, r, config.DialectAnthropic, "")
}

// handleInputTokens serves POST /v1/responses/input_tokens.
func (s *Server) handleInputTokens(w http.ResponseWriter, r *http.Request) {
	s.serveCountTokens(w, r, config.DialectOpenAIResponses, "")
}

// serveCountTokens answers one token-counting request. The count always comes
// from the upstream that would run the generation; there is no local
// estimate. Same-dialect counting passes through, everything else goes
// through the same decoder, planner and encoder as a generation. Counting
// holds no generation slot and never calls a generation endpoint.
//
// urlModel is the model of a Gemini path; other dialects name it in the body.
func (s *Server) serveCountTokens(w http.ResponseWriter, r *http.Request, ingress, urlModel string) {
	start := time.Now()
	status := 0
	defer func() {
		log.Printf("route=count_tokens status=%d duration_ms=%d", status, time.Since(start).Milliseconds())
	}()
	fail := func(rerr protocol.RouterError) {
		status = rerr.Status
		s.writeIngressError(w, ingress, rerr)
	}
	if r.Method != http.MethodPost {
		fail(protocol.RouterError{Status: 405, Code: protocol.CodeInvalidRequest, Msg: "Method not allowed"})
		return
	}
	if !s.authedQuery(r, ingress == config.DialectGemini) {
		fail(protocol.RouterError{Status: 401, Code: protocol.CodeUnauthorized, Msg: "Invalid API key"})
		return
	}
	ctx, cancel := context.WithDeadline(r.Context(), start.Add(time.Duration(s.cfg.Retry.Deadline*float64(time.Second))))
	defer cancel()
	r = r.WithContext(ctx)
	body, rerr := s.readBody(w, r)
	if rerr != nil {
		fail(*rerr)
		return
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'body' must be a JSON object"})
		return
	}
	modelName := urlModel
	if modelName == "" {
		_ = json.Unmarshal(probe["model"], &modelName)
	}
	generation := body // the generation-shaped body for decoding and rules
	if ingress == config.DialectGemini {
		if generation, rerr = protocol.GeminiCountBody(body); rerr != nil {
			fail(*rerr)
			return
		}
	}
	snap := s.reg.Current()
	noStream := false
	model, prov, ruleDec, rerr := resolveRequestRoute(snap, router.RouteRequest{
		Ingress: ingress, Model: modelName, Headers: r.Header, Body: generation, Stream: &noStream, AllowRefuse: false,
	})
	if rerr != nil {
		fail(*rerr)
		return
	}
	applyRouteHeader(w, ruleDec)
	dest := prov.ResolveDialect(ingress, model.Dialect)
	via, ok := transport.CountTokensDialect(prov, dest)
	if !ok {
		fail(countTokensUnsupported)
		return
	}
	c := &tokenCounter{s: s, r: r, snap: snap, prov: prov, model: model, ingress: ingress, dest: dest, body: generation}
	if via == ingress {
		var native bool
		if native, status = c.passThrough(w, body); native {
			return
		}
		// An older local server without this endpoint: count the Chat form.
		via = config.DialectOpenAIChat
	}
	n, losses, header, rerr := c.count(via)
	if rerr != nil {
		forwardRetryHints(w, header)
		fail(*rerr)
		return
	}
	forwardRetryHints(w, header)
	if lossHeader := protocol.EncodeLosses(losses); lossHeader != "" {
		w.Header().Set("X-Model-Router-Loss", lossHeader)
	}
	w.Header().Set("Content-Type", "application/json")
	status = 200
	s.writeJSON(w, 200, protocol.RenderTokenCount(protocolDialect(ingress), n))
}

// tokenCounter holds one resolved counting request.
type tokenCounter struct {
	s       *Server
	r       *http.Request
	snap    *router.Snapshot
	prov    *config.Provider
	model   *config.Model
	ingress string
	dest    string // where the generation would go
	body    []byte // generation-shaped ingress body
}

// passThrough forwards a same-dialect count unchanged apart from the model
// name and returns the upstream answer. It reports false, having written
// nothing, when a local server does not implement the endpoint.
func (c *tokenCounter) passThrough(w http.ResponseWriter, body []byte) (bool, int) {
	s, ingress := c.s, c.ingress
	fail := func(rerr *protocol.RouterError) (bool, int) {
		s.writeIngressError(w, ingress, *rerr)
		return true, rerr.Status
	}
	var rerr *protocol.RouterError
	if ingress == config.DialectGemini {
		body, rerr = c.nativeGeminiBody()
	} else {
		body, rerr = rewriteModelAlias(body, c.model.Upstream)
	}
	if rerr != nil {
		return fail(rerr)
	}
	res, rerr := c.post(ingress, body)
	if rerr != nil {
		if endpointMissing(res) && transport.IsLocalServer(c.prov) {
			return false, 0
		}
		if res != nil && res.Failed {
			// Error bodies are untrusted diagnostics: forward only retry
			// hints and a stable sanitized message, never raw bytes.
			forwardRetryHints(w, res.Header)
			rerr = &protocol.RouterError{Status: res.Status, Code: rerr.Code, Msg: "Upstream returned an error"}
		}
		return fail(rerr)
	}
	if _, rerr := protocol.ParseTokenCount(protocolDialect(ingress), res.Body); rerr != nil {
		return fail(rerr)
	}
	for name, value := range filteredResponseHeaders(res.Header) {
		w.Header().Set(name, value)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	s.writeJSON(w, res.Status, res.Body)
	return true, res.Status
}

func (c *tokenCounter) nativeGeminiBody() ([]byte, *protocol.RouterError) {
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(c.body, &inner); err != nil {
		return nil, &protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	if len(inner) == 1 && inner["contents"] != nil || c.vertex() {
		return c.body, nil
	}
	name, _ := json.Marshal(geminiModelResource(c.model.Upstream))
	inner["model"] = name
	out, err := json.Marshal(map[string]any{"generateContentRequest": inner})
	if err != nil {
		return nil, &protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
	}
	return out, nil
}

// vertex reports a Vertex AI upstream, whose countTokens takes the request
// members directly instead of a generateContentRequest wrapper.
func (c *tokenCounter) vertex() bool { return strings.Contains(c.prov.BaseURL, "/publishers/") }

// geminiModelResource is the resource name of an upstream model ID.
func geminiModelResource(upstream string) string {
	if strings.HasPrefix(upstream, "models/") || strings.HasPrefix(upstream, "tunedModels/") {
		return upstream
	}
	return "models/" + upstream
}

// count translates the request for via, asks the upstream and returns the
// count with the losses of the translation.
func (c *tokenCounter) count(via string) (int64, []protocol.Loss, http.Header, *protocol.RouterError) {
	wire, losses, rerr := c.encode(via)
	if rerr != nil {
		return 0, nil, nil, rerr
	}
	res, rerr := c.post(via, wire)
	if endpointMissing(res) && transport.IsLocalServer(c.prov) {
		if via != config.DialectOpenAIChat {
			return c.count(config.DialectOpenAIChat)
		}
		n, rerr := c.countWithTemplate(wire)
		return n, losses, nil, rerr
	}
	if rerr != nil {
		if res != nil && res.Failed {
			return 0, nil, res.Header, upstreamErrorDetail(res)
		}
		return 0, nil, nil, rerr
	}
	n, rerr := protocol.ParseTokenCount(protocolDialect(via), res.Body)
	return n, losses, res.Header, rerr
}

func (c *tokenCounter) encode(via string) ([]byte, []protocol.Loss, *protocol.RouterError) {
	gen, losses, rerr := protocol.DecodeCountTokens(protocolDialect(c.ingress), protocolDialect(via),
		c.body, c.model.Name, protocol.DefaultLimits(), anthropicDecodeOptions(c.prov, c.model))
	if rerr != nil {
		return nil, nil, rerr
	}
	contract := c.snap.RequestCapability(c.model, c.prov)
	requestparams.ApplyGeneration(gen, &losses, effectiveRequestParams(c.prov, c.model), contract, via)
	scope := provider.ForKind(c.prov.Kind).EffortScope(via)
	if via == config.DialectAnthropic {
		scope = protocol.OrdinaryAnthropicRoute(gen.MaxTokens, c.prov.IsLossy())
	}
	planned, planLosses := protocol.PlanEffort(gen.Reasoning, capability.ReasoningFor(contract), scope)
	kept, rerr := protocol.EnforcePolicy(append(losses, planLosses...), c.prov.IsLossy())
	if rerr != nil {
		return nil, nil, rerr
	}
	wire, rerr := protocol.EncodeCountTokens(protocolDialect(via), gen, planned, c.model.Upstream)
	if rerr == nil && via == config.DialectGemini && c.vertex() {
		wire, rerr = protocol.FlattenGeminiCount(wire)
	}
	return wire, kept, rerr
}

func (c *tokenCounter) post(via string, body []byte) (*transport.Result, *protocol.RouterError) {
	url, rerr := transport.CountTokensEndpoint(c.prov, via, c.model.Upstream)
	if rerr != nil {
		return nil, rerr
	}
	return c.postURL(url, via, body)
}

func (c *tokenCounter) postURL(url, via string, body []byte) (*transport.Result, *protocol.RouterError) {
	headers := transport.OutboundHeaders(c.r.Header, c.prov, c.ingress, via, "", false)
	return c.s.up.Do(c.r.Context(), c.prov, c.s.cfg.Retry, url, headers, body, false, MaxCountResponseBytes)
}

// countWithTemplate counts on a llama.cpp-style server without a counting
// endpoint: render the chat template, then tokenize the prompt the way
// generation does. Media has no text form, so it cannot be counted.
func (c *tokenCounter) countWithTemplate(chat []byte) (int64, *protocol.RouterError) {
	if protocol.ChatHasMedia(chat) {
		return 0, &countTokensUnsupported
	}
	ask := func(path string, body []byte, out any) *protocol.RouterError {
		url := transport.LocalServerURL(c.prov, c.model.Upstream, path)
		headers := transport.OutboundHeaders(c.r.Header, c.prov, c.ingress, config.DialectOpenAIChat, "", false)
		res, rerr := c.s.up.Do(c.r.Context(), c.prov, c.s.cfg.Retry, url, headers, body, false, c.s.cfg.Server.MaxBodyBytes)
		if endpointMissing(res) {
			return &countTokensUnsupported
		}
		if rerr != nil {
			if res != nil && res.Failed {
				return upstreamErrorDetail(res)
			}
			return rerr
		}
		if json.Unmarshal(res.Body, out) != nil {
			return &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad,
				Msg: "The upstream did not return a valid token count"}
		}
		return nil
	}
	var rendered struct {
		Prompt *string `json:"prompt"`
	}
	if rerr := ask("/apply-template", chat, &rendered); rerr != nil {
		return 0, rerr
	}
	var tokenized struct {
		Tokens []json.RawMessage `json:"tokens"`
	}
	if rendered.Prompt != nil {
		body, _ := json.Marshal(map[string]any{"content": *rendered.Prompt, "add_special": true, "parse_special": true})
		if rerr := ask("/tokenize", body, &tokenized); rerr != nil {
			return 0, rerr
		}
	}
	if tokenized.Tokens == nil {
		return 0, &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad,
			Msg: "The upstream did not return a valid token count"}
	}
	return int64(len(tokenized.Tokens)), nil
}

// endpointMissing reports an upstream that does not implement a path.
func endpointMissing(res *transport.Result) bool {
	return res != nil && res.Failed && (res.Status == 404 || res.Status == 405 || res.Status == 501)
}
