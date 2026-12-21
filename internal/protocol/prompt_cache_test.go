package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func countAnthropicBreakpoints(t *testing.T, body []byte) (total int, locations []string) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("unmarshal anthropic body: %v", err)
	}
	if _, ok := m["cache_control"]; ok {
		total++
		locations = append(locations, "top")
	}
	if tools, ok := m["tools"].([]any); ok {
		for i, raw := range tools {
			tm, _ := raw.(map[string]any)
			if cc, ok := tm["cache_control"].(map[string]any); ok {
				if cc["type"] != "ephemeral" {
					t.Fatalf("tools[%d] unexpected cache_control: %v", i, cc)
				}
				total++
				locations = append(locations, "tool:"+tm["name"].(string))
			}
		}
	}
	if sys, ok := m["system"].([]any); ok {
		for i, raw := range sys {
			bm, _ := raw.(map[string]any)
			if cc, ok := bm["cache_control"].(map[string]any); ok {
				if cc["type"] != "ephemeral" {
					t.Fatalf("system[%d] unexpected cache_control: %v", i, cc)
				}
				total++
				locations = append(locations, "system:"+string(rune('0'+i)))
			}
		}
	}
	if msgs, ok := m["messages"].([]any); ok {
		for i, raw := range msgs {
			mm, _ := raw.(map[string]any)
			blocks, _ := mm["content"].([]any)
			for j, b := range blocks {
				bm, _ := b.(map[string]any)
				if cc, ok := bm["cache_control"].(map[string]any); ok {
					if cc["type"] != "ephemeral" {
						t.Fatalf("messages[%d].content[%d] unexpected cache_control: %v", i, j, cc)
					}
					total++
					locations = append(locations, "msg:"+mm["role"].(string))
				}
			}
		}
	}
	return total, locations
}

