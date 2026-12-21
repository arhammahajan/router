// Package telemetry provides the router's unified, strictly metadata-only
// usage store, pricing engine, live event bus, provider-invariant target/quota
// snapshots, and embedded monitor HTTP server.
//
// Privacy invariant: telemetry records NEVER contain prompt text, messages,
// completions, raw request/response bodies, authorization headers, or raw API
// keys. Only structural metadata, timings, token counts, costs, error classes,
// and non-reversible key fingerprints are ever stored or served.
package telemetry

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/upstreamerr"
)

// Closed metadata-only session-source classifications recorded in telemetry.
const (
	SessionSourceNone               = ""
	SessionSourceHeaderDestination  = "header_destination"
	SessionSourceHeaderNative       = "header_native"
	SessionSourceBodyPromptCacheKey = "body_prompt_cache_key"
	SessionSourceBearerCompat       = "bearer_compat"
)

// SessionKey derives a non-reversible, domain-separated, provider-namespaced
// 16-hex-char session key for telemetry storage.
//
// It follows the same versioned SHA-256 construction as
// router.SessionPromptCacheKey ("router:prompt_cache_key:v1\x00"), but uses a
// distinct domain-separation prefix ("router:telemetry_session:v1\x00") so
// stored telemetry session keys cannot be correlated with outbound
// prompt_cache_key values sent upstream. Returns "" when rawSessionID is empty.
func SessionKey(provider, rawSessionID string) string {
	if rawSessionID == "" {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte("router:telemetry_session:v1\x00"))
	_, _ = h.Write([]byte(provider))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(rawSessionID))
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

// NormalizeSessionSource clamps source to the closed session-source enum.
func NormalizeSessionSource(source string) string {
	switch source {
	case SessionSourceHeaderDestination,
		SessionSourceHeaderNative,
		SessionSourceBodyPromptCacheKey,
		SessionSourceBearerCompat:
		return source
	default:
		return SessionSourceNone
	}
}

// Normalized error classes for provider-invariant failure grouping.
const (
	ErrClassNone              = ""
	ErrClassRateLimit         = "rate_limit"
	ErrClassAuthExpired       = "auth_expired"
	ErrClassUpstreamReset     = "upstream_reset"
	ErrClassUpstreamInvalid   = "upstream_invalid"
	ErrClassUpstreamTruncated = "upstream_truncated"
	ErrClassClientCanceled    = "client_canceled"
	ErrClassTimeout           = "timeout"
	ErrClassStreamStalled     = "stream_stalled"
	ErrClassBadRequest        = "bad_request"
	ErrClassModelNotFound     = "model_not_found"
	ErrClassOverloaded        = "overloaded"
	ErrClassServerError       = "server_error"
	ErrClassContextOverflow   = "context_overflow"
	ErrClassQuotaExhausted    = "quota_exhausted"
	ErrClassContentFilter     = "content_filter"
)

// Usage carries normalized token counts captured from an authoritative decoded
// upstream response (for example when downstream Chat SSE omits usage because
// stream_options.include_usage was false). Input includes CacheRead and
// excludes CacheWrite; Output excludes Reasoning.
type Usage struct {
	Input        int64
	CacheRead    int64
	CacheWrite   int64
	CacheWrite1h int64
	Output       int64
	Reasoning    int64
}

