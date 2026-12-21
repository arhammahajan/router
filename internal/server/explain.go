package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
)

type explainRequestPayload struct {
	Model     string            `json:"model"`
	Ingress   string            `json:"ingress"`
	Body      json.RawMessage   `json:"body"`
	Headers   map[string]string `json:"headers"`
	UserAgent string            `json:"user_agent"`
	Stream    *bool             `json:"stream"`
}

// handleDiagnosticsExplain serves GET and POST /diagnostics/explain (RTR-1).
//
// Auth matches /diagnostics exactly:
//   - Without configured router keys: HTTP 403 diagnostics_disabled.
//   - Otherwise: headers-only auth (never ?key=), HTTP 401 on failure.
//
// It evaluates routing rules, [aliases], route resolution, native vs
// translated dispatch, and effective capabilities against ONE pinned snapshot
// and ONE clock sample using the exact same functions as request handling.
// Output is sanitized through the registry redactor and contains no
// credentials, raw request bodies, prompt text, or header values.
func (s *Server) handleDiagnosticsExplain(w http.ResponseWriter, r *http.Request) {
	if len(s.cfg.Server.APIKeys) == 0 {
		s.writeChatError(w, protocol.RouterError{Status: 403, Code: "diagnostics_disabled",
			Msg: "Diagnostics require configured router authentication"})
		return
	}
	if !s.authed(r) {
		s.writeChatError(w, protocol.RouterError{Status: 401, Code: protocol.CodeUnauthorized, Msg: "Invalid API key"})
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		s.writeChatError(w, protocol.RouterError{Status: 405, Code: protocol.CodeInvalidRequest, Msg: "Method not allowed"})
		return
	}

	var req router.RouteRequest
	if r.Method == http.MethodGet {
		q := r.URL.Query()
		req.Model = strings.TrimSpace(q.Get("model"))
		req.Ingress = normalizeExplainIngress(q.Get("ingress"))
		if ua := strings.TrimSpace(q.Get("user_agent")); ua != "" {
			req.ClientName = telemetry.SanitizeClientName(ua)
		}
		if st := strings.TrimSpace(q.Get("stream")); st != "" {
			switch strings.ToLower(st) {
			case "true", "1":
				b := true
				req.Stream = &b
			case "false", "0":
				b := false
				req.Stream = &b
			default:
				s.writeChatError(w, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
					Msg: "'stream' must be 'true' or 'false'"})
				return
			}
		}
	} else {
		rawBody, rerr := s.readBody(w, r)
		if rerr != nil {
			s.writeChatError(w, *rerr)
			return
		}
		if len(bytes.TrimSpace(rawBody)) == 0 {
			s.writeChatError(w, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
				Msg: "Explain request body must be a JSON object"})
			return
		}
		// Reject unknown top-level keys strictly.
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(rawBody, &rawMap); err != nil || rawMap == nil {
			s.writeChatError(w, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
				Msg: "Explain request body must be a JSON object"})
			return
		}
		allowedExplainKeys := map[string]bool{
			"model": true, "ingress": true, "body": true,
			"headers": true, "user_agent": true, "stream": true,
		}
		for k := range rawMap {
			if !allowedExplainKeys[k] {
				s.writeChatError(w, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
					Msg: "Unknown field in explain request: " + k})
				return
			}
		}
		var payload explainRequestPayload
		if err := json.Unmarshal(rawBody, &payload); err != nil {
			s.writeChatError(w, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
				Msg: "Invalid explain request payload"})
			return
		}
		req.Model = strings.TrimSpace(payload.Model)
		req.Ingress = normalizeExplainIngress(payload.Ingress)
		req.Stream = payload.Stream
		if len(bytes.TrimSpace(payload.Body)) > 0 && string(bytes.TrimSpace(payload.Body)) != "null" {
			var sampleObj map[string]json.RawMessage
			if err := json.Unmarshal(payload.Body, &sampleObj); err != nil || sampleObj == nil {
				s.writeChatError(w, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
					Msg: "'body' must be a JSON object"})
				return
			}
			req.Body = payload.Body
			if req.Model == "" {
				var bodyModel string
				if json.Unmarshal(sampleObj["model"], &bodyModel) == nil {
					req.Model = strings.TrimSpace(bodyModel)
				}
			}
		}
		if len(payload.Headers) > 0 {
			hdr := make(http.Header, len(payload.Headers))
			for k, v := range payload.Headers {
				lower := strings.ToLower(strings.TrimSpace(k))
				if lower == "" || isSensitiveExplainHeader(lower) {
					continue
				}
				hdr.Set(k, v)
			}
			req.Headers = hdr
		}
		ua := strings.TrimSpace(payload.UserAgent)
		if ua == "" && req.Headers != nil {
			ua = strings.TrimSpace(req.Headers.Get("User-Agent"))
		}
		if ua != "" {
			req.ClientName = telemetry.SanitizeClientName(ua)
		}
	}

	if req.Model == "" {
		s.writeChatError(w, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
			Msg: "A 'model' name is required"})
		return
	}
	if req.Ingress == "" {
		req.Ingress = config.DialectOpenAIChat
	}
	if !isValidExplainDialect(req.Ingress) {
		s.writeChatError(w, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
			Msg: "'ingress' must be one of openai-chat, openai-responses, anthropic, gemini"})
		return
	}

	snap := s.reg.Current()
	sample := s.reg.Clock().Sample()
	result := snap.Explain(req, catalogInterval(s.cfg), llamaInterval(s.cfg), sample)

	// Render through a JSON round-trip and sanitize with the registry secret
	// corpus (same defense-in-depth as DiagnosticsPayload).
	raw, err := json.Marshal(result)
	if err != nil {
		s.writeChatError(w, protocol.RouterError{Status: 500, Code: "encoding_error",
			Msg: "failed to encode explain payload"})
		return
	}
	var generic any
	if json.Unmarshal(raw, &generic) == nil {
		if sanitized := s.reg.SanitizeReport(generic); sanitized != nil {
			if out, err := json.Marshal(sanitized); err == nil {
				raw = out
			}
		}
	}
	s.writeJSON(w, 200, raw)
}

func normalizeExplainIngress(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "chat":
		return config.DialectOpenAIChat
	case "responses":
		return config.DialectOpenAIResponses
	default:
		return s
	}
}

func isValidExplainDialect(d string) bool {
	switch d {
	case config.DialectOpenAIChat, config.DialectOpenAIResponses, config.DialectAnthropic, config.DialectGemini:
		return true
	}
	return false
}

func isSensitiveExplainHeader(lower string) bool {
	switch lower {
	case "authorization", "proxy-authorization", "x-api-key", "api-key", "x-goog-api-key", "cookie", "set-cookie":
		return true
	}
	return false
}
