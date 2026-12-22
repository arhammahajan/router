package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/router"
)

// Google Code Assist (v1internal) ingress. See RTR-8 in docs/features.md.

var (
	codeAssistCredentialHeaders = []string{"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key"}
	// Mirrors defaultNativeSourceOrder in internal/router/session.go so we
	// never shadow a session header the client already provided.
	codeAssistSessionHeaders = []string{
		"x-claude-code-session-id", "session-id", "session_id", "thread-id",
		"conversation_id", "x-session-id", "x-mavis-session-id",
	}
	codeAssistLevelSuffixes = []struct {
		suffix string
		level  string
	}{
		{"#minimal", "MINIMAL"},
		{"#low", "LOW"},
		{"#medium", "MEDIUM"},
		{"#high", "HIGH"},
	}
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
}

// parseCodeAssistPath parses /v1internal:{method} or /ca/{key}/v1internal:{method}
// from r.URL.EscapedPath(), decoding the path key exactly once.
func parseCodeAssistPath(escaped string) (codeAssistCall, bool) {
	if strings.HasPrefix(escaped, "/v1internal:") {
		method := escaped[len("/v1internal:"):]
		if !isValidCodeAssistMethod(method) {
			return codeAssistCall{}, false
		}
		return codeAssistCall{method: method}, true
	}
	if !strings.HasPrefix(escaped, "/ca/") {
		return codeAssistCall{}, false
	}
	rest := escaped[len("/ca/"):]
	rawKey, tail, ok := strings.Cut(rest, "/")
	if !ok || rawKey == "" || !strings.HasPrefix(tail, "v1internal:") {
		return codeAssistCall{}, false
	}
	method := tail[len("v1internal:"):]
	if !isValidCodeAssistMethod(method) {
		return codeAssistCall{}, false
	}
	key, err := url.PathUnescape(rawKey)
	if err != nil || key == "" {
		return codeAssistCall{}, false
	}
	return codeAssistCall{key: key, hasKey: true, method: method}, true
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
	if r.Method != http.MethodPost {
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
	endpointPath := "/v1internal:" + call.method
	req = req.WithContext(withEndpointPath(req.Context(), endpointPath))
	req.URL.Path = endpointPath
	req.URL.RawPath = endpointPath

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
	defer cw.Close()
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
	if sessionCandidate != "" && !hasRecognisedSessionHeader(req.Header) && validCodeAssistSessionValue(sessionCandidate) {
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

	// 3. #level suffix and antigravity thinkingConfig cleanup.
	level := ""
	if base, lvl, ok := splitCodeAssistLevel(s.reg.Current(), model); ok {
		model = base
		level = lvl
	}
	if userAgent == "antigravity" || level != "" {
		changed, err := cleanCodeAssistThinking(inner, userAgent == "antigravity", level)
		if err != nil {
			return "", nil, err
		}
		if changed {
			dirty = true
		}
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

func hasRecognisedSessionHeader(h http.Header) bool {
	for k, vals := range h {
		if len(vals) == 0 {
			continue
		}
		for _, name := range codeAssistSessionHeaders {
			if strings.EqualFold(k, name) {
				return true
			}
		}
	}
	return false
}

// validCodeAssistSessionValue matches router.validSessionValue:
// 1-256 ASCII chars, [A-Za-z0-9][A-Za-z0-9._:/-]*.
func validCodeAssistSessionValue(s string) bool {
	if len(s) == 0 || len(s) > 256 {
		return false
	}
	c := s[0]
	if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c = s[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == ':' || c == '/' || c == '-') {
			return false
		}
	}
	return true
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

// splitCodeAssistLevel strips a #minimal/#low/#medium/#high suffix unless the
// full model ID already resolves to a non-dynamic route on snap.
func splitCodeAssistLevel(snap *router.Snapshot, model string) (base, level string, ok bool) {
	for _, s := range codeAssistLevelSuffixes {
		if strings.HasSuffix(model, s.suffix) && len(model) > len(s.suffix) {
			if codeAssistExactRoute(snap, model) {
				return "", "", false
			}
			return model[:len(model)-len(s.suffix)], s.level, true
		}
	}
	return "", "", false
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
	// Under allow_dynamic_routes, "prov/anything#high" resolves dynamically;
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

func cleanCodeAssistThinking(inner map[string]json.RawMessage, isAntigravity bool, level string) (bool, error) {
	gcKey := "generationConfig"
	rawGC, hasGC := inner["generationConfig"]
	if !hasGC {
		if alt, ok := inner["generation_config"]; ok {
			gcKey = "generation_config"
			rawGC = alt
			hasGC = true
		}
	}
	var gc map[string]json.RawMessage
	if !hasGC || isRawNull(rawGC) {
		if level == "" {
			return false, nil
		}
		gcKey = "generationConfig"
		gc = make(map[string]json.RawMessage)
	} else {
		if err := json.Unmarshal(rawGC, &gc); err != nil || gc == nil {
			// Leave malformed generationConfig for the Gemini decoder to reject.
			return false, nil
		}
	}

	tcKey := "thinkingConfig"
	rawTC, hasTC := gc["thinkingConfig"]
	if !hasTC {
		if alt, ok := gc["thinking_config"]; ok {
			tcKey = "thinking_config"
			rawTC = alt
			hasTC = true
		}
	}
	var tc map[string]json.RawMessage
	if !hasTC || isRawNull(rawTC) {
		if level == "" {
			return false, nil
		}
		tcKey = "thinkingConfig"
		tc = make(map[string]json.RawMessage)
	} else {
		if err := json.Unmarshal(rawTC, &tc); err != nil || tc == nil {
			// Leave malformed thinkingConfig for the Gemini decoder to reject.
			return false, nil
		}
	}

	tcChanged := false
	if isAntigravity || level != "" {
		if _, ok := tc["thinkingBudget"]; ok {
			delete(tc, "thinkingBudget")
			tcChanged = true
		}
		if _, ok := tc["thinking_budget"]; ok {
			delete(tc, "thinking_budget")
			tcChanged = true
		}
	}
	if level != "" {
		delete(tc, "thinking_level")
		levelBytes, err := json.Marshal(level)
		if err != nil {
			return false, err
		}
		tc["thinkingLevel"] = levelBytes
		tcChanged = true
	}

	if isAntigravity && isEmptyOrFalseThoughtsOnly(tc) {
		if hasTC {
			delete(gc, tcKey)
			gcBytes, err := json.Marshal(gc)
			if err != nil {
				return false, err
			}
			inner[gcKey] = gcBytes
			return true, nil
		}
		return false, nil
	}

	if !tcChanged {
		return false, nil
	}
	tcBytes, err := json.Marshal(tc)
	if err != nil {
		return false, err
	}
	gc[tcKey] = tcBytes
	gcBytes, err := json.Marshal(gc)
	if err != nil {
		return false, err
	}
	inner[gcKey] = gcBytes
	return true, nil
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

func newCodeAssistTraceID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
