package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/transport"
)

// Beyond generation, the router relays vendor APIs it does not interpret. It
// picks a provider, swaps credentials, rewrites the model name and copies
// bytes. There are two kinds, and only listed paths are relayed:
//
//   - Model endpoints name a model, which selects the provider like a
//     generation does. They are always available.
//   - Account resources (files, batches, stored responses, ...) belong to an
//     upstream account, not to a model, and may hold other clients' data. A
//     provider serves them only with account_apis = true.

// ProviderHeader names the provider for a request that has no model.
const ProviderHeader = "X-Model-Router-Provider"

// modelEndpoint is one OpenAI-style POST endpoint with a model in its body.
type modelEndpoint struct {
	generates bool   // takes a generation slot
	dialect   string // required upstream dialect; empty accepts any OpenAI one
}

var modelEndpoints = map[string]modelEndpoint{
	"completions":          {generates: true},
	"images/generations":   {generates: true},
	"images/edits":         {generates: true},
	"images/variations":    {generates: true},
	"audio/speech":         {generates: true},
	"audio/transcriptions": {generates: true},
	"audio/translations":   {generates: true},
	"responses/compact":    {generates: true, dialect: config.DialectOpenAIResponses},
	"embeddings":           {},
	"moderations":          {},
	"rerank":               {},
	"reranking":            {},
}

// accountResources lists the first path segments of each vendor's account
// APIs. Administration (organization, projects, API keys) is left out.
var accountResources = map[transport.APIFamily][]string{
	transport.FamilyOpenAI: {
		"files", "uploads", "batches", "fine_tuning", "vector_stores", "conversations",
		"videos", "containers", "assistants", "threads", "evals", "skills",
		"realtime/client_secrets", "realtime/calls", "realtime/sessions", "realtime/transcription_sessions",
	},
	transport.FamilyGemini: {
		"files", "cachedContents", "batches", "operations", "fileSearchStores", "interactions",
	},
}

// geminiMediaResources take uploads and downloads outside the API version.
var geminiMediaPrefixes = []string{"/upload/v1beta/files", "/upload/v1beta/fileSearchStores/", "/download/v1beta/files/"}

// geminiModelMethods are relayed for the model in the path; true takes a
// generation slot. generateContent and countTokens have their own handlers.
var geminiModelMethods = map[string]bool{
	"embedContent": false, "batchEmbedContents": false, "asyncBatchEmbedContent": false,
	"countMessageTokens": false, "batchGenerateContent": false,
	"predict": true, "predictLongRunning": true, "generateAnswer": true,
}

// modelPaths are the body members that name a model across the relayed APIs.
// "*" steps through an array.
var modelPaths = [][]string{
	{"model"},
	{"requests", "*", "model"},           // Gemini batchEmbedContents
	{"requests", "*", "params", "model"}, // Anthropic message batches
	{"batch", "model"},                   // Gemini batchGenerateContent
	{"batch", "inputConfig", "requests", "requests", "*", "request", "model"},
	{"batch", "input_config", "requests", "requests", "*", "request", "model"},
	{"session", "model"}, // OpenAI realtime client secrets
}

func (s *Server) registerPassthroughRoutes() {
	both := func(p string, h http.HandlerFunc) {
		s.mux.HandleFunc("/v1/"+p, h)
		s.mux.HandleFunc("/"+p, h)
	}
	for name := range modelEndpoints {
		both(name, func(w http.ResponseWriter, r *http.Request) { s.handleModelEndpoint(w, r, name) })
	}
	for _, name := range accountResources[transport.FamilyOpenAI] {
		both(name, s.handleAccount)
		both(name+"/", s.handleAccount)
	}
	both("chat/completions/", s.handleAccount)
	for _, name := range accountResources[transport.FamilyGemini] {
		s.mux.HandleFunc("/v1beta/"+name, s.handleGeminiAccount)
		s.mux.HandleFunc("/v1beta/"+name+"/", s.handleGeminiAccount)
	}
	for _, prefix := range geminiMediaPrefixes {
		s.mux.HandleFunc(prefix, s.handleGeminiAccount)
	}
	both("realtime", s.handleRealtime)
	s.mux.HandleFunc("/ws/", s.handleGeminiLive)
}

