package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/arhammahajan/router/internal/cliproxy"
)

// CLIProxyAuthSource supplies secret-free runtime credential snapshots from an
// embedded CLIProxyAPI manager. *cliproxy.Manager satisfies this interface.
type CLIProxyAuthSource interface {
	AuthSnapshots(now time.Time) []cliproxy.AuthSnapshot
}

// CLIProxyQuotaAdapter translates CLIProxyAPI runtime auth snapshots into
// provider-invariant telemetry TargetSnapshot entries.
type CLIProxyQuotaAdapter struct {
	providerName string
	src          CLIProxyAuthSource
}

// NewCLIProxyQuotaAdapter constructs a QuotaAdapter for the named CLIProxyAPI
// router provider backed by src.
func NewCLIProxyQuotaAdapter(providerName string, src CLIProxyAuthSource) *CLIProxyQuotaAdapter {
	name := strings.TrimSpace(providerName)
	if name == "" {
		name = "cliproxyapi"
	}
	return &CLIProxyQuotaAdapter{
		providerName: name,
		src:          src,
	}
}

// Name returns the stable adapter identifier.
func (a *CLIProxyQuotaAdapter) Name() string {
	if a == nil || a.providerName == "" {
		return "cliproxyapi"
	}
	return "cliproxyapi:" + a.providerName
}

// Collect reads current credential snapshots from CLIProxyAPI and normalizes
// each credential into a TargetSnapshot.
func (a *CLIProxyQuotaAdapter) Collect(ctx context.Context, now time.Time) ([]TargetSnapshot, error) {
	if a == nil || a.src == nil {
		return nil, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()

	auths := a.src.AuthSnapshots(nowUTC)
	if len(auths) == 0 {
		return nil, nil
	}

	out := make([]TargetSnapshot, 0, len(auths))
	for _, snap := range auths {
		out = append(out, a.normalizeAuth(snap, nowUTC))
	}
	return out, nil
}

func (a *CLIProxyQuotaAdapter) normalizeAuth(snap cliproxy.AuthSnapshot, now time.Time) TargetSnapshot {
	sig := normalizeSignalMap(snap.Signals)

	plan := strings.TrimSpace(snap.Plan)
	if plan == "" {
		if p := sig["x-codex-plan-type"]; p != "" {
			plan = p
		} else if p := sig["plan"]; p != "" {
			plan = p
		}
	}

	ts := TargetSnapshot{
		TS:           now.UnixMilli(),
		TargetID:     a.providerName + ":" + snap.ID,
		Provider:     a.providerName,
		ProviderKind: "cliproxyapi",
		Label:        formatAuthLabel(snap),
		Tier:         formatAuthTier(snap.Provider, plan),
	}

	parseQuotaWindows(sig, snap, now, &ts)
	ts.Status, ts.StatusDetail = normalizeAuthStatus(snap, ts.RemainingPct, now)

	meta := map[string]any{
		"upstream_provider":  snap.Provider,
		"total_models":       snap.TotalModels,
		"unavailable_models": snap.UnavailableModels,
		"active_cooldowns":   len(snap.Cooldowns),
	}
	if snap.Prefix != "" {
		meta["prefix"] = snap.Prefix
	}
	if b, err := json.Marshal(meta); err == nil {
		ts.MetaJSON = string(b)
	}
	return ts
}

func formatAuthLabel(snap cliproxy.AuthSnapshot) string {
	if s := strings.TrimSpace(snap.Label); s != "" {
		return s
	}
	if s := strings.TrimSpace(snap.AccountHint); s != "" {
		return s
	}
	id := strings.TrimSpace(snap.ID)
	if len(id) > 5 && strings.EqualFold(id[len(id)-5:], ".json") {
		id = id[:len(id)-5]
	}
	if id == "" {
		return "account"
	}
	return id
}

func formatAuthTier(provider, plan string) string {
	p := strings.ToUpper(strings.TrimSpace(provider))
	pl := strings.ToUpper(strings.TrimSpace(plan))
	switch {
	case p != "" && pl != "":
		return p + " · " + pl
	case p != "":
		return p
	case pl != "":
		return "CLIPROXYAPI · " + pl
	default:
		return "CLIPROXYAPI"
	}
}

func normalizeSignalMap(signals map[string]string) map[string]string {
	if len(signals) == 0 {
		return nil
	}
	out := make(map[string]string, len(signals))
	for k, v := range signals {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" {
			continue
		}
		out[lk] = strings.TrimSpace(v)
	}
	return out
}

