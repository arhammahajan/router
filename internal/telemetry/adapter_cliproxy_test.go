package telemetry

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/cliproxy"
)

type stubCLIProxySource struct {
	snaps []cliproxy.AuthSnapshot
}

func (s stubCLIProxySource) AuthSnapshots(_ time.Time) []cliproxy.AuthSnapshot {
	return s.snaps
}

func assertPtrFloat(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %v", name, want)
	}
	if math.Abs(*got-want) > 0.01 {
		t.Fatalf("%s = %v, want %v", name, *got, want)
	}
}

func assertPtrInt64(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %d", name, want)
	}
	if *got != want {
		t.Fatalf("%s = %d, want %d", name, *got, want)
	}
}

func TestCLIProxyQuotaAdapterCodexSignals(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	secReset := now.Add(48 * time.Hour)

	src := stubCLIProxySource{
		snaps: []cliproxy.AuthSnapshot{
			{
				ID:          "codex-work.json",
				Provider:    "codex",
				AccountHint: "alice@example.com",
				Status:      "active",
				Signals: map[string]string{
					"x-codex-primary-used-percent":        "18",
					"X-Codex-Primary-Window-Minutes":      "300",
					"X-Codex-Primary-Reset-After-Seconds": "7200",
					"X-Codex-Secondary-Used-Percent":      "45.5",
					"X-Codex-Secondary-Window-Minutes":    "10080",
					"X-Codex-Secondary-Reset-At":          secReset.Format(time.RFC3339),
					"X-Codex-Plan-Type":                   "pro",
				},
			},
		},
	}

	adapter := NewCLIProxyQuotaAdapter("cliproxy", src)
	if adapter.Name() != "cliproxyapi:cliproxy" {
		t.Fatalf("Name() = %q, want cliproxyapi:cliproxy", adapter.Name())
	}

	got, err := adapter.Collect(context.Background(), now)
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Collect() len = %d, want 1", len(got))
	}
	s := got[0]
	if s.TargetID != "cliproxy:codex-work.json" || s.Provider != "cliproxy" || s.ProviderKind != "cliproxyapi" {
		t.Fatalf("identity mismatch: %+v", s)
	}
	if s.Label != "alice@example.com" {
		t.Fatalf("Label = %q, want alice@example.com", s.Label)
	}
	if s.Tier != "CODEX · PRO" {
		t.Fatalf("Tier = %q, want CODEX · PRO", s.Tier)
	}
	if s.WindowKind != "5h" || s.SecondaryKind != "weekly" {
		t.Fatalf("windows = (%q, %q), want (5h, weekly)", s.WindowKind, s.SecondaryKind)
	}
	assertPtrFloat(t, "RemainingPct", s.RemainingPct, 82)
	assertPtrFloat(t, "SecondaryPct", s.SecondaryPct, 54.5)
	assertPtrInt64(t, "ResetAt", s.ResetAt, now.Add(2*time.Hour).UnixMilli())
	assertPtrInt64(t, "SecondaryResetAt", s.SecondaryResetAt, secReset.UnixMilli())
	if s.Status != "healthy" {
		t.Fatalf("Status = %q, want healthy", s.Status)
	}
	if s.StatusDetail != "CODEX · 82% remaining" {
		t.Fatalf("StatusDetail = %q, want 'CODEX · 82%% remaining'", s.StatusDetail)
	}
}