// relay is one pass-through request being prepared.
type relay struct {
	s       *Server
	w       http.ResponseWriter
	r       *http.Request
	name    string // endpoint label for the journal
	ingress string // dialect of the error envelope
	family  transport.APIFamily
	start   time.Time
	wait    queueWait
	logged  bool // the rate-limited unsupported_endpoint line replaces the journal line
	snap    *router.Snapshot

	provider *config.Provider
	model    *config.Model // nil for account resources
	asked    string        // model name as the client wrote it
	dialect  string
	body     []byte
	stream   io.Reader // set instead of body for large opaque uploads
	mediaTyp string
}

// begin authenticates and bounds a relayed request. The returned function
// must be deferred with the final status.
func (s *Server) begin(w http.ResponseWriter, r *http.Request, name string, family transport.APIFamily) (*relay, func(*int), bool) {
	x := &relay{s: s, w: w, r: r, name: name, family: family, start: time.Now(), snap: s.reg.Current(),
		ingress: config.DialectOpenAIChat, mediaTyp: r.Header.Get("Content-Type")}
	switch family {
	case transport.FamilyAnthropic:
		x.ingress = config.DialectAnthropic
	case transport.FamilyGemini:
		x.ingress = config.DialectGemini
	}
	ctx, cancel := context.WithDeadline(r.Context(), x.start.Add(time.Duration(s.cfg.Retry.Deadline*float64(time.Second))))
	x.r = r.WithContext(ctx)
	finish := func(status *int) {
		cancel()
		if x.logged {
			return
		}
		logRouteDuration("passthrough endpoint="+name, *status, time.Since(x.start).Milliseconds(), x.wait)
	}
	return x, finish, s.authedQuery(r, family == transport.FamilyGemini)
}

func (x *relay) fail(rerr *protocol.RouterError) int {
	switch rerr.Code {
	case "account_api_unavailable", "unsupported_route", "model_not_found":
		x.s.logUnsupportedEndpoint(x.r, rerr.Status)
		x.logged = true
	}
	x.s.writeIngressError(x.w, x.ingress, *rerr)
	return rerr.Status
}

var (
	errInvalidKey       = &protocol.RouterError{Status: 401, Code: protocol.CodeUnauthorized, Msg: "Invalid API key"}
	errMethodNotAllowed = &protocol.RouterError{Status: 405, Code: protocol.CodeInvalidRequest, Msg: "Method not allowed"}
)

// readAdmitted reads the body, holding a generation slot when asked to. The
// returned release is never nil.
func (x *relay) readAdmitted(slot bool) (func(), *protocol.RouterError) {
	if !slot {
		body, rerr := x.s.readBody(x.w, x.r)
		x.body = body
		return func() {}, rerr
	}
	adm := x.s.acquireGenerationAndReadBody(x.r.Context(), x.w, x.r)
	x.wait, x.body = adm.wait, adm.body
	release := adm.release
	if release == nil {
		release = func() {}
	}
	if adm.err != nil {
		x.s.recordGenerationReject(x.r, x.ingress, x.asked, adm, x.start)
	}
	return release, adm.err
}

