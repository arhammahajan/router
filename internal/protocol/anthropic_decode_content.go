// Anthropic image, document and search-result content for translated routes.
package protocol

import (
	"encoding/json"
	"strings"
)

// anthropicHostedBlocks are assistant history blocks produced by tools that
// ran on Anthropic's side, plus provider-private reasoning. No destination can
// replay them; the visible text and client tool calls around them survive.
var anthropicHostedBlocks = map[string]string{
	"thinking":                               "private reasoning cannot be replayed to another provider",
	"redacted_thinking":                      "private reasoning cannot be replayed to another provider",
	"server_tool_use":                        "hosted tool history has no equivalent on this destination",
	"web_search_tool_result":                 "hosted tool history has no equivalent on this destination",
	"web_fetch_tool_result":                  "hosted tool history has no equivalent on this destination",
	"code_execution_tool_result":             "hosted tool history has no equivalent on this destination",
	"bash_code_execution_tool_result":        "hosted tool history has no equivalent on this destination",
	"text_editor_code_execution_tool_result": "hosted tool history has no equivalent on this destination",
	"tool_search_tool_result":                "hosted tool history has no equivalent on this destination",
	"mcp_tool_use":                           "hosted tool history has no equivalent on this destination",
	"mcp_tool_result":                        "hosted tool history has no equivalent on this destination",
	"container_upload":                       "hosted tool history has no equivalent on this destination",
}

// checkAnthropicThinking validates the reviewed shape of a history thinking
// block before it is omitted.
func checkAnthropicThinking(what, typ string, b map[string]json.RawMessage) *RouterError {
	members := map[string][]string{"thinking": {"thinking", "signature"}, "redacted_thinking": {"data"}}[typ]
	if members == nil {
		return nil
	}
	if rerr := closedMembers(what, b, append(members, "type")...); rerr != nil {
		return rerr
	}
	for _, k := range members {
		if _, rerr := optionalString(what, b, k); rerr != nil {
			return rerr
		}
	}
	if raw, ok := b[members[0]]; !ok || isNull(raw) {
		return invalidContent("'%s.%s' must be a string", what, members[0])
	}
	return nil
}

// decodeAnthropicMediaBlock decodes one image, document or search_result
// block into ordered neutral blocks. ok is false for any other type.
func decodeAnthropicMediaBlock(what, typ string, b map[string]json.RawMessage, lose loseFunc, lim Limits, dest *destination) (blocks []ContentBlock, ok bool, rerr *RouterError) {
	switch typ {
	case "image":
		rerr = closedMembers(what, b, "type", "source", "cache_control")
	case "document":
		rerr = closedMembers(what, b, "type", "source", "title", "context", "citations", "cache_control")
	case "search_result":
		rerr = closedMembers(what, b, "type", "source", "title", "content", "citations", "cache_control")
	default:
		return nil, false, nil
	}
	if rerr != nil {
		return nil, true, rerr
	}
	if raw, present := b["cache_control"]; present && !isNull(raw) {
		if rerr := validateAnthropicCacheHint(what+".cache_control", raw); rerr != nil {
			return nil, true, rerr
		}
		lose(what+".cache_control", "no reviewed bridge mapping", false)
	}
	if raw, present := b["citations"]; present && !isNull(raw) {
		var c struct {
			Enabled bool `json:"enabled"`
		}
		if json.Unmarshal(raw, &c) != nil {
			return nil, true, invalidContent("'%s.citations' must be an object", what)
		}
		if c.Enabled {
			lose(what+".citations", "document citations have no equivalent on this destination", false)
		}
	}
	switch typ {
	case "image":
		blocks, rerr = decodeAnthropicImage(what, b, lose, lim, dest)
	case "document":
		blocks, rerr = decodeAnthropicDocument(what, b, lose, lim, dest)
	default:
		blocks, rerr = decodeAnthropicSearchResult(what, b, lose)
	}
	return blocks, true, rerr
}

func decodeAnthropicImage(what string, b map[string]json.RawMessage, lose loseFunc, lim Limits, dest *destination) ([]ContentBlock, *RouterError) {
	src, rerr := contentObject(what, b, "source")
	if rerr != nil {
		return nil, rerr
	}
	block, rerr := decodeAnthropicMediaSource(what+".source", src, ContentKindImage, lim)
	if rerr != nil {
		return nil, rerr
	}
	if out := bridgeContentBlock(dest, what+".source", *block, lose); out != nil {
		return []ContentBlock{*out}, nil
	}
	return nil, nil
}

