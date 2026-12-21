package bifrost

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bifrostcore "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
)

const maxRequestBodyBytes = 32 << 20 // 32 MiB

// quietLogger implements schemas.Logger silently so embedded Bifrost never
// leaks credentials or request payloads to stdout/stderr or calls os.Exit.
type quietLogger struct {
	level atomic.Value
}

func newQuietLogger() *quietLogger {
	l := &quietLogger{}
	l.level.Store(schemas.LogLevelError)
	return l
}

func (l *quietLogger) Debug(string, ...any)                   {}
func (l *quietLogger) Info(string, ...any)                    {}
func (l *quietLogger) Warn(string, ...any)                    {}
func (l *quietLogger) Error(string, ...any)                   {}
func (l *quietLogger) Fatal(string, ...any)                   {}
func (l *quietLogger) SetLevel(level schemas.LogLevel)        { l.level.Store(level) }
func (l *quietLogger) SetOutputType(schemas.LoggerOutputType) {}
func (l *quietLogger) LogHTTPRequest(schemas.LogLevel, string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

// embeddedService supervises an in-process Bifrost SDK client and its HTTP API.
type embeddedService struct {
	client     *bifrostcore.Bifrost
	account    *fileAccount
	listenAddr string
	basePath   string
	rootPath   string
	apiKey     string

	mu              sync.Mutex
	server          *http.Server
	shuttingDown    bool
	srvShutdownOnce sync.Once
	srvShutdownDone chan struct{}
	srvShutdownErr  error

	clientShutdownOnce sync.Once
}

// buildSDKService loads the Bifrost JSON configuration, initializes the pure-Go
// Bifrost SDK client, and prepares the in-process HTTP server.
func buildSDKService(s Settings) (service, error) {
	listenAddr, basePath, rootPath, hostname, err := parseEndpointSettings(s.BaseURL)
	if err != nil {
		return nil, err
	}
	apiKey := strings.TrimSpace(s.APIKey)
	if apiKey == "" && !isLoopbackHost(hostname) {
		return nil, fmt.Errorf("bifrost: 'api_key' is required when 'config_path' is set with a non-loopback 'base_url'")
	}
	acc, err := loadAccount(s.ConfigPath)
	if err != nil {
		return nil, err
	}
	client, err := bifrostcore.Init(context.Background(), schemas.BifrostConfig{
		Account:            acc,
		Logger:             newQuietLogger(),
		InitialPoolSize:    acc.initialPoolSize,
		DropExcessRequests: acc.dropExcessRequests,
	})
	if err != nil {
		return nil, fmt.Errorf("bifrost: could not build embedded service: %w", err)
	}
	return &embeddedService{
		client:          client,
		account:         acc,
		listenAddr:      listenAddr,
		basePath:        basePath,
		rootPath:        rootPath,
		apiKey:          apiKey,
		srvShutdownDone: make(chan struct{}),
	}, nil
}

func parseEndpointSettings(baseURL string) (listenAddr, basePath, rootPath, hostname string, err error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return "", "", "", "", fmt.Errorf("bifrost: could not build embedded service: invalid base_url")
	}
	if u.Scheme != "http" {
		return "", "", "", "", fmt.Errorf("bifrost: 'base_url' must use http:// in embedded mode ('config_path' set)")
	}
	hostname = u.Hostname()
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(hostname, "80")
	}
	basePath = strings.TrimRight(u.Path, "/")
	rootPath = strings.TrimSuffix(basePath, "/v1")
	return host, basePath, rootPath, hostname, nil
}

// Run binds the TCP listener synchronously and serves until ctx is canceled or
// Shutdown is called.
func (s *embeddedService) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		s.shutdownClient()
		return err
	}

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		s.shutdownClient()
		return nil
	}
	s.mu.Unlock()

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.listenAddr)
	if err != nil {
		s.shutdownClient()
		return fmt.Errorf("bifrost: listen %s: %w", s.listenAddr, err)
	}

	srv := &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		_ = ln.Close()
		s.shutdownClient()
		return nil
	}
	s.server = srv
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.server == srv {
			s.server = nil
		}
		s.mu.Unlock()
	}()

	serveDone := make(chan struct{})
	defer close(serveDone)

	go func() {
		select {
		case <-ctx.Done():
			// Exceed net/http's 5s StateNew idle grace window so a spare dialed
			// connection does not force a spurious deadline error during shutdown.
			shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = s.shutdownServer(shutCtx)
		case <-serveDone:
		}
	}()

	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		// Wait for in-flight HTTP handlers to finish draining before shutting
		// down the underlying Bifrost SDK worker pool.
		_ = s.shutdownServer(context.Background())
		s.shutdownClient()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return nil
	}

	s.shutdownClient()
	return err
}

