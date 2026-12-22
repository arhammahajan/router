// Telemetry hooks for every generation ingress: an opt-in, strictly
// metadata-only capture that records timings (routing, connect, TTFT, total),
// full token mix (input, cache read, cache write, output, reasoning),
// normalized error class, cost, and passive rate-limit headers into the
// unified SQLite telemetry store.
//
// The [telemetry] section is nil-gated: without it no Recorder exists, no
// writer is wrapped, no probe is attached, and the hot path is byte-identical.
// Recording is async and fail-open — errors never fail or stall a request.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/telemetry"
)

// Telemetry returns the server's active telemetry recorder, or nil when
// [telemetry] is unconfigured or failed to open.
func (s *Server) Telemetry() *telemetry.Recorder {
	if s == nil {
		return nil
	}
	return s.tel
}

// CloseTelemetry flushes pending telemetry records and closes the SQLite store.
func (s *Server) CloseTelemetry(ctx context.Context) {
	if s == nil || s.tel == nil {
		return
	}
	s.tel.Close(ctx)
	if st := s.tel.Store(); st != nil {
		_ = st.Close()
	}
}

// tokenUsage holds the normalized token mix extracted from any ingress dialect.
type tokenUsage struct {
	Input        int64 // total prompt/input tokens (including CacheRead)
	CacheRead    int64
	CacheWrite   int64
	CacheWrite1h int64 // subset of CacheWrite with 1-hour TTL (Anthropic ephemeral_1h_input_tokens)
	Output       int64
	Reasoning    int64
}

// telemetryModelID returns the actual upstream route model ID for a resolved
// route, falling back to the public route name when Upstream is unset.
func telemetryModelID(m *config.Model) string {
	if m == nil {
		return ""
	}
	if u := strings.TrimSpace(m.Upstream); u != "" {
		return u
	}
	return m.Name
}

type telemetryOverrideCtxKey struct{}

type endpointPathCtxKey struct{}

func withEndpointPath(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, endpointPathCtxKey{}, path)
}

func endpointPathFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	p, _ := ctx.Value(endpointPathCtxKey{}).(string)
	return p
}

// telemetryEndpointPath returns the key-free endpoint path for telemetry rows.
func telemetryEndpointPath(r *http.Request) string {
	if r == nil {
		return ""
	}
	if p := endpointPathFromContext(r.Context()); p != "" {
		return p
	}
	if r.URL == nil {
		return ""
	}
	if call, ok := parseCodeAssistPath(r.URL.EscapedPath()); ok {
		return "/v1internal:" + call.method
	}
	if strings.HasPrefix(r.URL.Path, "/ca/") {
		return normalizeUnsupportedPath(r.URL.EscapedPath())
	}
	return r.URL.Path
}

// telemetryOverride lets the fallback orchestrator update the final recorded
// target metadata (model, provider, upstream dialect, attempt count, fallback
// provenance, and final attempt probe) for the single final RequestRecord row
// written when finishTelemetry runs.
type telemetryOverride struct {
	mu            sync.Mutex
	hasTarget     bool
	model         string
	provider      string
	providerKind  string
	upstream      string
	attemptCount  int
	fallbackFrom  string
	fallbackChain string
	finalProbe    *telemetry.RequestProbe
	extraConnect  int64
	extraRetries  int
}

func telemetryOverrideFromContext(ctx context.Context) *telemetryOverride {
	if ctx == nil {
		return nil
	}
	o, _ := ctx.Value(telemetryOverrideCtxKey{}).(*telemetryOverride)
	return o
}

func (o *telemetryOverride) setFinal(model, prov, provKind, upstream string, attemptCount int, fallbackFrom, fallbackChain string, probe *telemetry.RequestProbe, extraConnect int64, extraRetries int) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.hasTarget = true
	o.model = model
	o.provider = prov
	o.providerKind = provKind
	o.upstream = upstream
	o.attemptCount = attemptCount
	o.fallbackFrom = fallbackFrom
	o.fallbackChain = fallbackChain
	o.finalProbe = probe
	o.extraConnect = extraConnect
	o.extraRetries = extraRetries
	o.mu.Unlock()
}

