package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/router"
)

func codeAssistTestConfig(models []config.Model, overrides map[string]capability.Overrides) *config.Config {
	return &config.Config{
		Server: config.Server{
			AuthMode:          "none",
			MaxConnections:    16,
			MaxGenerations:    8,
			MaxBodyBytes:      1 << 20,
			HeaderReadTimeout: 5,
			BodyReadTimeout:   5,
			WriteTimeout:      5,
		},
		Providers: map[string]*config.Provider{
			"up": {
				Name:           "up",
				DefaultDialect: config.DialectAnthropic,
				BaseURL:        "http://127.0.0.1:9",
				APIKey:         "upstream-secret",
			},
		},
		Models:              models,
		CapabilityOverrides: overrides,
	}
}

func callCodeAssistControl(s *Server, method string, body io.Reader) (bool, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1internal:"+method, body)
	handled := s.serveCodeAssistControl(rec, req, method)
	return handled, rec
}

func decodeCodeAssistJSONMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("invalid JSON %q: %v", data, err)
	}
	return out
}

func decodeAvailableModels(t *testing.T, data []byte) fetchAvailableModelsResponse {
	t.Helper()
	var out fetchAvailableModelsResponse
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("invalid fetchAvailableModels JSON %q: %v", data, err)
	}
	return out
}

func foldEffortVariants(ids []string) []string {
	var out []string
	for _, id := range ids {
		for _, e := range codeAssistEfforts {
			if base, ok := strings.CutSuffix(id, "-"+e.level); ok {
				id = base
				break
			}
		}
		if len(out) == 0 || out[len(out)-1] != id {
			out = append(out, id)
		}
	}
	return out
}

func v1ModelIDs(t *testing.T, s *Server) []string {
	t.Helper()
	out := listedBody(t, s, nil)
	data := out["data"].([]any)
	ids := make([]string, 0, len(data))
	for _, item := range data {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids
}

func TestCodeAssistControlFixedResponses(t *testing.T) {
	var upstreamCalls atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	cfg := codeAssistTestConfig([]config.Model{
		{Name: "m1", Provider: "up", Upstream: "u1"},
	}, nil)
	cfg.Providers["up"].BaseURL = up.URL
	s := New(cfg)

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	wantLoad := `{"currentTier":{"id":"standard-tier","name":"Router","description":"Local router","isDefault":true,"hasAcceptedTos":true,"hasOnboardedPreviously":true},"allowedTiers":[{"id":"standard-tier","name":"Router","description":"Local router","isDefault":true,"hasAcceptedTos":true,"hasOnboardedPreviously":true}],"cloudaicompanionProject":"router-local"}`
	wantOnboard := `{"name":"operations/router-local","done":true,"response":{"cloudaicompanionProject":{"id":"router-local","name":"router-local"}}}`

	cases := []struct {
		method string
		want   string
	}{
		{"loadCodeAssist", wantLoad},
		{"onboardUser", wantOnboard},
		{"fetchUserInfo", `{}`},
		{"fetchAdminControls", `{}`},
		{"listExperiments", `{}`},
		{"retrieveUserQuotaSummary", `{}`},
		{"writeTrajectoryAcls", `{}`},
		{"recordCodeAssistMetrics", `{}`},
	}

	for _, tc := range cases {
		body := strings.NewReader(`{"secret":"never-log-this-body"}`)
		handled, rec := callCodeAssistControl(s, tc.method, body)
		if !handled {
			t.Fatalf("%s: expected handled=true", tc.method)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d want 200", tc.method, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("%s: Content-Type=%q want application/json", tc.method, ct)
		}
		if rec.Body.String() != tc.want {
			t.Fatalf("%s:\ngot:  %s\nwant: %s", tc.method, rec.Body.String(), tc.want)
		}
		if body.Len() != 0 {
			t.Fatalf("%s: small request body was not drained (%d bytes left)", tc.method, body.Len())
		}
	}

	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("startup calls must not make outbound requests, got %d", got)
	}
	if strings.Contains(logBuf.String(), "never-log-this-body") {
		t.Fatalf("request body must never be logged: %q", logBuf.String())
	}
}

