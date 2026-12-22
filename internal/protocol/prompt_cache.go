package protocol

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"strings"
)

// DefaultPromptCacheMinTokens is the minimum estimated cacheable prefix
// length in tokens (using the 4-bytes-per-token heuristic) applied when model
// metadata does not specify prompt_cache_min_tokens.
const DefaultPromptCacheMinTokens = 1024

// MaxAnthropicCacheBreakpoints is Anthropic's hard limit on cache_control
// breakpoints in a single Messages request.
const MaxAnthropicCacheBreakpoints = 4

// PromptCacheHintKind classifies which automatic prompt-cache hint (if any)
// was applied on a translated route. Values are strictly metadata-only enum
// tokens suitable for telemetry storage.
type PromptCacheHintKind string

const (
	PromptCacheHintNone                 PromptCacheHintKind = ""
	PromptCacheHintAnthropicBreakpoints PromptCacheHintKind = "anthropic_breakpoints"
	PromptCacheHintOpenAIPrefixKey      PromptCacheHintKind = "openai_prefix_key"
)

// CacheControl represents an Anthropic prompt-caching breakpoint marker.
type CacheControl struct {
	Type string // "ephemeral"
	TTL  string // optional: "5m" | "1h"
}

func (c *CacheControl) wireMap() map[string]any {
	if c == nil {
		return nil
	}
	typ := c.Type
	if typ == "" {
		typ = "ephemeral"
	}
	m := map[string]any{"type": typ}
	if c.TTL != "" {
		m["ttl"] = c.TTL
	}
	return m
}

// PromptCacheOptions configures automatic prompt-cache hints on translated
// routes. Native passthrough routes never invoke these helpers.
type PromptCacheOptions struct {
	// Enabled opts the route into automatic prompt-cache hint insertion.
	Enabled bool
	// Provider names the configured upstream provider (used to namespace
	// OpenAI prefix-hash keys across providers).
	Provider string
	// UpstreamModel is the resolved upstream model identifier (included in
	// OpenAI prefix hashes to isolate caches across models).
	UpstreamModel string
	// KnownUnsupported disables automatic hints when model metadata explicitly
	// reports supports_prompt_caching = false.
	KnownUnsupported bool
	// MinTokens is the model's minimum cacheable prefix length in tokens.
	// Zero or negative values fall back to DefaultPromptCacheMinTokens (1024).
	MinTokens int
}

func (o PromptCacheOptions) effectiveMinTokens() int {
	if o.MinTokens > 0 {
		return o.MinTokens
	}
	return DefaultPromptCacheMinTokens
}

// HasAnyCacheControl reports whether g already carries any explicit Anthropic
// cache_control marker (top-level, on any tool, or on any message/block/call/
// result) or has HasClientCacheControl set.
func (g *Generation) HasAnyCacheControl() bool {
	if g == nil {
		return false
	}
	if g.HasClientCacheControl || g.CacheControl != nil {
		return true
	}
	for _, t := range g.Tools {
		if t.CacheControl != nil {
			return true
		}
	}
	for _, m := range g.Messages {
		for _, tc := range m.Texts {
			if tc.CacheControl != nil {
				return true
			}
		}
		for _, b := range m.Blocks {
			if b.CacheControl != nil {
				return true
			}
		}
		for _, tc := range m.ToolCalls {
			if tc.CacheControl != nil {
				return true
			}
		}
		for _, tr := range m.Results {
			if tr.CacheControl != nil {
				return true
			}
		}
	}
	return false
}