// handleModelEndpoint relays one OpenAI-style endpoint to the provider of the
// model it names. The model may sit in a JSON body or a multipart form.
func (s *Server) handleModelEndpoint(w http.ResponseWriter, r *http.Request, name string) {
	endpoint := modelEndpoints[name]
	status := 0
	x, finish, authed := s.begin(w, r, name, transport.FamilyOpenAI)
	defer finish(&status)
	if r.Method != http.MethodPost {
		status = x.fail(errMethodNotAllowed)
		return
	}
	if !authed {
		status = x.fail(errInvalidKey)
		return
	}
	release, rerr := x.readAdmitted(endpoint.generates)
	defer release()
	if rerr != nil {
		status = x.fail(rerr)
		return
	}
	if x.asked, rerr = bodyModel(x.body, x.mediaTyp); rerr != nil {
		status = x.fail(rerr)
		return
	}
	if x.asked == "" {
		// Moderations and images have a vendor default model, so there is
		// nothing to route by except the provider itself.
		if rerr = x.chooseAccount(); rerr != nil && rerr.Code == "account_api_unavailable" {
			rerr = &protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "A model ID is required"}
		}
	} else {
		rerr = x.routeModel(x.asked, endpoint.dialect)
	}
	if rerr != nil {
		status = x.fail(rerr)
		return
	}
	target, rerr := transport.FamilyURL(x.provider, x.dialect, name)
	if rerr != nil {
		status = x.fail(rerr)
		return
	}
	status = x.send(target)
}

// handleGeminiMethod relays models/{name}:{method} calls other than
// generation and counting.
func (s *Server) handleGeminiMethod(w http.ResponseWriter, r *http.Request, call geminiCall) {
	status := 0
	x, finish, authed := s.begin(w, r, call.method, transport.FamilyGemini)
	defer finish(&status)
	if !authed {
		status = x.fail(errInvalidKey)
		return
	}
	x.asked = call.name
	release, rerr := x.readAdmitted(geminiModelMethods[call.method])
	defer release()
	if rerr == nil {
		rerr = x.routeModel(call.name, config.DialectGemini)
	}
	if rerr != nil {
		status = x.fail(rerr)
		return
	}
	target, rerr := transport.GeminiMethodURL(x.provider, x.model.Upstream, call.method, "")
	if rerr != nil {
		status = x.fail(rerr)
		return
	}
	status = x.send(target)
}

// handleGeminiAccount relays Gemini resources and the Interactions API.
// Creating an interaction with a model is an ordinary model call.
func (s *Server) handleGeminiAccount(w http.ResponseWriter, r *http.Request) {
	if p := strings.TrimRight(r.URL.Path, "/"); p == "/v1beta/interactions" && r.Method == http.MethodPost {
		s.handleInteraction(w, r)
		return
	}
	s.relayAccount(w, r, transport.FamilyGemini)
}

func (s *Server) handleInteraction(w http.ResponseWriter, r *http.Request) {
	status := 0
	x, finish, authed := s.begin(w, r, "interactions", transport.FamilyGemini)
	defer finish(&status)
	if !authed {
		status = x.fail(errInvalidKey)
		return
	}
	release, rerr := x.readAdmitted(true)
	defer release()
	if rerr == nil {
		x.asked, rerr = bodyModel(x.body, "application/json")
	}
	if rerr == nil {
		if x.asked == "" { // an agent run
			rerr = x.chooseAccount()
		} else {
			rerr = x.routeModel(strings.TrimPrefix(x.asked, "models/"), config.DialectGemini)
		}
	}
	if rerr != nil {
		status = x.fail(rerr)
		return
	}
	target, rerr := transport.FamilyURL(x.provider, config.DialectGemini, "interactions")
	if rerr != nil {
		status = x.fail(rerr)
		return
	}
	status = x.send(target)
}

// handleAccount relays an OpenAI or Anthropic account resource. Both vendors
// use /v1/files and /v1/skills; Anthropic clients always send
// anthropic-version.
func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	family := transport.FamilyOpenAI
	first, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1"), "/"), "/")
	if (first == "files" || first == "skills") && r.Header.Get("Anthropic-Version") != "" {
		family = transport.FamilyAnthropic
	}
	s.relayAccount(w, r, family)
}