func TestCodeAssistControlUnknownMethod(t *testing.T) {
	s := New(codeAssistTestConfig([]config.Model{
		{Name: "m1", Provider: "up", Upstream: "u1"},
	}, nil))

	for _, method := range []string{"generateContent", "streamGenerateContent", "countTokens", "unknown", ""} {
		body := strings.NewReader(`{"model":"m1"}`)
		handled, rec := callCodeAssistControl(s, method, body)
		if handled {
			t.Fatalf("%q: expected handled=false", method)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("%q: wrote body %q", method, rec.Body.String())
		}
		if len(rec.Header()) != 0 {
			t.Fatalf("%q: wrote headers %v", method, rec.Header())
		}
		if rec.Flushed {
			t.Fatalf("%q: flushed response", method)
		}
		if body.Len() != len(`{"model":"m1"}`) {
			t.Fatalf("%q: unhandled method must not consume request body", method)
		}
	}
}

func TestCodeAssistControlBodyDrainBounded(t *testing.T) {
	s := New(codeAssistTestConfig(nil, nil))
	oversized := strings.NewReader(strings.Repeat("a", codeAssistControlDrainBytes+8192))
	handled, rec := callCodeAssistControl(s, "fetchUserInfo", oversized)
	if !handled || rec.Code != http.StatusOK || rec.Body.String() != "{}" {
		t.Fatalf("handled=%v status=%d body=%s", handled, rec.Code, rec.Body.String())
	}
	if oversized.Len() != 8192 {
		t.Fatalf("drain must be bounded to %d bytes; remaining=%d want 8192", codeAssistControlDrainBytes, oversized.Len())
	}
}

func TestCodeAssistAvailableModelsCatalogOrderHiddenAndV1Parity(t *testing.T) {
	cfg := codeAssistTestConfig([]config.Model{
		{Name: "static-b", Provider: "up", Upstream: "ub", Aliases: []string{"alias-b"}},
		{Name: "disabled-m", Provider: "up", Upstream: "ud", Disabled: true},
		{Name: "static-a", Provider: "up", Upstream: "ua"},
	}, map[string]capability.Overrides{
		"static-a": {
			"reasoning.supported":     capability.BoolValue(true),
			"reasoning.effort.values": mustStringList(t, []string{"high", "low"}),
		},
	})
	cfg.Providers["llama-a"] = &config.Provider{
		Name:           "llama-a",
		DefaultDialect: config.DialectOpenAIChat,
		BaseURL:        "http://127.0.0.1:9",
	}
	cfg.Providers["llama-b"] = &config.Provider{
		Name:           "llama-b",
		DefaultDialect: config.DialectOpenAIChat,
		BaseURL:        "http://127.0.0.1:9",
	}
	cfg.Llama = &config.LlamaConfig{
		Servers: []config.LlamaServer{
			{Name: "llama-a", URL: "http://127.0.0.1:9"},
			{Name: "llama-b", URL: "http://127.0.0.1:9"},
		},
	}
	cfg.Aliases = &config.Aliases{
		Scopes: map[string]map[string]string{
			config.AliasScopeGlobal: {"global-alias": "static-b"},
		},
	}

	reg := router.NewRegistry(cfg)
	// Same canonical name on llama-b is hidden behind llama-a, and a llama row
	// matching a disabled explicit route stays suppressed.
	if err := reg.CommitLlama(router.LlamaAttempt{
		Layer: router.LlamaLayer{Servers: map[string]router.LlamaServerSnapshot{
			"llama-a": {
				State:   router.LlamaReachable,
				Entries: []router.LlamaEntry{{Name: "llama-one", Upstream: "shared", Aliases: []string{"llama-alias"}}},
			},
			"llama-b": {
				State: router.LlamaReachable,
				Entries: []router.LlamaEntry{
					{Name: "llama-one", Upstream: "shared-b"},
					{Name: "disabled-m", Upstream: "hidden-disabled"},
				},
			},
		}},
		AtWall: 100,
	}); err != nil {
		t.Fatal(err)
	}
	// Catalog includes an entry shadowed by static-a, a real entry, and an unmapped ID.
	if err := reg.CommitCatalog(router.CatalogAttempt{
		Success: &router.CatalogSuccess{
			Entries: []router.CatalogEntry{
				{Name: "static-a", Provider: "up", Upstream: "shadowed"},
				{Name: "cat-one", Provider: "up", Upstream: "cat-u1"},
			},
			Unmapped: []string{"unmapped-cat"},
			Wall:     200,
		},
	}); err != nil {
		t.Fatal(err)
	}

	s := NewWithRegistry(cfg, reg)
	handled, rec := callCodeAssistControl(s, "fetchAvailableModels", strings.NewReader(`{"project":"router-local"}`))
	if !handled || rec.Code != http.StatusOK {
		t.Fatalf("handled=%v status=%d body=%s", handled, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type=%q want application/json", ct)
	}

	got := decodeAvailableModels(t, rec.Body.Bytes())
	wantOrder := []string{"static-b", "static-a-low", "static-a-high", "llama-one", "cat-one"}
	if len(got.AgentModelSorts) != 1 || got.AgentModelSorts[0].DisplayName != "Recommended" || len(got.AgentModelSorts[0].Groups) != 1 {
		t.Fatalf("unexpected agentModelSorts: %+v", got.AgentModelSorts)
	}
	gotOrder := got.AgentModelSorts[0].Groups[0].ModelIDs
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("modelIds=%v want %v", gotOrder, wantOrder)
	}
	if len(got.Models) != len(wantOrder) {
		t.Fatalf("models count=%d want %d", len(got.Models), len(wantOrder))
	}

	// Hidden, disabled, alias, and unmapped routes must be absent.
	for _, absent := range []string{"disabled-m", "alias-b", "global-alias", "llama-alias", "unmapped-cat"} {
		if _, ok := got.Models[absent]; ok {
			t.Fatalf("route %q must not appear in catalog", absent)
		}
	}

	// Default and helper lists point to the first listed model.
	if got.DefaultAgentModelID != "static-b" {
		t.Fatalf("defaultAgentModelId=%q want static-b", got.DefaultAgentModelID)
	}
	wantSingle := []string{"static-b"}
	for name, list := range map[string][]string{
		"commandModelIds":       got.CommandModelIDs,
		"tabModelIds":           got.TabModelIDs,
		"mqueryModelIds":        got.MqueryModelIDs,
		"webSearchModelIds":     got.WebSearchModelIDs,
		"commitMessageModelIds": got.CommitMessageModelIDs,
	} {
		if !reflect.DeepEqual(list, wantSingle) {
			t.Fatalf("%s=%v want %v", name, list, wantSingle)
		}
	}

	checkCodeAssistSlots(t, got.Models)

	// Folding effort variants must match GET /v1/models in exact order.
	wantV1 := v1ModelIDs(t, s)
	gotBase := foldEffortVariants(gotOrder)
	if !reflect.DeepEqual(gotBase, wantV1) {
		t.Fatalf("base IDs=%v want /v1/models=%v", gotBase, wantV1)
	}
}

