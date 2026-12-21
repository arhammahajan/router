package transport

import (
	"net/http"
	"testing"

	"github.com/arhammahajan/router/internal/config"
)

func TestOutboundAnthropicBetaModesAcrossPaths(t *testing.T) {
	paths := []struct {
		name    string
		prov    func(mode string, allow []string) *config.Provider
		ingress string
		dest    string
	}{
		{
			name: "native messages",
			prov: func(mode string, allow []string) *config.Provider {
				p := testProvider(config.DialectAnthropic, "https://up.example")
				p.AnthropicBeta = mode
				p.AnthropicBetaAllow = allow
				return p
			},
			ingress: "messages",
			dest:    config.DialectAnthropic,
		},
		{
			name: "translated chat to anthropic",
			prov: func(mode string, allow []string) *config.Provider {
				p := testProvider(config.DialectAnthropic, "https://up.example")
				p.AnthropicBeta = mode
				p.AnthropicBetaAllow = allow
				return p
			},
			ingress: "chat",
			dest:    config.DialectAnthropic,
		},
		{
			name: "translated responses to anthropic",
			prov: func(mode string, allow []string) *config.Provider {
				p := testProvider(config.DialectAnthropic, "https://up.example")
				p.AnthropicBeta = mode
				p.AnthropicBetaAllow = allow
				return p
			},
			ingress: "responses",
			dest:    config.DialectAnthropic,
		},
		{
			name: "translated gemini to anthropic",
			prov: func(mode string, allow []string) *config.Provider {
				p := testProvider(config.DialectAnthropic, "https://up.example")
				p.AnthropicBeta = mode
				p.AnthropicBetaAllow = allow
				return p
			},
			ingress: "gemini",
			dest:    config.DialectAnthropic,
		},
		{
			name: "native count_tokens",
			prov: func(mode string, allow []string) *config.Provider {
				p := testProvider(config.DialectAnthropic, "https://up.example")
				p.AnthropicBeta = mode
				p.AnthropicBetaAllow = allow
				return p
			},
			ingress: "count_tokens",
			dest:    config.DialectAnthropic,
		},
		{
			name: "route dialect override native anthropic on chat-default provider",
			prov: func(mode string, allow []string) *config.Provider {
				p := testProvider(config.DialectOpenAIChat, "https://up.example")
				p.AnthropicBeta = mode
				p.AnthropicBetaAllow = allow
				return p
			},
			ingress: "messages",
			dest:    config.DialectAnthropic,
		},
		{
			name: "route dialect override translated chat to anthropic on chat-default provider",
			prov: func(mode string, allow []string) *config.Provider {
				p := testProvider(config.DialectOpenAIChat, "https://up.example")
				p.AnthropicBeta = mode
				p.AnthropicBetaAllow = allow
				return p
			},
			ingress: "chat",
			dest:    config.DialectAnthropic,
		},
	}

	const rawHeader = " prompt-caching-2024-07-31 , claude-code-20250219 , interleaved-thinking-2025-05-14 "
	allow := []string{"prompt-caching-2024-07-31", "interleaved-thinking-2025-05-14"}

	for _, tc := range paths {
		t.Run(tc.name, func(t *testing.T) {
			in := http.Header{}
			in.Set("Anthropic-Beta", rawHeader)
			in.Set("Anthropic-Version", "2023-06-01")

			// Default (empty string) must leave passthrough completely unchanged.
			outDefault := OutboundHeaders(in, tc.prov("", nil), tc.ingress, tc.dest, "", false)
			if got := outDefault["Anthropic-Beta"]; got != rawHeader {
				t.Fatalf("default passthrough changed header: got %q, want %q", got, rawHeader)
			}

			// Explicit passthrough must leave header unchanged.
			outPass := OutboundHeaders(in, tc.prov(config.AnthropicBetaPassthrough, nil), tc.ingress, tc.dest, "", false)
			if got := outPass["Anthropic-Beta"]; got != rawHeader {
				t.Fatalf("explicit passthrough changed header: got %q, want %q", got, rawHeader)
			}

			// Drop mode must remove Anthropic-Beta while keeping Anthropic-Version.
			outDrop := OutboundHeaders(in, tc.prov(config.AnthropicBetaDrop, nil), tc.ingress, tc.dest, "", false)
			if _, ok := outDrop["Anthropic-Beta"]; ok {
				t.Fatalf("drop mode leaked Anthropic-Beta: %v", outDrop)
			}
			if outDrop["Anthropic-Version"] != "2023-06-01" {
				t.Fatalf("drop mode must keep Anthropic-Version: %v", outDrop)
			}

			// Allowlist mode keeps only listed tokens in first-seen order.
			outAllow := OutboundHeaders(in, tc.prov(config.AnthropicBetaAllowlist, allow), tc.ingress, tc.dest, "", false)
			wantAllow := "prompt-caching-2024-07-31,interleaved-thinking-2025-05-14"
			if got := outAllow["Anthropic-Beta"]; got != wantAllow {
				t.Fatalf("allowlist got %q, want %q", got, wantAllow)
			}
		})
	}
}