// decodeAnthropicMediaSource reads a base64 or url source of the given kind.
func decodeAnthropicMediaSource(path string, src map[string]json.RawMessage, kind ContentKind, lim Limits) (*ContentBlock, *RouterError) {
	typ, rerr := optionalString(path, src, "type")
	if rerr != nil {
		return nil, rerr
	}
	switch typ {
	case "base64":
		if rerr := closedMembers(path, src, "type", "media_type", "data"); rerr != nil {
			return nil, rerr
		}
		mime, rerr := optionalString(path, src, "media_type")
		if rerr != nil {
			return nil, rerr
		}
		data, rerr := optionalString(path, src, "data")
		if rerr != nil {
			return nil, rerr
		}
		read := inlineBlock
		if kind == ContentKindFile {
			read = inlineDocument
		}
		block, rerr := read(path+".media_type", path+".data", mime, data, lim)
		if rerr != nil {
			return nil, rerr
		}
		if block == nil || block.Kind != kind && block.Kind != ContentKindText {
			return nil, invalidContent("'%s.media_type' is not a supported %s type", path, kind)
		}
		return block, nil
	case "url":
		if rerr := closedMembers(path, src, "type", "url"); rerr != nil {
			return nil, rerr
		}
		ref, rerr := optionalString(path, src, "url")
		if rerr != nil {
			return nil, rerr
		}
		if !isRemoteMediaURL(ref) {
			return nil, invalidContent("'%s.url' must be an http(s) URL", path)
		}
		return urlOrDataBlock(path+".url", ref, kind, lim)
	case "file":
		return nil, unsupportedContent("'%s' refers to a file stored by Anthropic and requires a native Anthropic route", path)
	default:
		return nil, unknownContentField(path + ".type")
	}
}

func decodeAnthropicDocument(what string, b map[string]json.RawMessage, lose loseFunc, lim Limits, dest *destination) ([]ContentBlock, *RouterError) {
	title, rerr := optionalString(what, b, "title")
	if rerr != nil {
		return nil, rerr
	}
	context, rerr := optionalString(what, b, "context")
	if rerr != nil {
		return nil, rerr
	}
	src, rerr := contentObject(what, b, "source")
	if rerr != nil {
		return nil, rerr
	}
	path := what + ".source"
	typ, rerr := optionalString(path, src, "type")
	if rerr != nil {
		return nil, rerr
	}
	var out []ContentBlock
	if context != "" {
		out = append(out, textBlock(context))
		lose(what+".context", "document context becomes text before the document", true)
	}
	if typ != "text" && typ != "content" {
		block, rerr := decodeAnthropicMediaSource(path, src, ContentKindFile, lim)
		if rerr != nil {
			return nil, rerr
		}
		nameDocument(what, "title", title, block, lose)
		if bridged := bridgeContentBlock(dest, path, *block, lose); bridged != nil {
			out = append(out, *bridged)
		}
		return out, nil
	}
	lose(path, "text documents become plain text", true)
	if title != "" {
		out = append(out, textBlock(title+"\n"))
	}
	if typ == "text" {
		if rerr := closedMembers(path, src, "type", "media_type", "data"); rerr != nil {
			return nil, rerr
		}
		text, rerr := optionalString(path, src, "data")
		if rerr != nil {
			return nil, rerr
		}
		return append(out, textBlock(text)), nil
	}
	if rerr := closedMembers(path, src, "type", "content"); rerr != nil {
		return nil, rerr
	}
	if text, rerr := optionalString(path, src, "content"); rerr == nil {
		return append(out, textBlock(text)), nil
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(src["content"], &parts) != nil {
		return nil, invalidContent("'%s.content' must be a string or an array of blocks", path)
	}
	for i, p := range parts {
		pp := indexed(path+".content", i)
		switch ptyp := anthropicBlockType(pp, i, p); ptyp {
		case "text":
			t, rerr := decodeAnthropicTextBlock(pp, p, lose)
			if rerr != nil {
				return nil, rerr
			}
			out = append(out, textBlock(t.Text))
		case "image":
			blocks, _, rerr := decodeAnthropicMediaBlock(pp, ptyp, p, lose, lim, dest)
			if rerr != nil {
				return nil, rerr
			}
			out = append(out, blocks...)
		default:
			return nil, unknownContentField(pp + ".type")
		}
	}
	return out, nil
}

func decodeAnthropicSearchResult(what string, b map[string]json.RawMessage, lose loseFunc) ([]ContentBlock, *RouterError) {
	source, rerr := optionalString(what, b, "source")
	if rerr != nil {
		return nil, rerr
	}
	title, rerr := optionalString(what, b, "title")
	if rerr != nil {
		return nil, rerr
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(b["content"], &parts) != nil {
		return nil, invalidContent("'%s.content' must be an array of text blocks", what)
	}
	var sb strings.Builder
	sb.WriteString(title + "\n" + source + "\n")
	for i, p := range parts {
		t, rerr := decodeAnthropicTextBlock(indexed(what+".content", i), p, lose)
		if rerr != nil {
			return nil, rerr
		}
		sb.WriteString(t.Text + "\n")
	}
	lose(what, "search results become plain text", true)
	return []ContentBlock{textBlock(sb.String())}, nil
}

func textBlock(s string) ContentBlock { return ContentBlock{Kind: ContentKindText, Text: s} }