// RequestRecord is one completed generation stored in SQLite.
// Strictly metadata-only: never carries prompt text, bodies, headers, or raw secrets.
type RequestRecord struct {
	ID                 string  `json:"id"`
	TS                 int64   `json:"ts"` // unix milliseconds UTC
	Model              string  `json:"model"`
	RequestedModel     string  `json:"requested_model,omitempty"`
	Provider           string  `json:"provider"`
	ProviderKind       string  `json:"provider_kind,omitempty"`
	AccountID          string  `json:"account_id,omitempty"`
	Ingress            string  `json:"ingress"`
	Upstream           string  `json:"upstream"`
	Endpoint           string  `json:"endpoint,omitempty"`
	Transport          string  `json:"transport,omitempty"` // "http" | "ws"
	Stream             bool    `json:"stream"`
	Status             int     `json:"status"`
	ErrorClass         string  `json:"error_class,omitempty"`
	ErrorDetail        string  `json:"error_detail,omitempty"`
	Retries            int     `json:"retries,omitempty"`
	RetriedOn          string  `json:"retried_on,omitempty"`
	AttemptCount       int     `json:"attempt_count,omitempty"`
	FallbackFrom       string  `json:"fallback_from,omitempty"`
	FallbackChain      string  `json:"fallback_chain,omitempty"`
	APIKeyID           string  `json:"api_key_id,omitempty"`    // 12-hex sha256 fingerprint or "anonymous"
	APIKeyLabel        string  `json:"api_key_label,omitempty"` // friendly label or masked hint
	ClientName         string  `json:"client_name,omitempty"`   // sanitized UA product/version
	Effort             string  `json:"effort,omitempty"`
	ServiceTier        string  `json:"service_tier,omitempty"`
	ParamsApplied      string  `json:"params_applied,omitempty"`
	MatchedRule        string  `json:"matched_rule,omitempty"`
	PromptCacheHint    string  `json:"prompt_cache_hint,omitempty"`
	SessionKey         string  `json:"session_key,omitempty"`
	SessionSource      string  `json:"session_source,omitempty"`
	RoutingMS          int64   `json:"routing_ms"`
	ConnectMS          int64   `json:"connect_ms"`
	TTFTMS             int64   `json:"ttft_ms"`
	DurationMS         int64   `json:"duration_ms"`
	InputTokens        int64   `json:"input_tokens"`
	CacheReadTokens    int64   `json:"cache_read_tokens"`
	CacheWriteTokens   int64   `json:"cache_write_tokens"`
	CacheWrite1hTokens int64   `json:"cache_write_1h_tokens,omitempty"`
	OutputTokens       int64   `json:"output_tokens"`
	ReasoningTokens    int64   `json:"reasoning_tokens"`
	CostUSD            float64 `json:"cost_usd"`
}

// TotalTokens returns input + cache_write + output + reasoning (note: input_tokens
// in OpenAI/Gemini already includes cache_read; we normalize at capture so
// InputTokens is total input tokens including cache_read, and UncachedInput is
// max(0, InputTokens - CacheReadTokens)).
func (r RequestRecord) TotalTokens() int64 {
	return r.InputTokens + r.CacheWriteTokens + r.OutputTokens + r.ReasoningTokens
}

// UncachedInputTokens returns non-cached input tokens.
func (r RequestRecord) UncachedInputTokens() int64 {
	if r.InputTokens <= r.CacheReadTokens {
		return 0
	}
	return r.InputTokens - r.CacheReadTokens
}

// PromptTokens returns total prompt tokens processed by the model without
// double-counting across dialects. At capture time, InputTokens is normalized
// across all four dialects to include CacheReadTokens (Anthropic: uncached
// input + cache_read; OpenAI Chat, OpenAI Responses, and Gemini: provider
// prompt/input total which already includes cached tokens), while
// CacheWriteTokens holds Anthropic cache-creation tokens separately. Total
// prompt tokens are therefore max(InputTokens, CacheReadTokens) + CacheWriteTokens.
func (r RequestRecord) PromptTokens() int64 {
	in := r.InputTokens
	if r.CacheReadTokens > in {
		in = r.CacheReadTokens
	}
	if in < 0 {
		in = 0
	}
	cw := r.CacheWriteTokens
	if cw < 0 {
		cw = 0
	}
	return in + cw
}

// CacheHitRatio returns the per-request prompt-cache hit ratio in [0, 1]
// (cache_read_tokens / PromptTokens()), plus ok=false when the request reported
// zero prompt tokens (for example failed requests or streaming Chat responses
// without stream_options.include_usage) so zero-token rows are excluded from
// hit-rate denominators and counted separately as "no usage reported".
func (r RequestRecord) CacheHitRatio() (ratio float64, ok bool) {
	denom := r.PromptTokens()
	if denom <= 0 {
		return 0, false
	}
	cr := r.CacheReadTokens
	if cr < 0 {
		cr = 0
	}
	return float64(cr) / float64(denom), true
}