func TestAnthropicPromptCacheBreakpointsPlacementAndMaxFour(t *testing.T) {
	longSys := strings.Repeat("You are a helpful coding assistant. ", 160) // >1024 tokens
	tools := []ToolDef{
		{Kind: ToolKindFunction, Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)},
		{Kind: ToolKindFunction, Name: "write_file", Schema: json.RawMessage(`{"type":"object"}`)},
	}
	opts := PromptCacheOptions{Enabled: true, Provider: "anth", UpstreamModel: "claude-sonnet-4-5"}

	t.Run("turn 1 with tools and system places 2 breakpoints", func(t *testing.T) {
		g := &Generation{
			Tools:    tools,
			HasTools: true,
			Messages: []Message{
				{Role: RoleSystem, Texts: []TextContent{{Text: "part 1"}, {Text: longSys}}},
				{Role: RoleUser, Texts: []TextContent{{Text: "hello"}}},
			},
		}
		wire, kind, rerr := EncodeAnthropicRequestWithOptions(g, AbsentEffort(), "claude-sonnet-4-5", opts)
		if rerr != nil {
			t.Fatalf("encode error: %+v", rerr)
		}
		if kind != PromptCacheHintAnthropicBreakpoints {
			t.Fatalf("hint kind = %q, want %q", kind, PromptCacheHintAnthropicBreakpoints)
		}
		total, locs := countAnthropicBreakpoints(t, wire)
		if total != 2 {
			t.Fatalf("total breakpoints = %d (%v), want 2", total, locs)
		}
		if locs[0] != "tool:write_file" || locs[1] != "system:1" {
			t.Fatalf("unexpected breakpoint locations: %v", locs)
		}
	})

	t.Run("multi-turn places tool, system, and message prefix breakpoints", func(t *testing.T) {
		g := &Generation{
			Tools:    tools,
			HasTools: true,
			Messages: []Message{
				{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
				{Role: RoleUser, Texts: []TextContent{{Text: "first question"}}},
				{Role: RoleAssistant, Texts: []TextContent{{Text: "first answer"}}},
				{Role: RoleUser, Texts: []TextContent{{Text: "newest question"}}},
			},
		}
		wire, kind, rerr := EncodeAnthropicRequestWithOptions(g, AbsentEffort(), "claude-sonnet-4-5", opts)
		if rerr != nil {
			t.Fatalf("encode error: %+v", rerr)
		}
		if kind != PromptCacheHintAnthropicBreakpoints {
			t.Fatalf("hint kind = %q, want %q", kind, PromptCacheHintAnthropicBreakpoints)
		}
		total, locs := countAnthropicBreakpoints(t, wire)
		if total != 3 {
			t.Fatalf("total breakpoints = %d (%v), want 3", total, locs)
		}
		if locs[0] != "tool:write_file" || locs[1] != "system:0" || locs[2] != "msg:assistant" {
			t.Fatalf("unexpected breakpoint locations: %v", locs)
		}
	})

	t.Run("long conversation strictly respects max 4 breakpoints", func(t *testing.T) {
		msgs := []Message{{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}}}
		for i := 0; i < 12; i++ {
			msgs = append(msgs,
				Message{Role: RoleUser, Texts: []TextContent{{Text: "user turn"}}},
				Message{Role: RoleAssistant, Texts: []TextContent{{Text: "assistant turn"}}},
			)
		}
		msgs = append(msgs, Message{Role: RoleUser, Texts: []TextContent{{Text: "final user turn"}}})
		g := &Generation{Tools: tools, HasTools: true, Messages: msgs}
		wire, kind, rerr := EncodeAnthropicRequestWithOptions(g, AbsentEffort(), "claude-sonnet-4-5", opts)
		if rerr != nil {
			t.Fatalf("encode error: %+v", rerr)
		}
		if kind != PromptCacheHintAnthropicBreakpoints {
			t.Fatalf("hint kind = %q, want %q", kind, PromptCacheHintAnthropicBreakpoints)
		}
		total, locs := countAnthropicBreakpoints(t, wire)
		if total > MaxAnthropicCacheBreakpoints || total != 4 {
			t.Fatalf("total breakpoints = %d (%v), want exactly 4 (<= %d)", total, locs, MaxAnthropicCacheBreakpoints)
		}
	})

	t.Run("skips empty text blocks when placing system and message breakpoints", func(t *testing.T) {
		g := &Generation{
			Messages: []Message{
				{Role: RoleSystem, Texts: []TextContent{{Text: longSys}, {Text: ""}}},
				{Role: RoleUser, Texts: []TextContent{{Text: "first"}}},
				{Role: RoleAssistant, Texts: []TextContent{{Text: "reply"}, {Text: ""}}},
				{Role: RoleUser, Texts: []TextContent{{Text: "second"}}},
			},
		}
		wire, kind, rerr := EncodeAnthropicRequestWithOptions(g, AbsentEffort(), "claude-sonnet-4-5", opts)
		if rerr != nil {
			t.Fatalf("encode error: %+v", rerr)
		}
		if kind != PromptCacheHintAnthropicBreakpoints {
			t.Fatalf("hint kind = %q", kind)
		}
		var m map[string]any
		_ = json.Unmarshal(wire, &m)
		sys := m["system"].([]any)
		if _, ok := sys[0].(map[string]any)["cache_control"]; !ok {
			t.Fatalf("expected cache_control on non-empty system[0]: %s", wire)
		}
		if _, ok := sys[1].(map[string]any)["cache_control"]; ok {
			t.Fatalf("must not place cache_control on empty system[1]: %s", wire)
		}
		msgs := m["messages"].([]any)
		asstBlocks := msgs[1].(map[string]any)["content"].([]any)
		if _, ok := asstBlocks[0].(map[string]any)["cache_control"]; !ok {
			t.Fatalf("expected cache_control on non-empty assistant block 0: %s", wire)
		}
		if _, ok := asstBlocks[1].(map[string]any)["cache_control"]; ok {
			t.Fatalf("must not place cache_control on empty assistant block 1: %s", wire)
		}
	})
}

