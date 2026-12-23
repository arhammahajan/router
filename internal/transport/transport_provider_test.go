package transport

import (
	"net/http"
	"testing"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
)

func TestAuthHeadersNilProvider(t *testing.T) {
	h := AuthHeaders(nil, config.DialectOpenAIChat)
	if h == nil || len(h) != 0 {
		t.Fatalf("AuthHeaders(nil, ...) = %v, want empty non-nil map", h)
	}
}

func TestAuthHeadersGenericProviderAndModelOverride(t *testing.T) {
	cases := []struct {
		name           string
		defaultDialect string
		destDialect    string
		authHeader     string
		wantKey        string
		wantVal        string
	}{
		{
			name:           "openai-chat default",
			defaultDialect: config.DialectOpenAIChat,
			destDialect:    config.DialectOpenAIChat,
			wantKey:        "Authorization",
			wantVal:        "Bearer k",
		},
		{
			name:           "openai-chat with anthropic model override stays bearer",
			defaultDialect: config.DialectOpenAIChat,
			destDialect:    config.DialectAnthropic,
			wantKey:        "Authorization",
			wantVal:        "Bearer k",
		},
		{
			name:           "anthropic with openai-chat model override stays x-api-key",
			defaultDialect: config.DialectAnthropic,
			destDialect:    config.DialectOpenAIChat,
			wantKey:        "x-api-key",
			wantVal:        "k",
		},
		{
			name:           "gemini with anthropic model override stays x-goog-api-key",
			defaultDialect: config.DialectGemini,
			destDialect:    config.DialectAnthropic,
			wantKey:        "x-goog-api-key",
			wantVal:        "k",
		},
		{
			name:           "explicit auth_header always wins",
			defaultDialect: config.DialectAnthropic,
			destDialect:    config.DialectAnthropic,
			authHeader:     "bearer",
			wantKey:        "Authorization",
			wantVal:        "Bearer k",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &config.Provider{
				Name:              "gen",
				Kind:              provider.KindGeneric,
				DefaultDialect:    tc.defaultDialect,
				SupportedDialects: []string{tc.defaultDialect},
				BaseURL:           "https://gen.example",
				APIKey:            "k",
				AuthHeader:        tc.authHeader,
			}
			got := AuthHeaders(p, tc.destDialect)
			if len(got) != 1 || got[tc.wantKey] != tc.wantVal {
				t.Fatalf("AuthHeaders(%q -> %q) = %v, want %s=%q",
					tc.defaultDialect, tc.destDialect, got, tc.wantKey, tc.wantVal)
			}
		})
	}
}

func TestAuthHeadersCLIProxyAPIMultiDialect(t *testing.T) {
	supported := []string{
		config.DialectOpenAIChat,
		config.DialectOpenAIResponses,
		config.DialectAnthropic,
	}

	p := &config.Provider{
		Name:              provider.CLIProxyAPIProviderName,
		Kind:              provider.KindCLIProxyAPI,
		DefaultDialect:    config.DialectOpenAIChat,
		SupportedDialects: supported,
		BaseURL:           "http://127.0.0.1:8317/v1",
		APIKey:            "cli-secret",
	}

	for _, dest := range []string{config.DialectOpenAIChat, config.DialectOpenAIResponses} {
		got := AuthHeaders(p, dest)
		if len(got) != 1 || got["Authorization"] != "Bearer cli-secret" {
			t.Fatalf("cliproxyapi dest=%s: got %v, want Authorization=Bearer cli-secret", dest, got)
		}
		out := OutboundHeaders(http.Header{}, p, "chat", dest, "", false)
		if out["Authorization"] != "Bearer cli-secret" {
			t.Fatalf("cliproxyapi OutboundHeaders dest=%s: got %v", dest, out)
		}
		if _, ok := out["X-Api-Key"]; ok {
			t.Fatalf("cliproxyapi OutboundHeaders dest=%s must not set X-Api-Key: %v", dest, out)
		}
	}

	got := AuthHeaders(p, config.DialectAnthropic)
	if len(got) != 1 || got["x-api-key"] != "cli-secret" {
		t.Fatalf("cliproxyapi dest=anthropic: got %v, want x-api-key=cli-secret", got)
	}
	out := OutboundHeaders(http.Header{}, p, "messages", config.DialectAnthropic, "", false)
	if out["X-Api-Key"] != "cli-secret" {
		t.Fatalf("cliproxyapi OutboundHeaders dest=anthropic: got %v", out)
	}
	if _, ok := out["Authorization"]; ok {
		t.Fatalf("cliproxyapi OutboundHeaders dest=anthropic must not set Authorization: %v", out)
	}

	// Explicit AuthHeader="bearer" override stays Bearer even on anthropic.
	pBearer := &config.Provider{
		Name:              provider.CLIProxyAPIProviderName,
		Kind:              provider.KindCLIProxyAPI,
		DefaultDialect:    config.DialectOpenAIChat,
		SupportedDialects: supported,
		BaseURL:           "http://127.0.0.1:8317/v1",
		APIKey:            "cli-secret",
		AuthHeader:        "bearer",
	}
	gotOverride := AuthHeaders(pBearer, config.DialectAnthropic)
	if len(gotOverride) != 1 || gotOverride["Authorization"] != "Bearer cli-secret" {
		t.Fatalf("cliproxyapi bearer override dest=anthropic: got %v, want Authorization=Bearer cli-secret", gotOverride)
	}
	outOverride := OutboundHeaders(http.Header{}, pBearer, "messages", config.DialectAnthropic, "", false)
	if outOverride["Authorization"] != "Bearer cli-secret" {
		t.Fatalf("cliproxyapi OutboundHeaders bearer override dest=anthropic: got %v", outOverride)
	}
	if _, ok := outOverride["X-Api-Key"]; ok {
		t.Fatalf("cliproxyapi OutboundHeaders bearer override must not set X-Api-Key: %v", outOverride)
	}
}

