package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/router"
)

// Google Code Assist (v1internal) ingress. See RTR-8 in docs/features.md.

var (
	codeAssistCredentialHeaders = []string{"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key"}
)

func (s *Server) registerCodeAssistRoutes() {
	// Prefix match captures /ca/{key}/v1internal:{method} (including keys with
	// percent-encoded slashes) and prevents unrecognised /ca/... paths from
	// reaching other handlers. /v1internal:{method} is dispatched from
	// nativeNotFound because ServeMux wildcards must span a full path segment.
	s.mux.HandleFunc("/ca/", s.handleCodeAssist)
}

type codeAssistCall struct {
	key    string // decoded once when hasKey is true
	hasKey bool
	method string
	list   bool // GET /v1internal/{method}, one of codeAssistLists
}

// codeAssistLists are the optional catalogs the desktop app fetches at start.
// The router has none to offer, so they are answered as empty.
var codeAssistLists = map[string]bool{"buildWithGooglePlugins": true, "cascadeNuxes": true}

// path returns the key-free endpoint path.
func (c codeAssistCall) path() string {
	if c.list {
		return "/v1internal/" + c.method
	}
	return "/v1internal:" + c.method
}

// parseCodeAssistPath parses /v1internal:{method}, a codeAssistLists path, or
// either of them below /ca/{key}, from r.URL.EscapedPath(), decoding the path key exactly once.
func parseCodeAssistPath(escaped string) (codeAssistCall, bool) {
	if tail, ok := strings.CutPrefix(escaped, "/v1internal"); ok {
		return parseCodeAssistTail(tail)
	}
	if !strings.HasPrefix(escaped, "/ca/") {
		return codeAssistCall{}, false
	}
	rest := escaped[len("/ca/"):]
	rawKey, tail, ok := strings.Cut(rest, "/")
	tail, isCodeAssist := strings.CutPrefix(tail, "v1internal")
	if !ok || rawKey == "" || !isCodeAssist {
		return codeAssistCall{}, false
	}
	call, ok := parseCodeAssistTail(tail)
	if !ok {
		return codeAssistCall{}, false
	}
	key, err := url.PathUnescape(rawKey)
	if err != nil || key == "" {
		return codeAssistCall{}, false
	}
	call.key, call.hasKey = key, true
	return call, true
}

// parseCodeAssistTail parses what follows "v1internal".
func parseCodeAssistTail(tail string) (codeAssistCall, bool) {
	if name, ok := strings.CutPrefix(tail, "/"); ok {
		return codeAssistCall{method: name, list: true}, codeAssistLists[name]
	}
	method, ok := strings.CutPrefix(tail, ":")
	return codeAssistCall{method: method}, ok && isValidCodeAssistMethod(method)
}