// beginTelemetry wraps the downstream writer and attaches a transport probe
// when [telemetry] is configured. Returns the wrapped writer, updated request
// (carrying the transport probe context), and finish closure called on exit.
func (s *Server) beginTelemetry(
	w http.ResponseWriter, r *http.Request,
	ingress, upstream string,
	model, requestedModel string,
	prov *config.Provider,
	wantStream bool, effort, serviceTier string,
	start time.Time,
) (http.ResponseWriter, *http.Request, func(status int)) {
	if s.tel == nil {
		return w, r, func(int) {}
	}
	routingMS := time.Since(start).Milliseconds()
	if routingMS < 0 {
		routingMS = 0
	}
	probe := &telemetry.RequestProbe{}
	override := &telemetryOverride{}
	ctx := telemetry.WithProbe(r.Context(), probe)
	ctx = context.WithValue(ctx, telemetryOverrideCtxKey{}, override)
	r = r.WithContext(ctx)

	rawKey := firstClientKey(r)
	keyID := config.KeyFingerprint(rawKey)
	keyLabel := config.MaskKeyHint(rawKey)
	if s.cfg != nil && s.cfg.Telemetry != nil {
		if lbl, ok := s.cfg.Telemetry.KeyLabels[keyID]; ok && lbl != "" {
			keyLabel = lbl
		}
	}
	clientName := telemetry.SanitizeClientName(r.Header.Get("User-Agent"))
	endpointPath := telemetryEndpointPath(r)
	provName, provKind := "", ""
	if prov != nil {
		provName = prov.Name
		provKind = prov.Kind
	}
	origRequestedModel := requestedModel
	if requestedModel == model {
		requestedModel = ""
	}

	capture := &responseCapture{
		ResponseWriter: w,
		start:          start,
		wantStream:     wantStream,
		probe:          probe,
	}
	return capture, r, func(status int) {
		durMS := time.Since(start).Milliseconds()
		if durMS < 0 {
			durMS = 0
		}
		usage := capture.usageFor(ingress)
		activeProbe := probe
		finalModel := model
		finalRequested := requestedModel
		finalProv := provName
		finalProvKind := provKind
		finalUpstream := upstream
		attemptCount := 1
		fallbackFrom := ""
		fallbackChain := ""
		var extraConnect int64
		var extraRetries int
		override.mu.Lock()
		if override.hasTarget {
			finalModel = override.model
			finalProv = override.provider
			finalProvKind = override.providerKind
			finalUpstream = override.upstream
			if override.attemptCount > 0 {
				attemptCount = override.attemptCount
			}
			fallbackFrom = override.fallbackFrom
			fallbackChain = override.fallbackChain
			if override.finalProbe != nil {
				activeProbe = override.finalProbe
			}
			extraConnect = override.extraConnect
			extraRetries = override.extraRetries
			if origRequestedModel != "" && origRequestedModel != finalModel {
				finalRequested = origRequestedModel
			} else {
				finalRequested = ""
			}
		}
		override.mu.Unlock()
		connectMS, retries, rl := activeProbe.Snapshot()
		if pu, ok := activeProbe.Usage(); ok {
			// Prefer authoritative decoded upstream usage when downstream bytes
			// omit usage (e.g. streaming Chat without stream_options.include_usage),
			// or when Chat wire format drops a cache_write split while reporting
			// identical totals. Never overwrite multi-round search aggregates.
			if usage == (tokenUsage{}) || (pu.CacheWrite > 0 && usage.CacheWrite == 0 && pu.Input+pu.CacheWrite == usage.Input && pu.Output+pu.Reasoning == usage.Output+usage.Reasoning) {
				usage = tokenUsage{
					Input:        pu.Input,
					CacheRead:    pu.CacheRead,
					CacheWrite:   pu.CacheWrite,
					CacheWrite1h: pu.CacheWrite1h,
					Output:       pu.Output,
					Reasoning:    pu.Reasoning,
				}
			}
		}
		connectMS += extraConnect
		retries += extraRetries
		if rl != nil {
			s.tel.ObserveRateLimit(*rl)
		}
		clientCanceled := r.Context().Err() == context.Canceled
		if status == 0 && clientCanceled {
			status = 499
		}
		errClass, errDetail := telemetry.ClassifyErrorDetailed(status, clientCanceled && status >= 400, activeProbe.UpstreamErrorClass(), activeProbe.RouterErrorCode())
		if activeProbe.IsStreamStalled() {
			errClass = telemetry.ErrClassStreamStalled
			errDetail = "Upstream stream stalled"
		}
		ttftMS := capture.ttftMS()
		if ttftMS > durMS {
			ttftMS = durMS
		}
		if connectMS > durMS {
			connectMS = durMS
		}
		paramsApplied, effectiveEffort := activeProbe.ParamsMeta()
		recordedEffort := strings.TrimSpace(effort)
		if effectiveEffort != "" {
			recordedEffort = effectiveEffort
		}
		promptCacheHint := activeProbe.PromptCacheHintValue()
		if promptCacheHint == "" {
			promptCacheHint = probe.PromptCacheHintValue()
		}
		var sessionKey, sessionSource string
		if s.cfg == nil || s.cfg.Telemetry == nil || s.cfg.Telemetry.ShouldRecordSessions() {
			sessionKey, sessionSource = activeProbe.SessionMeta()
			if sessionKey == "" {
				sessionKey, sessionSource = probe.SessionMeta()
			}
		}
		s.tel.Record(telemetry.RequestRecord{
			ID:                 telemetry.NewRequestID(start),
			TS:                 time.Now().UTC().UnixMilli(),
			Model:              finalModel,
			RequestedModel:     finalRequested,
			Provider:           finalProv,
			ProviderKind:       finalProvKind,
			AccountID:          finalProv,
			Ingress:            ingress,
			Upstream:           finalUpstream,
			Endpoint:           endpointPath,
			Transport:          "http",
			Stream:             wantStream,
			Status:             status,
			ErrorClass:         errClass,
			ErrorDetail:        errDetail,
			Retries:            retries,
			AttemptCount:       attemptCount,
			FallbackFrom:       fallbackFrom,
			FallbackChain:      fallbackChain,
			APIKeyID:           keyID,
			APIKeyLabel:        keyLabel,
			ClientName:         clientName,
			Effort:             recordedEffort,
			ServiceTier:        strings.TrimSpace(serviceTier),
			ParamsApplied:      paramsApplied,
			MatchedRule:        probe.MatchedRuleName(),
			PromptCacheHint:    promptCacheHint,
			SessionKey:         sessionKey,
			SessionSource:      sessionSource,
			RoutingMS:          routingMS,
			ConnectMS:          connectMS,
			TTFTMS:             ttftMS,
			DurationMS:         durMS,
			InputTokens:        usage.Input,
			CacheReadTokens:    usage.CacheRead,
			CacheWriteTokens:   usage.CacheWrite,
			CacheWrite1hTokens: usage.CacheWrite1h,
			OutputTokens:       usage.Output,
			ReasoningTokens:    usage.Reasoning,
		})
	}
}

