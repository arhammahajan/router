package server

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/router"
)

const codexCfg = staticBase + `
[providers.lossy]
dialect = "openai-chat"
base_url = "http://127.0.0.1:9/v1"
api_key = "x"
compatibility = "lossy"
[providers.native]
dialect = "openai-responses"
base_url = "http://127.0.0.1:9/v1"
api_key = "x"
[[models]]
name = "strict"
provider = "up"
model = "x"
[[models]]
name = "full"
provider = "lossy"
model = "x"
[models.metadata]
display_name = "Same"
[capabilities.overrides.full.modalities.input]
image = true
[capabilities.overrides.full.reasoning]
supported = true
[capabilities.overrides.full.reasoning.effort]
values = ["max", "low", "high"]
[[models]]
name = "plain"
provider = "native"
model = "x"
[models.metadata]
display_name = "Same"
[capabilities.overrides.plain.reasoning]
supported = false
[[models]]
name = "no-tools"
provider = "lossy"
model = "x"
[capabilities.overrides.no-tools.tools]
supported = false
[[models]]
name = "gpt-image-2"
provider = "lossy"
model = "x"
`

func codexCatalog(t *testing.T, path string) map[string]map[string]any {
	t.Helper()
	srv := httptest.NewServer(New(mustLoad(t, writeStaticCfg(t, codexCfg))).Handler())
	defer srv.Close()
	code, _, data := get(t, srv.URL+path, nil)
	if code != 200 {
		t.Fatalf("%s = %d %s", path, code, data)
	}
	var out struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	rows := map[string]map[string]any{}
	for i, m := range out.Models {
		if m["priority"] != float64(i) {
			t.Errorf("%v: priority %v, want list order %d", m["slug"], m["priority"], i)
		}
		rows[m["slug"].(string)] = m
	}
	return rows
}

// Codex rejects the whole catalog when any entry lacks one of these.
func TestCodexModelsRequiredFields(t *testing.T) {
	for _, path := range []string{"/codex/models", "/v1/codex/models?client_version=0.180.0"} {
		rows := codexCatalog(t, path)
		if len(rows) != 5 {
			t.Fatalf("%s: got %d models, want 5", path, len(rows))
		}
		for slug, m := range rows {
			for _, key := range []string{"slug", "display_name", "supported_reasoning_levels",
				"shell_type", "visibility", "supported_in_api", "priority", "support_verbosity",
				"truncation_policy", "experimental_supported_tools", "base_instructions",
				"supports_reasoning_summaries", "supports_parallel_tool_calls"} {
				if m[key] == nil {
					t.Errorf("%s: %s is missing or null", slug, key)
				}
			}
		}
	}
}

func TestCodexModelsVisibility(t *testing.T) {
	rows := codexCatalog(t, "/codex/models")
	for slug, want := range map[string]string{
		"full": "list", "plain": "list",
		"strict": "hide", "no-tools": "hide", "gpt-image-2": "hide",
	} {
		if got := rows[slug]["visibility"]; got != want {
			t.Errorf("%s visibility = %v, want %s", slug, got, want)
		}
	}
}

func TestCodexModelsCapabilities(t *testing.T) {
	rows := codexCatalog(t, "/codex/models")
	full, plain := rows["full"], rows["plain"]

	var efforts []string
	for _, e := range full["supported_reasoning_levels"].([]any) {
		efforts = append(efforts, e.(map[string]any)["effort"].(string))
	}
	if !slices.Equal(efforts, []string{"low", "high", "max"}) {
		t.Errorf("efforts = %v", efforts)
	}
	// No published default and no medium: high, never Codex's own "none".
	if full["default_reasoning_level"] != "high" {
		t.Errorf("default effort = %v, want high", full["default_reasoning_level"])
	}
	if !slices.Equal(full["input_modalities"].([]any), []any{"text", "image"}) {
		t.Errorf("input_modalities = %v", full["input_modalities"])
	}

	if _, ok := plain["default_reasoning_level"]; ok || len(plain["supported_reasoning_levels"].([]any)) != 0 {
		t.Errorf("non-reasoning model offers efforts: %v", plain)
	}
	if plain["supports_reasoning_summary_parameter"] != false {
		t.Error("non-reasoning model accepts reasoning summaries")
	}
	if plain["context_window"] != float64(128000) {
		t.Errorf("unknown context_window = %v, want 128000", plain["context_window"])
	}
	// A shared display name would make the picker ambiguous.
	if full["display_name"] != "full" || plain["display_name"] != "plain" {
		t.Errorf("duplicate names kept: %v, %v", full["display_name"], plain["display_name"])
	}
}

func TestCodexModelsContextWindow(t *testing.T) {
	c := testReviewContract(t, config.DialectOpenAIChat)
	mustReviewPut(t, &c, "limits.context_window", reviewInt(200000))
	if m := codexModelFor(listingRow{contract: c}, 0); m.ContextWindow != 200000 || m.MaxContextWindow != 200000 {
		t.Errorf("context = %d/%d, want 200000", m.ContextWindow, m.MaxContextWindow)
	}
	// Codex compacts against this number, so the smaller input limit wins.
	mustReviewPut(t, &c, "limits.max_input_tokens", reviewInt(150000))
	if m := codexModelFor(listingRow{contract: c}, 0); m.ContextWindow != 150000 {
		t.Errorf("context = %d, want the input limit 150000", m.ContextWindow)
	}
}

func TestCodexRouteFor(t *testing.T) {
	route := func(source, dialect string, lossy bool) codexRoute {
		return codexRouteFor(router.ListedModel{Source: source,
			Provider: &config.Provider{DefaultDialect: dialect, Lossy: lossy}})
	}
	local := func(kind string) codexRoute {
		return codexRouteFor(router.ListedModel{Source: "llama",
			Provider: &config.Provider{Kind: kind, DefaultDialect: config.DialectOpenAIResponses}})
	}
	for _, tc := range []struct {
		name string
		got  codexRoute
		want codexRoute
	}{
		{"strict translation", route("static", config.DialectAnthropic, false), codexRoute{}},
		{"lossy translation", route("catalog", config.DialectOpenAIChat, true), codexRoute{usable: true, customTools: true}},
		{"native", route("static", config.DialectOpenAIResponses, false), codexRoute{usable: true, customTools: true}},
		{"native on llama.cpp", local(provider.KindLlamaCpp), codexRoute{usable: true}},
		{"native on Basalt", local(provider.KindBasalt), codexRoute{usable: true, customTools: true}},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, tc.got, tc.want)
		}
	}
}

func TestCodexModelsRejectsOtherMethods(t *testing.T) {
	srv := httptest.NewServer(New(mustLoad(t, writeStaticCfg(t, codexCfg))).Handler())
	defer srv.Close()
	resp, err := srv.Client().Post(srv.URL+"/codex/models", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("POST = %d, want 404", resp.StatusCode)
	}
}