func TestCLIProxyQuotaAdapterClaudeUnifiedSignals(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	reset5h := now.Add(3 * time.Hour).Unix()
	reset7d := now.Add(5 * 24 * time.Hour)

	src := stubCLIProxySource{
		snaps: []cliproxy.AuthSnapshot{
			{
				ID:       "claude-max.json",
				Provider: "claude",
				Label:    "Claude Max",
				Plan:     "max",
				Status:   "active",
				Signals: map[string]string{
					// Fraction 0..1 for 7d, 0..100 pct for 5h to test both formats.
					"Anthropic-Ratelimit-Unified-7d-Utilization": "0.69",
					"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d.Format(time.RFC3339),
					"Anthropic-Ratelimit-Unified-5h-Utilization": "25",
					"Anthropic-Ratelimit-Unified-5h-Reset":       "1797778800", // 2026-12-20T15:00:00Z
				},
			},
			{
				ID:       "claude-5h-only.json",
				Provider: "claude",
				Status:   "active",
				Signals: map[string]string{
					"Anthropic-Ratelimit-Unified-5h-Utilization": "0.85",
				},
			},
		},
	}

	adapter := NewCLIProxyQuotaAdapter("cliproxy", src)
	got, err := adapter.Collect(context.Background(), now)
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Collect() len = %d, want 2", len(got))
	}

	// First: weekly primary (31% remaining), 5h secondary (75% remaining).
	s0 := got[0]
	if s0.Tier != "CLAUDE · MAX" {
		t.Fatalf("s0.Tier = %q, want CLAUDE · MAX", s0.Tier)
	}
	if s0.WindowKind != "weekly" || s0.SecondaryKind != "5h" {
		t.Fatalf("s0 windows = (%q, %q), want (weekly, 5h)", s0.WindowKind, s0.SecondaryKind)
	}
	assertPtrFloat(t, "s0.RemainingPct", s0.RemainingPct, 31)
	assertPtrFloat(t, "s0.SecondaryPct", s0.SecondaryPct, 75)
	assertPtrInt64(t, "s0.ResetAt", s0.ResetAt, reset7d.UnixMilli())
	assertPtrInt64(t, "s0.SecondaryResetAt", s0.SecondaryResetAt, reset5h*1000)
	if s0.Status != "healthy" {
		t.Fatalf("s0.Status = %q, want healthy", s0.Status)
	}

	// Second: 5h only (15% remaining -> warning <= 20%, label strips .json).
	s1 := got[1]
	if s1.Label != "claude-5h-only" {
		t.Fatalf("s1.Label = %q, want claude-5h-only", s1.Label)
	}
	if s1.WindowKind != "5h" || s1.SecondaryKind != "" {
		t.Fatalf("s1 windows = (%q, %q), want (5h, '')", s1.WindowKind, s1.SecondaryKind)
	}
	assertPtrFloat(t, "s1.RemainingPct", s1.RemainingPct, 15)
	if s1.Status != "warning" {
		t.Fatalf("s1.Status = %q, want warning", s1.Status)
	}
}

func TestCLIProxyQuotaAdapterDevinSignals(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	dailyReset := now.Add(12 * time.Hour)
	weeklyReset := now.Add(4 * 24 * time.Hour)

	src := stubCLIProxySource{
		snaps: []cliproxy.AuthSnapshot{
			{
				ID:       "devin-1.json",
				Provider: "devin",
				Status:   "active",
				Signals: map[string]string{
					"daily_quota_remaining_percent":  "80%",
					"weekly_quota_remaining_percent": "50%",
					"daily_quota_reset_at":           dailyReset.Format(time.RFC3339),
					"weekly_quota_reset_at":          weeklyReset.Format(time.RFC3339),
					"plan":                           "team",
				},
			},
		},
	}

	adapter := NewCLIProxyQuotaAdapter("cliproxy", src)
	got, err := adapter.Collect(context.Background(), now)
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	s := got[0]
	if s.Tier != "DEVIN · TEAM" {
		t.Fatalf("Tier = %q, want DEVIN · TEAM", s.Tier)
	}
	if s.WindowKind != "daily" || s.SecondaryKind != "weekly" {
		t.Fatalf("windows = (%q, %q), want (daily, weekly)", s.WindowKind, s.SecondaryKind)
	}
	assertPtrFloat(t, "RemainingPct", s.RemainingPct, 80)
	assertPtrFloat(t, "SecondaryPct", s.SecondaryPct, 50)
	assertPtrInt64(t, "ResetAt", s.ResetAt, dailyReset.UnixMilli())
	assertPtrInt64(t, "SecondaryResetAt", s.SecondaryResetAt, weeklyReset.UnixMilli())
	if s.Status != "healthy" {
		t.Fatalf("Status = %q, want healthy", s.Status)
	}
}

