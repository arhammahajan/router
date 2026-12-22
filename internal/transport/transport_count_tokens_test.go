package transport

import (
	"testing"

	"github.com/arhammahajan/router/internal/config"
)

func boolPtr(b bool) *bool { return &b }

func TestCountTokensEnabledOptInForNonAnthropic(t *testing.T) {
	cases := []struct {
		name    string
		dialect string
		baseURL string
		flag    *bool
		want    bool
	}{
		{"responses omitted on official host", config.DialectOpenAIResponses, "https://api.openai.com/v1", nil, true},
		{"responses omitted on another host", config.DialectOpenAIResponses, "https://proxy.example/v1", nil, false},
		{"responses explicit true", config.DialectOpenAIResponses, "https://proxy.example/v1", boolPtr(true), true},
		{"responses explicit false", config.DialectOpenAIResponses, "https://api.openai.com/v1", boolPtr(false), false},
		{"gemini omitted on official host", config.DialectGemini, "https://generativelanguage.googleapis.com", nil, true},
		{"gemini omitted on another host", config.DialectGemini, "https://proxy.example", nil, false},
		{"gemini explicit true", config.DialectGemini, "https://proxy.example", boolPtr(true), true},
		{"gemini explicit false", config.DialectGemini, "https://generativelanguage.googleapis.com", boolPtr(false), false},
		{"anthropic first-party omitted", config.DialectAnthropic, "https://api.anthropic.com", nil, true},
		{"anthropic first-party explicit false", config.DialectAnthropic, "https://api.anthropic.com", boolPtr(false), false},
		{"anthropic custom omitted", config.DialectAnthropic, "https://proxy.example", nil, false},
		{"anthropic custom explicit true", config.DialectAnthropic, "https://proxy.example", boolPtr(true), true},
		{"chat omitted on official host", config.DialectOpenAIChat, "https://api.openai.com/v1", nil, true},
		{"chat explicit true", config.DialectOpenAIChat, "https://proxy.example/v1", boolPtr(true), true},
		{"chat omitted on another host", config.DialectOpenAIChat, "https://proxy.example/v1", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &config.Provider{
				Name:           "p",
				DefaultDialect: tc.dialect,
				BaseURL:        tc.baseURL,
				CountTokens:    tc.flag,
			}
			if got := CountTokensEnabled(p); got != tc.want {
				t.Fatalf("CountTokensEnabled = %v, want %v", got, tc.want)
			}
		})
	}
	if CountTokensEnabled(nil) {
		t.Fatal("nil provider must not enable count_tokens")
	}
}

