package telemetry

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/upstreamerr"
)

type probeCtxKey struct{}

// RequestProbe is an optional per-request collector carried on context.Context
// when telemetry is enabled. Transport attaches connect timing, retry counts,
// passive rate-limit headers, and normalized upstream error class here without
// touching any hot-path behavior.
type RequestProbe struct {
	mu              sync.Mutex
	ConnectMS       int64
	Retries         int
	RateLimit       *RateLimitObservation
	UpstreamClass   upstreamerr.Class
	RouterErrCode   string
	StreamStalled   bool
	hasUsage        bool
	usage           Usage
	ParamsApplied   string
	EffectiveEffort string
	MatchedRule     string
	PromptCacheHint string
	SessionKey      string
	SessionSource   string
}

// WithProbe attaches a RequestProbe to ctx.
func WithProbe(ctx context.Context, p *RequestProbe) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, probeCtxKey{}, p)
}

// ProbeFromContext extracts the RequestProbe if telemetry is active on ctx.
func ProbeFromContext(ctx context.Context) *RequestProbe {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(probeCtxKey{}).(*RequestProbe)
	return p
}

// AddConnectDuration adds dial/TLS handshake latency in milliseconds.
func (p *RequestProbe) AddConnectDuration(d time.Duration) {
	if p == nil || d <= 0 {
		return
	}
	p.mu.Lock()
	p.ConnectMS += d.Milliseconds()
	p.mu.Unlock()
}

// SetRetries records the number of retries performed (attempt - 1).
func (p *RequestProbe) SetRetries(n int) {
	if p == nil || n < 0 {
		return
	}
	p.mu.Lock()
	if n > p.Retries {
		p.Retries = n
	}
	p.mu.Unlock()
}

// ObserveHeaders passively parses standard OpenAI/Anthropic/generic rate-limit
// response headers without ever touching secrets or response bodies.
func (p *RequestProbe) ObserveHeaders(provider string, h http.Header, now time.Time) {
	if p == nil || len(h) == 0 || provider == "" {
		return
	}
	obs, ok := ParseRateLimitHeaders(provider, h, now)
	if !ok {
		return
	}
	p.mu.Lock()
	p.RateLimit = &obs
	p.mu.Unlock()
}

// SetUpstreamClass records the normalized upstream error class from the
// classifier (never raw upstream error text).
func (p *RequestProbe) SetUpstreamClass(c upstreamerr.Class) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.UpstreamClass = c
	p.mu.Unlock()
}

// UpstreamErrorClass returns the recorded normalized upstream error class.
func (p *RequestProbe) UpstreamErrorClass() upstreamerr.Class {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.UpstreamClass
}

// SetRouterErrorCode records the typed protocol/transport RouterError.Code
// (never raw upstream error text).
func (p *RequestProbe) SetRouterErrorCode(code string) {
	if p == nil || code == "" {
		return
	}
	p.mu.Lock()
	p.RouterErrCode = code
	p.mu.Unlock()
}

// RouterErrorCode returns the recorded typed RouterError.Code.
func (p *RequestProbe) RouterErrorCode() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.RouterErrCode
}

// SetUsage records normalized authoritative usage decoded from an upstream
// response or stream.
func (p *RequestProbe) SetUsage(u Usage) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.usage = u
	p.hasUsage = true
	p.mu.Unlock()
}

// Usage returns the recorded authoritative upstream usage, if any.
func (p *RequestProbe) Usage() (Usage, bool) {
	if p == nil {
		return Usage{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.usage, p.hasUsage
}

// MarkStreamStalled records that the upstream stream stalled (either before
// the first byte or between reads), so telemetry classifies the failure as
// ErrClassStreamStalled even when HTTP 200 was already committed downstream.
func (p *RequestProbe) MarkStreamStalled() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.StreamStalled = true
	p.mu.Unlock()
}

// IsStreamStalled reports whether the upstream stream stalled.
func (p *RequestProbe) IsStreamStalled() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.StreamStalled
}

// SetParamsApplied records strictly metadata-only summary tokens of which
// route/provider defaults or forces were applied (parameter names only, never
// numeric values) and, when a default/forced effort applied, the normalized
// effort enum.
func (p *RequestProbe) SetParamsApplied(summary, effectiveEffort string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.ParamsApplied = summary
	if effectiveEffort != "" {
		p.EffectiveEffort = effectiveEffort
	}
	p.mu.Unlock()
}