func isValidCodeAssistMethod(method string) bool {
	if method == "" {
		return false
	}
	for i := 0; i < len(method); i++ {
		c := method[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func deleteClientCredentialHeaders(h http.Header) {
	for k := range h {
		for _, cred := range codeAssistCredentialHeaders {
			if strings.EqualFold(k, cred) {
				delete(h, k)
				break
			}
		}
	}
}

// authenticateCodeAssist validates the caller reusing s.authed and returns a
// cloned request whose credential headers hold only the authenticating router
// key (or none under auth_mode "none" with no path key), so the client's
// Google OAuth token can never leak into downstream handlers, telemetry, or
// bearer session compatibility.
func (s *Server) authenticateCodeAssist(r *http.Request, call codeAssistCall) (*http.Request, bool) {
	req := r.Clone(r.Context())
	deleteClientCredentialHeaders(req.Header)
	if call.hasKey {
		req.Header.Set("Authorization", "Bearer "+call.key)
		if !s.authed(req) {
			return nil, false
		}
		return req, true
	}
	if s.cfg.Server.AuthMode == "none" {
		return req, true
	}
	for _, hdr := range codeAssistCredentialHeaders {
		v := r.Header.Get(hdr)
		if v == "" {
			continue
		}
		deleteClientCredentialHeaders(req.Header)
		req.Header.Set(hdr, v)
		if s.authed(req) {
			return req, true
		}
	}
	return nil, false
}

// admissionClientKey extracts the client key for admission rejection telemetry
// without ever fingerprinting a Google OAuth token on a Code Assist request
// rejected before handleCodeAssist runs.
func (s *Server) admissionClientKey(r *http.Request) string {
	if r == nil {
		return ""
	}
	if endpointPathFromContext(r.Context()) != "" {
		return firstClientKey(r)
	}
	if r.URL != nil {
		if call, ok := parseCodeAssistPath(r.URL.EscapedPath()); ok {
			if call.hasKey {
				return call.key
			}
			if s == nil || s.cfg == nil || s.cfg.Server.AuthMode == "none" {
				return ""
			}
			if authedReq, ok := s.authenticateCodeAssist(r, call); ok {
				return firstClientKey(authedReq)
			}
			return ""
		}
	}
	return firstClientKey(r)
}

func (s *Server) handleCodeAssist(w http.ResponseWriter, r *http.Request) {
	call, ok := parseCodeAssistPath(r.URL.EscapedPath())
	if !ok {
		s.logUnsupportedEndpoint(r, 404)
		s.writeGeminiError(w, protocol.RouterError{
			Status: 404,
			Code:   "unknown_route",
			Msg:    "Unknown Code Assist route",
		})
		return
	}
	want := http.MethodPost
	if call.list {
		want = http.MethodGet
	}
	if r.Method != want {
		s.writeGeminiError(w, protocol.RouterError{
			Status: 405,
			Code:   protocol.CodeInvalidRequest,
			Msg:    "Method not allowed",
		})
		return
	}
	req, authed := s.authenticateCodeAssist(r, call)
	if !authed {
		s.writeGeminiError(w, protocol.RouterError{
			Status: 401,
			Code:   protocol.CodeUnauthorized,
			Msg:    "Invalid API key",
		})
		return
	}
	// Strip any /ca/{key} prefix from req before passing it anywhere else,
	// and carry the key-free endpoint path in context for telemetry.
	endpointPath := call.path()
	req = req.WithContext(withEndpointPath(req.Context(), endpointPath))
	req.URL.Path = endpointPath
	req.URL.RawPath = endpointPath

	if call.list {
		s.writeJSON(w, http.StatusOK, codeAssistEmptyResponse)
		return
	}
	switch call.method {
	case "generateContent", "streamGenerateContent":
		s.handleCodeAssistGenerate(w, req, call.method)
	case "countTokens":
		s.handleCodeAssistCountTokens(w, req)
	default:
		if s.serveCodeAssistControl(w, req, call.method) {
			return
		}
		s.logUnsupportedEndpoint(req, 404)
		s.writeGeminiError(w, protocol.RouterError{
			Status: 404,
			Code:   "unknown_route",
			Msg:    "Unknown Code Assist method",
		})
	}
}

func (s *Server) handleCodeAssistGenerate(w http.ResponseWriter, req *http.Request, method string) {
	fail := func(rerr protocol.RouterError) { s.writeGeminiError(w, rerr) }

	alts := req.URL.Query()["alt"]
	forwardQuery := ""
	if len(alts) == 1 && alts[0] == "sse" {
		forwardQuery = "alt=sse"
	}
	if method == "streamGenerateContent" && forwardQuery != "alt=sse" {
		fail(protocol.RouterError{
			Status: 400,
			Code:   protocol.CodeInvalidRequest,
			Msg:    "streamGenerateContent requires alt=sse",
		})
		return
	}

	raw, rerr := s.readBody(w, req)
	if rerr != nil {
		fail(*rerr)
		return
	}
	req.Header.Del("Content-Encoding")

	var env map[string]json.RawMessage
	if err := json.Unmarshal(raw, &env); err != nil || env == nil {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'body' must be a JSON object"})
		return
	}
	var model string
	if rawModel, ok := env["model"]; !ok || json.Unmarshal(rawModel, &model) != nil || strings.TrimSpace(model) == "" {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'model' must be a non-empty string"})
		return
	}
	model = strings.TrimPrefix(model, "models/")
	if strings.TrimSpace(model) == "" {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'model' must be a non-empty string"})
		return
	}
	rawInner, ok := env["request"]
	if !ok {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'request' must be a JSON object"})
		return
	}
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(rawInner, &inner); err != nil || inner == nil {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'request' must be a JSON object"})
		return
	}
	var userAgent string
	if rawUA, ok := env["userAgent"]; ok {
		_ = json.Unmarshal(rawUA, &userAgent)
	}

	model, out, err := s.cleanCodeAssistRequest(req, inner, rawInner, model, userAgent, false)
	if err != nil {
		fail(protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"})
		return
	}

	target, ok := withPath(req, "/v1beta/models/"+escapeGeminiModel(model)+":"+method)
	if !ok {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "The model name is malformed"})
		return
	}
	target.URL.RawQuery = forwardQuery
	target.Body = io.NopCloser(bytes.NewReader(out))
	target.ContentLength = int64(len(out))

	cw := newCodeAssistWriter(w, newCodeAssistTraceID())
	defer s.closeCodeAssistWriter(cw)
	s.handleGemini(cw, target)
}

func (s *Server) handleCodeAssistCountTokens(w http.ResponseWriter, req *http.Request) {
	fail := func(rerr protocol.RouterError) { s.writeGeminiError(w, rerr) }

	raw, rerr := s.readBody(w, req)
	if rerr != nil {
		fail(*rerr)
		return
	}
	req.Header.Del("Content-Encoding")

	var env map[string]json.RawMessage
	if err := json.Unmarshal(raw, &env); err != nil || env == nil {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'body' must be a JSON object"})
		return
	}
	rawInner, ok := env["request"]
	if !ok {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'request' must be a JSON object"})
		return
	}
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(rawInner, &inner); err != nil || inner == nil {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'request' must be a JSON object"})
		return
	}
	var model string
	if rawModel, ok := inner["model"]; !ok || json.Unmarshal(rawModel, &model) != nil || strings.TrimSpace(model) == "" {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'request.model' must be a non-empty string"})
		return
	}
	model = strings.TrimPrefix(model, "models/")
	if strings.TrimSpace(model) == "" {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'request.model' must be a non-empty string"})
		return
	}
	delete(inner, "model")

	var userAgent string
	if rawUA, ok := env["userAgent"]; ok {
		_ = json.Unmarshal(rawUA, &userAgent)
	}

	model, out, err := s.cleanCodeAssistRequest(req, inner, rawInner, model, userAgent, true)
	if err != nil {
		fail(protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"})
		return
	}

	target, ok := withPath(req, "/v1beta/models/"+escapeGeminiModel(model)+":countTokens")
	if !ok {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "The model name is malformed"})
		return
	}
	target.URL.RawQuery = ""
	target.Body = io.NopCloser(bytes.NewReader(out))
	target.ContentLength = int64(len(out))

	s.handleGemini(w, target)
}

// cleanCodeAssistRequest applies the RTR-8 transformations to inner, keeping
// original bytes on untouched members and re-encoding only modified entries.
func (s *Server) cleanCodeAssistRequest(
	req *http.Request,
	inner map[string]json.RawMessage,
	rawInner json.RawMessage,
	model, userAgent string,
	dirty bool,
) (string, []byte, error) {
	// 1. Session identity and labels cleanup.
	sessionCandidate := ""
	if rawLabels, ok := inner["labels"]; ok {
		var labels struct {
			CascadeID string `json:"cascade_id"`
		}
		if json.Unmarshal(rawLabels, &labels) == nil && labels.CascadeID != "" {
			sessionCandidate = labels.CascadeID
		}
		delete(inner, "labels")
		dirty = true
	}
	for _, k := range []string{"sessionId", "session_id"} {
		if rawSess, ok := inner[k]; ok {
			if sessionCandidate == "" {
				var v string
				if json.Unmarshal(rawSess, &v) == nil && v != "" {
					if strings.HasPrefix(v, "-") {
						v = "n" + v[1:]
					}
					sessionCandidate = v
				}
			}
			delete(inner, k)
			dirty = true
		}
	}
	if sessionCandidate != "" && !router.HasSessionHeader(req.Header) && router.ValidSessionValue(sessionCandidate) {
		req.Header.Set("X-Session-Id", sessionCandidate)
	}

	// 2. Fix functionResponse-only content entries whose role is not "user".
	if rawContents, ok := inner["contents"]; ok {
		if rewritten, changed, err := fixFunctionResponseRoles(rawContents); err != nil {
			return "", nil, err
		} else if changed {
			inner["contents"] = rewritten
			dirty = true
		}
	}

	// 3. -effort suffix and antigravity thinkingConfig cleanup.
	if base, effort, ok := splitCodeAssistEffort(s.reg.Current(), model); ok {
		model = base
		*req = *req.WithContext(context.WithValue(req.Context(), codeAssistEffortCtxKey{}, effort))
		// Routing rules read the body before the upstream is known, so it
		// carries the Gemini form too.
		if err := editThinkingConfig(inner, func(tc map[string]json.RawMessage) {
			setThinkingEffort(tc, effort, nil)
		}); err != nil {
			return "", nil, err
		}
		dirty = true
	} else if userAgent == "antigravity" {
		if err := editThinkingConfig(inner, func(tc map[string]json.RawMessage) {
			delete(tc, "thinkingBudget")
			delete(tc, "thinking_budget")
		}); err != nil {
			return "", nil, err
		}
		dirty = true
	}

	if !dirty {
		return model, rawInner, nil
	}
	out, err := json.Marshal(inner)
	if err != nil {
		return "", nil, err
	}
	return model, out, nil
}

// fixFunctionResponseRoles rewrites role to "user" on content entries whose
// parts are all functionResponse, re-encoding only the entries that change.
func fixFunctionResponseRoles(rawContents json.RawMessage) (json.RawMessage, bool, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(rawContents, &entries); err != nil || len(entries) == 0 {
		return nil, false, nil
	}
	changed := false
	for i, rawEntry := range entries {
		var entry map[string]json.RawMessage
		if err := json.Unmarshal(rawEntry, &entry); err != nil || entry == nil {
			continue
		}
		var role string
		if rawRole, ok := entry["role"]; ok {
			_ = json.Unmarshal(rawRole, &role)
		}
		if role == "user" {
			continue
		}
		rawParts, ok := entry["parts"]
		if !ok {
			continue
		}
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(rawParts, &parts); err != nil || len(parts) == 0 {
			continue
		}
		allFR := true
		for _, part := range parts {
			if !isFunctionResponsePart(part) {
				allFR = false
				break
			}
		}
		if !allFR {
			continue
		}
		entry["role"] = json.RawMessage(`"user"`)
		b, err := json.Marshal(entry)
		if err != nil {
			return nil, false, err
		}
		entries[i] = b
		changed = true
	}
	if !changed {
		return nil, false, nil
	}
	out, err := json.Marshal(entries)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func isFunctionResponsePart(part map[string]json.RawMessage) bool {
	if part == nil {
		return false
	}
	hasFR := false
	for k, v := range part {
		trimmed := bytes.TrimSpace(v)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		switch k {
		case "functionResponse", "function_response":
			hasFR = true
		case "text", "inlineData", "inline_data", "fileData", "file_data",
			"functionCall", "function_call", "executableCode", "executable_code",
			"codeExecutionResult", "code_execution_result", "toolCall", "tool_call",
			"toolResponse", "tool_response":
			return false
		}
	}
	return hasFR
}

// splitCodeAssistEffort undoes the effort variants of the model list: name-high
// is name at effort high when only name is a route.
func splitCodeAssistEffort(snap *router.Snapshot, model string) (base, effort string, ok bool) {
	for _, e := range codeAssistEfforts {
		base, found := strings.CutSuffix(model, "-"+e.level)
		if found && codeAssistExactRoute(snap, base) && !codeAssistExactRoute(snap, model) {
			return base, e.level, true
		}
	}
	return "", "", false
}

type codeAssistEffortCtxKey struct{}

// codeAssistEffortFrom returns the effort picked through a model variant.
func codeAssistEffortFrom(ctx context.Context) string {
	effort, _ := ctx.Value(codeAssistEffortCtxKey{}).(string)
	return effort
}

// applyCodeAssistEffort fits the picked effort to one upstream. Translated
// upstreams get it as an intent, because Gemini has no max. The published
// efforts pick the Gemini level that stands in for max.
func applyCodeAssistEffort(body []byte, effort, dest string, published []string) ([]byte, protocol.ReasoningIntent, error) {
	intent := protocol.AbsentReasoning()
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(body, &inner); err != nil {
		return nil, intent, err
	}
	err := editThinkingConfig(inner, func(tc map[string]json.RawMessage) {
		if dest == config.DialectGemini {
			setThinkingEffort(tc, effort, published)
			return
		}
		clearThinkingControls(tc)
		intent, _ = protocol.NewCompatEffort(effort)
	})
	if err != nil {
		return nil, intent, err
	}
	out, err := json.Marshal(inner)
	return out, intent, err
}

func clearThinkingControls(tc map[string]json.RawMessage) {
	for _, k := range []string{"thinkingBudget", "thinking_budget", "thinkingLevel", "thinking_level"} {
		delete(tc, k)
	}
}

func setThinkingEffort(tc map[string]json.RawMessage, effort string, published []string) {
	clearThinkingControls(tc)
	if effort == "none" {
		// Asking for thoughts makes no sense with thinking off.
		delete(tc, "includeThoughts")
		delete(tc, "include_thoughts")
		tc["thinkingBudget"] = json.RawMessage("0")
		return
	}
	wire, ok := protocol.GeminiThinkingLevelWire(effort)
	if !ok {
		wire = "HIGH"
		if slices.Contains(published, "xhigh") {
			wire = "XHIGH"
		}
	}
	tc["thinkingLevel"] = json.RawMessage(`"` + wire + `"`)
}

func codeAssistExactRoute(snap *router.Snapshot, name string) bool {
	if snap == nil {
		return false
	}
	_, _, fault, alias := snap.ResolveFor(config.DialectGemini, name)
	if fault != router.Found {
		return false
	}
	if alias.Matched {
		return true
	}
	prov, _, hasSlash := strings.Cut(name, "/")
	if !hasSlash {
		return true
	}
	if _, isProv := snap.Provider(prov); !isProv {
		return true
	}
	// Under allow_dynamic_routes, "prov/anything" resolves dynamically;
	// check the snapshot's explicit, llama and catalog routes before keeping it.
	for _, m := range snap.Models() {
		if m.Name == name {
			return true
		}
		for _, a := range m.Aliases {
			if a == name {
				return true
			}
		}
	}
	return false
}

func isRawNull(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || bytes.Equal(t, []byte("null"))
}

// editThinkingConfig applies edit to generationConfig.thinkingConfig and drops
// the member when nothing meaningful is left. Malformed values stay for the
// Gemini decoder to reject.
func editThinkingConfig(inner map[string]json.RawMessage, edit func(map[string]json.RawMessage)) error {
	gcKey, gc, ok := objectMember(inner, "generationConfig", "generation_config")
	if !ok {
		return nil
	}
	tcKey, tc, ok := objectMember(gc, "thinkingConfig", "thinking_config")
	if !ok {
		return nil
	}
	edit(tc)
	if isEmptyOrFalseThoughtsOnly(tc) {
		if _, had := gc[tcKey]; !had {
			return nil
		}
		delete(gc, tcKey)
	} else {
		raw, err := json.Marshal(tc)
		if err != nil {
			return err
		}
		gc[tcKey] = raw
	}
	raw, err := json.Marshal(gc)
	if err != nil {
		return err
	}
	inner[gcKey] = raw
	return nil
}

// objectMember reads an object member under either spelling. A missing or null
// member reads as empty; ok is false when it is not an object.
func objectMember(obj map[string]json.RawMessage, camel, snake string) (key string, val map[string]json.RawMessage, ok bool) {
	key = camel
	raw, has := obj[camel]
	if !has {
		if alt, hasAlt := obj[snake]; hasAlt {
			key, raw, has = snake, alt, true
		}
	}
	if !has || isRawNull(raw) {
		return key, map[string]json.RawMessage{}, true
	}
	if json.Unmarshal(raw, &val) != nil {
		return key, nil, false
	}
	return key, val, true
}

func isEmptyOrFalseThoughtsOnly(tc map[string]json.RawMessage) bool {
	if len(tc) == 0 {
		return true
	}
	if len(tc) == 1 {
		for k, v := range tc {
			if k == "includeThoughts" || k == "include_thoughts" {
				var b bool
				if json.Unmarshal(v, &b) == nil && !b {
					return true
				}
			}
		}
	}
	return false
}

// escapeGeminiModel escapes a model name for /v1beta/models/{model}:{method},
// also escaping ":" so splitGeminiMethod always splits on the method separator.
func escapeGeminiModel(model string) string {
	return strings.ReplaceAll(url.PathEscape(model), ":", "%3A")
}

// closeCodeAssistWriter sends the buffered response. The handlers below have
// already cleared their write deadline, so a stalled client needs a new one.
func (s *Server) closeCodeAssistWriter(cw *codeAssistWriter) {
	if timeout := time.Duration(s.cfg.Server.WriteTimeout * float64(time.Second)); timeout > 0 {
		rc := http.NewResponseController(cw)
		_ = rc.SetWriteDeadline(time.Now().Add(timeout))
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	}
	_ = cw.Close()
}

func newCodeAssistTraceID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