func firstClientKey(r *http.Request) string {
	if r == nil {
		return ""
	}
	keys := clientKeys(r.Header)
	if len(keys) > 0 {
		return keys[0]
	}
	if qk := strings.TrimSpace(r.URL.Query().Get("key")); qk != "" {
		return qk
	}
	return ""
}

// extractRequestHints pulls non-sensitive metadata fields (effort, service_tier)
// from a parsed JSON request probe without touching prompts or messages.
func extractRequestHints(probe map[string]json.RawMessage, h http.Header) (effort, serviceTier string) {
	if v := strings.TrimSpace(h.Get("X-Model-Router-Reasoning-Effort")); v != "" {
		effort = v
	}
	if raw, ok := probe["reasoning_effort"]; ok && effort == "" {
		_ = json.Unmarshal(raw, &effort)
	}
	if raw, ok := probe["reasoning"]; ok && effort == "" {
		var rObj struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(raw, &rObj) == nil && rObj.Effort != "" {
			effort = rObj.Effort
		}
	}
	if raw, ok := probe["service_tier"]; ok {
		_ = json.Unmarshal(raw, &serviceTier)
	}
	return strings.TrimSpace(effort), strings.TrimSpace(serviceTier)
}

const (
	// telemetryHeadBytes retains the start of a stream so early frames like
	// Anthropic's message_start (carrying input & cache tokens) are never lost
	// on long generations.
	telemetryHeadBytes = 16 * 1024
	// telemetryTailBytes bounds the retained downstream tail where terminal
	// usage frames arrive.
	telemetryTailBytes = 128 * 1024
)

