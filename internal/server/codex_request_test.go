package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/arhammahajan/router/internal/protocol"
)

var codexAgentTools = []string{"close_agent", "resume_agent", "send_input", "spawn_agent", "wait_agent"}

// codexAgentTurn is the second request of a Codex 0.180.0 run with full access
// that spawned a sub-agent. Prompts, descriptions and IDs are shortened.
func codexAgentTurn(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/codex/agent_turn.json")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCodexAgentTurnDecodes(t *testing.T) {
	for _, to := range []protocol.Dialect{protocol.DialectChat, protocol.DialectAnthropic, protocol.DialectGemini} {
		gen, losses, rerr := protocol.CodecFor(protocol.DialectResponses).DecodeRequest(codexAgentTurn(t),
			protocol.RequestOptions{To: to, Limits: protocol.DefaultLimits()})
		if rerr != nil {
			t.Fatalf("%v: %v", to, rerr)
		}
		var agents []string
		for _, tool := range gen.Tools {
			if source, ok := gen.ToolPlan.SourceFor(tool.Name); ok && source.Namespace == "multi_agent_v1" {
				agents = append(agents, source.Name)
			}
		}
		if !slices.Equal(agents, codexAgentTools) {
			t.Errorf("%v: agent tools = %v", to, agents)
		}
		if !slices.ContainsFunc(losses, func(l protocol.Loss) bool {
			return strings.HasPrefix(l.Reason, "optional web search") && l.Action == "dropped"
		}) {
			t.Errorf("%v: dropped web search not reported: %v", to, losses)
		}
	}
}

func TestCodexAgentTurnOnChatRoute(t *testing.T) {
	spawn := protocol.NamespaceAlias("multi_agent_v1", "spawn_agent")
	wait := protocol.NamespaceAlias("multi_agent_v1", "wait_agent")
	var sent struct {
		Tools []struct {
			Type     string
			Function struct{ Name string }
		}
		Messages []struct {
			Role       string
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string
				Function struct{ Name string }
			} `json:"tool_calls"`
		}
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Errorf("upstream body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []string{
			`{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_2","type":"function","function":{"name":"` + wait + `","arguments":"{\"targets\":[\"a\"]}"}}]},"finish_reason":null}]}`,
			`{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"id":"c","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
			`[DONE]`,
		} {
			_, _ = io.WriteString(w, "data: "+chunk+"\n\n")
		}
	}))
	defer up.Close()
	cfg := revBridgeCfg(t, "")
	for _, prov := range cfg.Providers {
		prov.BaseURL = up.URL
	}
	srv := httptest.NewServer(New(cfg).Handler())
	defer srv.Close()

	status, _, data := postRev(t, srv.URL+"/v1/responses", string(codexAgentTurn(t)))
	if status != 200 {
		t.Fatalf("status = %d %s", status, data)
	}

	declared := map[string]bool{}
	for _, tool := range sent.Tools {
		if tool.Type != "function" {
			t.Errorf("upstream got a %q tool", tool.Type)
		}
		declared[tool.Function.Name] = true
	}
	if !declared[spawn] || !declared[wait] {
		t.Errorf("agent tools not declared upstream: %v", declared)
	}
	// The earlier spawn_agent call must name the tool as it is declared now.
	var called, answered bool
	for _, m := range sent.Messages {
		for _, c := range m.ToolCalls {
			called = called || c.ID == "call_1" && c.Function.Name == spawn
		}
		answered = answered || m.Role == "tool" && m.ToolCallID == "call_1"
	}
	if !called || !answered {
		t.Errorf("agent history lost: %+v", sent.Messages)
	}

	var done bool
	for _, line := range strings.Split(string(data), "\n") {
		var event struct {
			Type string
			Item struct{ Type, Namespace, Name, Arguments string }
		}
		raw, ok := strings.CutPrefix(line, "data: ")
		if !ok || json.Unmarshal([]byte(raw), &event) != nil || event.Type != "response.output_item.done" {
			continue
		}
		done = true
		if event.Item.Type != "function_call" || event.Item.Namespace != "multi_agent_v1" ||
			event.Item.Name != "wait_agent" || event.Item.Arguments != `{"targets":["a"]}` {
			t.Errorf("returned call = %+v", event.Item)
		}
	}
	if !done || strings.Contains(string(data), wait) {
		t.Errorf("agent call not restored: %s", data)
	}
}