func (s *Server) relayAccount(w http.ResponseWriter, r *http.Request, family transport.APIFamily) {
	status := 0
	rest, ok := resourcePath(r.URL.EscapedPath())
	label, _, _ := strings.Cut(rest, "/")
	x, finish, authed := s.begin(w, r, label, family)
	defer finish(&status)
	if !authed {
		status = x.fail(errInvalidKey)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodPatch, http.MethodPut:
	default:
		status = x.fail(errMethodNotAllowed)
		return
	}
	if !ok {
		status = x.fail(&protocol.RouterError{Status: 404, Code: "unknown_route", Msg: "Unknown route"})
		return
	}
	var rerr *protocol.RouterError
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		if isJSONType(x.mediaTyp) {
			x.body, rerr = s.readBody(w, x.r)
		} else if r.ContentLength != 0 {
			// Uploads can exceed any sensible buffer: stream them once.
			x.stream = r.Body
		}
	}
	if rerr == nil {
		rerr = x.chooseAccount()
	}
	var target string
	if rerr == nil {
		target, rerr = transport.FamilyURL(x.provider, x.dialect, rest)
	}
	if rerr != nil {
		status = x.fail(rerr)
		return
	}
	status = x.send(target)
}

// resourcePath returns the escaped path below the API version. Gemini media
// paths keep their upload/ or download/ prefix. Dot segments and encoded
// separators are refused so a client cannot leave the listed resources.
func resourcePath(escaped string) (string, bool) {
	rest := strings.TrimPrefix(escaped, "/")
	for _, prefix := range []string{"v1beta/", "v1/"} {
		if after, ok := strings.CutPrefix(rest, prefix); ok {
			rest = after
			break
		}
	}
	for _, media := range []string{"upload/", "download/"} {
		if after, ok := strings.CutPrefix(rest, media+"v1beta/"); ok {
			rest = media + after
		}
	}
	for _, segment := range strings.Split(strings.TrimSuffix(rest, "/"), "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\\x00") {
			return "", false
		}
	}
	return rest, true
}

// routeModel resolves a model to its provider like a generation would and
// requires that the provider speaks the endpoint's API.
func (x *relay) routeModel(name, dialect string) *protocol.RouterError {
	noStream := false
	model, prov, dec, rerr := resolveRequestRoute(x.snap, router.RouteRequest{
		Ingress: x.ingress, Model: name, Headers: x.r.Header, Body: jsonOnly(x.body, x.mediaTyp), Stream: &noStream})
	if rerr != nil {
		return rerr
	}
	applyRouteHeader(x.w, dec)
	x.model, x.provider = model, prov
	if dialect != "" && prov.SupportsDialect(dialect) {
		x.dialect = dialect
		return nil
	}
	if dialect == "" {
		var ok bool
		if x.dialect, ok = transport.FamilyDialect(prov, x.family); ok {
			return nil
		}
	}
	return &protocol.RouterError{Status: 400, Code: "unsupported_route",
		Msg: "The provider of this model does not offer this API. The router relays it unchanged and cannot translate it to another vendor."}
}

// chooseAccount picks the provider of an account resource: the one named by
// the provider header, the one serving the model in the body, or the only
// one that opted in.
func (x *relay) chooseAccount() *protocol.RouterError {
	eligible := func(p *config.Provider) bool {
		if p == nil || !p.AccountAPIs {
			return false
		}
		dialect, ok := transport.FamilyDialect(p, x.family)
		if ok {
			x.provider, x.dialect = p, dialect
		}
		return ok
	}
	if name := strings.TrimSpace(x.r.Header.Get(ProviderHeader)); name != "" {
		if p, _ := x.snap.Provider(name); eligible(p) {
			return nil
		}
		return &protocol.RouterError{Status: 404, Code: "account_api_unavailable",
			Msg: "The provider named by " + ProviderHeader + " does not offer this API through the router"}
	}
	for _, name := range bodyModels(x.body) {
		if _, p, rerr := resolveSnapshotModel(x.snap, x.ingress, strings.TrimPrefix(name, "models/")); rerr == nil && eligible(p) {
			return nil
		}
	}
	found := 0
	for _, name := range x.snap.ProviderNames() {
		if p, _ := x.snap.Provider(name); eligible(p) {
			found++
		}
	}
	switch found {
	case 1:
		return nil
	case 0:
		return &protocol.RouterError{Status: 404, Code: "account_api_unavailable",
			Msg: "No provider offers this API through the router. Set account_apis = true on the provider that should."}
	}
	return &protocol.RouterError{Status: 400, Code: "provider_required",
		Msg: "Several providers offer this API. Name one with the " + ProviderHeader + " header."}
}