func TestAnthropicPromptCacheDisabledByExistingClientCacheControl(t *testing.T) {
	longSys := strings.Repeat("stable system prompt ", 250)
	opts := PromptCacheOptions{Enabled: true, Provider: "anth", UpstreamModel: "claude-sonnet-4-5"}

	cases := []struct {
		name     string
		build    func() *Generation
		wantMark int
	}{
		{
			name: "HasClientCacheControl flag",
			build: func() *Generation {
				return &Generation{
					HasClientCacheControl: true,
					Messages: []Message{
						{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
						{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}},
					},
				}
			},
			wantMark: 0,
		},
		{
			name: "top-level IR CacheControl",
			build: func() *Generation {
				return &Generation{
					CacheControl: &CacheControl{Type: "ephemeral"},
					Messages: []Message{
						{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
						{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}},
					},
				}
			},
			wantMark: 1,
		},
		{
			name: "tool IR CacheControl",
			build: func() *Generation {
				return &Generation{
					Tools: []ToolDef{{
						Kind: ToolKindFunction, Name: "t1", Schema: json.RawMessage(`{"type":"object"}`),
						CacheControl: &CacheControl{Type: "ephemeral"},
					}},
					HasTools: true,
					Messages: []Message{
						{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
						{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}},
					},
				}
			},
			wantMark: 1,
		},
		{
			name: "system text IR CacheControl",
			build: func() *Generation {
				return &Generation{
					Tools:    []ToolDef{{Kind: ToolKindFunction, Name: "t1", Schema: json.RawMessage(`{"type":"object"}`)}},
					HasTools: true,
					Messages: []Message{
						{Role: RoleSystem, Texts: []TextContent{{Text: longSys, CacheControl: &CacheControl{Type: "ephemeral"}}}},
						{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}},
					},
				}
			},
			wantMark: 1,
		},
		{
			name: "message text IR CacheControl",
			build: func() *Generation {
				return &Generation{
					Messages: []Message{
						{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
						{Role: RoleUser, Texts: []TextContent{{Text: "hi", CacheControl: &CacheControl{Type: "ephemeral"}}}},
					},
				}
			},
			wantMark: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := tc.build()
			wire, kind, rerr := EncodeAnthropicRequestWithOptions(g, AbsentEffort(), "claude-sonnet-4-5", opts)
			if rerr != nil {
				t.Fatalf("encode error: %+v", rerr)
			}
			if kind != PromptCacheHintNone {
				t.Fatalf("expected no automatic hint when client cache_control exists, got %q", kind)
			}
			total, locs := countAnthropicBreakpoints(t, wire)
			if total != tc.wantMark {
				t.Fatalf("breakpoints = %d (%v), want %d (client-only)", total, locs, tc.wantMark)
			}
		})
	}
}

