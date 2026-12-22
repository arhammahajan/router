// Destination-aware bridging for ordered user and tool-result content.
//
// Every request decoder turns its media parts into neutral ContentBlocks and
// passes them through bridgeContentBlock, the single owner of what each
// destination can carry. A block the destination cannot represent becomes a
// diagnosed loss before any I/O; nothing here fetches a URL or decodes media.
//
//	                 Chat        Responses    Anthropic    Gemini
//	inline image     yes         yes          yes          yes
//	image URL        yes         yes          yes          loss
//	inline audio     yes         loss         loss         yes
//	inline PDF       yes         yes          yes          yes
//	PDF URL          loss        yes          yes          loss
//	media in result  user turn   yes          yes          sibling part
//
// Sources:
//
//	https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create
//	https://developers.openai.com/api/reference/resources/responses/methods/create
//	https://docs.anthropic.com/en/api/messages
//	https://ai.google.dev/api/generate-content
package protocol

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// contentDest names the destination dialect for content bridging.
type contentDest int

const (
	contentDestChat contentDest = iota
	contentDestResponses
	contentDestAnthropic
	contentDestGemini
)

type loseFunc = func(field, reason string, approx bool)

func (d anthropicDestination) content() contentDest {
	switch d {
	case anthropicDestResponses:
		return contentDestResponses
	case anthropicDestGemini:
		return contentDestGemini
	default:
		return contentDestChat
	}
}

func (d chatDest) content() contentDest {
	switch d {
	case chatDestResponses:
		return contentDestResponses
	case chatDestGemini:
		return contentDestGemini
	default:
		return contentDestAnthropic
	}
}

func (d responsesDestination) content() contentDest {
	switch d {
	case responsesDestAnthropic:
		return contentDestAnthropic
	case responsesDestGemini:
		return contentDestGemini
	default:
		return contentDestChat
	}
}

func (d geminiDestination) content() contentDest {
	switch d {
	case geminiDestResponses:
		return contentDestResponses
	case geminiDestAnthropic:
		return contentDestAnthropic
	default:
		return contentDestChat
	}
}

// bridgeContentBlock returns the block as the destination can carry it, or
// nil after recording why it cannot. path names the source media member.
func bridgeContentBlock(dest contentDest, path string, b ContentBlock, lose loseFunc) *ContentBlock {
	switch b.Kind {
	case ContentKindImage:
		if b.Image.URL != "" && dest == contentDestGemini {
			lose(path, "remote images have no Gemini equivalent and are never fetched", false)
			return nil
		}
		switch d := b.Image.Detail; {
		case d == "" || d == "auto":
			b.Image.Detail = ""
		case dest == contentDestResponses, dest == contentDestChat && d != "original":
		default:
			lose(path+".detail", "image detail has no equivalent on this destination", false)
			b.Image.Detail = ""
		}
	case ContentKindAudio:
		if dest == contentDestResponses || dest == contentDestAnthropic {
			lose(path, "audio input has no equivalent on this destination", false)
			return nil
		}
	case ContentKindFile:
		if b.File.URL != "" && (dest == contentDestChat || dest == contentDestGemini) {
			lose(path, "remote files have no equivalent on this destination and are never fetched", false)
			return nil
		}
		if dest == contentDestGemini {
			if b.File.Filename != "" {
				lose(path+".filename", "file names have no Gemini equivalent", false)
				b.File.Filename = ""
			}
		} else if dest != contentDestAnthropic && b.File.URL == "" && b.File.Filename == "" {
			b.File.Filename = pdfDefaultFilename
		}
	}
	return &b
}

// resultMediaMoved diagnoses media inside a tool result on Chat, whose tool
// messages are text only, and Gemini, where only some models accept nested
// result media: there it follows the results it belongs to.
const resultMediaMoved = "tool result media follows the tool result as user content"

// bridgeResultBlock is bridgeContentBlock for media inside a tool result.
func bridgeResultBlock(dest contentDest, path string, b ContentBlock, lose loseFunc) *ContentBlock {
	out := bridgeContentBlock(dest, path, b, lose)
	if out != nil && (dest == contentDestChat || dest == contentDestGemini) {
		lose(path, resultMediaMoved, true)
	}
	return out
}

