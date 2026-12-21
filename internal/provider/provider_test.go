package provider_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
)

func TestSpecSupportsAndResolveDialect(t *testing.T) {
	// Empty SupportedDialects falls back to DefaultDialect.
	single := &provider.Spec{
		Name:           "anth",
		DefaultDialect: provider.DialectAnthropic,
	}
	if !single.SupportsDialect(provider.DialectAnthropic) {
		t.Fatal("single-dialect spec must support DefaultDialect")
	}
	if single.SupportsDialect(provider.DialectOpenAIChat) {
		t.Fatal("single-dialect spec must not support other dialects")
	}
	if got := single.ResolveDialect(provider.DialectOpenAIChat, ""); got != provider.DialectAnthropic {
		t.Fatalf("ResolveDialect fallback = %q, want %q", got, provider.DialectAnthropic)
	}
	if got := single.ResolveDialect(provider.DialectOpenAIChat, provider.DialectGemini); got != provider.DialectGemini {
		t.Fatalf("modelOverride must win, got %q", got)
	}

	// Multi-dialect spec passes through supported ingress dialects.
	multi := &provider.Spec{
		Name:              "cliproxyapi",
		DefaultDialect:    provider.DialectOpenAIChat,
		SupportedDialects: []string{provider.DialectOpenAIChat, provider.DialectOpenAIResponses, provider.DialectAnthropic},
	}
	if got := multi.ResolveDialect(provider.DialectAnthropic, ""); got != provider.DialectAnthropic {
		t.Fatalf("supported ingress must pass through, got %q", got)
	}
	if got := multi.ResolveDialect(provider.DialectGemini, ""); got != provider.DialectOpenAIChat {
		t.Fatalf("unsupported ingress must fall back to DefaultDialect, got %q", got)
	}
	if got := multi.ResolveDialect(provider.DialectAnthropic, provider.DialectOpenAIResponses); got != provider.DialectOpenAIResponses {
		t.Fatalf("modelOverride must beat supported ingress, got %q", got)
	}
}

func TestDefaultAuthHeaders(t *testing.T) {
	// Multi-dialect without explicit AuthHeader selects per destDialect.
	multi := &provider.Spec{
		Name:              "cliproxyapi",
		DefaultDialect:    provider.DialectOpenAIChat,
		SupportedDialects: []string{provider.DialectOpenAIChat, provider.DialectOpenAIResponses, provider.DialectAnthropic},
		APIKey:            "secret-k",
	}
	if got := provider.DefaultAuthHeaders(multi, provider.DialectOpenAIChat); got["Authorization"] != "Bearer secret-k" {
		t.Fatalf("chat auth = %+v", got)
	}
	if got := provider.DefaultAuthHeaders(multi, provider.DialectAnthropic); got["x-api-key"] != "secret-k" {
		t.Fatalf("anthropic auth = %+v", got)
	}
	// Unsupported destDialect falls back to DefaultDialect.
	if got := provider.DefaultAuthHeaders(multi, provider.DialectGemini); got["Authorization"] != "Bearer secret-k" {
		t.Fatalf("unsupported destDialect must fall back to DefaultDialect: %+v", got)
	}

	// Explicit AuthHeader always wins regardless of destDialect.
	pinned := &provider.Spec{
		Name:              "cliproxyapi",
		DefaultDialect:    provider.DialectOpenAIChat,
		SupportedDialects: []string{provider.DialectOpenAIChat, provider.DialectAnthropic},
		APIKey:            "secret-k",
		AuthHeader:        "bearer",
	}
	if got := provider.DefaultAuthHeaders(pinned, provider.DialectAnthropic); got["Authorization"] != "Bearer secret-k" {
		t.Fatalf("explicit bearer must win: %+v", got)
	}

	// Gemini default without explicit AuthHeader uses x-goog-api-key.
	gem := &provider.Spec{
		Name:           "gem",
		DefaultDialect: provider.DialectGemini,
		APIKey:         "gem-k",
	}
	if got := provider.DefaultAuthHeaders(gem, ""); got["x-goog-api-key"] != "gem-k" {
		t.Fatalf("gemini auth = %+v", got)
	}

	// Blank APIKey uses UnauthenticatedUpstreamKey.
	unauth := &provider.Spec{Name: "local", DefaultDialect: provider.DialectOpenAIChat}
	if got := provider.DefaultAuthHeaders(unauth, ""); got["Authorization"] != "Bearer "+provider.UnauthenticatedUpstreamKey {
		t.Fatalf("unauth header = %+v", got)
	}
}