func TestAnthropicPromptCacheMinTokensAndUnsupported(t *testing.T) {
	// ~1500 tokens (~6000 bytes): above 1024 default, below 4096 haiku-4-5 minimum.
	mediumSys := strings.Repeat("context token block ", 300)
	baseGen := func() *Generation {
		return &Generation{
			Messages: []Message{
				{Role: RoleSystem, Texts: []TextContent{{Text: mediumSys}}},
				{Role: RoleUser, Texts: []TextContent{{Text: "hello"}}},
			},
		}
	}

	// Below default 1024 -> no breakpoints.
	shortGen := &Generation{
		Messages: []Message{
			{Role: RoleSystem, Texts: []TextContent{{Text: "short system prompt"}}},
			{Role: RoleUser, Texts: []TextContent{{Text: "hello"}}},
		},
	}
	wire, kind, rerr := EncodeAnthropicRequestWithOptions(shortGen, AbsentEffort(), "claude-sonnet-4-5", PromptCacheOptions{Enabled: true})
	if rerr != nil || kind != PromptCacheHintNone {
		t.Fatalf("short prompt should not add hints: kind=%q err=%+v", kind, rerr)
	}
	if total, _ := countAnthropicBreakpoints(t, wire); total != 0 {
		t.Fatalf("short prompt got %d breakpoints", total)
	}

	// Medium (~1500 tok) passes default 1024.
	wire, kind, rerr = EncodeAnthropicRequestWithOptions(baseGen(), AbsentEffort(), "claude-sonnet-4-5", PromptCacheOptions{Enabled: true, MinTokens: 1024})
	if rerr != nil || kind != PromptCacheHintAnthropicBreakpoints {
		t.Fatalf("medium prompt at 1024 min: kind=%q err=%+v", kind, rerr)
	}
	if total, _ := countAnthropicBreakpoints(t, wire); total != 1 {
		t.Fatalf("expected 1 breakpoint, got %d", total)
	}

	// Same medium (~1500 tok) skipped when model requires 4096.
	wire, kind, rerr = EncodeAnthropicRequestWithOptions(baseGen(), AbsentEffort(), "claude-haiku-4-5-20251001", PromptCacheOptions{Enabled: true, MinTokens: 4096})
	if rerr != nil || kind != PromptCacheHintNone {
		t.Fatalf("medium prompt below 4096 min should skip: kind=%q err=%+v", kind, rerr)
	}
	if total, _ := countAnthropicBreakpoints(t, wire); total != 0 {
		t.Fatalf("expected 0 breakpoints below 4096 min, got %d", total)
	}

	// KnownUnsupported disables insertion even above min tokens.
	wire, kind, rerr = EncodeAnthropicRequestWithOptions(baseGen(), AbsentEffort(), "no-cache-model", PromptCacheOptions{Enabled: true, KnownUnsupported: true})
	if rerr != nil || kind != PromptCacheHintNone {
		t.Fatalf("known unsupported model should skip: kind=%q err=%+v", kind, rerr)
	}
	if total, _ := countAnthropicBreakpoints(t, wire); total != 0 {
		t.Fatalf("expected 0 breakpoints on unsupported model, got %d", total)
	}
}

