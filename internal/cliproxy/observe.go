package cliproxy

import (
	"context"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/catalog"
	sdkcliproxy "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// modelInfoSource is the registry surface read for observations. The SDK's
// shared registry implements it; the method is not part of the exported
// ModelRegistry interface, so it is reached by assertion.
type modelInfoSource interface {
	GetAvailableModelInfos() []*sdkcliproxy.ModelInfo
}

// registrySource returns the embedded proxy's shared model registry, or nil
// when it does not expose model metadata. Tests replace it.
var registrySource = func() modelInfoSource {
	src, _ := sdkcliproxy.GlobalModelRegistry().(modelInfoSource)
	return src
}

// Observations returns the embedded proxy's currently available models as
// capability observations keyed by catalog-stripped model ID. It reads the
// in-process registry only (no network) and returns nil unless an embedded
// service is running.
func (m *Manager) Observations() map[string]*capability.CLIProxyModelObs {
	if m == nil || !m.Running() {
		return nil
	}
	src := registrySource()
	if src == nil {
		return nil
	}
	return observationsFrom(src.GetAvailableModelInfos())
}

func observationsFrom(infos []*sdkcliproxy.ModelInfo) map[string]*capability.CLIProxyModelObs {
	out := make(map[string]*capability.CLIProxyModelObs, len(infos))
	for _, mi := range infos {
		if mi == nil {
			continue
		}
		id := catalog.StripModelID(mi.ID)
		if id == "" {
			continue
		}
		out[id] = observationFrom(mi)
	}
	return out
}

// observationFrom translates one SDK model record into the plain
// capability input; validation happens in the capability package.
func observationFrom(mi *sdkcliproxy.ModelInfo) *capability.CLIProxyModelObs {
	in := capability.CLIProxyModelInfo{
		ContextLength:       mi.ContextLength,
		InputTokenLimit:     mi.InputTokenLimit,
		MaxCompletionTokens: mi.MaxCompletionTokens,
		InputModalities:     mi.SupportedInputModalities,
		OutputModalities:    mi.SupportedOutputModalities,
		SupportedParameters: mi.SupportedParameters,
	}
	if mi.MaxContextLength > 0 {
		// An explicit per-model override from the proxy's configuration.
		in.ContextLength = mi.MaxContextLength
	}
	if t := mi.Thinking; t != nil {
		in.Thinking = &capability.CLIProxyThinking{
			Min:         t.Min,
			Max:         t.Max,
			ZeroAllowed: t.ZeroAllowed,
			Levels:      t.Levels,
		}
	}
	return capability.NewCLIProxyModelObs(in)
}

// AuthCooldown describes an unexpired retry or quota cooldown gate projected
// from CLIProxyAPI's runtime auth state. Contains no secrets or raw errors.
type AuthCooldown struct {
	Scope            string    `json:"scope"`
	ModelKey         string    `json:"model_key,omitempty"`
	Reason           string    `json:"reason"`
	RetryAt          time.Time `json:"retry_at"`
	RemainingSeconds int64     `json:"remaining_seconds"`
	BackoffLevel     *int      `json:"backoff_level,omitempty"`
	HTTPStatus       int       `json:"http_status,omitempty"`
}

// AuthSnapshot is a secret-free, point-in-time projection of one CLIProxyAPI
// runtime credential. It NEVER contains tokens, cookies, API keys, or secrets.
type AuthSnapshot struct {
	ID                string            `json:"id"`
	Provider          string            `json:"provider"`
	Label             string            `json:"label,omitempty"`
	Prefix            string            `json:"prefix,omitempty"`
	Plan              string            `json:"plan,omitempty"`
	AccountHint       string            `json:"account_hint,omitempty"`
	Status            string            `json:"status"`
	StatusMessage     string            `json:"status_message,omitempty"`
	Disabled          bool              `json:"disabled"`
	Unavailable       bool              `json:"unavailable"`
	QuotaExceeded     bool              `json:"quota_exceeded"`
	QuotaReason       string            `json:"quota_reason,omitempty"`
	NextRecoverAt     time.Time         `json:"next_recover_at,omitempty"`
	NextRetryAfter    time.Time         `json:"next_retry_after,omitempty"`
	ObservedAt        time.Time         `json:"observed_at,omitempty"`
	TokenExpired      bool              `json:"token_expired"`
	Signals           map[string]string `json:"signals,omitempty"`
	Cooldowns         []AuthCooldown    `json:"cooldowns,omitempty"`
	TotalModels       int               `json:"total_models"`
	UnavailableModels int               `json:"unavailable_models"`
}

// Whitelisted non-secret metadata/attribute keys for AccountHint and Plan.
// Secret keys (access_token, refresh_token, id_token, cookie, api_key, secret,
// password, token, authorization, etc.) are never read.
var (
	safeAccountHintKeys = []string{
		"email",
		"account_email",
		"account_name",
		"account",
		"username",
		"user",
		"login",
		"workspace",
		"organization",
		"org_name",
	}
	safePlanKeys = []string{
		"plan",
		"plan_type",
		"subscription_tier",
		"tier",
	}
)

// AuthSnapshots returns a secret-free projection of all runtime credentials
// currently managed by the embedded CLIProxyAPI service. Returns nil when the
// manager is nil, not running, or has no coreauth.Manager (e.g. Disabled,
// External, or fake-builder modes).
func (m *Manager) AuthSnapshots(now time.Time) []AuthSnapshot {
	coreMgr := m.runningCoreManager()
	if coreMgr == nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	return authSnapshotsFrom(coreMgr.List(), now)
}

// authSnapshotsFrom projects raw SDK auth records into secret-free AuthSnapshots.
func authSnapshotsFrom(auths []*coreauth.Auth, now time.Time) []AuthSnapshot {
	if len(auths) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	out := make([]AuthSnapshot, 0, len(auths))
	for _, a := range auths {
		if a == nil {
			continue
		}
		snap := AuthSnapshot{
			ID:             strings.TrimSpace(a.ID),
			Provider:       strings.TrimSpace(a.Provider),
			Label:          strings.TrimSpace(a.Label),
			Prefix:         strings.TrimSpace(a.Prefix),
			Plan:           extractSafePlan(a),
			AccountHint:    extractSafeAccountHint(a),
			Status:         strings.TrimSpace(string(a.Status)),
			StatusMessage:  strings.TrimSpace(a.StatusMessage),
			Disabled:       a.Disabled || a.Status == coreauth.StatusDisabled,
			Unavailable:    a.Unavailable,
			QuotaExceeded:  a.Quota.Exceeded,
			QuotaReason:    strings.TrimSpace(a.Quota.Reason),
			NextRecoverAt:  a.Quota.NextRecoverAt,
			NextRetryAfter: a.NextRetryAfter,
			ObservedAt:     a.Quota.ObservedAt,
		}
		if exp, ok := a.ExpirationTime(); ok && !exp.IsZero() {
			snap.TokenExpired = !a.HasValidAccessToken(now)
		}
		if len(a.Quota.Signals) > 0 {
			snap.Signals = maps.Clone(a.Quota.Signals)
		}
		if views := coreauth.CooldownSnapshotForAuth(a, now); len(views) > 0 {
			cooldowns := make([]AuthCooldown, 0, len(views))
			for _, cv := range views {
				var backoff *int
				if cv.BackoffLevel != nil {
					v := *cv.BackoffLevel
					backoff = &v
				}
				cooldowns = append(cooldowns, AuthCooldown{
					Scope:            cv.Scope,
					ModelKey:         cv.ModelKey,
					Reason:           cv.Reason,
					RetryAt:          cv.RetryAt,
					RemainingSeconds: cv.RemainingSeconds,
					BackoffLevel:     backoff,
					HTTPStatus:       cv.HTTPStatus,
				})
			}
			snap.Cooldowns = cooldowns
		}
		for _, ms := range a.ModelStates {
			if ms == nil {
				continue
			}
			snap.TotalModels++
			isUnavail := ms.Unavailable
			if isUnavail && !ms.NextRetryAfter.IsZero() && !ms.NextRetryAfter.After(now) &&
				(ms.Quota.NextRecoverAt.IsZero() || !ms.Quota.NextRecoverAt.After(now)) {
				isUnavail = false
			}
			if isUnavail {
				snap.UnavailableModels++
			}
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Provider < out[j].Provider
	})
	return out
}

func extractSafeAccountHint(a *coreauth.Auth) string {
	if a == nil {
		return ""
	}
	if v := lookupSafeString(a.Metadata, a.Attributes, safeAccountHintKeys); v != "" {
		return v
	}
	if a.Metadata != nil {
		if sa, ok := a.Metadata["service_account"].(map[string]any); ok {
			if v, ok := sa["client_email"].(string); ok {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func extractSafePlan(a *coreauth.Auth) string {
	if a == nil {
		return ""
	}
	return lookupSafeString(a.Metadata, a.Attributes, safePlanKeys)
}

func lookupSafeString(meta map[string]any, attrs map[string]string, keys []string) string {
	for _, k := range keys {
		if meta != nil {
			if raw, ok := meta[k]; ok {
				if s, ok := raw.(string); ok {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						return trimmed
					}
				}
			}
		}
		if attrs != nil {
			if s, ok := attrs[k]; ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

// UsageAttribution is a secret-free projection of a CLIProxyAPI usage record
// containing only the credential/account ID, provider, model/alias, and
// completion timestamp. It NEVER reads or exposes APIKey, AccessTokenSHA256,
// or response headers.
type UsageAttribution struct {
	AuthID      string
	Provider    string
	Model       string
	Alias       string
	CompletedAt time.Time
}

// usageAttributionPlugin adapts CLIProxyAPI's usage.Plugin callback into
// secret-free UsageAttribution events.
type usageAttributionPlugin struct {
	onUsage func(UsageAttribution)
	now     func() time.Time
}

func newUsageAttributionPlugin(onUsage func(UsageAttribution)) *usageAttributionPlugin {
	return &usageAttributionPlugin{
		onUsage: onUsage,
		now:     time.Now,
	}
}

func (p *usageAttributionPlugin) HandleUsage(_ context.Context, record sdkusage.Record) {
	if p == nil || p.onUsage == nil {
		return
	}
	nowFn := p.now
	if nowFn == nil {
		nowFn = time.Now
	}
	attr, ok := usageAttributionFromRecord(record, nowFn)
	if !ok {
		return
	}
	p.onUsage(attr)
}

// usageAttributionFromRecord extracts only secret-free attribution fields from
// a CLIProxyAPI usage.Record. It intentionally ignores APIKey,
// AccessTokenSHA256, ResponseHeaders, and all other credential/request fields.
func usageAttributionFromRecord(record sdkusage.Record, nowFn func() time.Time) (UsageAttribution, bool) {
	authID := strings.TrimSpace(record.AuthID)
	if authID == "" {
		return UsageAttribution{}, false
	}
	var completedAt time.Time
	if !record.RequestedAt.IsZero() {
		if record.Latency > 0 {
			completedAt = record.RequestedAt.Add(record.Latency).UTC()
		} else {
			completedAt = record.RequestedAt.UTC()
		}
	} else {
		if nowFn == nil {
			nowFn = time.Now
		}
		completedAt = nowFn().UTC()
	}
	return UsageAttribution{
		AuthID:      authID,
		Provider:    strings.TrimSpace(record.Provider),
		Model:       strings.TrimSpace(record.Model),
		Alias:       strings.TrimSpace(record.Alias),
		CompletedAt: completedAt,
	}, true
}