// OutputTPS computes output tokens per second using generation duration
// (duration - ttft when streaming and ttft > 0, else total duration).
func (r RequestRecord) OutputTPS() float64 {
	totalOut := r.OutputTokens + r.ReasoningTokens
	if totalOut <= 0 || r.DurationMS <= 0 {
		return 0
	}
	genMS := r.DurationMS
	if r.Stream && r.TTFTMS > 0 && r.DurationMS > r.TTFTMS {
		genMS = r.DurationMS - r.TTFTMS
	}
	if genMS <= 0 {
		return 0
	}
	return float64(totalOut) / (float64(genMS) / 1000.0)
}

// TargetSnapshot is one point-in-time health & quota/capacity snapshot for a
// provider or upstream account. Provider-invariant: works for OAuth quota
// pools, API-key rate-limit headers, local llama.cpp/strata/basalt slots, and
// operator budget windows alike.
type TargetSnapshot struct {
	ID               int64    `json:"id,omitempty"`
	TS               int64    `json:"ts"` // unix ms
	TargetID         string   `json:"target_id"`
	Provider         string   `json:"provider"`
	ProviderKind     string   `json:"provider_kind"`
	Label            string   `json:"label"`
	Tier             string   `json:"tier,omitempty"`
	Status           string   `json:"status"` // healthy | degraded | warning | auth_required | unavailable | disabled | idle
	StatusDetail     string   `json:"status_detail,omitempty"`
	WindowKind       string   `json:"window_kind,omitempty"` // 5h | daily | weekly | monthly | slots | rpm | budget | ""
	RemainingPct     *float64 `json:"remaining_pct,omitempty"`
	SecondaryKind    string   `json:"secondary_kind,omitempty"`
	SecondaryPct     *float64 `json:"secondary_pct,omitempty"`
	ResetAt          *int64   `json:"reset_at,omitempty"`
	SecondaryResetAt *int64   `json:"secondary_reset_at,omitempty"`
	UsedValue        float64  `json:"used_value,omitempty"`
	LimitValue       float64  `json:"limit_value,omitempty"`
	CycleStart       *int64   `json:"cycle_start,omitempty"`
	MetaJSON         string   `json:"meta_json,omitempty"`
}

// TargetSettings stores local UI-editable overrides for any target.
type TargetSettings struct {
	TargetID       string  `json:"target_id"`
	Priority       int     `json:"priority"`
	Disabled       bool    `json:"disabled"`
	AlertBelowPct  float64 `json:"alert_below_pct"`
	CustomLabel    string  `json:"custom_label,omitempty"`
	BudgetWindow   string  `json:"budget_window,omitempty"`
	BudgetLimitUSD float64 `json:"budget_limit_usd,omitempty"`
	UpdatedAt      int64   `json:"updated_at"`
}

// RateLimitObservation captures passive rate-limit metadata extracted from
// standard upstream HTTP response headers (x-ratelimit-*, anthropic-ratelimit-*).
type RateLimitObservation struct {
	Provider          string
	ObservedAt        time.Time
	LimitRequests     int64
	RemainingRequests int64
	ResetRequestsAt   time.Time
	LimitTokens       int64
	RemainingTokens   int64
	ResetTokensAt     time.Time
}

// NewRequestID generates a compact sortable request ID like "req_01JC8QR2ZT7".
func NewRequestID(now time.Time) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("req_%x%s", now.UTC().UnixMilli(), strings.ToUpper(hex.EncodeToString(b[:])))
}

// ClassifyError maps an HTTP status code and optional static failure context
// into a normalized error class and safe short label.
func ClassifyError(status int, clientCanceled bool) (class, detail string) {
	if status < 400 && !clientCanceled {
		return ErrClassNone, ""
	}
	if clientCanceled || status == 499 {
		return ErrClassClientCanceled, "Client closed request"
	}
	switch status {
	case 400, 422:
		return ErrClassBadRequest, fmt.Sprintf("Invalid request (HTTP %d)", status)
	case 401, 403:
		return ErrClassAuthExpired, fmt.Sprintf("Authentication failed (HTTP %d)", status)
	case 404:
		return ErrClassModelNotFound, "Route or model not found"
	case 408, 504:
		return ErrClassTimeout, fmt.Sprintf("Upstream timeout (HTTP %d)", status)
	case 429:
		return ErrClassRateLimit, "Upstream rate limit"
	case 502:
		return ErrClassUpstreamReset, "Upstream connection error"
	case 503, 529:
		return ErrClassOverloaded, "Upstream overloaded"
	default:
		if status >= 500 {
			return ErrClassServerError, fmt.Sprintf("Upstream error (HTTP %d)", status)
		}
		return ErrClassBadRequest, fmt.Sprintf("Client error (HTTP %d)", status)
	}
}