// responseUsageToTelemetry converts canonical protocol.ResponseUsage into
// telemetry.Usage using the exact same normalization rules as downstream
// byte extraction: Input includes CacheRead and excludes CacheWrite; Output
// excludes Reasoning.
func responseUsageToTelemetry(u protocol.ResponseUsage) telemetry.Usage {
	var in, cacheRead, cacheWrite, out, reasoning int64
	if u.Prompt != nil && *u.Prompt > 0 {
		in = int64(*u.Prompt)
	}
	if u.CacheRead != nil && *u.CacheRead > 0 {
		cacheRead = int64(*u.CacheRead)
	}
	if u.CacheCreation != nil && *u.CacheCreation > 0 {
		cacheWrite = int64(*u.CacheCreation)
	}
	if cacheWrite > 0 {
		if in >= cacheWrite {
			in -= cacheWrite
		} else {
			in = 0
		}
	}
	if u.Completion != nil && *u.Completion > 0 {
		out = int64(*u.Completion)
	}
	if u.Reasoning != nil && *u.Reasoning > 0 {
		reasoning = int64(*u.Reasoning)
	} else if u.Thoughts != nil && *u.Thoughts > 0 {
		reasoning = int64(*u.Thoughts)
	}
	if reasoning > 0 && out >= reasoning {
		out -= reasoning
	}
	return telemetry.Usage{
		Input:      in,
		CacheRead:  cacheRead,
		CacheWrite: cacheWrite,
		Output:     out,
		Reasoning:  reasoning,
	}
}

func observeStreamUsageProbe(probe *telemetry.RequestProbe, u protocol.ResponseUsage) {
	if probe == nil {
		return
	}
	probe.SetUsage(responseUsageToTelemetry(u))
}

type responseCapture struct {
	http.ResponseWriter
	start      time.Time
	wantStream bool
	probe      *telemetry.RequestProbe

	mu         sync.Mutex
	head       []byte
	tail       []byte
	firstAt    time.Time
	statusCode int
}

func (c *responseCapture) WriteHeader(code int) {
	c.mu.Lock()
	if c.statusCode == 0 {
		c.statusCode = code
	}
	c.mu.Unlock()
	c.ResponseWriter.WriteHeader(code)
}