func TestForKindAndForConfigName(t *testing.T) {
	wantBuiltins := []string{provider.KindCLIProxyAPI, provider.KindBifrost, provider.KindLlamaCpp, provider.KindStrata, provider.KindBasalt, provider.KindLlamaSwap}
	if got := provider.BuiltinProviders(); !reflect.DeepEqual(got, wantBuiltins) {
		t.Fatalf("BuiltinProviders() = %v, want %v", got, wantBuiltins)
	}
	if got := provider.ForConfigName("cliproxyapi").Kind(); got != provider.KindCLIProxyAPI {
		t.Fatalf("ForConfigName(cliproxyapi) = %q", got)
	}
	if got := provider.ForConfigName("bifrost").Kind(); got != provider.KindBifrost {
		t.Fatalf("ForConfigName(bifrost) = %q", got)
	}
	if got := provider.ForKind(provider.KindBifrost).Kind(); got != provider.KindBifrost {
		t.Fatalf("ForKind(bifrost) = %q", got)
	}
	if got := provider.ForConfigName("llama_cpp").Kind(); got != provider.KindLlamaCpp {
		t.Fatalf("ForConfigName(llama_cpp) = %q", got)
	}
	if got := provider.ForConfigName("strata").Kind(); got != provider.KindStrata {
		t.Fatalf("ForConfigName(strata) = %q", got)
	}
	if got := provider.ForConfigName("basalt").Kind(); got != provider.KindBasalt {
		t.Fatalf("ForConfigName(basalt) = %q", got)
	}
	if got := provider.ForKind(provider.KindBasalt).Kind(); got != provider.KindBasalt {
		t.Fatalf("ForKind(basalt) = %q", got)
	}
	if got := provider.ForConfigName("llama_swap").Kind(); got != provider.KindLlamaSwap {
		t.Fatalf("ForConfigName(llama_swap) = %q", got)
	}
	if got := provider.ForKind(provider.KindLlamaSwap).Kind(); got != provider.KindLlamaSwap {
		t.Fatalf("ForKind(llama_swap) = %q", got)
	}
	if got := provider.ForConfigName("openai").Kind(); got != provider.KindGeneric {
		t.Fatalf("ForConfigName(openai) = %q", got)
	}
	if got := provider.ForKind(provider.KindUnobserved).Kind(); got != provider.KindUnobserved {
		t.Fatalf("ForKind(unobserved) = %q", got)
	}
	if !provider.ForKind(provider.KindUnobserved).RefusesUnobservedReasoning() {
		t.Fatal("unobserved must refuse unobserved reasoning")
	}
	if provider.ForKind(provider.KindLlamaCpp).RefusesUnobservedReasoning() {
		t.Fatal("llama_cpp must not refuse unobserved reasoning")
	}
	if provider.ForKind(provider.KindBasalt).RefusesUnobservedReasoning() {
		t.Fatal("basalt must not refuse unobserved reasoning")
	}
	if provider.ForKind(provider.KindLlamaSwap).RefusesUnobservedReasoning() {
		t.Fatal("llama_swap must not refuse unobserved reasoning")
	}
	if provider.ForKind(provider.KindBifrost).RefusesUnobservedReasoning() {
		t.Fatal("bifrost must not refuse unobserved reasoning")
	}
}