// inlineBlock validates one inline payload and selects its media kind. It
// returns nil with no error for a well-formed type nothing here bridges.
func inlineBlock(mimePath, dataPath, mime, data string, lim Limits) (*ContentBlock, *RouterError) {
	mime, data, rerr := validateInlinePayload(mimePath, dataPath, mime, data, lim)
	if rerr != nil {
		return nil, rerr
	}
	if imageAllow[mime] {
		return &ContentBlock{Kind: ContentKindImage, Image: ImageContent{MIME: mime, Data: data}}, nil
	}
	if format, ok := audioFormatByMIME[mime]; ok {
		return &ContentBlock{Kind: ContentKindAudio, Audio: AudioContent{Format: format, Data: data}}, nil
	}
	if mime == pdfMIME {
		return &ContentBlock{Kind: ContentKindFile, File: FileContent{MIME: mime, Data: data}}, nil
	}
	return nil, nil
}

// inlineDocument reads an inline PDF, or a text file as a text block: text is
// the one form of a document every destination can read. Nil is a well-formed
// type nothing here bridges.
func inlineDocument(mimePath, dataPath, mime, data string, lim Limits) (*ContentBlock, *RouterError) {
	b, rerr := inlineBlock(mimePath, dataPath, mime, data, lim)
	if rerr != nil {
		return nil, rerr
	}
	if b != nil && b.Kind == ContentKindFile {
		return b, nil
	}
	if mime = strings.ToLower(mime); !strings.HasPrefix(mime, "text/") && mime != "application/json" {
		return nil, nil
	}
	canon, _ := canonicalInlineBase64(data)
	raw, err := base64.StdEncoding.DecodeString(canon)
	if err != nil || !utf8.Valid(raw) || len(raw) == 0 {
		return nil, nil
	}
	t := textBlock(string(raw))
	return &t, nil
}

// nameDocument attaches a source file name: as the file name when the
// document stays a file, or as a heading when it became text.
func nameDocument(path, member, name string, b *ContentBlock, lose loseFunc) {
	if b.Kind == ContentKindText {
		if name != "" {
			b.Text = name + "\n" + b.Text
		}
		lose(path, "text documents become plain text", true)
		return
	}
	if pdfSafeFilename(name) {
		b.File.Filename = name
	} else if name != "" {
		lose(path+"."+member, "file name cannot be preserved safely", false)
	}
}

// urlOrDataBlock reads an image or document reference that may be a data: URL
// or a remote http(s) URL. A remote reference takes the requested kind. Nil is
// a well-formed reference nothing here bridges, such as a gs:// URL.
func urlOrDataBlock(path, ref string, kind ContentKind, lim Limits) (*ContentBlock, *RouterError) {
	mime, data, isData, malformed := splitImageDataURL(ref)
	if malformed {
		return nil, invalidContent("'%s' must be a base64 data URL", path)
	}
	if isData {
		if kind == ContentKindFile {
			return inlineDocument(path, path, mime, data, lim)
		}
		b, rerr := inlineBlock(path, path, mime, data, lim)
		if rerr != nil || b == nil || b.Kind != kind {
			return nil, rerr
		}
		return b, nil
	}
	if !isRemoteMediaURL(ref) {
		return nil, nil
	}
	if kind == ContentKindFile {
		return &ContentBlock{Kind: kind, File: FileContent{MIME: pdfMIME, URL: ref}}, nil
	}
	return &ContentBlock{Kind: kind, Image: ImageContent{URL: ref}}, nil
}

func isRemoteMediaURL(ref string) bool {
	u, err := url.Parse(ref)
	return err == nil && u.Host != "" && (strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http"))
}

func indexed(path string, i int) string { return fmt.Sprintf("%s[%d]", path, i) }

func invalidContent(format string, args ...any) *RouterError {
	return &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: fmt.Sprintf(format, args...)}
}

func unsupportedContent(format string, args ...any) *RouterError {
	return &RouterError{Status: 400, Code: CodeInvalidGeneration, Msg: fmt.Sprintf(format, args...)}
}

func unknownContentField(path string) *RouterError {
	return unsupportedContent("Unsupported or invalid request field for translation: %q", path)
}

// closedMembers rejects members outside allowed. Null members are absent.
func closedMembers(path string, obj map[string]json.RawMessage, allowed ...string) *RouterError {
next:
	for k := range obj {
		for _, a := range allowed {
			if k == a {
				continue next
			}
		}
		return unknownContentField(path + "." + k)
	}
	return nil
}