func (c *responseCapture) Write(p []byte) (int, error) {
	if len(p) > 0 {
		c.mu.Lock()
		if c.firstAt.IsZero() {
			// Record TTFT on the first non-whitespace payload chunk.
			if len(bytes.TrimSpace(p)) > 0 {
				c.firstAt = time.Now()
			}
		}
		c.keepLocked(p)
		c.mu.Unlock()
	}
	return c.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the underlying Flusher and deadlines.
func (c *responseCapture) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *responseCapture) ttftMS() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.firstAt.IsZero() {
		return 0
	}
	ms := c.firstAt.Sub(c.start).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func (c *responseCapture) keepLocked(p []byte) {
	if len(c.head) < telemetryHeadBytes {
		rem := telemetryHeadBytes - len(c.head)
		if len(p) < rem {
			rem = len(p)
		}
		c.head = append(c.head, p[:rem]...)
	}
	if len(p) >= telemetryTailBytes {
		c.tail = append(c.tail[:0], p[len(p)-telemetryTailBytes:]...)
		return
	}
	if len(c.tail)+len(p) > telemetryTailBytes {
		drop := len(c.tail) + len(p) - telemetryTailBytes
		copy(c.tail, c.tail[drop:])
		c.tail = c.tail[:len(c.tail)-drop]
	}
	c.tail = append(c.tail, p...)
}

func (c *responseCapture) usageFor(ingress string) tokenUsage {
	c.mu.Lock()
	head := append([]byte(nil), c.head...)
	tail := append([]byte(nil), c.tail...)
	c.mu.Unlock()

	switch ingress {
	case config.DialectAnthropic:
		return extractAnthropicUsage(head, tail)
	case config.DialectOpenAIResponses:
		return extractResponsesUsage(tail)
	case config.DialectGemini:
		return extractGeminiUsage(tail)
	default:
		return extractChatUsage(tail)
	}
}

// --- Anthropic usage extraction ---

type anthropicCacheCreation struct {
	Ephemeral5mInputTokens float64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens float64 `json:"ephemeral_1h_input_tokens"`
}

type anthropicUsage struct {
	InputTokens              float64                 `json:"input_tokens"`
	OutputTokens             float64                 `json:"output_tokens"`
	CacheReadInputTokens     float64                 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens float64                 `json:"cache_creation_input_tokens"`
	CacheCreation            *anthropicCacheCreation `json:"cache_creation"`
}

type anthropicEvent struct {
	Type    string          `json:"type"`
	Usage   *anthropicUsage `json:"usage"`
	Message *struct {
		Usage *anthropicUsage `json:"usage"`
	} `json:"message"`
}

type anthropicUsageEnvelope struct {
	Usage *anthropicUsage `json:"usage"`
}

func extractAnthropicUsage(head, tail []byte) tokenUsage {
	trimmedTail := bytes.TrimSpace(tail)
	trimmedHead := bytes.TrimSpace(head)
	if len(trimmedTail) == 0 {
		return tokenUsage{}
	}
	if isSSE(trimmedTail) || isSSE(trimmedHead) {
		var uncachedIn, cacheRead, cacheWrite, cacheWrite1h, out int64
		applyUsage := func(u *anthropicUsage) {
			if u == nil {
				return
			}
			if v := clampTokens(u.InputTokens); v > 0 {
				uncachedIn = v
			}
			if v := clampTokens(u.CacheReadInputTokens); v > 0 {
				cacheRead = v
			}
			if v := clampTokens(u.CacheCreationInputTokens); v > 0 {
				cacheWrite = v
			}
			if u.CacheCreation != nil {
				if v := clampTokens(u.CacheCreation.Ephemeral1hInputTokens); v > 0 {
					cacheWrite1h = v
				}
			}
			if v := clampTokens(u.OutputTokens); v > 0 {
				out = v
			}
		}
		scan := func(buf []byte) {
			for _, line := range bytes.Split(buf, []byte("\n")) {
				payload, ok := sseDataPayload(line)
				if !ok {
					continue
				}
				var event anthropicEvent
				if json.Unmarshal(payload, &event) != nil {
					continue
				}
				switch event.Type {
				case "message_start":
					if event.Message != nil {
						applyUsage(event.Message.Usage)
					}
					applyUsage(event.Usage)
				case "message_delta":
					applyUsage(event.Usage)
				}
			}
		}
		scan(trimmedHead)
		scan(trimmedTail)
		if cacheWrite1h > cacheWrite {
			cacheWrite1h = cacheWrite
		}
		// Normalize Input = total input including cache reads for cross-provider consistency.
		return tokenUsage{
			Input:        uncachedIn + cacheRead,
			CacheRead:    cacheRead,
			CacheWrite:   cacheWrite,
			CacheWrite1h: cacheWrite1h,
			Output:       out,
		}
	}
	var env anthropicUsageEnvelope
	if json.Unmarshal(trimmedTail, &env) != nil || env.Usage == nil {
		return tokenUsage{}
	}
	uncached := clampTokens(env.Usage.InputTokens)
	cacheRead := clampTokens(env.Usage.CacheReadInputTokens)
	cacheWrite := clampTokens(env.Usage.CacheCreationInputTokens)
	var cacheWrite1h int64
	if env.Usage.CacheCreation != nil {
		cacheWrite1h = clampTokens(env.Usage.CacheCreation.Ephemeral1hInputTokens)
		if cacheWrite1h > cacheWrite {
			cacheWrite1h = cacheWrite
		}
	}
	return tokenUsage{
		Input:        uncached + cacheRead,
		CacheRead:    cacheRead,
		CacheWrite:   cacheWrite,
		CacheWrite1h: cacheWrite1h,
		Output:       clampTokens(env.Usage.OutputTokens),
	}
}