func TestAuthHeadersBifrostMultiDialect(t *testing.T) {
	supported := []string{
		config.DialectOpenAIChat,
		config.DialectOpenAIResponses,
		config.DialectAnthropic,
	}

	p := &config.Provider{
		Name:              provider.BifrostProviderName,
		Kind:              provider.KindBifrost,
		DefaultDialect:    config.DialectOpenAIChat,
		SupportedDialects: supported,
		BaseURL:           "http://127.0.0.1:8080/v1",
		APIKey:            "bf-secret",
	}

	for _, dest := range []string{config.DialectOpenAIChat, config.DialectOpenAIResponses} {
		got := AuthHeaders(p, dest)
		if len(got) != 1 || got["Authorization"] != "Bearer bf-secret" {
			t.Fatalf("bifrost dest=%s: got %v, want Authorization=Bearer bf-secret", dest, got)
		}
		out := OutboundHeaders(http.Header{}, p, "chat", dest, "", false)
		if out["Authorization"] != "Bearer bf-secret" {
			t.Fatalf("bifrost OutboundHeaders dest=%s: got %v", dest, out)
		}
		if _, ok := out["X-Api-Key"]; ok {
			t.Fatalf("bifrost OutboundHeaders dest=%s must not set X-Api-Key: %v", dest, out)
		}
	}

	got := AuthHeaders(p, config.DialectAnthropic)
	if len(got) != 1 || got["x-api-key"] != "bf-secret" {
		t.Fatalf("bifrost dest=anthropic: got %v, want x-api-key=bf-secret", got)
	}
	out := OutboundHeaders(http.Header{}, p, "messages", config.DialectAnthropic, "", false)
	if out["X-Api-Key"] != "bf-secret" {
		t.Fatalf("bifrost OutboundHeaders dest=anthropic: got %v", out)
	}
	if _, ok := out["Authorization"]; ok {
		t.Fatalf("bifrost OutboundHeaders dest=anthropic must not set Authorization: %v", out)
	}

	// Explicit AuthHeader="bearer" override stays Bearer even on anthropic.
	pBearer := &config.Provider{
		Name:              provider.BifrostProviderName,
		Kind:              provider.KindBifrost,
		DefaultDialect:    config.DialectOpenAIChat,
		SupportedDialects: supported,
		BaseURL:           "http://127.0.0.1:8080/v1",
		APIKey:            "bf-secret",
		AuthHeader:        "bearer",
	}
	gotOverride := AuthHeaders(pBearer, config.DialectAnthropic)
	if len(gotOverride) != 1 || gotOverride["Authorization"] != "Bearer bf-secret" {
		t.Fatalf("bifrost bearer override dest=anthropic: got %v, want Authorization=Bearer bf-secret", gotOverride)
	}
	outOverride := OutboundHeaders(http.Header{}, pBearer, "messages", config.DialectAnthropic, "", false)
	if outOverride["Authorization"] != "Bearer bf-secret" {
		t.Fatalf("bifrost OutboundHeaders bearer override dest=anthropic: got %v", outOverride)
	}
	if _, ok := outOverride["X-Api-Key"]; ok {
		t.Fatalf("bifrost OutboundHeaders bearer override must not set X-Api-Key: %v", outOverride)
	}
}