func TestCodeAssistAvailableModelsCapabilitiesLimitsAndTextFilter(t *testing.T) {
	cfg := codeAssistTestConfig([]config.Model{
		{
			Name:     "full",
			Provider: "up",
			Upstream: "u1",
			Metadata: json.RawMessage(`{"display_name":"Full Model"}`),
		},
		{
			Name:     "explicit-false",
			Provider: "up",
			Upstream: "u2",
			// Raw metadata limits must never be trusted.
			Metadata: json.RawMessage(`{"context_window":999999,"max_tokens":88888}`),
		},
		{
			Name:     "unknown",
			Provider: "up",
			Upstream: "u3",
		},
		{
			Name:     "ctx-only",
			Provider: "up",
			Upstream: "u4",
		},
		{
			Name:     "out-only",
			Provider: "up",
			Upstream: "u5",
		},
		{
			Name:     "multimodal-text-image",
			Provider: "up",
			Upstream: "u6",
		},
		{
			Name:     "embed-only",
			Provider: "up",
			Upstream: "u7",
		},
		{
			Name:     "audio-stt-only",
			Provider: "up",
			Upstream: "u8",
		},
	}, map[string]capability.Overrides{
		"full": {
			"modalities.input.image":      capability.BoolValue(true),
			"reasoning.supported":         capability.BoolValue(true),
			"reasoning.budget.supported":  capability.BoolValue(true),
			"reasoning.budget.max_tokens": capability.IntValue(16000),
			"limits.context_window":       capability.IntValue(200000),
			"limits.max_output_tokens":    capability.IntValue(32000),
		},
		"explicit-false": {
			"modalities.input.image": capability.BoolValue(false),
			"reasoning.supported":    capability.BoolValue(false),
		},
		"ctx-only": {
			"limits.context_window": capability.IntValue(128000),
		},
		"out-only": {
			"limits.max_output_tokens": capability.IntValue(8192),
		},
		"multimodal-text-image": {
			"modalities.input.text":   capability.BoolValue(true),
			"modalities.output.text":  capability.BoolValue(true),
			"modalities.output.image": capability.BoolValue(true),
		},
		"embed-only": {
			"modalities.input.text":       capability.BoolValue(true),
			"modalities.output.text":      capability.BoolValue(false),
			"modalities.output.embedding": capability.BoolValue(true),
		},
		"audio-stt-only": {
			"modalities.input.text":  capability.BoolValue(false),
			"modalities.input.audio": capability.BoolValue(true),
			"modalities.output.text": capability.BoolValue(true),
		},
	})

	s := New(cfg)
	handled, rec := callCodeAssistControl(s, "fetchAvailableModels", nil)
	if !handled || rec.Code != http.StatusOK {
		t.Fatalf("handled=%v status=%d", handled, rec.Code)
	}

	raw := decodeCodeAssistJSONMap(t, rec.Body.Bytes())
	modelsRaw := raw["models"].(map[string]any)

	// Full model: all known fields present, no thinkingBudget.
	full := modelsRaw["full"].(map[string]any)
	if full["displayName"] != "Full Model" {
		t.Fatalf("full displayName=%v", full["displayName"])
	}
	if full["supportsImages"] != true || full["supportsThinking"] != true || full["recommended"] != true {
		t.Fatalf("full flags: %v", full)
	}
	if full["maxTokens"] != float64(200000) || full["maxOutputTokens"] != float64(32000) {
		t.Fatalf("full limits: %v", full)
	}
	if qi := full["quotaInfo"].(map[string]any); qi["remainingFraction"] != float64(1) {
		t.Fatalf("full quotaInfo: %v", qi)
	}
	if _, has := full["thinkingBudget"]; has {
		t.Fatalf("thinkingBudget must never be emitted: %v", full)
	}

	// Explicit-false and unknown: supportsImages, supportsThinking, maxTokens, maxOutputTokens all omitted.
	for _, id := range []string{"explicit-false", "unknown"} {
		m := modelsRaw[id].(map[string]any)
		for _, omittedKey := range []string{"supportsImages", "supportsThinking", "maxTokens", "maxOutputTokens", "thinkingBudget"} {
			if _, has := m[omittedKey]; has {
				t.Fatalf("%s must omit %s: %v", id, omittedKey, m)
			}
		}
		if m["recommended"] != true {
			t.Fatalf("%s recommended: %v", id, m)
		}
	}

	// Partial limits: emit only the known limit.
	ctxOnly := modelsRaw["ctx-only"].(map[string]any)
	if ctxOnly["maxTokens"] != float64(128000) {
		t.Fatalf("ctx-only maxTokens: %v", ctxOnly)
	}
	if _, has := ctxOnly["maxOutputTokens"]; has {
		t.Fatalf("ctx-only must omit maxOutputTokens: %v", ctxOnly)
	}
	outOnly := modelsRaw["out-only"].(map[string]any)
	if outOnly["maxOutputTokens"] != float64(8192) {
		t.Fatalf("out-only maxOutputTokens: %v", outOnly)
	}
	if _, has := outOnly["maxTokens"]; has {
		t.Fatalf("out-only must omit maxTokens: %v", outOnly)
	}

	// Non-text models excluded; multimodal text+image model included.
	if _, ok := modelsRaw["multimodal-text-image"]; !ok {
		t.Fatalf("multimodal text+image model should be included")
	}
	for _, excluded := range []string{"embed-only", "audio-stt-only"} {
		if _, ok := modelsRaw[excluded]; ok {
			t.Fatalf("non-text model %q should be excluded", excluded)
		}
	}
}

