package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	prov "github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/requestparams"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/transport"
)

// geminiCall is a parsed /{version|""}/{models|tunedModels}/{name}:{method}
// ingress path. Name is percent-decoded and may contain "/" and ":".
type geminiCall struct {
	kind   string
	name   string
	method string
}

// parseGeminiPath parses an escaped request path for generation methods. The
// input must be r.URL.EscapedPath(): net/http has already decoded URL.Path
// once, so unescaping Path again would double-decode legitimate "%2F"
// sequences in model aliases. EscapedPath preserves the wire encoding and a
// single PathUnescape here decodes exactly once, matching Python's
// urlsplit(self.path).path + unquote(name) single decode. Splitting on "/"
// before decoding keeps an encoded "%2F" inside the name (both raw "/" and
// "%2F" resolve to the same "/" model, per the baseline); splitting on the
// last ":" before decoding keeps an encoded "%3A" inside the name instead of
// treating it as the method separator. It accepts the /v1beta and /v1
// version prefixes as well as version-less /models/ and /tunedModels/ forms.
// It returns ok=false when the path is not a "<resource>:<Method>" shape.
func parseGeminiPath(path string) (geminiCall, bool) {
	rest := path
	for _, prefix := range []string{"/v1beta", "/v1"} {
		if rest == prefix {
			return geminiCall{}, false
		}
		if strings.HasPrefix(rest, prefix+"/") {
			rest = rest[len(prefix):]
			break
		}
	}
	var kind string
	for _, k := range []string{"models", "tunedModels"} {
		head := "/" + k + "/"
		if strings.HasPrefix(rest, head) && len(rest) > len(head) {
			kind = k
			rest = rest[len(head):]
			break
		}
	}
	if kind == "" {
		return geminiCall{}, false
	}
	name, method, ok := splitGeminiMethod(rest)
	if !ok {
		return geminiCall{}, false
	}
	decoded, err := url.PathUnescape(name)
	if err != nil {
		return geminiCall{}, false
	}
	if decoded == "" {
		return geminiCall{}, false
	}
	return geminiCall{kind: kind, name: decoded, method: method}, true
}

func splitGeminiMethod(rest string) (string, string, bool) {
	idx := strings.LastIndex(rest, ":")
	if idx <= 0 || idx == len(rest)-1 {
		return "", "", false
	}
	name, method := rest[:idx], rest[idx+1:]
	for _, ch := range method {
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z')) {
			return "", "", false
		}
	}
	return name, method, true
}