// send forwards the prepared request and relays the answer.
func (x *relay) send(target string) int {
	if rerr := x.rewriteModels(); rerr != nil {
		return x.fail(rerr)
	}
	query := x.r.URL.Query()
	query.Del("key") // a client credential, never an upstream one
	if encoded := query.Encode(); encoded != "" {
		target += "?" + encoded
	}
	headers := transport.OutboundHeaders(x.r.Header, x.provider, x.dialect, x.dialect, "", false)
	delete(headers, "Content-Type")
	if x.mediaTyp != "" && (x.stream != nil || len(x.body) > 0) {
		headers["Content-Type"] = x.mediaTyp
	}
	if encoding := x.r.Header.Get("Content-Encoding"); encoding != "" && x.stream != nil {
		headers["Content-Encoding"] = encoding // buffered bodies are already decoded
	}
	w, r, status := x.w, x.r, 0
	if x.model != nil && x.s.tel != nil {
		var finish func(int)
		w, r, finish = x.s.beginTelemetry(w, r, x.ingress, x.dialect, telemetryModelID(x.model), x.asked, x.provider, false, "", "", x.start)
		defer func() { finish(status) }()
	}
	res, rerr := x.s.up.Forward(r.Context(), x.provider, x.s.cfg.Retry, transport.ForwardRequest{
		Method: r.Method, URL: target, Headers: headers, Body: x.body, Stream: x.stream, Length: r.ContentLength})
	if rerr != nil {
		x.s.writeIngressError(w, x.ingress, *rerr)
		status = rerr.Status
		return status
	}
	defer res.Body.Close()
	status = x.s.relayResponse(w, res)
	return status
}

// relayResponse copies an upstream response of any status and type, flushing
// as it arrives so event streams and audio stay live.
func (s *Server) relayResponse(w http.ResponseWriter, res *http.Response) int {
	for name, value := range filteredResponseHeaders(res.Header) {
		w.Header().Set(name, value)
	}
	timeout := time.Duration(s.cfg.Server.WriteTimeout * float64(time.Second))
	rc := http.NewResponseController(w)
	if timeout > 0 {
		defer rc.SetWriteDeadline(time.Time{})
		rc.SetWriteDeadline(time.Now().Add(timeout))
	}
	w.WriteHeader(res.StatusCode)
	dw := &deadlineWriter{w: w, rc: rc, timeout: timeout}
	buf := make([]byte, 32*1024)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			if _, werr := dw.Write(buf[:n]); werr != nil {
				return res.StatusCode
			}
			_ = rc.Flush()
		}
		if errors.Is(err, io.EOF) {
			return res.StatusCode
		}
		if err != nil {
			// The status is already sent; break the connection so the
			// client does not take a truncated body for a complete one.
			log.Printf("passthrough upstream body ended early")
			panic(http.ErrAbortHandler)
		}
	}
}

// --- model names inside bodies ---

func isJSONType(contentType string) bool {
	if contentType == "" {
		return true
	}
	media, _, err := mime.ParseMediaType(contentType)
	return err == nil && (media == "application/json" || strings.HasSuffix(media, "+json"))
}

func jsonOnly(body []byte, contentType string) []byte {
	if isJSONType(contentType) {
		return body
	}
	return []byte("{}")
}

// bodyModel returns the model named by a JSON or multipart body, or "".
func bodyModel(body []byte, contentType string) (string, *protocol.RouterError) {
	bad := func(msg string) (string, *protocol.RouterError) {
		return "", &protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: msg}
	}
	if boundary, ok := multipartBoundary(contentType); ok {
		name := ""
		_, err := mapMultipartModel(body, boundary, func(model string) string { name = model; return model })
		if err != nil {
			return bad("The multipart body is malformed")
		}
		return name, nil
	}
	if !isJSONType(contentType) {
		return bad("The body must be JSON or multipart/form-data")
	}
	var probe struct {
		Model json.RawMessage `json:"model"`
	}
	if len(body) == 0 || json.Unmarshal(body, &probe) != nil {
		return bad("'body' must be a JSON object")
	}
	name := ""
	if len(probe.Model) > 0 && string(probe.Model) != "null" && json.Unmarshal(probe.Model, &name) != nil {
		return bad("'model' must be a string")
	}
	return name, nil
}

