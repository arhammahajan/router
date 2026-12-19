package cliproxy

import (
	"encoding/json"
	"testing"

	"github.com/arhammahajan/router/internal/capability"
	sdkcliproxy "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
)

func decodeInfos(t *testing.T, raw string) []*sdkcliproxy.ModelInfo {
	t.Helper()
	var infos []*sdkcliproxy.ModelInfo
	if err := json.Unmarshal([]byte(raw), &infos); err != nil {
		t.Fatal(err)
	}
	return infos
}

func obsContract(o *capability.CLIProxyModelObs) capability.Contract {
	c := capability.Empty("openai-chat")
	c.ApplyCLIProxyObs(o, 1)
	return c
}

// SDK records translate field by field, keyed by catalog-stripped ID; the
// configured context override wins and blank IDs are skipped.
func TestObservationsFromRegistryRecords(t *testing.T) {
	infos := decodeInfos(t, `[
		{"id": " gpt-6-luna ", "context_length": 272000, "max_completion_tokens": 128000,
		 "supported_parameters": ["tools"], "supportedInputModalities": ["text", "image"],
		 "supportedOutputModalities": ["text"],
		 "thinking": {"levels": ["low", "high"], "zero_allowed": true}},
		{"id": "opencode-go/kimi-k3", "context_length": 1048576, "max_completion_tokens": 1048576,
		 "supportedInputModalities": ["text", "video/mp4"]},
		{"id": "  "},
		null
	]`)
	infos[1].MaxContextLength = 500000

	got := observationsFrom(infos)
	if len(got) != 2 {
		t.Fatalf("observations = %d, want 2", len(got))
	}
	luna := obsContract(got["gpt-6-luna"])
	if v, _ := luna.Get("limits.context_window"); !v.Equal(capability.IntValue(272000)) {
		t.Fatalf("luna context_window = %v", v)
	}
	if v, _ := luna.Get("tools.supported"); !v.Equal(capability.BoolValue(true)) {
		t.Fatalf("luna tools = %v", v)
	}
	if v, _ := luna.Get("reasoning.toggle.supported"); !v.Equal(capability.BoolValue(true)) {
		t.Fatalf("luna toggle = %v", v)
	}
	levels, _ := luna.Get("reasoning.effort.values")
	if list, ok := levels.StringList(); !ok || len(list) != 2 || list[0] != "low" || list[1] != "high" {
		t.Fatalf("luna levels = %v", levels)
	}

	kimi := obsContract(got["opencode-go/kimi-k3"])
	if v, _ := kimi.Get("limits.context_window"); !v.Equal(capability.IntValue(500000)) {
		t.Fatalf("configured override must win, got %v", v)
	}
	if v, _ := kimi.Get("modalities.input.video"); !v.Equal(capability.BoolValue(true)) {
		t.Fatalf("kimi video = %v", v)
	}
	if v, _ := kimi.Get("reasoning.supported"); !v.IsNull() {
		t.Fatalf("no thinking object must stay unknown, got %v", v)
	}
}

// Without a running embedded service nothing is observed, and the shared
// registry is never read.
func TestObservationsRequireRunningService(t *testing.T) {
	orig := registrySource
	defer func() { registrySource = orig }()
	registrySource = func() modelInfoSource {
		t.Fatal("registry must not be read without a running service")
		return nil
	}
	if got := New(Settings{}).Observations(); got != nil {
		t.Fatalf("observations = %v, want nil", got)
	}
	var nilMgr *Manager
	if got := nilMgr.Observations(); got != nil {
		t.Fatalf("nil manager observations = %v, want nil", got)
	}
}