func TestCodeAssistAvailableModelsEffortVariantsAndCollisions(t *testing.T) {
	cfg := codeAssistTestConfig([]config.Model{
		{Name: "beta-low", Provider: "up", Upstream: "u-beta-low"},
		{
			Name:     "beta",
			Provider: "up",
			Upstream: "u-beta",
			Metadata: json.RawMessage(`{"display_name":"Beta Display"}`),
		},
		{Name: "alpha", Provider: "up", Upstream: "u-alpha"},
		{Name: "alpha-high", Provider: "up", Upstream: "u-alpha-high"},
		{Name: "no-efforts", Provider: "up", Upstream: "u-no-efforts"},
		{Name: "empty-efforts", Provider: "up", Upstream: "u-empty"},
	}, map[string]capability.Overrides{
		"beta": {
			"reasoning.supported":     capability.BoolValue(true),
			"reasoning.effort.values": mustStringList(t, []string{"high", "xhigh", "minimal", "none", "low", "medium"}),
			"limits.context_window":   capability.IntValue(100000),
		},
		"alpha": {
			"reasoning.supported":     capability.BoolValue(true),
			"reasoning.effort.values": mustStringList(t, []string{"high", "low"}),
		},
		"alpha-high": {
			"limits.context_window": capability.IntValue(50000),
		},
		"no-efforts": {
			"reasoning.supported": capability.BoolValue(true),
		},
		"empty-efforts": {
			"reasoning.supported":     capability.BoolValue(true),
			"reasoning.effort.values": mustStringList(t, []string{}),
		},
	})

	s := New(cfg)
	handled, rec := callCodeAssistControl(s, "fetchAvailableModels", nil)
	if !handled || rec.Code != http.StatusOK {
		t.Fatalf("handled=%v status=%d", handled, rec.Code)
	}

	got := decodeAvailableModels(t, rec.Body.Bytes())
	// beta-low collides with the listed route beta-low; alpha-high collides with alpha-high.
	wantOrder := []string{
		"beta-low",
		"beta-none", "beta-minimal", "beta-medium", "beta-high", "beta-xhigh",
		"alpha-low",
		"alpha-high",
		"no-efforts",
		"empty-efforts",
	}
	gotOrder := got.AgentModelSorts[0].Groups[0].ModelIDs
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("order=%v\nwant: %v", gotOrder, wantOrder)
	}

	// Display names for variants.
	if got.Models["beta-minimal"].DisplayName != "Beta Display (Minimal)" ||
		got.Models["beta-medium"].DisplayName != "Beta Display (Medium)" ||
		got.Models["beta-high"].DisplayName != "Beta Display (High)" {
		t.Fatalf("beta display names: min=%q med=%q high=%q",
			got.Models["beta-minimal"].DisplayName,
			got.Models["beta-medium"].DisplayName,
			got.Models["beta-high"].DisplayName)
	}
	if got.Models["alpha-low"].DisplayName != "alpha (Low)" {
		t.Fatalf("alpha-low displayName=%q want %q", got.Models["alpha-low"].DisplayName, "alpha (Low)")
	}
	// Colliding listed route retains its own capabilities and was not overwritten.
	if got.Models["alpha-high"].MaxTokens != 50000 || got.Models["alpha-high"].SupportsThinking {
		t.Fatalf("colliding listed route alpha-high was overwritten: %+v", got.Models["alpha-high"])
	}
	if got.Models["beta-low"].DisplayName != "beta-low" || got.Models["beta-low"].SupportsThinking {
		t.Fatalf("colliding listed route beta-low was overwritten: %+v", got.Models["beta-low"])
	}
	// Variants inherit base capabilities and limits, and get unique enums.
	if !got.Models["beta-high"].SupportsThinking || got.Models["beta-high"].MaxTokens != 100000 {
		t.Fatalf("variant should carry base capability facts: %+v", got.Models["beta-high"])
	}
	checkCodeAssistSlots(t, got.Models)
}