// bodyModels lists every model named by a JSON body.
func bodyModels(body []byte) []string {
	var names []string
	for _, p := range modelPaths {
		mapJSONStrings(body, p, func(name string) string { names = append(names, name); return name })
	}
	return names
}

// rewriteModels replaces public model names with upstream ones. For a routed
// request that is the model asked for; for an account resource it is every
// name that the chosen provider serves.
func (x *relay) rewriteModels() *protocol.RouterError {
	upstream := func(name string) string {
		bare := strings.TrimPrefix(name, "models/")
		target := ""
		if x.model != nil {
			if bare == strings.TrimPrefix(x.asked, "models/") {
				target = x.model.Upstream
			}
		} else if m, p, rerr := resolveSnapshotModel(x.snap, x.ingress, bare); rerr == nil && p.Name == x.provider.Name {
			target = m.Upstream
		}
		if target == "" {
			return name
		}
		if bare != name {
			return geminiModelResource(target)
		}
		return target
	}
	if x.stream != nil || len(x.body) == 0 {
		return nil
	}
	if boundary, ok := multipartBoundary(x.mediaTyp); ok {
		body, err := mapMultipartModel(x.body, boundary, upstream)
		if err != nil {
			return &protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest, Msg: "The multipart body is malformed"}
		}
		x.body = body
		return nil
	}
	for _, p := range modelPaths {
		x.body = mapJSONStrings(x.body, p, upstream)
	}
	return nil
}

// mapJSONStrings applies fn to the string at path. Everything else keeps its
// exact bytes; a body without the path comes back unchanged.
func mapJSONStrings(raw json.RawMessage, path []string, fn func(string) string) json.RawMessage {
	if len(path) == 0 {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return raw
		}
		mapped := fn(value)
		if mapped == value {
			return raw
		}
		out, _ := json.Marshal(mapped)
		return out
	}
	if path[0] == "*" {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return raw
		}
		changed := false
		for i, item := range items {
			mapped := mapJSONStrings(item, path[1:], fn)
			changed = changed || !bytes.Equal(mapped, item)
			items[i] = mapped
		}
		if !changed {
			return raw
		}
		out, _ := json.Marshal(items)
		return out
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj[path[0]] == nil {
		return raw
	}
	mapped := mapJSONStrings(obj[path[0]], path[1:], fn)
	if bytes.Equal(mapped, obj[path[0]]) {
		return raw
	}
	obj[path[0]] = mapped
	out, _ := json.Marshal(obj)
	return out
}

func multipartBoundary(contentType string) (string, bool) {
	media, params, err := mime.ParseMediaType(contentType)
	return params["boundary"], err == nil && media == "multipart/form-data" && params["boundary"] != ""
}

// mapMultipartModel applies fn to the "model" field of a form. The body is
// only rebuilt when the name changes.
func mapMultipartModel(body []byte, boundary string, fn func(string) string) ([]byte, error) {
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var out bytes.Buffer
	writer := multipart.NewWriter(&out)
	if err := writer.SetBoundary(boundary); err != nil {
		return nil, err
	}
	changed := false
	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(part)
		if err != nil {
			return nil, err
		}
		if part.FormName() == "model" && part.FileName() == "" {
			mapped := fn(string(data))
			changed = changed || mapped != string(data)
			data = []byte(mapped)
		}
		dst, err := writer.CreatePart(part.Header)
		if err != nil {
			return nil, err
		}
		if _, err := dst.Write(data); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	if !changed {
		return body, nil
	}
	return out.Bytes(), nil
}

// --- WebSockets ---