type parsedWindow struct {
	kind    string
	remPct  float64
	resetAt *int64
}

func parseQuotaWindows(sig map[string]string, snap cliproxy.AuthSnapshot, now time.Time, ts *TargetSnapshot) {
	// a) Codex signals: X-Codex-Primary-* / X-Codex-Secondary-*
	if parseCodexWindows(sig, now, ts) {
		return
	}
	// b) Claude unified signals: Anthropic-Ratelimit-Unified-5h-* / 7d-*
	if parseClaudeUnifiedWindows(sig, now, ts) {
		return
	}
	// c) Devin signals: daily_quota_remaining_percent / weekly_quota_remaining_percent
	if parseDevinWindows(sig, now, ts) {
		return
	}
	// d) Generic fallback when no signal percentages exist and QuotaExceeded is true.
	if snap.QuotaExceeded {
		zero := 0.0
		ts.RemainingPct = &zero
		if !snap.NextRecoverAt.IsZero() {
			ms := snap.NextRecoverAt.UTC().UnixMilli()
			ts.ResetAt = &ms
		}
	}
}

func parseCodexWindows(sig map[string]string, now time.Time, ts *TargetSnapshot) bool {
	var primary, secondary *parsedWindow
	if used, ok := parsePercentValue(sig["x-codex-primary-used-percent"]); ok {
		rem := clampPct(100.0 - used)
		kind := codexWindowKind(sig["x-codex-primary-window-minutes"], "5h")
		reset := parseCodexReset(sig["x-codex-primary-reset-at"], sig["x-codex-primary-reset-after-seconds"], now)
		primary = &parsedWindow{kind: kind, remPct: rem, resetAt: reset}
	}
	if used, ok := parsePercentValue(sig["x-codex-secondary-used-percent"]); ok {
		rem := clampPct(100.0 - used)
		kind := codexWindowKind(sig["x-codex-secondary-window-minutes"], "weekly")
		reset := parseCodexReset(sig["x-codex-secondary-reset-at"], sig["x-codex-secondary-reset-after-seconds"], now)
		secondary = &parsedWindow{kind: kind, remPct: rem, resetAt: reset}
	}
	if primary == nil && secondary == nil {
		return false
	}
	if primary == nil {
		primary = secondary
		secondary = nil
	}
	applyParsedWindows(ts, primary, secondary)
	return true
}

func codexWindowKind(minutesRaw, fallback string) string {
	if minutesRaw == "" {
		return fallback
	}
	mins, err := strconv.ParseFloat(strings.TrimSpace(minutesRaw), 64)
	if err != nil || mins <= 0 {
		return fallback
	}
	if mins <= 360 {
		return "5h"
	}
	if mins <= 1440 {
		return "daily"
	}
	return "weekly"
}

func parseCodexReset(resetAtRaw, resetAfterRaw string, now time.Time) *int64 {
	if ms := parseResetTimestamp(resetAtRaw); ms != nil {
		return ms
	}
	if resetAfterRaw != "" {
		if secs, err := strconv.ParseFloat(strings.TrimSpace(resetAfterRaw), 64); err == nil && secs > 0 {
			ms := now.Add(time.Duration(secs * float64(time.Second))).UTC().UnixMilli()
			return &ms
		}
	}
	return nil
}

func parseClaudeUnifiedWindows(sig map[string]string, _ time.Time, ts *TargetSnapshot) bool {
	var w5h, w7d *parsedWindow
	if used, ok := parseUtilizationPct(sig["anthropic-ratelimit-unified-5h-utilization"]); ok {
		w5h = &parsedWindow{
			kind:    "5h",
			remPct:  clampPct(100.0 - used),
			resetAt: parseResetTimestamp(sig["anthropic-ratelimit-unified-5h-reset"]),
		}
	}
	if used, ok := parseUtilizationPct(sig["anthropic-ratelimit-unified-7d-utilization"]); ok {
		w7d = &parsedWindow{
			kind:    "weekly",
			remPct:  clampPct(100.0 - used),
			resetAt: parseResetTimestamp(sig["anthropic-ratelimit-unified-7d-reset"]),
		}
	}
	if w5h == nil && w7d == nil {
		return false
	}
	// Prefer weekly as primary when both 7d and 5h exist, with 5h as secondary.
	if w7d != nil {
		applyParsedWindows(ts, w7d, w5h)
	} else {
		applyParsedWindows(ts, w5h, nil)
	}
	return true
}