// isRunning reports whether the embedded HTTP server is active and not shutting down.
func (s *embeddedService) isRunning() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.server != nil && !s.shuttingDown
}

// Shutdown gracefully drains the HTTP server and shuts down the Bifrost client
// exactly once.
func (s *embeddedService) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	s.shuttingDown = true
	srv := s.server
	s.mu.Unlock()

	var err error
	if srv != nil {
		err = s.shutdownServer(ctx)
	}
	s.shutdownClient()
	return err
}

func (s *embeddedService) shutdownServer(ctx context.Context) error {
	s.mu.Lock()
	srv := s.server
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	s.srvShutdownOnce.Do(func() {
		defer close(s.srvShutdownDone)
		s.srvShutdownErr = srv.Shutdown(ctx)
	})
	<-s.srvShutdownDone
	return s.srvShutdownErr
}

func (s *embeddedService) shutdownClient() {
	s.clientShutdownOnce.Do(func() {
		if s.client != nil {
			s.client.Shutdown()
		}
	})
}

func (s *embeddedService) routes() http.Handler {
	mux := http.NewServeMux()

	register := func(path string, isAnthropic bool, handler http.HandlerFunc) {
		mux.Handle(path, s.authMiddleware(isAnthropic, handler))
	}

	register(s.basePath+"/models", false, s.handleModels)
	register(s.basePath+"/chat/completions", false, s.handleChatCompletions)
	register(s.basePath+"/responses", false, s.handleResponses)

	messagesPath := s.basePath + "/messages"
	anthropicPath := s.rootPath + "/anthropic/v1/messages"
	register(messagesPath, true, s.handleAnthropicMessages)
	if anthropicPath != messagesPath {
		register(anthropicPath, true, s.handleAnthropicMessages)
	}

	return mux
}

func (s *embeddedService) authMiddleware(isAnthropic bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.apiKey != "" && !s.isAuthorized(r) {
			if isAnthropic {
				writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "invalid API key")
			} else {
				writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "invalid API key")
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *embeddedService) isAuthorized(r *http.Request) bool {
	if auth := r.Header.Get("Authorization"); len(auth) > len("Bearer ") && strings.EqualFold(auth[:7], "Bearer ") {
		if constantTimeEqual(auth[7:], s.apiKey) {
			return true
		}
	}
	if key := r.Header.Get("x-api-key"); key != "" && constantTimeEqual(key, s.apiKey) {
		return true
	}
	if key := r.Header.Get("x-goog-api-key"); key != "" && constantTimeEqual(key, s.apiKey) {
		return true
	}
	return false
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *embeddedService) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "method not allowed")
		return
	}

	bctx, cancel := schemas.NewBifrostContextWithCancel(r.Context())
	defer cancel()
	bctx.SetValue(schemas.BifrostContextKeyIntegrationType, "openai")

	resp, bErr := s.client.ListAllModels(bctx, &schemas.BifrostListModelsRequest{})
	if bErr != nil {
		writeBifrostOpenAIError(w, bErr)
		return
	}

	out := openai.ToOpenAIListModelsResponse(resp)
	if out == nil {
		out = &openai.OpenAIListModelsResponse{Data: []openai.OpenAIModel{}}
	}
	out.Object = "list"
	if out.Data == nil {
		out.Data = []openai.OpenAIModel{}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *embeddedService) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "method not allowed")
		return
	}

	body, ok := readRequestBody(w, r, false)
	if !ok {
		return
	}

	var req openai.OpenAIChatRequest
	if err := schemas.Unmarshal(body, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "invalid JSON request body")
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "model is required")
		return
	}

	bctx, cancel := schemas.NewBifrostContextWithCancel(r.Context())
	defer cancel()
	bctx.SetValue(schemas.BifrostContextKeyIntegrationType, "openai")

	bifrostReq := req.ToBifrostChatRequest(bctx)
	if bifrostReq == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "could not convert chat completion request")
		return
	}
	if err := s.resolveDefaultProvider(&bifrostReq.Provider); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_model", err.Error())
		return
	}

	if !req.IsStreamingRequested() {
		resp, bErr := s.client.ChatCompletionRequest(bctx, bifrostReq)
		if bErr != nil {
			writeBifrostOpenAIError(w, bErr)
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	ch, bErr := s.client.ChatCompletionStreamRequest(bctx, bifrostReq)
	if bErr != nil {
		writeBifrostOpenAIError(w, bErr)
		return
	}

	flusher := startSSE(w)
	for chunk := range ch {
		if chunk == nil {
			continue
		}
		if chunk.BifrostError != nil {
			if payload, err := schemas.Marshal(openAIErrorFromBifrost(chunk.BifrostError)); err == nil {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
				flush(flusher)
			}
			return
		}
		if chunk.BifrostChatResponse != nil {
			payload, err := schemas.Marshal(chunk.BifrostChatResponse)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
				return
			}
			flush(flusher)
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	flush(flusher)
}

func (s *embeddedService) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "method not allowed")
		return
	}

	body, ok := readRequestBody(w, r, false)
	if !ok {
		return
	}

	var req openai.OpenAIResponsesRequest
	if err := schemas.Unmarshal(body, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "invalid JSON request body")
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "model is required")
		return
	}

	bctx, cancel := schemas.NewBifrostContextWithCancel(r.Context())
	defer cancel()
	bctx.SetValue(schemas.BifrostContextKeyIntegrationType, "openai")

	bifrostReq := req.ToBifrostResponsesRequest(bctx)
	if bifrostReq == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "could not convert responses request")
		return
	}
	if err := s.resolveDefaultProvider(&bifrostReq.Provider); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_model", err.Error())
		return
	}

	if !req.IsStreamingRequested() {
		resp, bErr := s.client.ResponsesRequest(bctx, bifrostReq)
		if bErr != nil {
			writeBifrostOpenAIError(w, bErr)
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	ch, bErr := s.client.ResponsesStreamRequest(bctx, bifrostReq)
	if bErr != nil {
		writeBifrostOpenAIError(w, bErr)
		return
	}

	flusher := startSSE(w)
	for chunk := range ch {
		if chunk == nil {
			continue
		}
		if chunk.BifrostError != nil {
			if payload, err := schemas.Marshal(openAIErrorFromBifrost(chunk.BifrostError)); err == nil {
				_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", payload)
				flush(flusher)
			}
			return
		}
		if chunk.BifrostResponsesStreamResponse != nil {
			ev := chunk.BifrostResponsesStreamResponse
			payload, err := schemas.Marshal(ev)
			if err != nil {
				continue
			}
			if ev.Type != "" {
				if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, payload); err != nil {
					return
				}
			} else {
				if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
					return
				}
			}
			flush(flusher)
		}
	}
}

