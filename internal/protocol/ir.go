// Package protocol owns the typed semantic IR and the Chat<->Anthropic
// translation for milestone 2. Protocol code performs no network I/O and
// reads no process environment.
package protocol

import (
	"encoding/json"
	"fmt"
)

// Loss is one diagnosed translation loss. It carries the source field path,
// the reason, and the action — never request values, prompt text, or secrets.
type Loss struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
	Action string `json:"action"` // "approximated" | "dropped"
}

// RouterError is an ingress-facing failure with a stable machine code.
type RouterError struct {
	Status int
	Code   string
	Msg    string
	// PromptTokens and MaxTokens carry strictly positive integers parsed from
	// an upstream context-overflow error (CodeContextLengthExceeded only).
	// Never populated with raw upstream text.
	PromptTokens int64
	MaxTokens    int64
}

func (e *RouterError) Error() string { return e.Msg }

// Common error codes (mirror the Python router's code strings).
const (
	CodeTranslationLoss       = "translation_loss"
	CodeInvalidGeneration     = "invalid_generation_parameter"
	CodeInvalidRequest        = "invalid_request"
	CodeUpstreamBad           = "upstream_response_invalid"
	CodeUpstreamTruncated     = "upstream_truncated"
	CodeUpstreamReset         = "upstream_reset"
	CodeUpstreamStreamStalled = "upstream_stream_stalled"
	CodeOverloaded            = "overloaded"
	CodeUnauthorized          = "unauthorized"
	CodeContextLengthExceeded = "context_length_exceeded"
	CodeVisionFallbackFailed  = "vision_fallback_failed"
	CodeVisionFallbackTimeout = "vision_fallback_timeout"
)

// --- Typed semantic IR (no map[string]any) ---

// Role is a normalized message role.
type Role string