func parseDevinWindows(sig map[string]string, _ time.Time, ts *TargetSnapshot) bool {
	var daily, weekly *parsedWindow
	if rem, ok := parsePercentValue(sig["daily_quota_remaining_percent"]); ok {
		daily = &parsedWindow{
			kind:    "daily",
			remPct:  clampPct(rem),
			resetAt: parseResetTimestamp(sig["daily_quota_reset_at"]),
		}
	}
	if rem, ok := parsePercentValue(sig["weekly_quota_remaining_percent"]); ok {
		weekly = &parsedWindow{
			kind:    "weekly",
			remPct:  clampPct(rem),
			resetAt: parseResetTimestamp(sig["weekly_quota_reset_at"]),
		}
	}
	if daily == nil && weekly == nil {
		return false
	}
	if daily != nil {
		applyParsedWindows(ts, daily, weekly)
	} else {
		applyParsedWindows(ts, weekly, nil)
	}
	return true
}

func applyParsedWindows(ts *TargetSnapshot, primary, secondary *parsedWindow) {
	if primary != nil {
		p := primary.remPct
		ts.WindowKind = primary.kind
		ts.RemainingPct = &p
		ts.ResetAt = primary.resetAt
	}
	if secondary != nil {
		s := secondary.remPct
		ts.SecondaryKind = secondary.kind
		ts.SecondaryPct = &s
		ts.SecondaryResetAt = secondary.resetAt
	}
}

// parsePercentValue parses a numeric percentage string (e.g. "58", "58.5", "100%").
func parsePercentValue(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	raw = strings.TrimSpace(strings.TrimSuffix(raw, "%"))
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// parseUtilizationPct parses a utilization value that may be either a 0..1
// fraction (e.g. "0.69" -> 69) or a 0..100 percentage (e.g. "69" or "69%" -> 69).
func parseUtilizationPct(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	hasPercent := strings.HasSuffix(raw, "%")
	cleaned := strings.TrimSpace(strings.TrimSuffix(raw, "%"))
	v, err := strconv.ParseFloat(cleaned, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	if !hasPercent && v <= 1.0 {
		v *= 100.0
	}
	return v, true
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*100) / 100
}

func parseResetTimestamp(raw string) *int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		ms := t.UTC().UnixMilli()
		return &ms
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		ms := t.UTC().UnixMilli()
		return &ms
	}
	if iv, err := strconv.ParseInt(raw, 10, 64); err == nil && iv > 0 {
		if iv >= 1_000_000_000_000 {
			return &iv
		}
		ms := iv * 1000
		return &ms
	}
	if fv, err := strconv.ParseFloat(raw, 64); err == nil && fv > 0 && !math.IsNaN(fv) && !math.IsInf(fv, 0) {
		if fv >= 1e12 {
			ms := int64(fv)
			return &ms
		}
		ms := int64(fv * 1000)
		return &ms
	}
	return nil
}