// ApplyOpenAIPromptCacheHint populates g.PromptCacheKey with a deterministic,
// provider-namespaced prefix hash on translated OpenAI Chat and Responses
// routes when:
//   - opts.Enabled is true and opts.KnownUnsupported is false;
//   - g.PromptCacheKey is empty (client key and session-derived key win);
//   - the estimated cacheable prefix (tools + system/developer messages +
//     non-system messages before the latest message) meets the model's minimum
//     cacheable token threshold (opts.MinTokens or DefaultPromptCacheMinTokens).
//
// The hashed prefix covers provider + upstream model + tools + all
// system/developer messages + the first non-system message so the key stays
// stable across turns of the same conversation while changing whenever tools,
// system instructions, the opening turn, provider, or model changes.
//
// Format: "rtr-pfx-" + 48 lowercase hex chars (56 ASCII characters total,
// within OpenAI's 64-character bound; contains no raw prompt text).
func ApplyOpenAIPromptCacheHint(g *Generation, opts PromptCacheOptions) PromptCacheHintKind {
	if g == nil || !opts.Enabled || opts.KnownUnsupported {
		return PromptCacheHintNone
	}
	if strings.TrimSpace(g.PromptCacheKey) != "" {
		return PromptCacheHintNone
	}
	var sysMsgs []Message
	var convMsgs []Message
	for _, m := range g.Messages {
		if m.Role == RoleSystem || m.Role == RoleDeveloper {
			sysMsgs = append(sysMsgs, m)
		} else {
			convMsgs = append(convMsgs, m)
		}
	}
	var convPrefix []Message
	if len(convMsgs) >= 2 {
		convPrefix = convMsgs[:len(convMsgs)-1]
	}
	if estimateIRPrefixTokens(g.Tools, sysMsgs, convPrefix) < opts.effectiveMinTokens() {
		return PromptCacheHintNone
	}

	h := sha256.New()
	_, _ = h.Write([]byte("router:prompt_cache_prefix:v1\x00"))
	writeHashString(h, opts.Provider)
	writeHashString(h, opts.UpstreamModel)
	writeHashTools(h, g.Tools)
	writeHashMessages(h, sysMsgs)
	if len(convMsgs) > 0 {
		writeHashMessages(h, convMsgs[:1])
	} else {
		writeHashLen(h, 0)
	}
	sum := h.Sum(nil)
	g.PromptCacheKey = "rtr-pfx-" + hex.EncodeToString(sum[:24])
	return PromptCacheHintOpenAIPrefixKey
}

// applyAnthropicCacheBreakpoints inserts up to MaxAnthropicCacheBreakpoints (4)
// ephemeral cache_control markers onto the structured Anthropic tools, system,
// and messages slices before JSON marshaling.
//
// Placement order (capped at 4 breakpoints):
//  1. Last tool definition (if tools are present).
//  2. Last cacheable (non-empty) system block (if system blocks are present).
//  3. Last cacheable content block of the last message before the newest turn
//     (msgs[len(msgs)-2] walking backward when len(msgs) >= 2).
//  4. Previous-turn history anchor (walking backward from msgIdx-2 when
//     msgIdx >= 2 and fewer than 4 breakpoints have been placed), ensuring
//     rolling multi-turn cache hits while strictly obeying Anthropic's 4-limit.
func applyAnthropicCacheBreakpoints(g *Generation, tools, system, msgs []any, opts PromptCacheOptions) PromptCacheHintKind {
	if g == nil || !opts.Enabled || opts.KnownUnsupported {
		return PromptCacheHintNone
	}
	if g.HasAnyCacheControl() {
		return PromptCacheHintNone
	}
	prefixMsgEnd := -1
	if len(msgs) >= 2 {
		prefixMsgEnd = len(msgs) - 2
	}
	var prefixMsgs []any
	if prefixMsgEnd >= 0 {
		prefixMsgs = msgs[:prefixMsgEnd+1]
	}
	if estimateAnthropicPrefixTokens(tools, system, prefixMsgs) < opts.effectiveMinTokens() {
		return PromptCacheHintNone
	}

	breakpoints := 0
	if len(tools) > 0 && breakpoints < MaxAnthropicCacheBreakpoints {
		if toolMap, ok := tools[len(tools)-1].(map[string]any); ok {
			toolMap["cache_control"] = map[string]any{"type": "ephemeral"}
			breakpoints++
		}
	}
	if len(system) > 0 && breakpoints < MaxAnthropicCacheBreakpoints {
		if markLastCacheableBlock(system) {
			breakpoints++
		}
	}
	if prefixMsgEnd >= 0 && breakpoints < MaxAnthropicCacheBreakpoints {
		if markedIdx := markAnthropicMessagePrefix(msgs, prefixMsgEnd); markedIdx >= 0 {
			breakpoints++
			// Rolling prior-turn anchor (at most 4 total breakpoints).
			if markedIdx >= 2 && breakpoints < MaxAnthropicCacheBreakpoints {
				if markAnthropicMessagePrefix(msgs, markedIdx-2) >= 0 {
					breakpoints++
				}
			}
		}
	}
	if breakpoints == 0 {
		return PromptCacheHintNone
	}
	return PromptCacheHintAnthropicBreakpoints
}

