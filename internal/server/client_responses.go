package server

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
)

// refuseUnobservedReasoning refuses Responses reasoning on a Chat upstream
// whose local runtime was never identified: nothing says what an effort would
// do there, so it is never sent as if it were ordinary Chat.
func refuseUnobservedReasoning(gen *protocol.Generation, p *config.Provider, dest string) *protocol.RouterError {
	if dest != config.DialectOpenAIChat || !gen.Reasoning.IsPresent() || !provider.ForKind(p.Kind).RefusesUnobservedReasoning() {
		return nil
	}
	return &protocol.RouterError{Status: 400, Code: protocol.CodeInvalidGeneration,
		Msg: "Responses reasoning requires a same-protocol route"}
}

// responsesClient is the Responses client side. Responses objects repeat the
// request's tools and tool_choice, which upstreams of other dialects do not
// return, so they are added to every response object here. A broken stream
// ends with one response.failed event.
type responsesClient struct {
	sseClient
	model         string
	tools, choice json.RawMessage
	events        int
	failedSent    bool
	respID        string
}

func newResponsesClient(t *translation, gen *protocol.Generation) clientSpoke {
	tools, choice := responsesRequestEcho(gen)
	return &responsesClient{model: t.publicModel(), tools: tools, choice: choice}
}

func (*responsesClient) dialect() string { return config.DialectOpenAIResponses }

func (c *responsesClient) finish(body []byte) ([]byte, *protocol.RouterError) {
	return enrichResponsesEnvelope(body, c.tools, c.choice)
}

func (c *responsesClient) frame(p []byte) ([]byte, error) {
	return enrichResponsesFrame(p, c.tools, c.choice, protocol.DefaultLimits().MaxFrameBytes)
}

// sent counts events and remembers the response ID, so a failure event
// continues the sequence the client has seen. Only the SSE event field counts,
// never model text that looks like one.
func (c *responsesClient) sent(p []byte) {
	c.events++
	for _, line := range strings.Split(string(p), "\n") {
		name, value, found := strings.Cut(strings.TrimSuffix(line, "\r"), ":")
		if !found || strings.TrimSpace(name) != "event" {
			continue
		}
		switch strings.TrimSpace(value) {
		case "response.failed":
			c.failedSent = true
		case "response.created":
			if c.respID == "" {
				c.respID = sniffCreatedResponseID(p)
			}
		}
	}
}

func (c *responsesClient) failureFrame(rerr *protocol.RouterError) []byte {
	if c.failedSent {
		return nil
	}
	errCode, errMsg := "server_error", "Upstream stream reported an error"
	if rerr != nil {
		switch rerr.Code {
		case protocol.CodeContextLengthExceeded:
			errCode, errMsg = rerr.Code, protocol.OpenAIOverflowMessage
		case protocol.CodeUpstreamStreamStalled:
			errCode, errMsg = rerr.Code, protocol.MsgUpstreamStreamStalled
		}
	}
	data, err := json.Marshal(map[string]any{
		"type":            "response.failed",
		"sequence_number": c.events,
		"response": map[string]any{
			"id": c.respID, "object": "response", "model": c.model, "status": "failed",
			"error":              map[string]any{"code": errCode, "message": errMsg},
			"incomplete_details": nil,
			"output":             []any{},
			"usage":              nil,
			"tools":              c.tools,
			"tool_choice":        c.choice,
		},
	})
	if err != nil {
		return nil
	}
	return []byte("event: response.failed\ndata: " + string(data) + "\n\n")
}

// sniffCreatedResponseID extracts response.id from a committed
// response.created event buffer. It returns "" when the buffer does not
// carry a parseable created envelope; callers fall back to emitting the
// failure without an ID rather than fabricating one.
func sniffCreatedResponseID(p []byte) string {
	for _, line := range strings.Split(string(p), "\n") {
		line = strings.TrimSuffix(line, "\r")
		name, value, found := strings.Cut(line, ":")
		if !found || strings.TrimSpace(name) != "data" {
			continue
		}
		var payload struct {
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(value)), &payload); err != nil {
			continue
		}
		if payload.Response.ID != "" {
			return payload.Response.ID
		}
	}
	return ""
}