func normalizeAuthStatus(snap cliproxy.AuthSnapshot, remPct *float64, now time.Time) (status, detail string) {
	// 1. Disabled
	if snap.Disabled || strings.EqualFold(snap.Status, "disabled") {
		return "disabled", "Disabled in CLIProxyAPI"
	}

	// 2. Token expired or auth error
	if snap.TokenExpired {
		return "auth_required", "Access token expired — re-authentication required"
	}
	if strings.EqualFold(snap.Status, "error") && isAuthErrorMessage(snap.StatusMessage) {
		if snap.StatusMessage != "" {
			return "auth_required", snap.StatusMessage
		}
		return "auth_required", "Authentication required"
	}

	// 3. Quota exceeded or active account-level cooldown
	credCooldown := activeAccountCooldown(snap.Cooldowns, now)
	if snap.QuotaExceeded || credCooldown != nil {
		st := "warning"
		if snap.Unavailable {
			st = "unavailable"
		}
		return st, formatQuotaOrCooldownDetail(snap, credCooldown, now)
	}

	// 4. Unavailable
	if snap.Unavailable {
		if snap.StatusMessage != "" {
			return "unavailable", snap.StatusMessage
		}
		return "unavailable", "Unavailable in CLIProxyAPI"
	}

	// 5. Low remaining quota (<= 20%)
	provTag := strings.ToUpper(strings.TrimSpace(snap.Provider))
	if provTag == "" {
		provTag = "ACTIVE"
	}
	if remPct != nil && *remPct <= 20 {
		return "warning", fmt.Sprintf("%s · %.0f%% remaining", provTag, *remPct)
	}

	// 6. Partial model degradation
	if snap.UnavailableModels > 0 {
		if snap.TotalModels > 0 {
			return "degraded", fmt.Sprintf("%d/%d models unavailable", snap.UnavailableModels, snap.TotalModels)
		}
		return "degraded", fmt.Sprintf("%d models unavailable", snap.UnavailableModels)
	}

	// 7. Healthy
	if remPct != nil {
		return "healthy", fmt.Sprintf("%s · %.0f%% remaining", provTag, *remPct)
	}
	if snap.TotalModels > 0 {
		return "healthy", fmt.Sprintf("ACTIVE · %d models", snap.TotalModels)
	}
	return "healthy", "ACTIVE"
}

func isAuthErrorMessage(msg string) bool {
	l := strings.ToLower(strings.TrimSpace(msg))
	if l == "" {
		return false
	}
	for _, kw := range []string{
		"unauthorized",
		"unauthenticated",
		"invalid_grant",
		"invalid token",
		"token expired",
		"expired token",
		"re-auth",
		"reauth",
		"sign in",
		"signin",
		"auth failed",
		"authentication",
		"401",
	} {
		if strings.Contains(l, kw) {
			return true
		}
	}
	return false
}

func activeAccountCooldown(cooldowns []cliproxy.AuthCooldown, now time.Time) *cliproxy.AuthCooldown {
	for i := range cooldowns {
		cd := &cooldowns[i]
		if !strings.EqualFold(cd.Scope, "credential") {
			continue
		}
		if cd.RemainingSeconds > 0 || cd.RetryAt.After(now) {
			return cd
		}
	}
	return nil
}

func formatQuotaOrCooldownDetail(snap cliproxy.AuthSnapshot, cd *cliproxy.AuthCooldown, now time.Time) string {
	if cd != nil {
		remSec := cd.RemainingSeconds
		if remSec <= 0 && cd.RetryAt.After(now) {
			remSec = int64(math.Ceil(cd.RetryAt.Sub(now).Seconds()))
		}
		reason := strings.TrimSpace(cd.Reason)
		if reason == "" || reason == "unknown" {
			reason = strings.TrimSpace(snap.QuotaReason)
		}
		if reason != "" && remSec > 0 {
			return fmt.Sprintf("Cooldown (%s · %s remaining)", reason, formatCompactDuration(remSec))
		}
		if remSec > 0 {
			return fmt.Sprintf("Cooldown (%s remaining)", formatCompactDuration(remSec))
		}
		if reason != "" {
			return fmt.Sprintf("Cooldown (%s)", reason)
		}
		return "Account in cooldown"
	}
	if !snap.NextRecoverAt.IsZero() && snap.NextRecoverAt.After(now) {
		remSec := int64(math.Ceil(snap.NextRecoverAt.Sub(now).Seconds()))
		if snap.QuotaReason != "" {
			return fmt.Sprintf("Quota exceeded (%s · %s remaining)", snap.QuotaReason, formatCompactDuration(remSec))
		}
		return fmt.Sprintf("Quota exceeded (%s remaining)", formatCompactDuration(remSec))
	}
	if snap.QuotaReason != "" {
		return "Quota exceeded: " + snap.QuotaReason
	}
	return "Quota exceeded"
}

func formatCompactDuration(seconds int64) string {
	if seconds <= 0 {
		return "0s"
	}
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	mins := (seconds + 30) / 60
	if mins < 60 {
		return fmt.Sprintf("%dm", mins)
	}
	hours := mins / 60
	remMins := mins % 60
	if remMins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh %dm", hours, remMins)
}
