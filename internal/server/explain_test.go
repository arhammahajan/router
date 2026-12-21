package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/telemetry"
)

func explainTestServer(keys ...string) *Server {
	cfg := &config.Config{
		Server: config.Server{
			Host:              "127.0.0.1",
			APIKeys:           keys,
			AuthMode:          "required",
			MaxBodyBytes:      1 << 20,
			MaxConnections:    8,
			MaxGenerations:    8,
			HeaderReadTimeout: 5,
			BodyReadTimeout:   5,
			WriteTimeout:      5,
		},
		Providers: map[string]*config.Provider{
			"anth": {
				Name:           "anth",
				DefaultDialect: config.DialectAnthropic,
				BaseURL:        "https://anth.example.invalid",
				APIKey:         "sk-super-secret-provider-key",
			},
			"chat": {
				Name:           "chat",
				DefaultDialect: config.DialectOpenAIChat,
				BaseURL:        "https://chat.example.invalid/v1",
				APIKey:         "sk-another-secret-key",
			},
		},
		Models: []config.Model{
			{Name: "claude-sonnet-4-5", Provider: "anth", Upstream: "claude-sonnet-4-5"},
			{Name: "big-chat", Provider: "chat", Upstream: "gpt-big"},
			{Name: "disabled-m", Provider: "chat", Upstream: "x", Disabled: true},
		},
		CapabilityOverrides: map[string]capability.Overrides{
			"big-chat": {
				"limits.context_window": capability.IntValue(256000),
				"reasoning.supported":   capability.BoolValue(true),
			},
		},
		Aliases: &config.Aliases{
			Scopes: map[string]map[string]string{
				config.AliasScopeGlobal: {"fast": "big-chat"},
			},
		},
		Routing: &config.Routing{
			AllowedHeaders: []string{"x-profile"},
			Rules: []config.RoutingRule{
				{
					Name:   "profile-big",
					Models: []string{"claude-sonnet-4-5"},
					Target: "big-chat",
					Match: config.RoutingMatch{
						Header:         map[string]string{"x-profile": "TOP-SECRET-HEADER-VALUE"},
						SystemContains: "SECRET_SYSTEM_NEEDLE",
					},
				},
			},
		},
	}
	if len(keys) == 0 {
		cfg.Server.AuthMode = "none"
	}
	return New(cfg)
}