func TestCountTokensAllowedTwoGate(t *testing.T) {
	cases := []struct {
		name              string
		defaultDialect    string
		supportedDialects []string
		baseURL           string
		flag              *bool
		dest              string
		want              bool
	}{
		// First-party Anthropic auto-detection must NOT grant non-Anthropic overrides.
		{"anthropic first-party native", config.DialectAnthropic, nil, "https://api.anthropic.com", nil, config.DialectAnthropic, true},
		{"anthropic first-party override responses", config.DialectAnthropic, nil, "https://api.anthropic.com", nil, config.DialectOpenAIResponses, false},
		{"anthropic first-party override gemini", config.DialectAnthropic, nil, "https://api.anthropic.com", nil, config.DialectGemini, false},
		{"anthropic first-party override chat", config.DialectAnthropic, nil, "https://api.anthropic.com", nil, config.DialectOpenAIChat, false},

		// Explicit true allows the provider's own default dialect and refuses chat.
		{"anthropic true -> anthropic", config.DialectAnthropic, []string{config.DialectAnthropic}, "https://gw.example", boolPtr(true), config.DialectAnthropic, true},
		{"responses true -> responses", config.DialectOpenAIResponses, []string{config.DialectOpenAIResponses}, "https://gw.example/v1", boolPtr(true), config.DialectOpenAIResponses, true},
		{"gemini true -> gemini", config.DialectGemini, []string{config.DialectGemini}, "https://gw.example", boolPtr(true), config.DialectGemini, true},

		// KB-8: single-dialect providers with count_tokens = true must NOT authorize
		// route-level overrides to other dialects they do not natively support.
		{"anthropic true -> responses refused", config.DialectAnthropic, []string{config.DialectAnthropic}, "https://gw.example", boolPtr(true), config.DialectOpenAIResponses, false},
		{"anthropic true -> gemini refused", config.DialectAnthropic, []string{config.DialectAnthropic}, "https://gw.example", boolPtr(true), config.DialectGemini, false},
		{"anthropic true -> chat refused", config.DialectAnthropic, []string{config.DialectAnthropic}, "https://gw.example", boolPtr(true), config.DialectOpenAIChat, false},
		{"responses true -> gemini refused", config.DialectOpenAIResponses, []string{config.DialectOpenAIResponses}, "https://gw.example/v1", boolPtr(true), config.DialectGemini, false},
		{"responses true -> anthropic refused", config.DialectOpenAIResponses, []string{config.DialectOpenAIResponses}, "https://gw.example/v1", boolPtr(true), config.DialectAnthropic, false},
		{"responses true -> chat refused", config.DialectOpenAIResponses, []string{config.DialectOpenAIResponses}, "https://gw.example/v1", boolPtr(true), config.DialectOpenAIChat, false},
		{"gemini true -> responses refused", config.DialectGemini, []string{config.DialectGemini}, "https://gw.example", boolPtr(true), config.DialectOpenAIResponses, false},
		{"gemini true -> anthropic refused", config.DialectGemini, []string{config.DialectGemini}, "https://gw.example", boolPtr(true), config.DialectAnthropic, false},
		{"gemini true -> chat refused", config.DialectGemini, []string{config.DialectGemini}, "https://gw.example", boolPtr(true), config.DialectOpenAIChat, false},

		// Multi-dialect providers authorize only natively supported counting dialects.
		{"multi-dialect anthropic+responses true -> anthropic", config.DialectAnthropic, []string{config.DialectAnthropic, config.DialectOpenAIResponses}, "https://gw.example", boolPtr(true), config.DialectAnthropic, true},
		{"multi-dialect anthropic+responses true -> responses", config.DialectAnthropic, []string{config.DialectAnthropic, config.DialectOpenAIResponses}, "https://gw.example", boolPtr(true), config.DialectOpenAIResponses, true},
		{"multi-dialect anthropic+responses true -> gemini refused", config.DialectAnthropic, []string{config.DialectAnthropic, config.DialectOpenAIResponses}, "https://gw.example", boolPtr(true), config.DialectGemini, false},
		{"multi-dialect anthropic+responses true -> chat refused", config.DialectAnthropic, []string{config.DialectAnthropic, config.DialectOpenAIResponses}, "https://gw.example", boolPtr(true), config.DialectOpenAIChat, false},

		// Hard disable and omitted on non-Anthropic refuse all destinations.
		{"responses false -> responses", config.DialectOpenAIResponses, nil, "https://gw.example/v1", boolPtr(false), config.DialectOpenAIResponses, false},
		{"responses nil -> responses", config.DialectOpenAIResponses, nil, "https://gw.example/v1", nil, config.DialectOpenAIResponses, false},
		{"gemini false -> gemini", config.DialectGemini, nil, "https://gw.example", boolPtr(false), config.DialectGemini, false},
		{"gemini nil -> gemini", config.DialectGemini, nil, "https://gw.example", nil, config.DialectGemini, false},

		// Chat provider refuses all overrides.
		{"chat nil -> responses", config.DialectOpenAIChat, nil, "https://gw.example/v1", nil, config.DialectOpenAIResponses, false},
		{"chat nil -> gemini", config.DialectOpenAIChat, nil, "https://gw.example/v1", nil, config.DialectGemini, false},
		{"chat nil -> anthropic", config.DialectOpenAIChat, nil, "https://gw.example/v1", nil, config.DialectAnthropic, false},
		{"chat true -> responses", config.DialectOpenAIChat, nil, "https://gw.example/v1", boolPtr(true), config.DialectOpenAIResponses, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &config.Provider{
				Name:              "p",
				DefaultDialect:    tc.defaultDialect,
				SupportedDialects: tc.supportedDialects,
				BaseURL:           tc.baseURL,
				CountTokens:       tc.flag,
			}
			if got := CountTokensAllowed(p, tc.dest); got != tc.want {
				t.Fatalf("CountTokensAllowed(%s, dest=%s) = %v, want %v", tc.defaultDialect, tc.dest, got, tc.want)
			}
		})
	}
}