// handleGemini serves POST /v1beta/models/{name}:generateContent and
// :streamGenerateContent (plus /v1 and version-less forms, tunedModels).
// The model and streaming mode come from the URL; a body that also names
// "model" or "stream" is rejected. Only alt=sse|json is accepted and only
// alt=sse is forwarded; any ?key= credential is auth-only and stripped.
// All other query parameters are rejected before upstream I/O.
func (s *Server) handleGemini(w http.ResponseWriter, r *http.Request) {
	if call, ok := parseGeminiPath(r.URL.EscapedPath()); ok && r.Method == http.MethodPost {
		if call.method == "countTokens" {
			s.serveCountTokens(w, r, config.DialectGemini, call.name)
			return
		}
		if _, relayed := geminiModelMethods[call.method]; relayed {
			s.handleGeminiMethod(w, r, call)
			return
		}
	}
	if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations/") {
		s.relayAccount(w, r, transport.FamilyGemini) // poll a predictLongRunning result
		return
	}
	start := time.Now()
	status := 0
	var wait queueWait
	defer func() {
		logRouteDuration("gemini", status, time.Since(start).Milliseconds(), wait)
	}()
	fail := func(code int, rerr protocol.RouterError) {
		status = code
		s.writeIngressError(w, config.DialectGemini, rerr)
	}
	// Discovery GETs route before the generation 405: list + resource get
	// share one pinned snapshot per report; POST behavior below is unchanged.
	if r.Method == http.MethodGet {
		if handled, code := s.serveGeminiGetDispatch(w, r); handled {
			status = code
			return
		}
		s.logUnsupportedEndpoint(r, 404)
		fail(404, protocol.RouterError{Status: 404, Code: "unknown_route",
			Msg: "Unknown route or unsupported Gemini method; generateContent and streamGenerateContent are supported"})
		return
	}
	if r.Method != http.MethodPost {
		fail(405, protocol.RouterError{Status: 405, Code: protocol.CodeInvalidRequest, Msg: "Method not allowed"})
		return
	}
	call, ok := parseGeminiPath(r.URL.EscapedPath())
	if !ok {
		s.logUnsupportedEndpoint(r, 404)
		fail(404, protocol.RouterError{Status: 404, Code: "unknown_route",
			Msg: "Unknown route or unsupported Gemini method; generateContent and streamGenerateContent are supported"})
		return
	}
	if call.method != "generateContent" && call.method != "streamGenerateContent" {
		if call.method == "bidiGenerateContent" {
			s.logUnsupportedEndpoint(r, 501)
			fail(501, protocol.RouterError{Status: 501, Code: "unimplemented_method",
				Msg: "bidiGenerateContent is a WebSocket method; connect to /ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"})
			return
		}
		s.logUnsupportedEndpoint(r, 404)
		fail(404, protocol.RouterError{Status: 404, Code: "unknown_route",
			Msg: "Unknown route or unsupported Gemini method; generateContent and streamGenerateContent are supported"})
		return
	}
	// Query allowlist: alt (0-1 of sse|json) and key (auth-only, stripped).
	// Anything else is rejected before credentials or the query travel.
	q := r.URL.Query()
	for name := range q {
		if name != "alt" && name != "key" {
			fail(400, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
				Msg: "Unsupported query parameter; only 'alt' and 'key' are accepted"})
			return
		}
	}
	alts := q["alt"]
	alt := ""
	if len(alts) > 0 {
		if len(alts) > 1 || (alts[0] != "sse" && alts[0] != "json") {
			fail(400, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
				Msg: "'alt' must be 'sse' or 'json'"})
			return
		}
		alt = alts[0]
	}
	if !s.authedQuery(r, true) {
		fail(401, protocol.RouterError{Status: 401, Code: protocol.CodeUnauthorized, Msg: "Invalid API key"})
		return
	}
	// Absolute deadline covers preparation, attempts, backoff and full
	// stream consumption; ingress body reads stay on the separate
	// body_read_timeout inside readBody.
	deadline := start.Add(time.Duration(s.cfg.Retry.Deadline * float64(time.Second)))
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	adm := s.acquireGenerationAndReadBody(ctx, w, r)
	wait = adm.wait
	if adm.release != nil {
		defer adm.release()
	}
	if adm.err != nil {
		s.recordGenerationReject(r, config.DialectGemini, call.name, adm, start)
		fail(adm.err.Status, *adm.err)
		return
	}
	body := adm.body
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		fail(400, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
			Msg: "'body' must be a JSON object"})
		return
	}
	if _, has := obj["model"]; has {
		fail(400, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
			Msg: "Invalid JSON payload received. Unknown name \"model\": Cannot find field."})
		return
	}
	if _, has := obj["stream"]; has {
		fail(400, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
			Msg: "Invalid JSON payload received. Unknown name \"stream\": Cannot find field."})
		return
	}
	// Pin the current snapshot once where the model is resolved; the
	// same pin resolves the route and supplies capability facts and the
	// local runtime to both translated bridges below. The custom URL
	// preamble keeps the path-owned model/method (never startPreamble,
	// which reads a body "model").
	snap := s.reg.Current()
	isStream := call.method == "streamGenerateContent"
	model, provider, ruleDec, merr := resolveRequestRoute(snap, router.RouteRequest{
		Ingress:     config.DialectGemini,
		Model:       call.name,
		Headers:     r.Header,
		Body:        body,
		Stream:      &isStream,
		AllowRefuse: true,
	})
	if merr != nil {
		if merr.Code != "model_not_found" {
			fail(merr.Status, *merr)
			return
		}
		if ruleDec.Matched {
			fail(404, *merr)
			return
		}
		fail(404, protocol.RouterError{Status: 404, Code: "model_not_found",
			Msg: "models/" + call.name + " is not found for API version v1beta. Call ListModels to see the list of available models."})
		return
	}
	applyRouteHeader(w, ruleDec)
	dest := provider.ResolveDialect(config.DialectGemini, model.Dialect)
	if !model.HasFallbackConfig() {
		if _, derr := dispatchNativeOrTranslated(config.DialectGemini, dest); derr != nil {
			fail(derr.Status, *derr)
			return
		}
	}
	var ka *sseKeepaliveWriter
	if s.cfg.Server.StreamKeepaliveInterval > 0 {
		if ka = s.newSSEKeepaliveWriter(w); ka != nil {
			w = ka
			defer ka.Close()
		}
	}
	// Usage accounting hook, mirroring handleChat: one wrap per ingress,
	// finished after the dispatch returns with the downstream bytes
	// Gemini-shaped on every exit of this ingress. The fail closure keeps
	// the unwrapped writer; those errors still record with zero tokens.
	if s.tel != nil {
		effort, tier := extractRequestHints(nil, r.Header)
		if picked := codeAssistEffortFrom(ctx); picked != "" {
			effort = picked
		}
		var finishTelemetry func(int)
		w, r, finishTelemetry = s.beginTelemetry(w, r.WithContext(ctx), config.DialectGemini, dest, telemetryModelID(model), call.name, provider,
			call.method == "streamGenerateContent", effort, tier, start)
		ctx = r.Context()
		observeMatchedRule(ctx, ruleDec.RuleName)
		defer func() {
			if ka != nil {
				ka.Close()
			}
			finishTelemetry(status)
		}()
	}
	if !model.HasFallbackConfig() {
		status = s.dispatchGeminiTarget(w, r.WithContext(ctx), model, provider, body, call, alt, snap)
		return
	}
	var stickyFB router.CompatFallback
	if s.cfg.Server.BearerSessionCompat {
		hdrNoEffort := r.Header.Clone()
		hdrNoEffort.Del("X-Model-Router-Reasoning-Effort")
		_, stickyFB, _, _ = router.PrepareGeminiCompat(hdrNoEffort, r.URL.Query()["key"], body, capability.OptionalStringList{}, "")
	}
	stickySess := router.StickySession(provider, r.Header, body, stickyFB)
	status = s.runWithFallback(w, r.WithContext(ctx), config.DialectGemini, snap, model, provider, stickySess,
		func(aw http.ResponseWriter, req *http.Request, m *config.Model, prov *config.Provider) int {
			return s.dispatchGeminiTarget(aw, req, m, prov, body, call, alt, snap)
		})
}