// ParamsMeta returns the recorded applied-parameter metadata summary and
// effective effort enum override (if any).
func (p *RequestProbe) ParamsMeta() (summary, effectiveEffort string) {
	if p == nil {
		return "", ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ParamsApplied, p.EffectiveEffort
}

// SetMatchedRule records the matched routing rule name (metadata-only; never
// header values or prompt text).
func (p *RequestProbe) SetMatchedRule(ruleName string) {
	if p == nil || ruleName == "" {
		return
	}
	p.mu.Lock()
	p.MatchedRule = ruleName
	p.mu.Unlock()
}

// MatchedRuleName returns the recorded matched routing rule name, if any.
func (p *RequestProbe) MatchedRuleName() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.MatchedRule
}

// SetPromptCacheHint records the closed metadata-only hint kind applied on a
// translated route (for example "anthropic_breakpoints" or "openai_prefix_key").
// Never records prompt text, cache keys, or hashes.
func (p *RequestProbe) SetPromptCacheHint(kind string) {
	if p == nil || kind == "" {
		return
	}
	p.mu.Lock()
	p.PromptCacheHint = kind
	p.mu.Unlock()
}

// PromptCacheHintValue returns the recorded prompt-cache hint kind.
func (p *RequestProbe) PromptCacheHintValue() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.PromptCacheHint
}

// SetSession records the hashed telemetry session key and closed session-source
// enum selected for this request. Callers must pass only the one-way hashed key
// from SessionKey, never a raw client session ID.
func (p *RequestProbe) SetSession(key, source string) {
	if p == nil || key == "" {
		return
	}
	p.mu.Lock()
	p.SessionKey = key
	p.SessionSource = NormalizeSessionSource(source)
	p.mu.Unlock()
}

// SessionMeta returns the recorded hashed telemetry session key and closed
// session-source enum.
func (p *RequestProbe) SessionMeta() (key, source string) {
	if p == nil {
		return "", ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.SessionKey, p.SessionSource
}

// Snapshot returns a thread-safe copy of the collected transport metrics.
func (p *RequestProbe) Snapshot() (connectMS int64, retries int, rl *RateLimitObservation) {
	if p == nil {
		return 0, 0, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.RateLimit != nil {
		cp := *p.RateLimit
		rl = &cp
	}
	return p.ConnectMS, p.Retries, rl
}

// ParseRateLimitHeaders extracts standard rate-limit headers from an upstream
// HTTP response (OpenAI `x-ratelimit-*`, Anthropic `anthropic-ratelimit-*`).
func ParseRateLimitHeaders(provider string, h http.Header, now time.Time) (RateLimitObservation, bool) {
	obs := RateLimitObservation{Provider: provider, ObservedAt: now.UTC()}
	found := false

	parseInt := func(names ...string) int64 {
		for _, n := range names {
			if v := strings.TrimSpace(h.Get(n)); v != "" {
				if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed >= 0 {
					found = true
					return parsed
				}
			}
		}
		return 0
	}
	parseReset := func(names ...string) time.Time {
		for _, n := range names {
			v := strings.TrimSpace(h.Get(n))
			if v == "" {
				continue
			}
			// RFC3339 timestamp (Anthropic)
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				found = true
				return t.UTC()
			}
			// Duration like "1s", "500ms", "1m30s" (OpenAI)
			if d, err := time.ParseDuration(v); err == nil && d >= 0 {
				found = true
				return now.UTC().Add(d)
			}
			// Plain seconds
			if sec, err := strconv.ParseFloat(v, 64); err == nil && sec >= 0 {
				found = true
				return now.UTC().Add(time.Duration(sec * float64(time.Second)))
			}
		}
		return time.Time{}
	}

	obs.LimitRequests = parseInt("x-ratelimit-limit-requests", "anthropic-ratelimit-requests-limit")
	obs.RemainingRequests = parseInt("x-ratelimit-remaining-requests", "anthropic-ratelimit-requests-remaining")
	obs.ResetRequestsAt = parseReset("x-ratelimit-reset-requests", "anthropic-ratelimit-requests-reset")

	obs.LimitTokens = parseInt("x-ratelimit-limit-tokens", "anthropic-ratelimit-tokens-limit", "anthropic-ratelimit-input-tokens-limit")
	obs.RemainingTokens = parseInt("x-ratelimit-remaining-tokens", "anthropic-ratelimit-tokens-remaining", "anthropic-ratelimit-input-tokens-remaining")
	obs.ResetTokensAt = parseReset("x-ratelimit-reset-tokens", "anthropic-ratelimit-tokens-reset", "anthropic-ratelimit-input-tokens-reset")

	return obs, found
}