func TestCodeAssistAvailableModelsSpecialNames(t *testing.T) {
	cfg := codeAssistTestConfig([]config.Model{
		{Name: "team/gem:flash", Provider: "up", Upstream: "u1"},
		{Name: "org/sub/model:v2", Provider: "up", Upstream: "u2"},
	}, map[string]capability.Overrides{
		"team/gem:flash": {
			"reasoning.supported":     capability.BoolValue(true),
			"reasoning.effort.values": mustStringList(t, []string{"low", "high"}),
		},
	})
	s := New(cfg)
	handled, rec := callCodeAssistControl(s, "fetchAvailableModels", nil)
	if !handled || rec.Code != http.StatusOK {
		t.Fatalf("handled=%v status=%d", handled, rec.Code)
	}

	got := decodeAvailableModels(t, rec.Body.Bytes())
	wantOrder := []string{
		"team/gem:flash-low",
		"team/gem:flash-high",
		"org/sub/model:v2",
	}
	gotOrder := got.AgentModelSorts[0].Groups[0].ModelIDs
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("order=%v want %v", gotOrder, wantOrder)
	}
	if got.Models["team/gem:flash-high"].DisplayName != "team/gem:flash (High)" {
		t.Fatalf("displayName=%q", got.Models["team/gem:flash-high"].DisplayName)
	}
	if got.DefaultAgentModelID != "team/gem:flash-high" {
		t.Fatalf("default=%q", got.DefaultAgentModelID)
	}
	if !reflect.DeepEqual(foldEffortVariants(gotOrder), v1ModelIDs(t, s)) {
		t.Fatalf("parity with /v1/models failed for special names")
	}
}