// realtimeKeyProtocol carries the API key of browser clients, which cannot
// set headers on a WebSocket.
const realtimeKeyProtocol = "openai-insecure-api-key."

// handleRealtime joins a client to the OpenAI Realtime API of the provider
// that serves ?model=.
func (s *Server) handleRealtime(w http.ResponseWriter, r *http.Request) {
	protocols, key := splitRealtimeProtocols(r.Header.Values("Sec-Websocket-Protocol"))
	if key != "" && r.Header.Get("Authorization") == "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if len(protocols) > 0 {
		r.Header.Set("Sec-Websocket-Protocol", strings.Join(protocols, ", "))
	} else {
		r.Header.Del("Sec-Websocket-Protocol")
	}
	s.relayWebSocket(w, r, "realtime", transport.FamilyOpenAI, func(x *relay) (string, *protocol.RouterError) {
		query := r.URL.Query()
		if x.asked = query.Get("model"); x.asked == "" {
			if rerr := x.chooseAccount(); rerr != nil {
				return "", rerr
			}
		} else {
			if rerr := x.routeModel(x.asked, ""); rerr != nil {
				return "", rerr
			}
			query.Set("model", x.model.Upstream)
		}
		target, rerr := transport.FamilyURL(x.provider, x.dialect, "realtime")
		return target + "?" + query.Encode(), rerr
	})
}

func splitRealtimeProtocols(values []string) (kept []string, key string) {
	for _, value := range values {
		for _, name := range strings.Split(value, ",") {
			name = strings.TrimSpace(name)
			if rest, ok := strings.CutPrefix(name, realtimeKeyProtocol); ok {
				key = rest
			} else if name != "" {
				kept = append(kept, name)
			}
		}
	}
	return kept, key
}

// handleGeminiLive joins a client to the Gemini Live API. The model is in the
// first frame, which the router does not read, so the provider is chosen like
// an account resource and the frame must name the upstream model.
func (s *Server) handleGeminiLive(w http.ResponseWriter, r *http.Request) {
	service := path.Base(r.URL.Path)
	if !strings.HasPrefix(service, "google.ai.generativelanguage.") || !strings.Contains(service, ".GenerativeService.BidiGenerateContent") ||
		r.URL.Path != "/ws/"+service {
		s.handleNotFound(w, r)
		return
	}
	s.relayWebSocket(w, r, "live", transport.FamilyGemini, func(x *relay) (string, *protocol.RouterError) {
		if rerr := x.chooseAccount(); rerr != nil {
			return "", rerr
		}
		base, rerr := transport.FamilyURL(x.provider, x.dialect, "")
		if rerr != nil {
			return "", rerr
		}
		base = strings.TrimRight(base, "/")
		return base[:strings.LastIndex(base, "/")] + "/ws/" + service, nil
	})
}

// relayWebSocket authenticates, asks choose for the upstream URL and joins
// the two connections. A session outlives any request deadline and holds a
// connection but no generation slot.
func (s *Server) relayWebSocket(w http.ResponseWriter, r *http.Request, name string, family transport.APIFamily, choose func(*relay) (string, *protocol.RouterError)) {
	status := 0
	x, finish, authed := s.begin(w, r, name, family)
	defer finish(&status)
	if !authed {
		status = x.fail(errInvalidKey)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		status = x.fail(&protocol.RouterError{Status: 426, Code: protocol.CodeInvalidRequest, Msg: "This endpoint needs a WebSocket upgrade"})
		return
	}
	target, rerr := choose(x)
	if rerr != nil {
		status = x.fail(rerr)
		return
	}
	u, err := url.Parse(target)
	if err != nil {
		status = x.fail(&protocol.RouterError{Status: 500, Code: "internal", Msg: "invalid upstream URL"})
		return
	}
	headers := transport.OutboundHeaders(r.Header, x.provider, x.dialect, x.dialect, "", false)
	status = http.StatusSwitchingProtocols
	s.up.ProxyWebSocket(w, r, u, headers, func(w http.ResponseWriter) {
		status = x.fail(&protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamReset, Msg: "Upstream request failed"})
	})
}