// responsesRequestEcho builds the validated Responses tools/tool_choice
// echo from the typed plan. The source of truth is the decoded Generation
// (ToolDef with explicit Strict pointer, ToolChoice, canonical schema
// RawMessage) — never the raw request body, so unvalidated members cannot
// leak into the response. Ordinary function tools echo with their effective
// strictness: an explicit true/false is retained exactly; an omitted strict
// (implicit diagnosed loss, only reachable in lossy mode since strict policy
// refuses it) reflects the effective Chat upstream guarantee, which is
// non-strict, so it echoes as false rather than implying Responses strict
// normalization. A dropped lossy tool choice (allowed_tools sets) leaves
// Choice nil and is never echoed as if enforced. With no tools the echo is
// the documented schema default: tools [] with tool_choice "auto".
func responsesRequestEcho(gen *protocol.Generation) (toolsRaw, choiceRaw json.RawMessage) {
	functionEntry := func(t protocol.ToolDef, name string) map[string]any {
		strict := false
		if t.Strict != nil {
			strict = *t.Strict
		}
		entry := map[string]any{"type": "function", "name": name, "strict": strict,
			"parameters": json.RawMessage(append(json.RawMessage(nil), t.Schema...))}
		if t.Description != "" {
			entry["description"] = t.Description
		}
		return entry
	}
	customEntry := func(t protocol.ToolDef, name string) map[string]any {
		entry := map[string]any{"type": "custom", "name": name}
		if t.Description != "" {
			entry["description"] = t.Description
		}
		if t.Format != nil {
			if t.Format.Type == "grammar" {
				entry["format"] = map[string]any{"type": "grammar", "syntax": t.Format.Syntax, "definition": t.Format.Definition}
			} else {
				entry["format"] = map[string]any{"type": "text"}
			}
		}
		return entry
	}
	tools := make([]any, 0, len(gen.Tools))
	if declarations := gen.ToolPlan.Declarations(); len(declarations) > 0 {
		for _, declaration := range declarations {
			if declaration.Namespace == "" {
				t := gen.Tools[declaration.Start]
				if t.IsCustom() {
					tools = append(tools, customEntry(t, t.Name))
				} else {
					tools = append(tools, functionEntry(t, t.Name))
				}
				continue
			}
			children := make([]any, 0, declaration.Count)
			for _, t := range gen.Tools[declaration.Start : declaration.Start+declaration.Count] {
				source, _ := gen.ToolPlan.SourceFor(t.Name)
				if t.IsCustom() {
					children = append(children, customEntry(t, source.Name))
				} else {
					children = append(children, functionEntry(t, source.Name))
				}
			}
			group := map[string]any{"type": "namespace", "name": declaration.Namespace, "tools": children}
			if declaration.HasDescription {
				group["description"] = declaration.Description
			}
			tools = append(tools, group)
		}
	} else {
		for _, t := range gen.Tools {
			if t.IsCustom() {
				tools = append(tools, customEntry(t, t.Name))
			} else {
				tools = append(tools, functionEntry(t, t.Name))
			}
		}
	}
	toolsRaw, _ = json.Marshal(tools)
	var choice any = "auto"
	if gen.Choice != nil {
		switch gen.Choice.Mode {
		case "none":
			choice = "none"
		case "auto":
			choice = "auto"
		case "any":
			choice = "required"
		case "specific":
			kind := "function"
			if gen.Choice.IsCustomChoice() {
				kind = "custom"
			}
			selected := map[string]any{"type": kind, "name": gen.Choice.Name}
			if source, ok := gen.ToolPlan.SourceFor(gen.Choice.Name); ok {
				selected["name"] = source.Name
				selected["namespace"] = source.Namespace
			} else if emu, ok := gen.ToolPlan.EmulatedSource(gen.Choice.Name); ok && emu.Namespace != "" {
				// Plain emu map covers namespaced customs when declarations
				// are absent; SourceFor already covers the declared case.
				selected["name"] = emu.Name
				selected["namespace"] = emu.Namespace
			}
			choice = selected
		}
	}
	choiceRaw, _ = json.Marshal(choice)
	return toolsRaw, choiceRaw
}

// enrichResponsesEnvelope adds the tools/tool_choice echo to a translated
// Responses body.
func enrichResponsesEnvelope(translated []byte, toolsRaw, choiceRaw json.RawMessage) ([]byte, *protocol.RouterError) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(translated, &top); err != nil || top == nil {
		return nil, &protocol.RouterError{Status: 502, Code: protocol.CodeUpstreamBad,
			Msg: "Upstream returned an invalid response"}
	}
	top["tools"] = toolsRaw
	top["tool_choice"] = choiceRaw
	out, err := json.Marshal(top)
	if err != nil {
		return nil, &protocol.RouterError{Status: 500, Code: "encoding_error",
			Msg: "failed to encode downstream response"}
	}
	return out, nil
}

// enrichResponsesFrame adds the echo to the response object of one SSE frame.
// Frames without one (deltas, item adds) pass through. A frame over maxFrame
// is an error, never a truncated frame.
func enrichResponsesFrame(frame []byte, toolsRaw, choiceRaw json.RawMessage, maxFrame int) ([]byte, error) {
	if len(frame) > maxFrame {
		return nil, fmt.Errorf("Downstream response exceeds the size bound")
	}
	lines := strings.Split(string(frame), "\n")
	changed := false
	for i, ln := range lines {
		rest, ok := strings.CutPrefix(ln, "data:")
		if !ok {
			continue
		}
		rest = strings.TrimPrefix(rest, " ")
		var payload map[string]json.RawMessage
		if err := json.Unmarshal([]byte(rest), &payload); err != nil {
			continue
		}
		rawResp, ok := payload["response"]
		if !ok {
			continue
		}
		var respObj map[string]json.RawMessage
		if err := json.Unmarshal(rawResp, &respObj); err != nil || respObj == nil {
			continue
		}
		respObj["tools"] = toolsRaw
		respObj["tool_choice"] = choiceRaw
		newResp, err := json.Marshal(respObj)
		if err != nil {
			return nil, fmt.Errorf("failed to encode downstream event")
		}
		payload["response"] = json.RawMessage(newResp)
		newPayload, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to encode downstream event")
		}
		lines[i] = "data: " + string(newPayload)
		changed = true
	}
	if !changed {
		return frame, nil
	}
	enriched := []byte(strings.Join(lines, "\n"))
	if len(enriched) > maxFrame {
		return nil, fmt.Errorf("Downstream response exceeds the size bound")
	}
	return enriched, nil
}