func TestCodeAssistAvailableModelsEmptyRegistry(t *testing.T) {
	cases := []struct {
		name   string
		models []config.Model
	}{
		{"no models", nil},
		{"only disabled model", []config.Model{{Name: "off", Provider: "up", Upstream: "x", Disabled: true}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(codeAssistTestConfig(tc.models, nil))
			handled, rec := callCodeAssistControl(s, "fetchAvailableModels", nil)
			if !handled || rec.Code != http.StatusOK {
				t.Fatalf("handled=%v status=%d", handled, rec.Code)
			}
			want := `{"models":{},"agentModelSorts":[],"commandModelIds":[],"tabModelIds":[],"mqueryModelIds":[],"webSearchModelIds":[],"commitMessageModelIds":[]}`
			if rec.Body.String() != want {
				t.Fatalf("\ngot:  %s\nwant: %s", rec.Body.String(), want)
			}
			if strings.Contains(rec.Body.String(), "null") {
				t.Fatalf("empty catalog must not contain null: %s", rec.Body.String())
			}
			raw := decodeCodeAssistJSONMap(t, rec.Body.Bytes())
			if _, has := raw["defaultAgentModelId"]; has {
				t.Fatalf("defaultAgentModelId must be omitted when empty: %s", rec.Body.String())
			}
		})
	}
}

func TestCodeAssistAvailableModelsCapAndGroupBoundaries(t *testing.T) {
	captureLogs := func(t *testing.T) *bytes.Buffer {
		t.Helper()
		var buf bytes.Buffer
		orig := log.Writer()
		log.SetOutput(&buf)
		t.Cleanup(func() { log.SetOutput(orig) })
		return &buf
	}

	t.Run("group does not fit stops without splitting or skipping", func(t *testing.T) {
		buf := captureLogs(t)
		models := make([]config.Model, 0, 1500)
		for i := 0; i < 1498; i++ {
			models = append(models, config.Model{
				Name: fmt.Sprintf("m%04d", i), Provider: "up", Upstream: "u",
			})
		}
		models = append(models,
			config.Model{Name: "group-3", Provider: "up", Upstream: "u"},
			config.Model{Name: "after-group", Provider: "up", Upstream: "u"},
		)
		overrides := map[string]capability.Overrides{
			"group-3": {
				"reasoning.supported":     capability.BoolValue(true),
				"reasoning.effort.values": mustStringList(t, []string{"low", "medium", "high"}),
			},
		}
		s := New(codeAssistTestConfig(models, overrides))

		handled, rec := callCodeAssistControl(s, "fetchAvailableModels", nil)
		if !handled || rec.Code != http.StatusOK {
			t.Fatalf("handled=%v status=%d", handled, rec.Code)
		}
		got := decodeAvailableModels(t, rec.Body.Bytes())
		gotIDs := got.AgentModelSorts[0].Groups[0].ModelIDs
		if len(gotIDs) != 1498 || len(got.Models) != 1498 {
			t.Fatalf("got %d entries, want 1498", len(gotIDs))
		}
		for _, absent := range []string{"group-3", "group-3-low", "group-3-medium", "group-3-high", "after-group"} {
			if _, ok := got.Models[absent]; ok {
				t.Fatalf("%q must not be emitted when group exceeds cap", absent)
			}
		}
		checkCodeAssistSlots(t, got.Models)
		// One log line reporting 2 omitted models; repeated calls do not repeat it.
		lines1 := codeAssistLogLines(buf.String())
		if len(lines1) != 1 || !strings.Contains(lines1[0], "2") {
			t.Fatalf("expected 1 log line mentioning 2 omitted models, got %q", buf.String())
		}
		_, _ = callCodeAssistControl(s, "fetchAvailableModels", nil)
		_, _ = callCodeAssistControl(s, "fetchAvailableModels", nil)
		if lines2 := codeAssistLogLines(buf.String()); len(lines2) != 1 {
			t.Fatalf("omission log must not repeat on every call, got %d lines: %q", len(lines2), buf.String())
		}
	})

	t.Run("group fits exactly at 1500", func(t *testing.T) {
		buf := captureLogs(t)
		models := make([]config.Model, 0, 1499)
		for i := 0; i < 1497; i++ {
			models = append(models, config.Model{
				Name: fmt.Sprintf("m%04d", i), Provider: "up", Upstream: "u",
			})
		}
		models = append(models,
			config.Model{Name: "group-3", Provider: "up", Upstream: "u"},
			config.Model{Name: "overflow", Provider: "up", Upstream: "u"},
		)
		overrides := map[string]capability.Overrides{
			"group-3": {
				"reasoning.supported":     capability.BoolValue(true),
				"reasoning.effort.values": mustStringList(t, []string{"low", "medium", "high"}),
			},
		}
		s := New(codeAssistTestConfig(models, overrides))

		_, rec := callCodeAssistControl(s, "fetchAvailableModels", nil)
		got := decodeAvailableModels(t, rec.Body.Bytes())
		gotIDs := got.AgentModelSorts[0].Groups[0].ModelIDs
		if len(gotIDs) != 1500 || len(got.Models) != 1500 {
			t.Fatalf("got %d entries, want 1500", len(gotIDs))
		}
		checkCodeAssistSlots(t, got.Models)
		if _, ok := got.Models["overflow"]; ok {
			t.Fatalf("overflow model must be omitted")
		}
		lines := codeAssistLogLines(buf.String())
		if len(lines) != 1 || !strings.Contains(lines[0], "1") {
			t.Fatalf("expected 1 log line mentioning 1 omitted model, got %q", buf.String())
		}
	})

	t.Run("exact 1500 with zero omitted logs nothing", func(t *testing.T) {
		buf := captureLogs(t)
		models := make([]config.Model, 1500)
		for i := 0; i < 1500; i++ {
			models[i] = config.Model{Name: fmt.Sprintf("m%04d", i), Provider: "up", Upstream: "u"}
		}
		s := New(codeAssistTestConfig(models, nil))

		_, rec := callCodeAssistControl(s, "fetchAvailableModels", nil)
		got := decodeAvailableModels(t, rec.Body.Bytes())
		if len(got.Models) != 1500 {
			t.Fatalf("got %d models want 1500", len(got.Models))
		}
		if buf.Len() != 0 {
			t.Fatalf("expected no omission log when all models fit, got %q", buf.String())
		}
	})
}