func TestDiagnosticsExplainAuth(t *testing.T) {
	open := explainTestServer()
	rec := httptest.NewRecorder()
	open.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/diagnostics/explain?model=claude-sonnet-4-5", nil))
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "diagnostics_disabled") {
		t.Fatalf("no keys must return 403 diagnostics_disabled, got %d %s", rec.Code, rec.Body.String())
	}

	closed := explainTestServer("router-secret-key")
	// Missing auth -> 401
	rec = httptest.NewRecorder()
	closed.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/diagnostics/explain?model=claude-sonnet-4-5", nil))
	if rec.Code != 401 {
		t.Fatalf("unauthed must be 401, got %d", rec.Code)
	}
	// ?key query rejected -> 401
	rec = httptest.NewRecorder()
	closed.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/diagnostics/explain?model=claude-sonnet-4-5&key=router-secret-key", nil))
	if rec.Code != 401 {
		t.Fatalf("query key must be rejected on /diagnostics/explain, got %d", rec.Code)
	}
	// Header auth succeeds
	req := httptest.NewRequest(http.MethodGet, "/diagnostics/explain?model=claude-sonnet-4-5&ingress=anthropic", nil)
	req.Header.Set("Authorization", "Bearer router-secret-key")
	rec = httptest.NewRecorder()
	closed.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("authed GET explain failed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDiagnosticsExplainPostAndPrivacy(t *testing.T) {
	srv := explainTestServer("router-secret-key")

	payload := `{
		"model": "claude-sonnet-4-5",
		"ingress": "anthropic",
		"user_agent": "claude-cli/2.1.0 (linux)",
		"headers": {
			"X-Profile": "TOP-SECRET-HEADER-VALUE",
			"Authorization": "Bearer client-secret-should-never-echo"
		},
		"body": {
			"model": "claude-sonnet-4-5",
			"system": "PRIVATE_PROMPT_TEXT SECRET_SYSTEM_NEEDLE",
			"messages": [{"role": "user", "content": "CONFIDENTIAL_USER_MESSAGE"}]
		}
	}`
	req := httptest.NewRequest(http.MethodPost, "/diagnostics/explain", strings.NewReader(payload))
	req.Header.Set("X-Api-Key", "router-secret-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST explain failed: %d %s", rec.Code, rec.Body.String())
	}

	raw := rec.Body.String()
	// Privacy & security: no secrets, no prompt text, no header values.
	for _, forbidden := range []string{
		"router-secret-key",
		"sk-super-secret-provider-key",
		"sk-another-secret-key",
		"TOP-SECRET-HEADER-VALUE",
		"client-secret-should-never-echo",
		"PRIVATE_PROMPT_TEXT",
		"SECRET_SYSTEM_NEEDLE",
		"CONFIDENTIAL_USER_MESSAGE",
	} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("explain output leaked %q:\n%s", forbidden, raw)
		}
	}

	var doc struct {
		RequestedModel  string `json:"requested_model"`
		Ingress         string `json:"ingress"`
		Resolved        bool   `json:"resolved"`
		CanonicalModel  string `json:"canonical_model"`
		UpstreamModel   string `json:"upstream_model"`
		Provider        string `json:"provider"`
		UpstreamDialect string `json:"upstream_dialect"`
		Mode            string `json:"mode"`
		Routing         struct {
			Matched           bool     `json:"matched"`
			RuleName          string   `json:"rule_name"`
			MatchedConditions []string `json:"matched_conditions"`
		} `json:"routing"`
		CapabilityOverrides []struct {
			Path   string `json:"path"`
			Source string `json:"source"`
		} `json:"capability_overrides"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Resolved || doc.CanonicalModel != "big-chat" || doc.UpstreamModel != "gpt-big" ||
		doc.Provider != "chat" || doc.UpstreamDialect != "openai-chat" || doc.Mode != "translated" {
		t.Fatalf("unexpected explain doc: %+v", doc)
	}
	if !doc.Routing.Matched || doc.Routing.RuleName != "profile-big" {
		t.Fatalf("expected profile-big rule match, got %+v", doc.Routing)
	}
	if len(doc.CapabilityOverrides) != 2 {
		t.Fatalf("expected 2 capability overrides, got %+v", doc.CapabilityOverrides)
	}

	// Unknown JSON fields rejected with 400
	badReq := httptest.NewRequest(http.MethodPost, "/diagnostics/explain", strings.NewReader(`{"model":"fast","bogus":1}`))
	badReq.Header.Set("X-Api-Key", "router-secret-key")
	badRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != 400 {
		t.Fatalf("unknown field must return 400, got %d", badRec.Code)
	}

	// Bad ingress rejected with 400
	badIng := httptest.NewRequest(http.MethodGet, "/diagnostics/explain?model=fast&ingress=nope", nil)
	badIng.Header.Set("X-Api-Key", "router-secret-key")
	badIngRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badIngRec, badIng)
	if badIngRec.Code != 400 {
		t.Fatalf("bad ingress must return 400, got %d", badIngRec.Code)
	}

	// Disabled model returns 200 with resolved=false and clear reason
	disReq := httptest.NewRequest(http.MethodGet, "/diagnostics/explain?model=disabled-m&ingress=responses", nil)
	disReq.Header.Set("X-Api-Key", "router-secret-key")
	disRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(disRec, disReq)
	if disRec.Code != 200 || !strings.Contains(disRec.Body.String(), `"disabled_reserved"`) {
		t.Fatalf("disabled explain = %d %s", disRec.Code, disRec.Body.String())
	}
}

func TestDiagnosticsExplainFallbacksAndQuotaScores(t *testing.T) {
	cfg := explainTestServer("router-secret-key").cfg
	cfg.Providers["gem"] = &config.Provider{
		Name:           "gem",
		DefaultDialect: config.DialectGemini,
		BaseURL:        "https://gem.example.invalid",
		APIKey:         "sk-gem-secret-key",
	}
	cfg.Models = append(cfg.Models,
		config.Model{Name: "gem-backup", Provider: "gem", Upstream: "gemini-2.5-pro"},
		config.Model{
			Name:                       "quota-route",
			Provider:                   "anth",
			Upstream:                   "claude-sonnet-4-5",
			Fallbacks:                  []string{"big-chat", "gem-backup"},
			ContextWindowFallbacks:     []string{"gem-backup"},
			FallbackStrategy:           config.FallbackStrategyQuota,
			StickySession:              true,
			FallbackOnFirstByteTimeout: true,
		},
		config.Model{
			Name:      "ordered-route",
			Provider:  "anth",
			Upstream:  "claude-sonnet-4-5",
			Fallbacks: []string{"big-chat"},
		},
	)
	srv := New(cfg)

	now := time.Now().UTC()
	in2h := now.Add(2 * time.Hour).UnixMilli()
	remZero := 0.0
	rem50 := 50.0
	srv.SetQuotaSource(telemetry.NewStaticQuotaSource(
		telemetry.TargetSnapshot{
			Provider:     "anth",
			TargetID:     "anth",
			Status:       "ok",
			RemainingPct: &rem50,
			ResetAt:      &in2h,
		},
		telemetry.TargetSnapshot{
			Provider:     "chat",
			TargetID:     "chat",
			Status:       "ok",
			RemainingPct: &remZero,
			ResetAt:      &in2h,
		},
		telemetry.TargetSnapshot{
			Provider:     "gem",
			TargetID:     "gem",
			Status:       "ok",
			RemainingPct: &rem50,
			ResetAt:      &in2h,
		},
	))

	// Plain route omits fallbacks key.
	plainReq := httptest.NewRequest(http.MethodGet, "/diagnostics/explain?model=big-chat&ingress=chat", nil)
	plainReq.Header.Set("Authorization", "Bearer router-secret-key")
	plainRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(plainRec, plainReq)
	if plainRec.Code != 200 || strings.Contains(plainRec.Body.String(), `"fallbacks"`) {
		t.Fatalf("plain route should omit fallbacks: %d %s", plainRec.Code, plainRec.Body.String())
	}

	// Quota fallback route includes full fallback config, target resolution, and live quota scores.
	req := httptest.NewRequest(http.MethodGet, "/diagnostics/explain?model=quota-route&ingress=anthropic", nil)
	req.Header.Set("Authorization", "Bearer router-secret-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("explain failed: %d %s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, secret := range []string{"router-secret-key", "sk-super-secret-provider-key", "sk-another-secret-key", "sk-gem-secret-key"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("explain leaked secret %q: %s", secret, raw)
		}
	}

	var doc struct {
		Fallbacks *struct {
			Strategy                   string  `json:"strategy"`
			StickySession              bool    `json:"sticky_session"`
			StickySessionTTL           float64 `json:"sticky_session_ttl"`
			FallbackOnFirstByteTimeout bool    `json:"fallback_on_first_byte_timeout"`
			Targets                    []struct {
				Route           string `json:"route"`
				Resolved        bool   `json:"resolved"`
				Provider        string `json:"provider"`
				UpstreamModel   string `json:"upstream_model"`
				UpstreamDialect string `json:"upstream_dialect"`
				Mode            string `json:"mode"`
				Healthy         bool   `json:"healthy"`
				QuotaScore      string `json:"quota_score"`
				QuotaSkipped    string `json:"quota_skipped"`
			} `json:"targets"`
			ContextWindowTargets []struct {
				Route           string `json:"route"`
				Resolved        bool   `json:"resolved"`
				Provider        string `json:"provider"`
				UpstreamModel   string `json:"upstream_model"`
				UpstreamDialect string `json:"upstream_dialect"`
				Mode            string `json:"mode"`
				Healthy         bool   `json:"healthy"`
				QuotaScore      string `json:"quota_score"`
				QuotaSkipped    string `json:"quota_skipped"`
			} `json:"context_window_targets"`
		} `json:"fallbacks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Fallbacks == nil {
		t.Fatalf("expected fallbacks section in %s", raw)
	}
	fb := doc.Fallbacks
	if fb.Strategy != "quota" || !fb.StickySession || fb.StickySessionTTL != config.DefaultStickySessionTTL || !fb.FallbackOnFirstByteTimeout {
		t.Fatalf("unexpected fallback settings: %+v", fb)
	}
	if len(fb.Targets) != 2 {
		t.Fatalf("expected 2 targets, got %+v", fb.Targets)
	}
	if fb.Targets[0].Route != "big-chat" || !fb.Targets[0].Resolved || fb.Targets[0].Mode != "translated" ||
		fb.Targets[0].Healthy || fb.Targets[0].QuotaSkipped != telemetry.QuotaSkipZeroHeadroom || fb.Targets[0].QuotaScore != "unknown" {
		t.Fatalf("unexpected exhausted target[0]: %+v", fb.Targets[0])
	}
	if fb.Targets[1].Route != "gem-backup" || !fb.Targets[1].Resolved || fb.Targets[1].Mode != "translated" ||
		!fb.Targets[1].Healthy || fb.Targets[1].QuotaSkipped != "" || fb.Targets[1].QuotaScore == "" || fb.Targets[1].QuotaScore == "unknown" {
		t.Fatalf("unexpected scored target[1]: %+v", fb.Targets[1])
	}
	if len(fb.ContextWindowTargets) != 1 || !fb.ContextWindowTargets[0].Healthy || fb.ContextWindowTargets[0].QuotaScore == "" {
		t.Fatalf("unexpected context_window_targets: %+v", fb.ContextWindowTargets)
	}

	// Verify ordered route omits quota scores and leaves sticky_session_ttl omitted when sticky is false.
	ordReq := httptest.NewRequest(http.MethodGet, "/diagnostics/explain?model=ordered-route&ingress=anthropic", nil)
	ordReq.Header.Set("Authorization", "Bearer router-secret-key")
	ordRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ordRec, ordReq)
	if ordRec.Code != 200 {
		t.Fatalf("ordered explain failed: %d %s", ordRec.Code, ordRec.Body.String())
	}
	ordRaw := ordRec.Body.String()
	if strings.Contains(ordRaw, `"quota_score"`) || strings.Contains(ordRaw, `"sticky_session_ttl"`) {
		t.Fatalf("ordered non-sticky explain should omit quota_score and sticky_session_ttl: %s", ordRaw)
	}
	if !strings.Contains(ordRaw, `"strategy":"ordered"`) {
		t.Fatalf("ordered explain missing strategy: %s", ordRaw)
	}
}