func (s *Server) dispatchGeminiTarget(w http.ResponseWriter, r *http.Request, model *config.Model, provider *config.Provider, body []byte, call geminiCall, alt string, snap *router.Snapshot) int {
	fail := func(code int, rerr protocol.RouterError) int {
		s.writeIngressError(w, config.DialectGemini, rerr)
		return code
	}
	dest := provider.ResolveDialect(config.DialectGemini, model.Dialect)
	mode, derr := dispatchNativeOrTranslated(config.DialectGemini, dest)
	if derr != nil {
		return fail(derr.Status, *derr)
	}
	// Opt-in compat pre-step (Gemini generation POST only): collect
	// carrier tokens, consume sessionId and validate/mutate the effort
	// carrier against the SAME pinned snapshot used for planning below.
	// Headers stay intact; the fallback threads into session selection.
	var fb router.CompatFallback
	compatEffort := protocol.AbsentReasoning()
	if s.cfg.Server.BearerSessionCompat {
		contract := snap.RequestCapability(model, provider)
		published := capability.ReasoningFor(contract).EffortValues
		newBody, newFb, newEffort, cerr := router.PrepareGeminiCompat(r.Header, r.URL.Query()["key"], body, published, dest)
		if cerr != nil {
			return fail(cerr.Status, *cerr)
		}
		body = newBody
		fb = newFb
		compatEffort = newEffort
	}
	if effort := codeAssistEffortFrom(r.Context()); effort != "" {
		// Applied per attempt, because a fallback may use another dialect.
		published := capability.ReasoningFor(snap.RequestCapability(model, provider)).EffortValues.List
		newBody, intent, err := applyCodeAssistEffort(body, effort, dest, published)
		if err != nil {
			return fail(500, protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"})
		}
		body, compatEffort = newBody, intent
	}
	// One shared affinity prep for the native and all three Gemini bridges:
	// select the identity and consume prompt_cache_key on translated routes.
	sess, effBody, serr := prepareSession(provider, r.Header, body, mode != "native", fb)
	if serr != nil {
		return fail(serr.Status, *serr)
	}
	s.observeSession(r.Context(), provider.Name, sess)
	body = effBody
	if mode != "native" && mode != "gemini_to_chat" && mode != "gemini_to_responses" && mode != "gemini_to_anthropic" {
		return fail(400, protocol.RouterError{Status: 400, Code: "unsupported_route",
			Msg: "Upstream dialect is not implemented for this ingress; use a same-protocol route"})
	}
	body, vfApplied, vfErr := s.applyVisionFallback(r.Context(), config.DialectGemini, snap, model, provider, body)
	if vfErr != nil {
		return fail(vfErr.Status, *vfErr)
	}
	if vfApplied {
		w = newVisionLossResponseWriter(w)
	}
	if mode == "gemini_to_chat" {
		// Branch before native forwarding: the parsed URL model/method
		// selects the public name and the streaming mode; the body carries
		// neither. The auth, query allowlist, deadline, generation slot
		// and body handling above are shared with the native path.
		return s.serveGeminiToChat(w, r, provider, model, body, call, alt, sess, snap, compatEffort)
	}
	if mode == "gemini_to_responses" {
		// Same shared preamble as the Chat bridge: URL-owned model/method,
		// auth, query allowlist, deadline, generation slot and body.
		return s.serveGeminiToResponses(w, r, provider, model, body, call, alt, sess, snap, compatEffort)
	}
	if mode == "gemini_to_anthropic" {
		// Same shared preamble: URL-owned model/method, auth, query
		// allowlist, deadline, generation slot and body.
		return s.serveGeminiToAnthropic(w, r, provider, model, body, call, alt, sess, snap, compatEffort)
	}
	// Dynamic provider/model routes resolve the public name; the upstream
	// path always uses the configured upstream model ID, escaped.
	upstreamName := providerUpstreamName(provider, model, call.kind)
	forwardAlt := ""
	if alt == "sse" {
		forwardAlt = "sse"
	}
	u, rerr := transport.GeminiURL(provider.BaseURL, upstreamName, call.method, forwardAlt)
	if rerr != nil {
		return fail(rerr.Status, *rerr)
	}
	wantStream := call.method == "streamGenerateContent"
	var lossHeader string
	if effParams := effectiveRequestParams(provider, model); !effParams.IsZero() {
		contract := snap.RequestCapability(model, provider)
		scope := prov.ForKind(provider.Kind).EffortScope(dest)
		var kept []protocol.Loss
		var report requestparams.ApplyReport
		var perr *protocol.RouterError
		body, kept, report, perr = requestparams.ApplyNative(dest, body, effParams, contract, scope, provider.IsLossy())
		if perr != nil {
			return fail(perr.Status, *perr)
		}
		observeRequestParams(r.Context(), report)
		lossHeader = protocol.EncodeLosses(kept)
	}
	// Gemini streams (SSE or JSON array) preserve the upstream content
	// type: never force text/event-stream.
	body, _ = prov.ForKind(provider.Kind).PrepareNativeBody(dest, body)
	return s.serveNativeForward(w, r, provider, body, wantStream, false, u, config.DialectGemini, dest, sess, lossHeader)
}

// providerUpstreamName selects the upstream model resource segment: the
// configured upstream ID, preserving an explicit models|tunedModels prefix.
func providerUpstreamName(_ *config.Provider, model *config.Model, _ string) string {
	return model.Upstream
}