func TestCodeAssistControlConcurrentRace(t *testing.T) {
	models := make([]config.Model, 1505)
	for i := range models {
		models[i] = config.Model{Name: fmt.Sprintf("m%04d", i), Provider: "up", Upstream: "u"}
	}
	s := New(codeAssistTestConfig(models, nil))
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			methods := []string{"loadCodeAssist", "fetchAvailableModels", "onboardUser", "fetchUserInfo", "generateContent"}
			m := methods[n%len(methods)]
			handled, rec := callCodeAssistControl(s, m, strings.NewReader(`{}`))
			if m == "generateContent" {
				if handled {
					t.Errorf("generateContent must return false")
				}
				return
			}
			if !handled || rec.Code != http.StatusOK {
				t.Errorf("%s: handled=%v status=%d", m, handled, rec.Code)
			}
		}(i)
	}
	wg.Wait()
}

func mustStringList(t *testing.T, ss []string) capability.Value {
	t.Helper()
	v, ok := capability.StringListValue(ss)
	if !ok {
		t.Fatalf("invalid string list: %v", ss)
	}
	return v
}

func codeAssistLogLines(s string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// The client picks models by label, so shared display names fall back to the
// unique route names.
func TestCodeAssistAvailableModelsDuplicateDisplayNames(t *testing.T) {
	cfg := codeAssistTestConfig([]config.Model{
		{Name: "a/m", Provider: "up", Upstream: "m", Metadata: json.RawMessage(`{"display_name":"Same"}`)},
		{Name: "b/m", Provider: "up", Upstream: "m", Metadata: json.RawMessage(`{"display_name":"Same"}`)},
		{Name: "c/m", Provider: "up", Upstream: "m", Metadata: json.RawMessage(`{"display_name":"Other"}`)},
	}, nil)
	var got fetchAvailableModelsResponse
	if err := json.Unmarshal(New(cfg).codeAssistAvailableModels(), &got); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"a/m": "a/m", "b/m": "b/m", "c/m": "Other"} {
		if got.Models[id].DisplayName != want {
			t.Errorf("%s display name = %q, want %q", id, got.Models[id].DisplayName, want)
		}
	}
}

// Every variant the model list offers must resolve back to its route.
func TestCodeAssistVariantsRoundTrip(t *testing.T) {
	efforts := map[string]capability.Overrides{}
	var models []config.Model
	for _, name := range []string{"plain", "og/m:x", "odd-low"} {
		models = append(models, config.Model{Name: name, Provider: "up", Upstream: "m"})
		efforts[name] = capability.Overrides{
			"reasoning.supported":     capability.BoolValue(true),
			"reasoning.effort.values": mustStringList(t, []string{"none", "low", "high", "xhigh", "max"}),
		}
	}
	s := New(codeAssistTestConfig(models, efforts))
	var got fetchAvailableModelsResponse
	if err := json.Unmarshal(s.codeAssistAvailableModels(), &got); err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		if base, _, ok := splitCodeAssistEffort(s.reg.Current(), m.Name); ok {
			t.Errorf("route %q was split to %q", m.Name, base)
		}
		for id, want := range map[string]string{m.Name + "-none": "none", m.Name + "-low": "low", m.Name + "-high": "high", m.Name + "-xhigh": "xhigh", m.Name + "-max": "max"} {
			if _, listed := got.Models[id]; !listed {
				t.Errorf("%q is not listed", id)
			}
			if base, level, ok := splitCodeAssistEffort(s.reg.Current(), id); !ok || base != m.Name || level != want {
				t.Errorf("split(%q) = %q, %q, %v", id, base, level, ok)
			}
		}
	}
}