const (
	RoleSystem    Role = "system"
	RoleDeveloper Role = "developer"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// TextContent is a plain text block.
type TextContent struct {
	Text         string
	CacheControl *CacheControl
}

// ImageContent is one image: either bounded inline bytes (lowercased MIME,
// standard padded base64 Data) or a remote URL carried verbatim. Images are
// never fetched or decoded to pixels.
type ImageContent struct {
	MIME string
	Data string
	URL  string
	// Detail is the OpenAI detail level; empty reads as "auto".
	Detail string
}

// AudioContent is one bounded inline audio, carried by Chat and Gemini only. Format is the Chat format ("wav" | "mp3")
// mapped from the Gemini MIME; Data is standard padded base64 for the
// original bytes. Audio is never fetched or decoded.
type AudioContent struct {
	Format string
	Data   string
}

// FileContent carries one PDF: bounded inline bytes (standard padded base64
// Data) or a remote URL carried verbatim.
// Filename is the safe supplied name, an OpenAI filename default, or empty
// when the destination allows omission.
type FileContent struct {
	MIME     string
	Data     string
	Filename string
	URL      string
}

// ContentKind is the closed set of ordered user content variants. Blocks
// preserve the Gemini part order so the Chat wire array interleaves text,
// image_url, input_audio, and file blocks exactly.
type ContentKind string

const (
	ContentKindText  ContentKind = "text"
	ContentKindImage ContentKind = "image"
	ContentKindAudio ContentKind = "audio"
	ContentKindFile  ContentKind = "file"
)

// ContentBlock is one ordered user content element: plain text, inline
// image, inline audio, or inline file. Kind is closed; Text is set only for
// text blocks, Image only for image blocks, Audio only for audio blocks,
// and File only for file blocks.
type ContentBlock struct {
	Kind         ContentKind
	Text         string        // when Kind == ContentKindText
	Image        ImageContent  // when Kind == ContentKindImage
	Audio        AudioContent  // when Kind == ContentKindAudio
	File         FileContent   // when Kind == ContentKindFile
	CacheControl *CacheControl // optional Anthropic cache_control marker
}

// ToolCall is one assistant-requested invocation with a stable identity.
// Function calls carry compact JSON-object Arguments; custom calls carry
// a freeform string CustomInput and never touch CompactArgs.
type ToolCall struct {
	ID        string
	Name      string
	Arguments json.RawMessage // compact JSON object; validated at decode (function only)
	// Signature carries an opaque Gemini thought signature restored from
	// a wrapped public identity (see gemini_signature_id.go). Only the
	// Gemini destination renders it (part-level thoughtSignature beside
	// functionCall); other destinations ignore it, exactly as they ignore
	// any other provider-private state they cannot represent.
	Signature string
	// IsCustom marks a freeform custom invocation. CustomInput is the
	// exact preserved string input; Arguments is nil for custom calls.
	IsCustom     bool
	CustomInput  string
	CacheControl *CacheControl
}

// ToolResult is the harness-provided result for one ToolCall ID.
type ToolResult struct {
	CallID  string
	Content string
	// Blocks carries ordered text and media when the result holds media;
	// Content still holds the concatenated text. Nil for text-only results.
	Blocks       []ContentBlock
	IsError      bool
	CacheControl *CacheControl
}

// Message is one ordered conversation message.
type Message struct {
	Role      Role
	Texts     []TextContent
	ToolCalls []ToolCall
	Results   []ToolResult
	// Blocks carries ordered text and media (user messages only), already
	// limited to what the destination can carry (see bridgeContentBlock).
	// Nil when the message carries no media: text-only messages keep the
	// Texts-only shape.
	Blocks []ContentBlock
}

// Tool kind identities for the closed definition table. Empty Kind reads
// as function for pre-custom literals; decoders always set it explicitly.
const (
	ToolKindFunction = "function"
	ToolKindCustom   = "custom"
)

// CustomFormat is the preserved freeform format for a custom tool.
// Type is "text" (no constraint) or "grammar" (Syntax/Definition preserved
// exactly for native routes; emulated routes carry it as description text).
type CustomFormat struct {
	Type       string // "text" | "grammar"
	Syntax     string // grammar only: "lark" | "regex"
	Definition string // grammar only: preserved grammar source
}

// ToolDef is one function or custom tool definition. Kind is closed
// ("function" | "custom"); function tools use Schema/Strict, custom tools
// use Format and never carry a JSON schema.
type ToolDef struct {
	Kind        string // ToolKindFunction | ToolKindCustom ("" reads as function)
	Name        string
	Description string
	Schema      json.RawMessage // JSON Schema object, preserved as bounded raw JSON (function only)
	// Strict carries the explicit Responses `strict` flag when present.
	// Nil means omitted/null on the wire (implicit default, diagnosed as loss).
	// Non-nil retains an explicit true/false exactly for Chat encoding.
	Strict *bool
	// Format carries the preserved custom format (custom only, nil = freeform text).
	Format *CustomFormat
	// CacheControl carries an optional client-supplied Anthropic cache_control marker.
	CacheControl *CacheControl
}

// IsCustom reports whether this definition is a freeform custom tool.
func (t ToolDef) IsCustom() bool { return t.Kind == ToolKindCustom }

// ToolChoice selects how the model must use tools. Kind distinguishes
// the forced tool family ("function" | "custom", "" reads as function for
// pre-custom literals); Name is set when Mode == "specific".
type ToolChoice struct {
	Mode string // "none" | "auto" | "any" | "specific"
	Name string // set when Mode == "specific"
	Kind string // ToolKindFunction | ToolKindCustom ("" reads as function)
}

// IsCustomChoice reports whether the forced choice targets a custom tool.
func (c *ToolChoice) IsCustomChoice() bool { return c != nil && c.Kind == ToolKindCustom }

// Generation is the decoded, validated source request in IR form.
type Generation struct {
	Model              string
	Messages           []Message
	Tools              []ToolDef
	HasTools           bool
	Choice             *ToolChoice
	ParallelToolCalls  *bool
	Temperature        *float64
	TopP               *float64
	MaxTokens          *int
	Stop               []string
	Stream             bool
	StreamIncludeUsage bool
	// ExtraTopK carries top_k for the Anthropic and Gemini destinations.
	ExtraTopK *int
	// Format, Seed, the penalties and Verbosity are set only when the
	// destination can carry them (see request_settings.go).
	Format           *OutputFormat
	Seed             *int64
	PresencePenalty  *float64
	FrequencyPenalty *float64
	Verbosity        string
	// Reasoning carries the closed validated Chat effort control
	// (absent when no reasoning_effort was supplied).
	Reasoning ReasoningIntent
	// ToolPlan carries immutable tool bindings for translated requests.
	// An empty Chat-to-Responses plan still rules out native custom replies.
	ToolPlan *ToolPlan
	// PromptCacheKey carries an OpenAI prompt_cache_key for translated Chat
	// and Responses upstreams (either preserved from a Chat/Responses client,
	// derived from the selected session when session_body_prompt_cache_key is
	// enabled, or derived from a stable prefix hash when prompt_cache_hints is
	// enabled). Empty means omit the wire field.
	PromptCacheKey string
	// CacheControl carries an optional top-level client Anthropic cache_control
	// directive on the IR.
	CacheControl *CacheControl
	// HasClientCacheControl reports whether the decoded request carried any
	// explicit cache_control directive. When true (or when any IR element
	// carries a non-nil CacheControl), automatic Anthropic breakpoint insertion
	// is disabled.
	HasClientCacheControl bool
}

// Limits bounds all translation buffers.
type Limits struct {
	// MaxArgsChars bounds one accumulated tool-argument field.
	MaxArgsChars int
	// MaxMediaChars bounds one inline media payload in base64 characters.
	// Zero falls back to MaxArgsChars.
	MaxMediaChars int
	// MaxStreamArgsChars bounds total accumulated tool arguments per stream.
	MaxStreamArgsChars int
	// MaxToolCalls bounds reconstructed tool calls per response.
	MaxToolCalls int
	// MaxStreamBlocks bounds the total distinct content-block indices opened
	// per SSE stream. Text blocks carry no tool identity but still allocate
	// block state and index records, so the total (not just the tool count)
	// needs an explicit bound.
	MaxStreamBlocks int
	// MaxFrameBytes bounds one SSE frame line.
	MaxFrameBytes int
}

// DefaultLimits mirrors the documented Python translation bounds.
func DefaultLimits() Limits {
	return Limits{
		MaxArgsChars:       1_000_000,
		MaxMediaChars:      48_000_000,
		MaxStreamArgsChars: 8_000_000,
		MaxToolCalls:       1024,
		MaxStreamBlocks:    1024,
		MaxFrameBytes:      8_000_000,
	}
}

func (l Limits) mediaChars() int {
	if l.MaxMediaChars > 0 {
		return l.MaxMediaChars
	}
	return l.MaxArgsChars
}

// EnforcePolicy applies the strict/lossy policy. Strict refuses any planned
// loss before upstream I/O; lossy keeps the plan and returns the losses for
// the x-model-router-loss header.
func EnforcePolicy(losses []Loss, lossy bool) ([]Loss, *RouterError) {
	if len(losses) > 0 && !lossy {
		fields := ""
		seen := map[string]bool{}
		for _, l := range losses {
			key := l.Field + " (" + l.Reason + ")"
			if !seen[key] {
				seen[key] = true
				if fields != "" {
					fields += "; "
				}
				fields += key
			}
		}
		return nil, &RouterError{
			Status: 400,
			Code:   CodeTranslationLoss,
			Msg: fmt.Sprintf("Translation would lose or approximate: %s. "+
				"Use a same-protocol route, remove these controls, or ask the operator "+
				"to configure compatibility = \"lossy\" (with loss diagnostics).", fields),
		}
	}
	return losses, nil
}

// EncodeLosses serializes losses for the x-model-router-loss header.
func EncodeLosses(losses []Loss) string {
	if len(losses) == 0 {
		return ""
	}
	data, err := json.Marshal(losses)
	if err != nil {
		return "[]"
	}
	return string(data)
}