func TestOpenAIPromptCacheKeyStabilityPrecedenceAndBounds(t *testing.T) {
	longSys := strings.Repeat("Secret system instructions xyzzy12345. ", 150) // >1024 tokens
	optsA := PromptCacheOptions{Enabled: true, Provider: "openai-a", UpstreamModel: "gpt-4o"}
	optsB := PromptCacheOptions{Enabled: true, Provider: "openai-b", UpstreamModel: "gpt-4o"}

	turn1 := &Generation{
		Tools:    []ToolDef{{Kind: ToolKindFunction, Name: "lookup", Schema: json.RawMessage(`{"type":"object"}`)}},
		HasTools: true,
		Messages: []Message{
			{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
			{Role: RoleUser, Texts: []TextContent{{Text: "first user prompt"}}},
		},
	}
	turn2 := &Generation{
		Tools:    []ToolDef{{Kind: ToolKindFunction, Name: "lookup", Schema: json.RawMessage(`{"type":"object"}`)}},
		HasTools: true,
		Messages: []Message{
			{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
			{Role: RoleUser, Texts: []TextContent{{Text: "first user prompt"}}},
			{Role: RoleAssistant, Texts: []TextContent{{Text: "first assistant reply"}}},
			{Role: RoleUser, Texts: []TextContent{{Text: "second user prompt"}}},
		},
	}
	changedSys := &Generation{
		Tools:    []ToolDef{{Kind: ToolKindFunction, Name: "lookup", Schema: json.RawMessage(`{"type":"object"}`)}},
		HasTools: true,
		Messages: []Message{
			{Role: RoleSystem, Texts: []TextContent{{Text: longSys + " amended"}}},
			{Role: RoleUser, Texts: []TextContent{{Text: "first user prompt"}}},
			{Role: RoleAssistant, Texts: []TextContent{{Text: "first assistant reply"}}},
			{Role: RoleUser, Texts: []TextContent{{Text: "second user prompt"}}},
		},
	}
	provB := &Generation{
		Tools:    []ToolDef{{Kind: ToolKindFunction, Name: "lookup", Schema: json.RawMessage(`{"type":"object"}`)}},
		HasTools: true,
		Messages: []Message{
			{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
			{Role: RoleUser, Texts: []TextContent{{Text: "first user prompt"}}},
		},
	}

	if k := ApplyOpenAIPromptCacheHint(turn1, optsA); k != PromptCacheHintOpenAIPrefixKey {
		t.Fatalf("turn1 hint kind = %q", k)
	}
	if k := ApplyOpenAIPromptCacheHint(turn2, optsA); k != PromptCacheHintOpenAIPrefixKey {
		t.Fatalf("turn2 hint kind = %q", k)
	}
	if k := ApplyOpenAIPromptCacheHint(changedSys, optsA); k != PromptCacheHintOpenAIPrefixKey {
		t.Fatalf("changedSys hint kind = %q", k)
	}
	if k := ApplyOpenAIPromptCacheHint(provB, optsB); k != PromptCacheHintOpenAIPrefixKey {
		t.Fatalf("provB hint kind = %q", k)
	}

	// Stability across turns.
	if turn1.PromptCacheKey != turn2.PromptCacheKey {
		t.Fatalf("prefix key drifted across turns: turn1=%q turn2=%q", turn1.PromptCacheKey, turn2.PromptCacheKey)
	}
	// Changed system prompt -> different key.
	if changedSys.PromptCacheKey == turn1.PromptCacheKey {
		t.Fatalf("changed system prompt must produce different key: %q", changedSys.PromptCacheKey)
	}
	// Namespaced per provider.
	if provB.PromptCacheKey == turn1.PromptCacheKey {
		t.Fatalf("different provider must produce different key: %q", provB.PromptCacheKey)
	}
	// OpenAI 64-character bound and no raw text.
	if len(turn1.PromptCacheKey) == 0 || len(turn1.PromptCacheKey) > 64 {
		t.Fatalf("key length %d outside (0, 64]: %q", len(turn1.PromptCacheKey), turn1.PromptCacheKey)
	}
	if !strings.HasPrefix(turn1.PromptCacheKey, "rtr-pfx-") {
		t.Fatalf("unexpected key prefix: %q", turn1.PromptCacheKey)
	}
	if strings.Contains(turn1.PromptCacheKey, "xyzzy") || strings.Contains(turn1.PromptCacheKey, "openai-a") {
		t.Fatalf("key leaked raw text: %q", turn1.PromptCacheKey)
	}

	// Existing key (client or session) wins and is never overwritten.
	withExisting := &Generation{
		PromptCacheKey: "client-or-session-key",
		Messages: []Message{
			{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
			{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}},
		},
	}
	if k := ApplyOpenAIPromptCacheHint(withExisting, optsA); k != PromptCacheHintNone {
		t.Fatalf("existing key should suppress hint, got %q", k)
	}
	if withExisting.PromptCacheKey != "client-or-session-key" {
		t.Fatalf("existing key mutated to %q", withExisting.PromptCacheKey)
	}

	// Short prefix skipped; known unsupported skipped.
	short := &Generation{Messages: []Message{
		{Role: RoleSystem, Texts: []TextContent{{Text: "short"}}},
		{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}},
	}}
	if k := ApplyOpenAIPromptCacheHint(short, optsA); k != PromptCacheHintNone || short.PromptCacheKey != "" {
		t.Fatalf("short prompt should skip: kind=%q key=%q", k, short.PromptCacheKey)
	}
	unsup := &Generation{Messages: []Message{
		{Role: RoleSystem, Texts: []TextContent{{Text: longSys}}},
		{Role: RoleUser, Texts: []TextContent{{Text: "hi"}}},
	}}
	optsUnsup := optsA
	optsUnsup.KnownUnsupported = true
	if k := ApplyOpenAIPromptCacheHint(unsup, optsUnsup); k != PromptCacheHintNone || unsup.PromptCacheKey != "" {
		t.Fatalf("unsupported model should skip: kind=%q key=%q", k, unsup.PromptCacheKey)
	}
}