func TestResponsesAndGeminiCountTokensURLs(t *testing.T) {
	respCases := []struct {
		base, want string
	}{
		{"https://api.openai.com/v1", "https://api.openai.com/v1/responses/input_tokens"},
		{"https://api.openai.com/v1/", "https://api.openai.com/v1/responses/input_tokens"},
		{"https://api.openai.com/v1/responses", "https://api.openai.com/v1/responses/input_tokens"},
		{"https://api.openai.com/v1/responses/", "https://api.openai.com/v1/responses/input_tokens"},
		{"https://proxy.example", "https://proxy.example/responses/input_tokens"},
	}
	for _, tc := range respCases {
		got, rerr := ResponsesCountTokensURL(tc.base)
		if rerr != nil || got != tc.want {
			t.Fatalf("ResponsesCountTokensURL(%q) = (%q, %v), want %q", tc.base, got, rerr, tc.want)
		}
	}

	gemCases := []struct {
		base, model, want string
	}{
		{"https://generativelanguage.googleapis.com", "gemini-2.5-flash", "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:countTokens"},
		{"https://generativelanguage.googleapis.com/v1beta", "models/gemini-2.5-flash", "https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-flash:countTokens"},
		{"https://generativelanguage.googleapis.com/v1", "gemini-2.5-pro", "https://generativelanguage.googleapis.com/v1/models/gemini-2.5-pro:countTokens"},
		{"https://generativelanguage.googleapis.com/v1beta", "tunedModels/custom-1", "https://generativelanguage.googleapis.com/v1beta/tunedModels/custom-1:countTokens"},
	}
	for _, tc := range gemCases {
		got, rerr := GeminiCountTokensURL(tc.base, tc.model)
		if rerr != nil || got != tc.want {
			t.Fatalf("GeminiCountTokensURL(%q, %q) = (%q, %v), want %q", tc.base, tc.model, got, rerr, tc.want)
		}
	}

	if _, rerr := GeminiCountTokensURL("https://generativelanguage.googleapis.com", "../escape"); rerr == nil || rerr.Status != 400 {
		t.Fatalf("expected 400 on traversal model, got %v", rerr)
	}

	// CountTokensEndpoint dispatches by dialect and refuses chat/nil.
	p := &config.Provider{Name: "p", DefaultDialect: config.DialectOpenAIResponses, BaseURL: "https://up.example/v1"}
	if u, rerr := CountTokensEndpoint(p, config.DialectOpenAIResponses, "gpt-5"); rerr != nil || u != "https://up.example/v1/responses/input_tokens" {
		t.Fatalf("responses endpoint = (%q, %v)", u, rerr)
	}
	if u, rerr := CountTokensEndpoint(p, config.DialectGemini, "gemini-2.5-flash"); rerr != nil || u != "https://up.example/v1/models/gemini-2.5-flash:countTokens" {
		t.Fatalf("gemini endpoint = (%q, %v)", u, rerr)
	}
	if u, rerr := CountTokensEndpoint(p, config.DialectAnthropic, "claude-3-5-sonnet"); rerr != nil || u != "https://up.example/v1/messages/count_tokens" {
		t.Fatalf("anthropic endpoint = (%q, %v)", u, rerr)
	}
	if _, rerr := CountTokensEndpoint(p, config.DialectOpenAIChat, "gpt-4o"); rerr == nil || rerr.Status != 400 {
		t.Fatalf("chat count endpoint must fail with 400, got %v", rerr)
	}
	if _, rerr := CountTokensEndpoint(nil, config.DialectOpenAIResponses, "gpt-5"); rerr == nil || rerr.Status != 500 {
		t.Fatalf("nil provider must fail with 500, got %v", rerr)
	}
}