func TestCodeAssistDefaultAndLightModels(t *testing.T) {
	efforts := func(def string, levels ...string) capability.Overrides {
		o := capability.Overrides{
			"reasoning.supported":     capability.BoolValue(true),
			"reasoning.effort.values": mustStringList(t, levels),
		}
		if def != "" {
			o["reasoning.effort.default"] = capability.StringValue(def)
		}
		return o
	}
	for _, tc := range []struct {
		name        string
		big         capability.Overrides
		light       string
		wantDefault string
		wantLight   string
	}{
		{"published default", efforts("low", "low", "medium", "high"), "", "big-low", "big-low"},
		{"medium", efforts("", "low", "medium", "high"), "", "big-medium", "big-low"},
		{"high without medium", efforts("", "low", "high", "max"), "", "big-high", "big-low"},
		{"lowest otherwise", efforts("", "none", "max"), "", "big-none", "big-none"},
		{"no efforts", nil, "", "big", "big"},
		{"configured", efforts("", "low", "high"), "small", "big-high", "small"},
		{"configured variant", efforts("", "low", "high"), "big-high", "big-high", "big-high"},
		{"configured but unlisted", efforts("", "low", "high"), "gone", "big-high", "big-low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := codeAssistTestConfig([]config.Model{
				{Name: "gpt-image-2", Provider: "up", Upstream: "m"},
				{Name: "codex-auto-review", Provider: "up", Upstream: "m"},
				{Name: "big", Provider: "up", Upstream: "m"},
				{Name: "small", Provider: "up", Upstream: "m"},
			}, map[string]capability.Overrides{"big": tc.big})
			cfg.Server.CodeAssistLightModel = tc.light
			got := decodeAvailableModels(t, New(cfg).codeAssistAvailableModels())
			if got.DefaultAgentModelID != tc.wantDefault {
				t.Errorf("default = %q, want %q", got.DefaultAgentModelID, tc.wantDefault)
			}
			want := &codeAssistModelTiers{FlashLite: []string{tc.wantLight}, Flash: []string{tc.wantDefault}, Pro: []string{tc.wantDefault}}
			if !reflect.DeepEqual(got.TieredModelIDs, want) {
				t.Errorf("tiers = %+v, want %+v", got.TieredModelIDs, want)
			}
			for _, hidden := range []string{"gpt-image-2", "codex-auto-review"} {
				if _, listed := got.Models[hidden]; listed {
					t.Errorf("%q is listed", hidden)
				}
			}
		})
	}
}

// checkCodeAssistSlots checks that every enum is unique and in the range the
// client accepts.
func checkCodeAssistSlots(t *testing.T, models map[string]codeAssistModel) {
	t.Helper()
	seen := map[string]string{}
	for id, m := range models {
		n, err := strconv.Atoi(strings.TrimPrefix(m.Model, "MODEL_PLACEHOLDER_M"))
		if err != nil || n < 0 || n >= codeAssistMaxEntries {
			t.Fatalf("%q has enum %q", id, m.Model)
		}
		if other, dup := seen[m.Model]; dup {
			t.Fatalf("%q and %q share enum %q", id, other, m.Model)
		}
		seen[m.Model] = id
	}
}

// The client saves the selected model as its enum, so listing order must not
// change it.
func TestCodeAssistSlotsIgnoreOrder(t *testing.T) {
	list := func(names ...string) map[string]codeAssistModel {
		var models []config.Model
		for _, n := range names {
			models = append(models, config.Model{Name: n, Provider: "up", Upstream: "m"})
		}
		return decodeAvailableModels(t, New(codeAssistTestConfig(models, nil)).codeAssistAvailableModels()).Models
	}
	a, b := list("one", "two", "three"), list("three", "new", "one", "two")
	for id, m := range a {
		if b[id].Model != m.Model {
			t.Errorf("%q moved from %s to %s", id, m.Model, b[id].Model)
		}
	}
}