// optionalString reads an optional string member; null reads as absent.
func optionalString(path string, obj map[string]json.RawMessage, key string) (string, *RouterError) {
	raw, ok := obj[key]
	if !ok || isNull(raw) {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", invalidContent("'%s.%s' must be a string", path, key)
	}
	return s, nil
}

// contentObject reads a required object member.
func contentObject(path string, obj map[string]json.RawMessage, key string) (map[string]json.RawMessage, *RouterError) {
	var out map[string]json.RawMessage
	if raw, ok := obj[key]; !ok || json.Unmarshal(raw, &out) != nil || out == nil {
		return nil, invalidContent("'%s.%s' must be an object", path, key)
	}
	return out, nil
}

// contentBuilder accumulates one ordered run of text and media.
type contentBuilder struct {
	blocks   []ContentBlock
	hasMedia bool
}

func (c *contentBuilder) add(b ContentBlock) {
	c.blocks = append(c.blocks, b)
	c.hasMedia = c.hasMedia || b.Kind != ContentKindText
}

func (c *contentBuilder) empty() bool { return len(c.blocks) == 0 }

func (c *contentBuilder) texts() []TextContent {
	var out []TextContent
	for _, b := range c.blocks {
		if b.Kind == ContentKindText {
			out = append(out, TextContent{Text: b.Text, CacheControl: b.CacheControl})
		}
	}
	return out
}

func (c *contentBuilder) text() string {
	var sb strings.Builder
	for _, b := range c.blocks {
		sb.WriteString(b.Text)
	}
	return sb.String()
}

// media returns the ordered blocks, or nil for a text-only run so text
// messages keep the Texts-only shape.
func (c *contentBuilder) media() []ContentBlock {
	if !c.hasMedia {
		return nil
	}
	return c.blocks
}

// moveTextBeforeCalls joins text that followed a tool call onto the text
// before it. The IR and three of the four dialects put assistant text first.
func moveTextBeforeCalls(m *Message, text, path string, lose loseFunc) {
	if len(m.Texts) > 0 {
		text = "\n\n" + text
	}
	m.Texts = append(m.Texts, TextContent{Text: text})
	lose(path, "assistant text after a tool call moves before the call", true)
}