func TestLlamaCppAndStrataPluginParseAndHooks(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }

	// llama_cpp base_url shorthand + /v1 stripping.
	raw := map[string]any{
		"base_url":      "http://127.0.0.1:9931/v1/",
		"timeout":       int64(120),
		"probe_timeout": 3.5,
	}
	common, err := provider.ParseCommonConfig("llama_cpp", raw, noEnv)
	if err != nil {
		t.Fatalf("ParseCommonConfig: %v", err)
	}
	res, err := provider.ForConfigName("llama_cpp").ParseConfig(common, raw, "", noEnv)
	if err != nil {
		t.Fatalf("llama_cpp ParseConfig: %v", err)
	}
	if res.Provider != nil {
		t.Fatal("llama_cpp must not produce a static Provider")
	}
	if len(res.LocalServers) != 1 {
		t.Fatalf("expected 1 server, got %d", len(res.LocalServers))
	}
	srv := res.LocalServers[0]
	if srv.Kind != provider.KindLlamaCpp || srv.URL != "http://127.0.0.1:9931" || srv.BaseURL != "http://127.0.0.1:9931/v1" {
		t.Fatalf("server URLs/kind wrong: %+v", srv)
	}
	if srv.Prefix != "" || !srv.ExposeAliases || srv.Timeout != 120 || srv.ProbeTimeout != 3.5 {
		t.Fatalf("server defaults/timeouts wrong: %+v", srv)
	}
	if !strings.HasPrefix(srv.Name, "llama-") {
		t.Fatalf("generated name must have llama- prefix: %q", srv.Name)
	}

	// base_url mutually exclusive with servers/ports.
	badRaw := map[string]any{"base_url": "http://127.0.0.1:9931", "ports": []any{int64(8080)}}
	badCommon, err := provider.ParseCommonConfig("llama_cpp", badRaw, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.ForConfigName("llama_cpp").ParseConfig(badCommon, badRaw, "", noEnv); err == nil {
		t.Fatal("base_url + ports must fail")
	}

	// strata defaults: prefix="", aliases=true, strata- generated name, no LLAMA_SERVER_URL fallback.
	withEnv := func(k string) (string, bool) {
		if k == "LLAMA_SERVER_URL" {
			return "http://127.0.0.1:7777", true
		}
		return "", false
	}
	sCommon, err := provider.ParseCommonConfig("strata", map[string]any{}, withEnv)
	if err != nil {
		t.Fatal(err)
	}
	sRes, err := provider.ForConfigName("strata").ParseConfig(sCommon, map[string]any{}, "", withEnv)
	if err != nil {
		t.Fatalf("strata ParseConfig: %v", err)
	}
	if len(sRes.LocalServers) != 1 {
		t.Fatalf("strata servers = %+v", sRes.LocalServers)
	}
	ss := sRes.LocalServers[0]
	if ss.Kind != provider.KindStrata || ss.URL != provider.DefaultLlamaURL || ss.Prefix != "" || !ss.ExposeAliases || !strings.HasPrefix(ss.Name, "strata-") {
		t.Fatalf("strata server wrong: %+v", ss)
	}

	// basalt defaults: prefix="", aliases=true, basalt- generated name, DefaultBasaltURL and BASALT_SERVER_URL fallback.
	bCommon, err := provider.ParseCommonConfig("basalt", map[string]any{}, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	bRes, err := provider.ForConfigName("basalt").ParseConfig(bCommon, map[string]any{}, "", noEnv)
	if err != nil {
		t.Fatalf("basalt ParseConfig: %v", err)
	}
	if len(bRes.LocalServers) != 1 {
		t.Fatalf("basalt servers = %+v", bRes.LocalServers)
	}
	bs := bRes.LocalServers[0]
	if bs.Kind != provider.KindBasalt || bs.URL != provider.DefaultBasaltURL || bs.BaseURL != provider.DefaultBasaltURL+"/v1" || bs.Prefix != "" || !bs.ExposeAliases || !strings.HasPrefix(bs.Name, "basalt-") {
		t.Fatalf("basalt server wrong: %+v", bs)
	}

	withBasaltEnv := func(k string) (string, bool) {
		if k == "BASALT_SERVER_URL" {
			return "http://127.0.0.1:8181/v1", true
		}
		return "", false
	}
	bEnvCommon, err := provider.ParseCommonConfig("basalt", map[string]any{}, withBasaltEnv)
	if err != nil {
		t.Fatal(err)
	}
	bEnvRes, err := provider.ForConfigName("basalt").ParseConfig(bEnvCommon, map[string]any{}, "", withBasaltEnv)
	if err != nil || len(bEnvRes.LocalServers) != 1 || bEnvRes.LocalServers[0].URL != "http://127.0.0.1:8181" {
		t.Fatalf("basalt BASALT_SERVER_URL fallback wrong: res=%+v err=%v", bEnvRes, err)
	}

	// PrepareNativeBody: llama_cpp transforms openai-chat only, NOT anthropic; strata is no-op.
	chatBody := []byte(`{"model":"m","reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`)
	outChat, changed := provider.ForKind(provider.KindLlamaCpp).PrepareNativeBody(provider.DialectOpenAIChat, chatBody)
	if !changed || !strings.Contains(string(outChat), "thinking_budget_tokens") {
		t.Fatalf("llama_cpp openai-chat PrepareNativeBody expected transform: changed=%v out=%s", changed, outChat)
	}
	outAnth, changedAnth := provider.ForKind(provider.KindLlamaCpp).PrepareNativeBody(provider.DialectAnthropic, chatBody)
	if changedAnth || string(outAnth) != string(chatBody) {
		t.Fatalf("llama_cpp anthropic PrepareNativeBody must be no-op: changed=%v", changedAnth)
	}
	_, changedStrata := provider.ForKind(provider.KindStrata).PrepareNativeBody(provider.DialectOpenAIChat, chatBody)
	if changedStrata {
		t.Fatal("strata PrepareNativeBody must be no-op")
	}
	outBasalt, changedBasalt := provider.ForKind(provider.KindBasalt).PrepareNativeBody(provider.DialectOpenAIChat, chatBody)
	if changedBasalt || string(outBasalt) != string(chatBody) {
		t.Fatalf("basalt PrepareNativeBody must be no-op: changed=%v", changedBasalt)
	}

	// EffortScope & ApplyCapabilities.
	if sc := provider.ForKind(provider.KindLlamaCpp).EffortScope(provider.DialectOpenAIChat); sc != protocol.LocalRoute(capability.RuntimeLlamaCpp) {
		t.Fatalf("llama_cpp EffortScope = %+v", sc)
	}
	if sc := provider.ForKind(provider.KindStrata).EffortScope(provider.DialectOpenAIChat); sc != protocol.LocalRoute(capability.RuntimeStrata) {
		t.Fatalf("strata EffortScope = %+v", sc)
	}
	if sc := provider.ForKind(provider.KindBasalt).EffortScope(provider.DialectOpenAIChat); sc != protocol.LocalRoute(capability.RuntimeBasalt) {
		t.Fatalf("basalt EffortScope = %+v", sc)
	}
	if sc := provider.ForKind(provider.KindBasalt).EffortScope(provider.DialectOpenAIResponses); sc != protocol.LocalResponsesRoute(capability.RuntimeBasalt) {
		t.Fatalf("basalt EffortScope(responses) = %+v", sc)
	}
	if sc := provider.ForKind(provider.KindUnobserved).EffortScope(provider.DialectOpenAIChat); sc != protocol.LocalRoute(capability.RuntimeUnobserved) {
		t.Fatalf("unobserved EffortScope = %+v", sc)
	}
	if sc := provider.ForKind(provider.KindGeneric).EffortScope(provider.DialectOpenAIChat); sc != protocol.OrdinaryRoute() {
		t.Fatalf("generic EffortScope = %+v", sc)
	}

	cLlama := capability.Empty(provider.DialectOpenAIChat)
	provider.ForKind(provider.KindLlamaCpp).ApplyCapabilities(&cLlama, 1000)
	if v, ok := cLlama.Get("reasoning.effort.supported"); !ok || v.IsNull() {
		t.Fatalf("llama_cpp ApplyCapabilities did not set reasoning.effort.supported")
	}
	cStrata := capability.Empty(provider.DialectOpenAIChat)
	provider.ForKind(provider.KindStrata).ApplyCapabilities(&cStrata, 1000)
	if v, ok := cStrata.Get("reasoning.toggle.supported"); !ok || v.IsNull() {
		t.Fatalf("strata ApplyCapabilities did not set reasoning.toggle.supported")
	}
	cBasalt := capability.Empty(provider.DialectOpenAIChat)
	provider.ForKind(provider.KindBasalt).ApplyCapabilities(&cBasalt, 1000)
	if v, ok := cBasalt.Get("reasoning.toggle.supported"); !ok || v.IsNull() {
		t.Fatalf("basalt ApplyCapabilities did not set reasoning.toggle.supported")
	}
	if v, ok := cBasalt.Get("reasoning.effort.values"); !ok || v.IsNull() {
		t.Fatalf("basalt ApplyCapabilities did not set reasoning.effort.values")
	}
	cUnobs := capability.Empty(provider.DialectOpenAIChat)
	provider.ForKind(provider.KindUnobserved).ApplyCapabilities(&cUnobs, 1000)
	if v, ok := cUnobs.Get("reasoning.effort.supported"); ok && !v.IsNull() {
		t.Fatalf("unobserved ApplyCapabilities must be no-op")
	}
}

func TestCLIProxyAPIPluginParse(t *testing.T) {
	raw := map[string]any{
		"passthrough":     true,
		"refresh_seconds": int64(45),
		"probe_timeout":   int64(15),
		"config_path":     " /etc/cliproxy.yaml ",
	}
	common, err := provider.ParseCommonConfig("cliproxyapi", raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := provider.ForConfigName("cliproxyapi").ParseConfig(common, raw, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.CLIProxy == nil || res.Provider == nil {
		t.Fatalf("expected both CLIProxy and Provider: %+v", res)
	}
	if res.Provider.AuthHeader != "" {
		t.Fatalf("AuthHeader must stay empty, got %q", res.Provider.AuthHeader)
	}
	wantDialects := []string{provider.DialectOpenAIChat, provider.DialectOpenAIResponses, provider.DialectAnthropic}
	if !reflect.DeepEqual(res.Provider.SupportedDialects, wantDialects) {
		t.Fatalf("SupportedDialects = %v, want %v", res.Provider.SupportedDialects, wantDialects)
	}
	if res.CLIProxy.ConfigPath != "/etc/cliproxy.yaml" || res.CLIProxy.RefreshSeconds != 45 || res.CLIProxy.ProbeTimeout != 15 {
		t.Fatalf("CLIProxy fields wrong: %+v", res.CLIProxy)
	}
}

func TestBifrostPluginParseAndHooks(t *testing.T) {
	plug := provider.ForConfigName("bifrost")

	// Defaults when table is empty.
	defCommon, err := provider.ParseCommonConfig("bifrost", map[string]any{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defRes, err := plug.ParseConfig(defCommon, map[string]any{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if defRes.Bifrost == nil || defRes.Provider == nil {
		t.Fatalf("expected both Bifrost and Provider: %+v", defRes)
	}
	if defRes.Bifrost.BaseURL != provider.DefaultBifrostBaseURL ||
		defRes.Bifrost.RefreshSeconds != provider.DefaultBifrostRefreshSeconds ||
		defRes.Bifrost.ProbeTimeout != provider.DefaultBifrostProbeTimeout ||
		defRes.Bifrost.Timeout != provider.DefaultProviderTimeout {
		t.Fatalf("Bifrost defaults wrong: %+v", defRes.Bifrost)
	}
	if defRes.Provider.Name != provider.BifrostProviderName ||
		defRes.Provider.Kind != provider.KindBifrost ||
		defRes.Provider.DefaultDialect != provider.DialectOpenAIChat ||
		defRes.Provider.LitellmProvider != "openai" {
		t.Fatalf("Bifrost Provider spec wrong: %+v", defRes.Provider)
	}
	if want := []string{provider.DialectOpenAIChat}; !reflect.DeepEqual(defRes.Provider.SupportedDialects, want) {
		t.Fatalf("default SupportedDialects = %v, want %v", defRes.Provider.SupportedDialects, want)
	}

	// Explicit fields including passthrough.
	raw := map[string]any{
		"passthrough":     true,
		"refresh_seconds": int64(45),
		"probe_timeout":   int64(15),
		"config_path":     " /etc/bifrost.json ",
		"timeout":         int64(180),
	}
	common, err := provider.ParseCommonConfig("bifrost", raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := plug.ParseConfig(common, raw, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Bifrost == nil || res.Provider == nil {
		t.Fatalf("expected both Bifrost and Provider: %+v", res)
	}
	if res.Provider.AuthHeader != "" {
		t.Fatalf("AuthHeader must stay empty, got %q", res.Provider.AuthHeader)
	}
	wantDialects := []string{provider.DialectOpenAIChat, provider.DialectOpenAIResponses, provider.DialectAnthropic}
	if !reflect.DeepEqual(res.Provider.SupportedDialects, wantDialects) {
		t.Fatalf("SupportedDialects = %v, want %v", res.Provider.SupportedDialects, wantDialects)
	}
	if res.Bifrost.ConfigPath != "/etc/bifrost.json" || res.Bifrost.RefreshSeconds != 45 || res.Bifrost.ProbeTimeout != 15 || res.Bifrost.Timeout != 180 {
		t.Fatalf("Bifrost fields wrong: %+v", res.Bifrost)
	}

	// Unknown key rejected.
	badRaw := map[string]any{"unknown_field": true}
	badCommon, err := provider.ParseCommonConfig("bifrost", badRaw, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plug.ParseConfig(badCommon, badRaw, "", nil); err == nil {
		t.Fatal("unknown key must fail")
	}

	// PrepareNativeBody is a no-op; ApplyCapabilities is a no-op; EffortScope matches CLIProxyAPI.
	body := []byte(`{"model":"openai/gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	if out, changed := plug.PrepareNativeBody(provider.DialectOpenAIChat, body); changed || string(out) != string(body) {
		t.Fatalf("bifrost PrepareNativeBody must be no-op: changed=%v out=%s", changed, out)
	}
	if sc := plug.EffortScope(provider.DialectOpenAIChat); sc != protocol.OrdinaryRoute() {
		t.Fatalf("EffortScope(openai-chat) = %+v", sc)
	}
	if sc := plug.EffortScope(provider.DialectOpenAIResponses); sc != protocol.OrdinaryResponsesRoute() {
		t.Fatalf("EffortScope(openai-responses) = %+v", sc)
	}
	if sc := plug.EffortScope(provider.DialectAnthropic); sc != protocol.OrdinaryAnthropicRoute(nil, false) {
		t.Fatalf("EffortScope(anthropic) = %+v", sc)
	}
	if sc := plug.EffortScope(provider.DialectGemini); sc != protocol.OrdinaryGeminiRoute() {
		t.Fatalf("EffortScope(gemini) = %+v", sc)
	}
	c := capability.Empty(provider.DialectOpenAIChat)
	plug.ApplyCapabilities(&c, 1000)
	if v, ok := c.Get("reasoning.effort.supported"); ok && !v.IsNull() {
		t.Fatalf("bifrost ApplyCapabilities must be no-op")
	}
}

func TestBifrostPluginGenerationEndpoint(t *testing.T) {
	plug := provider.ForKind(provider.KindBifrost)
	cases := []struct {
		name    string
		baseURL string
		dialect string
		want    string
	}{
		// OpenAI Chat
		{"chat /v1", "http://127.0.0.1:8080/v1", provider.DialectOpenAIChat, "http://127.0.0.1:8080/v1/chat/completions"},
		{"chat /v1/", "http://127.0.0.1:8080/v1/", provider.DialectOpenAIChat, "http://127.0.0.1:8080/v1/chat/completions"},
		{"chat bare", "http://127.0.0.1:8080", provider.DialectOpenAIChat, "http://127.0.0.1:8080/chat/completions"},
		{"chat already suffixed", "http://127.0.0.1:8080/v1/chat/completions", provider.DialectOpenAIChat, "http://127.0.0.1:8080/v1/chat/completions"},

		// OpenAI Responses
		{"responses /v1", "http://127.0.0.1:8080/v1", provider.DialectOpenAIResponses, "http://127.0.0.1:8080/v1/responses"},
		{"responses /v1/", "http://127.0.0.1:8080/v1/", provider.DialectOpenAIResponses, "http://127.0.0.1:8080/v1/responses"},
		{"responses bare", "http://127.0.0.1:8080", provider.DialectOpenAIResponses, "http://127.0.0.1:8080/responses"},
		{"responses already suffixed", "http://127.0.0.1:8080/v1/responses", provider.DialectOpenAIResponses, "http://127.0.0.1:8080/v1/responses"},

		// Anthropic (/anthropic/v1/messages)
		{"anthropic /v1", "http://127.0.0.1:8080/v1", provider.DialectAnthropic, "http://127.0.0.1:8080/anthropic/v1/messages"},
		{"anthropic /v1/", "http://127.0.0.1:8080/v1/", provider.DialectAnthropic, "http://127.0.0.1:8080/anthropic/v1/messages"},
		{"anthropic bare", "http://127.0.0.1:8080", provider.DialectAnthropic, "http://127.0.0.1:8080/anthropic/v1/messages"},
		{"anthropic /anthropic", "http://127.0.0.1:8080/anthropic", provider.DialectAnthropic, "http://127.0.0.1:8080/anthropic/v1/messages"},
		{"anthropic /anthropic/", "http://127.0.0.1:8080/anthropic/", provider.DialectAnthropic, "http://127.0.0.1:8080/anthropic/v1/messages"},
		{"anthropic /anthropic/v1", "http://127.0.0.1:8080/anthropic/v1", provider.DialectAnthropic, "http://127.0.0.1:8080/anthropic/v1/messages"},
		{"anthropic /anthropic/v1/messages", "http://127.0.0.1:8080/anthropic/v1/messages", provider.DialectAnthropic, "http://127.0.0.1:8080/anthropic/v1/messages"},
		{"anthropic /v1/messages", "http://127.0.0.1:8080/v1/messages", provider.DialectAnthropic, "http://127.0.0.1:8080/v1/messages"},
		{"anthropic prefix /v1", "http://127.0.0.1:8080/gw/v1", provider.DialectAnthropic, "http://127.0.0.1:8080/gw/anthropic/v1/messages"},

		// Gemini (/genai/v1beta)
		{"gemini /v1", "http://127.0.0.1:8080/v1", provider.DialectGemini, "http://127.0.0.1:8080/genai/v1beta"},
		{"gemini /v1/", "http://127.0.0.1:8080/v1/", provider.DialectGemini, "http://127.0.0.1:8080/genai/v1beta"},
		{"gemini bare", "http://127.0.0.1:8080", provider.DialectGemini, "http://127.0.0.1:8080/genai/v1beta"},
		{"gemini /genai", "http://127.0.0.1:8080/genai", provider.DialectGemini, "http://127.0.0.1:8080/genai/v1beta"},
		{"gemini /genai/", "http://127.0.0.1:8080/genai/", provider.DialectGemini, "http://127.0.0.1:8080/genai/v1beta"},
		{"gemini /genai/v1", "http://127.0.0.1:8080/genai/v1", provider.DialectGemini, "http://127.0.0.1:8080/genai/v1"},
		{"gemini /genai/v1beta", "http://127.0.0.1:8080/genai/v1beta", provider.DialectGemini, "http://127.0.0.1:8080/genai/v1beta"},
		{"gemini /v1beta", "http://127.0.0.1:8080/v1beta", provider.DialectGemini, "http://127.0.0.1:8080/v1beta"},
		{"gemini prefix /v1", "http://127.0.0.1:8080/gw/v1", provider.DialectGemini, "http://127.0.0.1:8080/gw/genai/v1beta"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := plug.GenerationEndpoint(tc.baseURL, tc.dialect)
			if err != nil {
				t.Fatalf("GenerationEndpoint(%q, %q) unexpected error: %v", tc.baseURL, tc.dialect, err)
			}
			if got != tc.want {
				t.Fatalf("GenerationEndpoint(%q, %q) = %q, want %q", tc.baseURL, tc.dialect, got, tc.want)
			}
		})
	}

	if _, err := plug.GenerationEndpoint("http://127.0.0.1:8080/v1", "unknown"); err == nil {
		t.Fatal("unknown dialect must return error")
	}
}

func TestResolveCredentialPrecedence(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(keyFile, []byte(" from-file \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(k string) (string, bool) {
		if k == "K_ENV" {
			return "from-env", true
		}
		return "", false
	}
	if got, err := provider.ResolveCredential("p", map[string]any{"api_key": "direct", "api_key_env": "K_ENV", "api_key_file": keyFile}, env); err != nil || got != "direct" {
		t.Fatalf("api_key must win: got=%q err=%v", got, err)
	}
	if got, err := provider.ResolveCredential("p", map[string]any{"api_key_env": "K_ENV", "api_key_file": keyFile}, env); err != nil || got != "from-env" {
		t.Fatalf("api_key_env must win over file: got=%q err=%v", got, err)
	}
	if got, err := provider.ResolveCredential("p", map[string]any{"api_key_file": keyFile}, env); err != nil || got != "from-file" {
		t.Fatalf("api_key_file failed: got=%q err=%v", got, err)
	}
}