func markAnthropicMessagePrefix(msgs []any, startIdx int) int {
	for i := startIdx; i >= 0; i-- {
		msgMap, ok := msgs[i].(map[string]any)
		if !ok {
			continue
		}
		blocks, ok := msgMap["content"].([]any)
		if !ok || len(blocks) == 0 {
			continue
		}
		if markLastCacheableBlock(blocks) {
			return i
		}
	}
	return -1
}

// markLastCacheableBlock attaches {"type":"ephemeral"} to the last block in
// blocks that Anthropic accepts cache_control on (non-empty text, image,
// document, tool_use, or tool_result). Anthropic rejects cache_control on
// empty text blocks.
func markLastCacheableBlock(blocks []any) bool {
	for i := len(blocks) - 1; i >= 0; i-- {
		block, ok := blocks[i].(map[string]any)
		if !ok {
			continue
		}
		if _, exists := block["cache_control"]; exists {
			return false
		}
		typ, _ := block["type"].(string)
		switch typ {
		case "text":
			txt, _ := block["text"].(string)
			if txt == "" {
				continue
			}
		case "image", "document", "tool_use", "tool_result":
		default:
			continue
		}
		block["cache_control"] = map[string]any{"type": "ephemeral"}
		return true
	}
	return false
}

// --- token estimation helpers (4 bytes per token, matching GoModel) ---

type byteCounter struct {
	n int
}

func (c *byteCounter) Write(p []byte) (int, error) {
	c.n += len(p)
	return len(p), nil
}

func estimateAnthropicPrefixTokens(tools, system, prefixMsgs []any) int {
	if len(tools) == 0 && len(system) == 0 && len(prefixMsgs) == 0 {
		return 0
	}
	var c byteCounter
	enc := json.NewEncoder(&c)
	enc.SetEscapeHTML(false)
	if len(tools) > 0 {
		_ = enc.Encode(tools)
	}
	if len(system) > 0 {
		_ = enc.Encode(system)
	}
	if len(prefixMsgs) > 0 {
		_ = enc.Encode(prefixMsgs)
	}
	return (c.n + 3) / 4
}

func estimateIRPrefixTokens(tools []ToolDef, sysMsgs, convPrefix []Message) int {
	if len(tools) == 0 && len(sysMsgs) == 0 && len(convPrefix) == 0 {
		return 0
	}
	var c byteCounter
	countTools(&c, tools)
	countMessages(&c, sysMsgs)
	countMessages(&c, convPrefix)
	return (c.n + 3) / 4
}

func countTools(c *byteCounter, tools []ToolDef) {
	for _, t := range tools {
		c.n += len(t.Kind) + len(t.Name) + len(t.Description) + len(t.Schema) + 32
		if t.Format != nil {
			c.n += len(t.Format.Type) + len(t.Format.Syntax) + len(t.Format.Definition) + 16
		}
	}
}