// joinAssistantItems folds the one-item-per-message Responses history into
// whole assistant turns. Parallel calls must share one turn: Chat requires
// every call to be answered directly after it, and Gemini requires as many
// responses as the preceding model turn made calls.
func joinAssistantItems(msgs []Message, lose loseFunc) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if n := len(out); n > 0 && m.Role == RoleAssistant && out[n-1].Role == RoleAssistant {
			prev := &out[n-1]
			if len(m.ToolCalls) > 0 && len(m.Texts) == 0 {
				prev.ToolCalls = append(prev.ToolCalls, m.ToolCalls...)
				continue
			}
			if len(prev.ToolCalls) > 0 && len(m.ToolCalls) == 0 {
				for _, t := range m.Texts {
					moveTextBeforeCalls(prev, t.Text, "input", lose)
				}
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// checkToolCaller validates a call's `caller`. A direct call is the ordinary
// case; a call made from hosted code keeps its identity but loses the link.
func checkToolCaller(path string, raw json.RawMessage, lose loseFunc) *RouterError {
	if len(raw) == 0 || isNull(raw) {
		return nil
	}
	var c struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Type == "" {
		return invalidContent("'%s' must be an object with a string type", path)
	}
	if c.Type != "direct" {
		lose(path, "programmatic tool callers have no equivalent on this destination", false)
	}
	return nil
}

// --- encoders ---

func resultMediaLabel(callID string) string {
	return "[Media returned by tool call " + callID + "]"
}

func imageRef(img ImageContent) string {
	if img.URL != "" {
		return img.URL
	}
	return "data:" + img.MIME + ";base64," + img.Data
}

func encodeMediaErr() *RouterError {
	return &RouterError{Status: 500, Code: "encoding_error", Msg: "failed to encode upstream request"}
}

func chatContentParts(blocks []ContentBlock) ([]any, *RouterError) {
	parts := make([]any, 0, len(blocks))
	for _, b := range blocks {
		switch b.Kind {
		case ContentKindText, "":
			if b.Text != "" {
				parts = append(parts, map[string]any{"type": "text", "text": b.Text})
			}
		case ContentKindImage:
			img := map[string]any{"url": imageRef(b.Image)}
			if b.Image.Detail != "" {
				img["detail"] = b.Image.Detail
			}
			parts = append(parts, map[string]any{"type": "image_url", "image_url": img})
		case ContentKindAudio:
			parts = append(parts, map[string]any{"type": "input_audio",
				"input_audio": map[string]any{"data": b.Audio.Data, "format": b.Audio.Format}})
		case ContentKindFile:
			if b.File.URL != "" {
				return nil, encodeMediaErr()
			}
			parts = append(parts, map[string]any{"type": "file", "file": map[string]any{
				"file_data": "data:" + b.File.MIME + ";base64," + b.File.Data, "filename": b.File.Filename}})
		default:
			return nil, encodeMediaErr()
		}
	}
	return parts, nil
}

func responsesContentParts(blocks []ContentBlock) ([]any, *RouterError) {
	parts := make([]any, 0, len(blocks))
	for _, b := range blocks {
		switch b.Kind {
		case ContentKindText, "":
			if b.Text != "" {
				parts = append(parts, map[string]any{"type": "input_text", "text": b.Text})
			}
		case ContentKindImage:
			detail := b.Image.Detail
			if detail == "" {
				detail = "auto"
			}
			parts = append(parts, map[string]any{"type": "input_image", "detail": detail, "image_url": imageRef(b.Image)})
		case ContentKindFile:
			part := map[string]any{"type": "input_file"}
			if b.File.URL != "" {
				part["file_url"] = b.File.URL
			} else {
				part["filename"] = b.File.Filename
				part["file_data"] = "data:" + b.File.MIME + ";base64," + b.File.Data
			}
			parts = append(parts, part)
		default:
			return nil, encodeMediaErr()
		}
	}
	return parts, nil
}

func anthropicContentBlocks(blocks []ContentBlock) ([]any, *RouterError) {
	parts := make([]any, 0, len(blocks))
	for _, b := range blocks {
		var entry map[string]any
		switch b.Kind {
		case ContentKindText, "":
			if b.Text == "" {
				continue
			}
			entry = map[string]any{"type": "text", "text": b.Text}
		case ContentKindImage:
			entry = map[string]any{"type": "image", "source": anthropicSource(b.Image.URL, b.Image.MIME, b.Image.Data)}
		case ContentKindFile:
			entry = map[string]any{"type": "document", "source": anthropicSource(b.File.URL, b.File.MIME, b.File.Data)}
			if b.File.Filename != "" {
				entry["title"] = b.File.Filename
			}
		default:
			return nil, encodeMediaErr()
		}
		if b.CacheControl != nil {
			entry["cache_control"] = b.CacheControl.wireMap()
		}
		parts = append(parts, entry)
	}
	return parts, nil
}

func anthropicSource(ref, mime, data string) map[string]any {
	if ref != "" {
		return map[string]any{"type": "url", "url": ref}
	}
	return map[string]any{"type": "base64", "media_type": mime, "data": data}
}

func geminiContentParts(blocks []ContentBlock) ([]any, *RouterError) {
	parts := make([]any, 0, len(blocks))
	inline := func(mime, data string) {
		parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": data}})
	}
	for _, b := range blocks {
		switch {
		case b.Kind == ContentKindText || b.Kind == "":
			if b.Text != "" {
				parts = append(parts, map[string]any{"text": b.Text})
			}
		case b.Kind == ContentKindImage && b.Image.URL == "":
			inline(b.Image.MIME, b.Image.Data)
		case b.Kind == ContentKindAudio:
			mime := "audio/wav"
			if b.Audio.Format == "mp3" {
				mime = "audio/mp3"
			}
			inline(mime, b.Audio.Data)
		case b.Kind == ContentKindFile && b.File.URL == "":
			inline(b.File.MIME, b.File.Data)
		default:
			return nil, encodeMediaErr()
		}
	}
	return parts, nil
}

// labeledResultMedia is the media of one tool result, introduced by the call
// it answers, for destinations that carry it beside the result.
func labeledResultMedia(r ToolResult) []ContentBlock {
	var out []ContentBlock
	for _, b := range r.Blocks {
		if b.Kind != ContentKindText {
			if out == nil {
				out = append(out, ContentBlock{Kind: ContentKindText, Text: resultMediaLabel(r.CallID)})
			}
			out = append(out, b)
		}
	}
	return out
}
