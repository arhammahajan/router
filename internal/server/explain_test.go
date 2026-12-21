package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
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