func (s *embeddedService) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}

	body, ok := readRequestBody(w, r, true)
	if !ok {
		return
	}

	var req anthropic.AnthropicMessageRequest
	if err := schemas.Unmarshal(body, &req); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON request body")
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}

	bctx, cancel := schemas.NewBifrostContextWithCancel(r.Context())
	defer cancel()
	bctx.SetValue(schemas.BifrostContextKeyIntegrationType, "anthropic")

	bifrostReq := req.ToBifrostResponsesRequest(bctx)
	if bifrostReq == nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "could not convert messages request")
		return
	}
	if err := s.resolveDefaultProvider(&bifrostReq.Provider); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	if !req.IsStreamingRequested() {
		resp, bErr := s.client.ResponsesRequest(bctx, bifrostReq)
		if bErr != nil {
			writeBifrostAnthropicError(w, bErr)
			return
		}
		writeJSON(w, http.StatusOK, anthropic.ToAnthropicResponsesResponse(bctx, resp))
		return
	}

	ch, bErr := s.client.ResponsesStreamRequest(bctx, bifrostReq)
	if bErr != nil {
		writeBifrostAnthropicError(w, bErr)
		return
	}

	flusher := startSSE(w)
	for chunk := range ch {
		if chunk == nil {
			continue
		}
		if chunk.BifrostError != nil {
			if sse := anthropic.ToAnthropicResponsesStreamError(chunk.BifrostError); sse != "" {
				_, _ = io.WriteString(w, sse)
				flush(flusher)
			}
			return
		}
		if chunk.BifrostResponsesStreamResponse != nil {
			events := anthropic.ToAnthropicResponsesStreamResponse(bctx, chunk.BifrostResponsesStreamResponse)
			for _, ev := range events {
				if ev == nil {
					continue
				}
				payload, err := schemas.Marshal(ev)
				if err != nil {
					continue
				}
				if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, payload); err != nil {
					return
				}
				flush(flusher)
			}
			continue
		}
		if chunk.BifrostChatResponse != nil {
			if sse := anthropic.ToAnthropicChatStreamResponse(chunk.BifrostChatResponse); sse != "" {
				if _, err := io.WriteString(w, sse); err != nil {
					return
				}
				flush(flusher)
			}
		}
	}
}

