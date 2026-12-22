package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
)

// Vertex AI clients put the project, location and publisher in front of an
// otherwise ordinary Gemini or Anthropic call. The router has no use for
// those names, so it turns the call into the plain one.

func (s *Server) registerVertexRoutes() {
	for _, prefix := range []string{"/v1/projects/", "/v1beta1/projects/", "/v1/publishers/", "/v1beta1/publishers/"} {
		s.mux.HandleFunc(prefix, s.handleVertex)
	}
}

// vertexCall is a parsed .../publishers/{publisher}/models/{model}:{method}.
type vertexCall struct {
	publisher, model, method string // model is still percent-encoded
}

func parseVertexPath(escaped string) (vertexCall, bool) {
	_, rest, ok := strings.Cut(escaped, "/publishers/")
	if !ok {
		return vertexCall{}, false
	}
	publisher, rest, ok := strings.Cut(rest, "/models/")
	if !ok || strings.Contains(publisher, "/") {
		return vertexCall{}, false
	}
	model, method, ok := splitGeminiMethod(rest)
	return vertexCall{publisher, model, method}, ok
}

func (s *Server) handleVertex(w http.ResponseWriter, r *http.Request) {
	call, ok := parseVertexPath(r.URL.EscapedPath())
	if ok && call.publisher == "google" {
		if plain, ok := withPath(r, "/v1beta/models/"+call.model+":"+call.method); ok {
			s.handleGemini(w, plain)
			return
		}
	}
	if ok && call.publisher == "anthropic" && (call.method == "rawPredict" || call.method == "streamRawPredict") {
		s.handleVertexAnthropic(w, r, call)
		return
	}
	s.logUnsupportedEndpoint(r, 404)
	s.writeGeminiError(w, protocol.RouterError{Status: 404, Code: "unknown_route",
		Msg: "Unknown Vertex AI route; google and anthropic publisher models are supported"})
}

// handleVertexAnthropic turns a rawPredict body into a Messages request: the
// model and stream flag move from the URL into the body, the API version and
// betas from the body into headers.
func (s *Server) handleVertexAnthropic(w http.ResponseWriter, r *http.Request, call vertexCall) {
	fail := func(rerr protocol.RouterError) { s.writeIngressError(w, config.DialectAnthropic, rerr) }
	if r.Method != http.MethodPost {
		fail(*errMethodNotAllowed)
		return
	}
	if !s.authed(r) {
		fail(*errInvalidKey)
		return
	}
	raw, rerr := s.readBody(w, r)
	if rerr != nil {
		fail(*rerr)
		return
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil || body == nil {
		fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "'body' must be a JSON object"})
		return
	}
	target, handler := "/v1/messages", s.handleMessages
	if call.model == "count-tokens" {
		target, handler = "/v1/messages/count_tokens", s.handleCountTokens
	} else {
		model, err := url.PathUnescape(call.model)
		if err != nil {
			fail(protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "The model name is malformed"})
			return
		}
		body["model"], _ = json.Marshal(model)
		if call.method == "streamRawPredict" {
			body["stream"] = json.RawMessage("true")
		}
	}
	plain, _ := withPath(r, target)
	delete(body, "anthropic_version") // names the Vertex revision, not the API's
	plain.Header.Del("Anthropic-Version")
	var betas []string
	if json.Unmarshal(body["anthropic_beta"], &betas) == nil && len(betas) > 0 {
		plain.Header.Add("Anthropic-Beta", strings.Join(betas, ","))
	}
	delete(body, "anthropic_beta")
	out, err := json.Marshal(body)
	if err != nil {
		fail(protocol.RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"})
		return
	}
	plain.Body = io.NopCloser(bytes.NewReader(out))
	plain.ContentLength = int64(len(out))
	plain.Header.Del("Content-Encoding") // readBody already decoded it
	handler(w, plain)
}

// withPath returns a copy of r for another escaped path.
func withPath(r *http.Request, escaped string) (*http.Request, bool) {
	decoded, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, false
	}
	out := r.Clone(r.Context())
	out.URL.Path, out.URL.RawPath = decoded, escaped
	return out, true
}