func TestCLIProxyQuotaAdapterStatusNormalization(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	recoverAt := now.Add(20 * time.Minute)

	src := stubCLIProxySource{
		snaps: []cliproxy.AuthSnapshot{
			{
				ID:       "disabled.json",
				Provider: "opencode-go",
				Disabled: true,
			},
			{
				ID:           "expired.json",
				Provider:     "codex",
				TokenExpired: true,
			},
			{
				ID:            "auth-err.json",
				Provider:      "claude",
				Status:        "error",
				StatusMessage: "HTTP 401 unauthorized token",
			},
			{
				ID:            "cooldown-warn.json",
				Provider:      "codex",
				Status:        "active",
				QuotaExceeded: true,
				QuotaReason:   "credential_quota",
				NextRecoverAt: recoverAt,
				Cooldowns: []cliproxy.AuthCooldown{
					{
						Scope:            "credential",
						Reason:           "credential_quota",
						RetryAt:          recoverAt,
						RemainingSeconds: 1200,
					},
				},
			},
			{
				ID:            "cooldown-unavail.json",
				Provider:      "codex",
				Unavailable:   true,
				QuotaExceeded: true,
				QuotaReason:   "quota",
				NextRecoverAt: recoverAt,
			},
			{
				ID:                "degraded.json",
				Provider:          "gemini",
				Status:            "active",
				TotalModels:       10,
				UnavailableModels: 2,
			},
			{
				ID:          "healthy-models.json",
				Provider:    "opencode-go",
				Status:      "active",
				TotalModels: 12,
			},
			{
				ID:     "healthy-plain.json",
				Status: "active",
			},
		},
	}

	adapter := NewCLIProxyQuotaAdapter("cliproxy", src)
	got, err := adapter.Collect(context.Background(), now)
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if len(got) != 8 {
		t.Fatalf("Collect() len = %d, want 8", len(got))
	}

	// 0: Disabled
	if got[0].Status != "disabled" || got[0].StatusDetail != "Disabled in CLIProxyAPI" || got[0].Tier != "OPENCODE-GO" {
		t.Fatalf("disabled mismatch: %+v", got[0])
	}
	// 1: TokenExpired
	if got[1].Status != "auth_required" {
		t.Fatalf("expired status = %q, want auth_required", got[1].Status)
	}
	// 2: Error with unauthorized message
	if got[2].Status != "auth_required" {
		t.Fatalf("auth-err status = %q, want auth_required", got[2].Status)
	}
	// 3: QuotaExceeded + credential cooldown -> warning + generic fallback 0% + ResetAt
	if got[3].Status != "warning" || !strings.Contains(got[3].StatusDetail, "20m") {
		t.Fatalf("cooldown-warn mismatch: status=%q detail=%q", got[3].Status, got[3].StatusDetail)
	}
	assertPtrFloat(t, "cooldown-warn.RemainingPct", got[3].RemainingPct, 0)
	assertPtrInt64(t, "cooldown-warn.ResetAt", got[3].ResetAt, recoverAt.UnixMilli())
	// 4: QuotaExceeded + Unavailable -> unavailable
	if got[4].Status != "unavailable" || !strings.Contains(got[4].StatusDetail, "20m") {
		t.Fatalf("cooldown-unavail mismatch: status=%q detail=%q", got[4].Status, got[4].StatusDetail)
	}
	// 5: Degraded models
	if got[5].Status != "degraded" || got[5].StatusDetail != "2/10 models unavailable" {
		t.Fatalf("degraded mismatch: status=%q detail=%q", got[5].Status, got[5].StatusDetail)
	}
	// 6: Healthy with model count
	if got[6].Status != "healthy" || got[6].StatusDetail != "ACTIVE · 12 models" {
		t.Fatalf("healthy-models mismatch: status=%q detail=%q", got[6].Status, got[6].StatusDetail)
	}
	// 7: Healthy plain + default tier
	if got[7].Status != "healthy" || got[7].StatusDetail != "ACTIVE" || got[7].Tier != "CLIPROXYAPI" {
		t.Fatalf("healthy-plain mismatch: %+v", got[7])
	}
}

func TestCLIProxyQuotaAdapterEmptyAndCanceled(t *testing.T) {
	now := time.Now().UTC()

	var nilAdapter *CLIProxyQuotaAdapter
	if snaps, err := nilAdapter.Collect(context.Background(), now); err != nil || snaps != nil {
		t.Fatalf("nil adapter Collect = (%v, %v), want (nil, nil)", snaps, err)
	}

	emptyAdapter := NewCLIProxyQuotaAdapter("cliproxy", stubCLIProxySource{})
	if snaps, err := emptyAdapter.Collect(context.Background(), now); err != nil || snaps != nil {
		t.Fatalf("empty source Collect = (%v, %v), want (nil, nil)", snaps, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := emptyAdapter.Collect(ctx, now); err == nil {
		t.Fatal("canceled context Collect = nil, want context.Canceled")
	}
}