func TestAuthHeadersLlamaCppAndStrataMultiDialect(t *testing.T) {
	supported := []string{config.DialectOpenAIChat, config.DialectAnthropic}
	for _, kind := range []string{provider.KindLlamaCpp, provider.KindStrata} {
		t.Run(kind, func(t *testing.T) {
			p := &config.Provider{
				Name:              kind + "-local",
				Kind:              kind,
				DefaultDialect:    config.DialectOpenAIChat,
				SupportedDialects: supported,
				BaseURL:           "http://127.0.0.1:9931/v1",
				APIKey:            "local-key",
			}

			gotChat := AuthHeaders(p, config.DialectOpenAIChat)
			if len(gotChat) != 1 || gotChat["Authorization"] != "Bearer local-key" {
				t.Fatalf("%s dest=openai-chat: got %v, want Authorization=Bearer local-key", kind, gotChat)
			}

			gotAnth := AuthHeaders(p, config.DialectAnthropic)
			if len(gotAnth) != 1 || gotAnth["x-api-key"] != "local-key" {
				t.Fatalf("%s dest=anthropic: got %v, want x-api-key=local-key", kind, gotAnth)
			}

			outAnth := OutboundHeaders(http.Header{}, p, "messages", config.DialectAnthropic, "", false)
			if outAnth["X-Api-Key"] != "local-key" {
				t.Fatalf("%s OutboundHeaders dest=anthropic: got %v", kind, outAnth)
			}
			if _, ok := outAnth["Authorization"]; ok {
				t.Fatalf("%s OutboundHeaders dest=anthropic must not set Authorization: %v", kind, outAnth)
			}

			// Explicit AuthHeader="bearer" wins on anthropic too.
			p.AuthHeader = "bearer"
			gotOverride := AuthHeaders(p, config.DialectAnthropic)
			if len(gotOverride) != 1 || gotOverride["Authorization"] != "Bearer local-key" {
				t.Fatalf("%s bearer override dest=anthropic: got %v", kind, gotOverride)
			}
		})
	}
}

func TestCountTokensDialectPerProviderKind(t *testing.T) {
	yes := true
	chat, anthropic, responses := config.DialectOpenAIChat, config.DialectAnthropic, config.DialectOpenAIResponses
	cases := []struct {
		kind string
		flag *bool
		dest string
		want string
	}{
		{provider.KindLlamaCpp, nil, chat, chat},
		{provider.KindStrata, nil, anthropic, anthropic},
		{provider.KindBasalt, nil, chat, chat},
		{provider.KindLlamaSwap, nil, chat, chat},
		{provider.KindUnobserved, nil, chat, ""},
		{provider.KindCLIProxyAPI, nil, chat, ""},
		{provider.KindCLIProxyAPI, &yes, chat, anthropic},
		{provider.KindBifrost, &yes, chat, responses},
		{provider.KindBifrost, &yes, anthropic, anthropic},
		{provider.KindGeneric, &yes, config.DialectGemini, ""},
	}
	for _, tc := range cases {
		p := &config.Provider{Kind: tc.kind, DefaultDialect: chat, SupportedDialects: []string{chat, anthropic},
			BaseURL: "http://127.0.0.1:9/v1", CountTokens: tc.flag}
		if got, ok := CountTokensDialect(p, tc.dest); got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s to %s = %q, %v, want %q", tc.kind, tc.dest, got, ok, tc.want)
		}
	}
}

func TestLocalServerURL(t *testing.T) {
	p := &config.Provider{Kind: provider.KindLlamaCpp, BaseURL: "http://h:1/v1"}
	if got := LocalServerURL(p, "a/b c", "/tokenize"); got != "http://h:1/tokenize" {
		t.Errorf("llama.cpp: %s", got)
	}
	p.Kind = provider.KindLlamaSwap
	if got := LocalServerURL(p, "a/b c", "/tokenize"); got != "http://h:1/upstream/a/b%20c/tokenize" {
		t.Errorf("llama-swap: %s", got)
	}
}