func countMessages(c *byteCounter, msgs []Message) {
	for _, m := range msgs {
		c.n += len(m.Role) + 16
		for _, tc := range m.Texts {
			c.n += len(tc.Text) + 16
		}
		countBlocks(c, m.Blocks)
		for _, tc := range m.ToolCalls {
			c.n += len(tc.ID) + len(tc.Name) + len(tc.Arguments) + len(tc.CustomInput) + 24
		}
		for _, tr := range m.Results {
			c.n += len(tr.CallID) + len(tr.Content) + 24
			countBlocks(c, tr.Blocks)
		}
	}
}

func countBlocks(c *byteCounter, blocks []ContentBlock) {
	for _, b := range blocks {
		c.n += len(b.Kind) + len(b.Text) + len(b.Image.MIME) + len(b.Image.Data) + len(b.Image.URL) +
			len(b.Audio.Format) + len(b.Audio.Data) + len(b.File.MIME) + len(b.File.Data) +
			len(b.File.Filename) + len(b.File.URL) + 24
	}
}

// --- canonical deterministic prefix hashing (length-prefixed, no map iteration) ---

func writeHashLen(h hash.Hash, n int) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(n))
	_, _ = h.Write(buf[:])
}

func writeHashString(h hash.Hash, s string) {
	writeHashLen(h, len(s))
	_, _ = h.Write([]byte(s))
}

func writeHashBytes(h hash.Hash, b []byte) {
	writeHashLen(h, len(b))
	_, _ = h.Write(b)
}

func writeHashBool(h hash.Hash, b bool) {
	if b {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
}

func writeHashTools(h hash.Hash, tools []ToolDef) {
	writeHashLen(h, len(tools))
	for _, t := range tools {
		kind := t.Kind
		if kind == "" {
			kind = ToolKindFunction
		}
		writeHashString(h, kind)
		writeHashString(h, t.Name)
		writeHashString(h, t.Description)
		writeHashBytes(h, t.Schema)
		if t.Strict == nil {
			_, _ = h.Write([]byte{0})
		} else if *t.Strict {
			_, _ = h.Write([]byte{2})
		} else {
			_, _ = h.Write([]byte{1})
		}
		if t.Format == nil {
			_, _ = h.Write([]byte{0})
		} else {
			_, _ = h.Write([]byte{1})
			writeHashString(h, t.Format.Type)
			writeHashString(h, t.Format.Syntax)
			writeHashString(h, t.Format.Definition)
		}
	}
}

func writeHashMessages(h hash.Hash, msgs []Message) {
	writeHashLen(h, len(msgs))
	for _, m := range msgs {
		writeHashString(h, string(m.Role))
		writeHashLen(h, len(m.Texts))
		for _, tc := range m.Texts {
			writeHashString(h, tc.Text)
		}
		writeHashBlocks(h, m.Blocks)
		writeHashLen(h, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			writeHashString(h, tc.ID)
			writeHashString(h, tc.Name)
			writeHashBytes(h, tc.Arguments)
			writeHashBool(h, tc.IsCustom)
			writeHashString(h, tc.CustomInput)
		}
		writeHashLen(h, len(m.Results))
		for _, tr := range m.Results {
			writeHashString(h, tr.CallID)
			writeHashString(h, tr.Content)
			writeHashBool(h, tr.IsError)
			writeHashBlocks(h, tr.Blocks)
		}
	}
}

func writeHashBlocks(h hash.Hash, blocks []ContentBlock) {
	writeHashLen(h, len(blocks))
	for _, b := range blocks {
		for _, s := range []string{string(b.Kind), b.Text, b.Image.MIME, b.Image.Data, b.Image.URL, b.Image.Detail,
			b.Audio.Format, b.Audio.Data, b.File.MIME, b.File.Data, b.File.Filename, b.File.URL} {
			writeHashString(h, s)
		}
	}
}