func TestOutboundAnthropicBetaTokenFilteringEdgeCases(t *testing.T) {
	allow := []string{"beta-a", "beta-b", "bash_20250124"}

	cases := []struct {
		name      string
		headers   []string
		wantVal   string
		wantExist bool
	}{
		{
			name:      "whitespace empty segments and duplicates",
			headers:   []string{" ,  beta-b , , beta-a , beta-b , unknown , beta-a , "},
			wantVal:   "beta-b,beta-a",
			wantExist: true,
		},
		{
			name:      "multiple header lines combined and deduplicated",
			headers:   []string{"beta-a, unknown-1", " , bash_20250124 , beta-a , beta-b "},
			wantVal:   "beta-a,bash_20250124,beta-b",
			wantExist: true,
		},
		{
			name:      "none match omits header",
			headers:   []string{"unknown-1, unknown-2"},
			wantExist: false,
		},
		{
			name:      "only commas and whitespace omits header",
			headers:   []string{" , ,  , "},
			wantExist: false,
		},
		{
			name:      "case-sensitive token matching",
			headers:   []string{"BETA-A, Beta-B, beta-a"},
			wantVal:   "beta-a",
			wantExist: true,
		},
		{
			name:      "absent header stays omitted",
			headers:   nil,
			wantExist: false,
		},
	}

	p := testProvider(config.DialectAnthropic, "https://up.example")
	p.AnthropicBeta = config.AnthropicBetaAllowlist
	p.AnthropicBetaAllow = allow

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := http.Header{}
			for _, h := range tc.headers {
				in.Add("Anthropic-Beta", h)
			}
			out := OutboundHeaders(in, p, "messages", config.DialectAnthropic, "", false)
			got, ok := out["Anthropic-Beta"]
			if ok != tc.wantExist {
				t.Fatalf("Anthropic-Beta present=%v (val=%q), want present=%v", ok, got, tc.wantExist)
			}
			if ok && got != tc.wantVal {
				t.Fatalf("Anthropic-Beta = %q, want %q", got, tc.wantVal)
			}
		})
	}
}

func TestOutboundAnthropicBetaPrecedenceAndIsolation(t *testing.T) {
	// Connection-nominated Anthropic-Beta must still be dropped even when allowed.
	pAllow := testProvider(config.DialectAnthropic, "https://up.example")
	pAllow.AnthropicBeta = config.AnthropicBetaAllowlist
	pAllow.AnthropicBetaAllow = []string{"beta-a"}
	inNom := http.Header{}
	inNom.Set("Connection", "Anthropic-Beta")
	inNom.Set("Anthropic-Beta", "beta-a")
	outNom := OutboundHeaders(inNom, pAllow, "messages", config.DialectAnthropic, "", false)
	if _, ok := outNom["Anthropic-Beta"]; ok {
		t.Fatalf("Connection-nominated Anthropic-Beta must drop: %v", outNom)
	}

	// Trusted static provider header still takes precedence over inbound drop/allowlist.
	pStatic := testProvider(config.DialectAnthropic, "https://up.example")
	pStatic.AnthropicBeta = config.AnthropicBetaDrop
	pStatic.Headers = map[string]string{"Anthropic-Beta": "static-beta"}
	inClient := http.Header{}
	inClient.Set("Anthropic-Beta", "client-beta")
	outStatic := OutboundHeaders(inClient, pStatic, "messages", config.DialectAnthropic, "", false)
	if outStatic["Anthropic-Beta"] != "static-beta" {
		t.Fatalf("static provider header must override inbound: %v", outStatic)
	}

	// Non-Anthropic translated destination still drops Anthropic-Beta even in allowlist mode.
	pChat := testProvider(config.DialectOpenAIChat, "https://up.example")
	pChat.AnthropicBeta = config.AnthropicBetaAllowlist
	pChat.AnthropicBetaAllow = []string{"beta-a"}
	inChat := http.Header{}
	inChat.Set("Anthropic-Beta", "beta-a")
	outChat := OutboundHeaders(inChat, pChat, "messages", config.DialectOpenAIChat, "", false)
	if _, ok := outChat["Anthropic-Beta"]; ok {
		t.Fatalf("non-Anthropic bridged destination must still drop Anthropic-Beta: %v", outChat)
	}

	// Multiple inbound Anthropic-Beta lines in passthrough mode join cleanly.
	pPass := testProvider(config.DialectAnthropic, "https://up.example")
	inMulti := http.Header{}
	inMulti.Add("Anthropic-Beta", "beta-a")
	inMulti.Add("Anthropic-Beta", "beta-b")
	outMulti := OutboundHeaders(inMulti, pPass, "messages", config.DialectAnthropic, "", false)
	if outMulti["Anthropic-Beta"] != "beta-a,beta-b" {
		t.Fatalf("passthrough multi-line got %q, want %q", outMulti["Anthropic-Beta"], "beta-a,beta-b")
	}
}