// Providers that serve Gemini beside /v1 must get translated requests on the
// same path as native ones.
func TestTranslatedEndpointUsesProviderGeminiPath(t *testing.T) {
	for kind, base := range map[string]string{
		provider.KindGeneric:     "http://h:1/v1",
		provider.KindCLIProxyAPI: "http://h:1/v1beta",
		provider.KindBifrost:     "http://h:1/genai/v1beta",
	} {
		p := &config.Provider{Name: kind, Kind: kind, BaseURL: "http://h:1/v1"}
		if got, rerr := TranslatedEndpoint(p, config.DialectGemini, "g", false); rerr != nil || got != base+"/models/g:generateContent" {
			t.Errorf("%s: %q %v", kind, got, rerr)
		}
		if got, rerr := TranslatedEndpoint(p, config.DialectGemini, "g", true); rerr != nil || got != base+"/models/g:streamGenerateContent?alt=sse" {
			t.Errorf("%s stream: %q %v", kind, got, rerr)
		}
	}
}

func TestGenerationEndpointDelegatesToProviderPlugin(t *testing.T) {
	if _, rerr := GenerationEndpoint(nil, config.DialectOpenAIChat); rerr == nil || rerr.Status != 500 {
		t.Fatalf("nil provider must return RouterError 500, got %v", rerr)
	}
	for _, kind := range []string{provider.KindGeneric, provider.KindCLIProxyAPI, provider.KindLlamaCpp, provider.KindStrata} {
		p := &config.Provider{
			Name:           kind,
			Kind:           kind,
			DefaultDialect: config.DialectOpenAIChat,
			BaseURL:        "http://127.0.0.1:8080/v1",
		}
		gotDefault, rerr := GenerationEndpoint(p, "")
		if rerr != nil || gotDefault != "http://127.0.0.1:8080/v1/chat/completions" {
			t.Fatalf("%s default endpoint = %q err=%v", kind, gotDefault, rerr)
		}
		gotAnth, rerr := GenerationEndpoint(p, config.DialectAnthropic)
		if rerr != nil || gotAnth != "http://127.0.0.1:8080/v1/messages" {
			t.Fatalf("%s anthropic endpoint = %q err=%v", kind, gotAnth, rerr)
		}
		if _, rerr := GenerationEndpoint(p, "bogus"); rerr == nil || rerr.Status != 500 {
			t.Fatalf("%s bogus dialect must return RouterError 500, got %v", kind, rerr)
		}
	}

	// Bifrost uses /anthropic/v1/messages and /genai/v1beta paths.
	bf := &config.Provider{
		Name:           provider.BifrostProviderName,
		Kind:           provider.KindBifrost,
		DefaultDialect: config.DialectOpenAIChat,
		BaseURL:        "http://127.0.0.1:8080/v1",
	}
	if got, rerr := GenerationEndpoint(bf, ""); rerr != nil || got != "http://127.0.0.1:8080/v1/chat/completions" {
		t.Fatalf("bifrost default endpoint = %q err=%v", got, rerr)
	}
	if got, rerr := GenerationEndpoint(bf, config.DialectOpenAIResponses); rerr != nil || got != "http://127.0.0.1:8080/v1/responses" {
		t.Fatalf("bifrost responses endpoint = %q err=%v", got, rerr)
	}
	if got, rerr := GenerationEndpoint(bf, config.DialectAnthropic); rerr != nil || got != "http://127.0.0.1:8080/anthropic/v1/messages" {
		t.Fatalf("bifrost anthropic endpoint = %q err=%v", got, rerr)
	}
	if got, rerr := GenerationEndpoint(bf, config.DialectGemini); rerr != nil || got != "http://127.0.0.1:8080/genai/v1beta" {
		t.Fatalf("bifrost gemini endpoint = %q err=%v", got, rerr)
	}
	if _, rerr := GenerationEndpoint(bf, "bogus"); rerr == nil || rerr.Status != 500 {
		t.Fatalf("bifrost bogus dialect must return RouterError 500, got %v", rerr)
	}
}