func (s *embeddedService) resolveDefaultProvider(provider *schemas.ModelProvider) error {
	if *provider != "" {
		return nil
	}
	providers, err := s.account.GetConfiguredProviders()
	if err != nil {
		return err
	}
	if len(providers) == 1 {
		*provider = providers[0]
		return nil
	}
	return fmt.Errorf("model must include a configured provider prefix (e.g. provider/model)")
}

func readRequestBody(w http.ResponseWriter, r *http.Request, isAnthropic bool) ([]byte, bool) {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes+1))
	if err != nil {
		if isAnthropic {
			writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "could not read request body")
		} else {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "read_error", "could not read request body")
		}
		return nil, false
	}
	if int64(len(body)) > maxRequestBodyBytes {
		if isAnthropic {
			writeAnthropicError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		} else {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "request body too large")
		}
		return nil, false
	}
	return body, true
}

func startSSE(w http.ResponseWriter) http.Flusher {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	flush(flusher)
	return flusher
}

func flush(flusher http.Flusher) {
	if flusher != nil {
		flusher.Flush()
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := schemas.Marshal(v)
	if err != nil {
		data, err = json.Marshal(v)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"failed to encode response"}}`)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

type openAIErrorEnvelope struct {
	Error openAIErrorDetail `json:"error"`
}

type openAIErrorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
	Param   any    `json:"param,omitempty"`
}

func writeOpenAIError(w http.ResponseWriter, status int, errType, code, msg string) {
	writeJSON(w, status, openAIErrorEnvelope{
		Error: openAIErrorDetail{
			Message: msg,
			Type:    errType,
			Code:    code,
		},
	})
}

func openAIErrorFromBifrost(bErr *schemas.BifrostError) openAIErrorEnvelope {
	detail := openAIErrorDetail{
		Message: "upstream request failed",
		Type:    "api_error",
	}
	if bErr == nil {
		return openAIErrorEnvelope{Error: detail}
	}
	if msg := bErr.GetErrorString(); msg != "" {
		detail.Message = msg
	}
	if bErr.Error != nil {
		if bErr.Error.Type != nil && *bErr.Error.Type != "" {
			detail.Type = *bErr.Error.Type
		}
		if bErr.Error.Code != nil && *bErr.Error.Code != "" {
			detail.Code = *bErr.Error.Code
		}
		detail.Param = bErr.Error.Param
	} else if bErr.Type != nil && *bErr.Type != "" {
		detail.Type = *bErr.Type
	}
	return openAIErrorEnvelope{Error: detail}
}

func writeBifrostOpenAIError(w http.ResponseWriter, bErr *schemas.BifrostError) {
	writeJSON(w, bifrostErrorStatus(bErr), openAIErrorFromBifrost(bErr))
}

func writeAnthropicError(w http.ResponseWriter, status int, errType, msg string) {
	writeJSON(w, status, &anthropic.AnthropicMessageError{
		Type: "error",
		Error: anthropic.AnthropicMessageErrorStruct{
			Type:    errType,
			Message: msg,
		},
	})
}

func writeBifrostAnthropicError(w http.ResponseWriter, bErr *schemas.BifrostError) {
	anthErr := anthropic.ToAnthropicChatCompletionError(bErr)
	if anthErr == nil {
		writeAnthropicError(w, bifrostErrorStatus(bErr), "api_error", "upstream request failed")
		return
	}
	if anthErr.Error.Message == "" && bErr != nil {
		anthErr.Error.Message = bErr.GetErrorString()
	}
	writeJSON(w, bifrostErrorStatus(bErr), anthErr)
}

func bifrostErrorStatus(bErr *schemas.BifrostError) int {
	if bErr == nil {
		return http.StatusInternalServerError
	}
	if bErr.StatusCode != nil && *bErr.StatusCode >= 400 && *bErr.StatusCode < 600 {
		return *bErr.StatusCode
	}
	errType := ""
	if bErr.Type != nil {
		errType = *bErr.Type
	} else if bErr.Error != nil && bErr.Error.Type != nil {
		errType = *bErr.Error.Type
	}
	switch errType {
	case schemas.RequestTimedOut:
		return http.StatusGatewayTimeout
	case schemas.RequestDropped:
		return http.StatusTooManyRequests
	case schemas.ProviderConnectionFailed:
		return http.StatusBadGateway
	}
	if bErr.Error != nil && errors.Is(bErr.Error.Error, context.Canceled) {
		return http.StatusRequestTimeout
	}
	if !bErr.IsBifrostError {
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}