// ClassifyErrorWithUpstream combines HTTP status, client cancellation, and an
// optional body-aware upstreamerr.Class into a normalized error class and
// static privacy-safe detail label. Raw upstream text never enters telemetry.
func ClassifyErrorWithUpstream(status int, clientCanceled bool, upstreamClass upstreamerr.Class) (class, detail string) {
	if clientCanceled || status == 499 {
		return ErrClassClientCanceled, "Client closed request"
	}
	if status < 400 {
		if upstreamClass == upstreamerr.ClassContextOverflow {
			return ErrClassContextOverflow, "Context window exceeded"
		}
		return ErrClassNone, ""
	}
	switch upstreamClass {
	case upstreamerr.ClassContextOverflow:
		return ErrClassContextOverflow, "Context window exceeded"
	case upstreamerr.ClassQuotaExhausted:
		return ErrClassQuotaExhausted, "Upstream quota exhausted"
	case upstreamerr.ClassContentFilter:
		return ErrClassContentFilter, "Content filtered by upstream"
	case upstreamerr.ClassAuth:
		return ErrClassAuthExpired, fmt.Sprintf("Authentication failed (HTTP %d)", status)
	case upstreamerr.ClassRateLimit:
		return ErrClassRateLimit, "Upstream rate limit"
	case upstreamerr.ClassOverloaded:
		return ErrClassOverloaded, "Upstream overloaded"
	}
	return ClassifyError(status, clientCanceled)
}

// ClassifyErrorByRouterCode maps a typed protocol/transport RouterError.Code
// to a normalized error class and static privacy-safe detail label. Returns
// ok=false when code has no specific override so callers fall back to
// upstreamerr.Class or HTTP status classification.
func ClassifyErrorByRouterCode(code string) (class, detail string, ok bool) {
	switch code {
	case "upstream_response_invalid":
		return ErrClassUpstreamInvalid, "Upstream response invalid", true
	case "upstream_truncated":
		return ErrClassUpstreamTruncated, "Upstream stream truncated", true
	case "upstream_stream_stalled":
		return ErrClassStreamStalled, "Upstream stream stalled", true
	case "request_deadline_exceeded":
		return ErrClassTimeout, "Upstream timeout", true
	case "upstream_reset":
		return ErrClassUpstreamReset, "Upstream connection error", true
	case "context_length_exceeded":
		return ErrClassContextOverflow, "Context window exceeded", true
	case "vision_fallback_timeout":
		return ErrClassTimeout, "Vision fallback timeout", true
	default:
		return "", "", false
	}
}

// ClassifyErrorDetailed combines HTTP status, client cancellation, an optional
// body-aware upstreamerr.Class, and an optional typed RouterError.Code into a
// normalized error class and static privacy-safe detail label. Client
// cancellation always wins; otherwise RouterError.Code is classified before
// falling back to upstreamerr.Class and HTTP status. Raw upstream text never
// enters telemetry.
func ClassifyErrorDetailed(status int, clientCanceled bool, upstreamClass upstreamerr.Class, routerErrCode string) (class, detail string) {
	if clientCanceled || status == 499 {
		return ErrClassClientCanceled, "Client closed request"
	}
	if class, detail, ok := ClassifyErrorByRouterCode(routerErrCode); ok {
		return class, detail
	}
	return ClassifyErrorWithUpstream(status, clientCanceled, upstreamClass)
}

// SanitizeClientName extracts a safe, compact client product token from a
// User-Agent header (e.g. "codex-cli/0.48.0" -> "codex-cli 0.48.0"), stripping
// parenthetical OS noise and bounding length so no sensitive tokens leak.
func SanitizeClientName(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return ""
	}
	// Take the first whitespace-delimited product token.
	if idx := strings.IndexAny(ua, " \t\r\n("); idx > 0 {
		ua = ua[:idx]
	}
	ua = strings.ReplaceAll(ua, "/", " ")
	if len(ua) > 48 {
		ua = ua[:48]
	}
	// Strip any control characters.
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, ua)
}