// --- OpenAI Responses usage extraction ---

type responsesUsageBody struct {
	InputTokens   float64                 `json:"input_tokens"`
	OutputTokens  float64                 `json:"output_tokens"`
	InputDetails  *responsesInputDetails  `json:"input_tokens_details"`
	OutputDetails *responsesOutputDetails `json:"output_tokens_details"`
}

type responsesInputDetails struct {
	CachedTokens float64 `json:"cached_tokens"`
}

type responsesOutputDetails struct {
	ReasoningTokens float64 `json:"reasoning_tokens"`
}

type responsesUsageEnvelope struct {
	Usage *responsesUsageBody `json:"usage"`
}

type responsesCompletedEnvelope struct {
	Response *struct {
		Usage *responsesUsageBody `json:"usage"`
	} `json:"response"`
}

func extractResponsesUsage(tail []byte) tokenUsage {
	trimmed := bytes.TrimSpace(tail)
	if len(trimmed) == 0 {
		return tokenUsage{}
	}
	var usage *responsesUsageBody
	if isSSE(trimmed) {
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			payload, ok := sseDataPayload(line)
			if !ok {
				continue
			}
			var completed responsesCompletedEnvelope
			if json.Unmarshal(payload, &completed) != nil {
				continue
			}
			if completed.Response != nil && completed.Response.Usage != nil {
				usage = completed.Response.Usage
			}
		}
	} else {
		var env responsesUsageEnvelope
		if json.Unmarshal(trimmed, &env) == nil {
			usage = env.Usage
		}
	}
	if usage == nil {
		return tokenUsage{}
	}
	var cached, reasoning int64
	if usage.InputDetails != nil {
		cached = clampTokens(usage.InputDetails.CachedTokens)
	}
	if usage.OutputDetails != nil {
		reasoning = clampTokens(usage.OutputDetails.ReasoningTokens)
	}
	out := clampTokens(usage.OutputTokens)
	// OpenAI Responses includes reasoning_tokens inside output_tokens; split cleanly
	// so Output + Reasoning = total completion tokens without double counting.
	if reasoning > 0 && out >= reasoning {
		out -= reasoning
	}
	return tokenUsage{
		Input:     clampTokens(usage.InputTokens),
		CacheRead: cached,
		Output:    out,
		Reasoning: reasoning,
	}
}

// --- Gemini usage extraction ---

type geminiUsageMetadata struct {
	PromptTokenCount        float64 `json:"promptTokenCount"`
	CandidatesTokenCount    float64 `json:"candidatesTokenCount"`
	CachedContentTokenCount float64 `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      float64 `json:"thoughtsTokenCount"`
}

func extractGeminiUsage(tail []byte) tokenUsage {
	const key = `"usageMetadata"`
	var u tokenUsage
	for offset := 0; ; {
		at := bytes.Index(tail[offset:], []byte(key))
		if at < 0 {
			break
		}
		at += offset
		open := bytes.IndexByte(tail[at:], '{')
		if open < 0 {
			break
		}
		open += at
		if end := braceMatch(tail, open); end > open {
			var meta geminiUsageMetadata
			if json.Unmarshal(tail[open:end+1], &meta) == nil {
				u.Input = clampTokens(meta.PromptTokenCount)
				u.Output = clampTokens(meta.CandidatesTokenCount)
				u.CacheRead = clampTokens(meta.CachedContentTokenCount)
				u.Reasoning = clampTokens(meta.ThoughtsTokenCount)
			}
		}
		offset = at + len(key)
	}
	return u
}

func braceMatch(b []byte, open int) int {
	depth := 0
	inString := false
	escaped := false
	for i := open; i < len(b); i++ {
		if inString {
			if escaped {
				escaped = false
			} else if b[i] == '\\' {
				escaped = true
			} else if b[i] == '"' {
				inString = false
			}
			continue
		}
		switch b[i] {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// --- OpenAI Chat usage extraction ---

type chatUsageEnvelope struct {
	Usage *chatUsage `json:"usage"`
}

type chatUsage struct {
	PromptTokens      float64                `json:"prompt_tokens"`
	CompletionTokens  float64                `json:"completion_tokens"`
	PromptDetails     *chatPromptDetails     `json:"prompt_tokens_details"`
	CompletionDetails *chatCompletionDetails `json:"completion_tokens_details"`
}

type chatPromptDetails struct {
	CachedTokens float64 `json:"cached_tokens"`
}

type chatCompletionDetails struct {
	ReasoningTokens float64 `json:"reasoning_tokens"`
}

func (u *chatUsage) totals() tokenUsage {
	var cached, reasoning int64
	if u.PromptDetails != nil {
		cached = clampTokens(u.PromptDetails.CachedTokens)
	}
	if u.CompletionDetails != nil {
		reasoning = clampTokens(u.CompletionDetails.ReasoningTokens)
	}
	out := clampTokens(u.CompletionTokens)
	if reasoning > 0 && out >= reasoning {
		out -= reasoning
	}
	return tokenUsage{
		Input:     clampTokens(u.PromptTokens),
		CacheRead: cached,
		Output:    out,
		Reasoning: reasoning,
	}
}

func clampTokens(v float64) int64 {
	if v <= 0 {
		return 0
	}
	return int64(v)
}

func extractChatUsage(tail []byte) tokenUsage {
	trimmed := bytes.TrimSpace(tail)
	if len(trimmed) == 0 {
		return tokenUsage{}
	}
	if isSSE(trimmed) {
		var u tokenUsage
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			payload, ok := sseDataPayload(line)
			if !ok {
				continue
			}
			var env chatUsageEnvelope
			if json.Unmarshal(payload, &env) != nil || env.Usage == nil {
				continue
			}
			u = env.Usage.totals()
		}
		return u
	}
	var env chatUsageEnvelope
	if json.Unmarshal(trimmed, &env) != nil || env.Usage == nil {
		return tokenUsage{}
	}
	return env.Usage.totals()
}

func isSSE(b []byte) bool {
	return bytes.Contains(b, []byte("\ndata:")) || bytes.HasPrefix(b, []byte("data:"))
}

func sseDataPayload(line []byte) ([]byte, bool) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return nil, false
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return nil, false
	}
	return payload, true
}
