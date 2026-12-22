// Chat ingress decoding: closed, typed validation of a Chat Completions
// request into the semantic IR. Unknown fields are validation errors, never
// silent accepts. Known fields without a milestone-2 bridge mapping become
// Loss records for the strict/lossy policy — but only when they are
// well-formed: malformed types/values and unknown nested members are
// validation errors in both modes, before any upstream I/O.
//
// Null policy (mirroring the Python baseline): explicit null on an optional
// field means "absent" and is skipped, except for `stream`, whose contract
// is an explicit boolean, and for nested boolean controls, where null is a
// type error. Omitted, null, zero and false are therefore distinguished
// explicitly at every boundary.
//
// Loss records are deterministic (sorted by field path) and bounded; they
// carry field paths and reasons only, never request values or prompt text.
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// maxLossRecords bounds the diagnosed loss list of one request. The known
// loss-field universe is small; per-index entries (tools[i], messages[i]…)
// are what can grow, so the bound keeps the header and error text finite.
const maxLossRecords = 64

// DecodeChatRequest decodes raw JSON Chat request bytes into the IR plus the
// planned losses. It performs no I/O.
func DecodeChatRequest(raw []byte, lim Limits) (*Generation, []Loss, *RouterError) {
	return decodeChatSource(raw, lim, chatSourcePolicy{
		dest:         chatDestAnthropic,
		validateLoss: validateLossField,
	})
}

// chatDest selects the destination contract for the shared Chat source
// validator. The three Chat ingress entrypoints share one source contract
// and differ only where the destination wire contract differs.
type chatDest int

const (
	// chatDestAnthropic targets the Anthropic bridge (DecodeChatRequest).
	chatDestAnthropic chatDest = iota
	// chatDestResponses targets the Responses bridge.
	chatDestResponses
	// chatDestGemini targets the Gemini bridge.
	chatDestGemini
)

// chatSourcePolicy is the typed destination policy for decodeChatSource:
// one private Chat source validator plus per-destination hooks, so the
// ~400-line top-level decode is written once instead of three times.
// Wrappers preserve the public Decode* APIs and their exact loss and
// error behavior; no serialize/decode intermediate is involved.
type chatSourcePolicy struct {
	dest chatDest
	// validateLoss validates a known-but-unbridged top-level field for
	// the destination. The Anthropic and Responses validators differ
	// observably (quoted numerics, audio/prediction shapes), so each
	// destination keeps its own function rather than a merged one.
	validateLoss func(key string, raw json.RawMessage, lose func(string, string)) *RouterError
	// storeLossReason diagnoses an explicit store:true for destinations
	// without stored state. Unused for the Anthropic destination, which
	// routes store through validateLoss instead.
	storeLossReason string
}

// decodeChatSource validates a Chat Completions request body into the IR
// under the destination policy. Malformed known fields and unknown nested
// members are validation errors in both modes; well-formed known fields
// without a reviewed destination mapping become diagnosed losses.
func decodeChatSource(raw []byte, lim Limits, pol chatSourcePolicy) (*Generation, []Loss, *RouterError) {
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil {
		return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: "'body' must be a JSON object"}
	}
	if top == nil {
		return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: "'body' must be a JSON object"}
	}
	var losses []Loss
	lose := func(field, reason string, approx bool) {
		action := "dropped"
		if approx {
			action = "approximated"
		}
		losses = append(losses, Loss{Field: field, Reason: reason, Action: action})
	}
	loseDrop := func(field, reason string) { lose(field, reason, false) }

	g := &Generation{}
	// model: required.
	rawModel, ok := top["model"]
	if !ok {
		return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: "A model ID is required"}
	}
	var model string
	if err := json.Unmarshal(rawModel, &model); err != nil || strings.TrimSpace(model) == "" {
		return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: "A model ID is required"}
	}
	g.Model = model

	// Closed Chat effort control for all translated destinations
	// (Anthropic, Responses, and Gemini).
	var cfrEffortLevel *string

	// stream: explicit bool only; null is a type error, not false.
	if rawStream, ok := top["stream"]; ok {
		if strings.TrimSpace(string(rawStream)) == "null" {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: "'stream' must be bool"}
		}
		var b bool
		if err := json.Unmarshal(rawStream, &b); err != nil {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: "'stream' must be bool"}
		}
		g.Stream = b
	}

	// Closed field gate: every admitted field is represented, diagnosed, or
	// rejected. Known-but-unbridged fields are validated for shape first; a
	// malformed value is a 400 even in lossy mode.
	for key := range top {
		switch key {
		case "model", "messages", "temperature", "top_p", "max_tokens",
			"max_completion_tokens", "stop", "stream", "stream_options",
			"tools", "tool_choice", "parallel_tool_calls", "extra_body",
			"top_k", "min_p", "repetition_penalty", "thinking":
			// handled below
		default:
			if key == "metadata" {
				if rerr := loseOpenAIMetadata(top[key], loseDrop); rerr != nil {
					return nil, nil, rerr
				}
				continue
			}
			if key == "store" && pol.dest != chatDestAnthropic {
				// Destinations without stored state: explicit false
				// matches exactly; true would change the request and is
				// a diagnosed loss. Malformed is 400.
				rawS := top[key]
				if isNull(rawS) {
					continue
				}
				var b bool
				if err := json.Unmarshal(rawS, &b); err != nil {
					return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
						Msg: "'store' must be bool"}
				}
				if b {
					loseDrop("store", pol.storeLossReason)
				}
				continue
			}
			if knownChatField(key) {
				if key == "n" {
					// n is validated with the numeric fields below.
					continue
				}
				if isNull(top[key]) {
					continue // explicit null means absent.
				}
				if key == "reasoning_effort" {
					var s string
					if err := json.Unmarshal(top[key], &s); err != nil || s == "" {
						return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
							Msg: "'reasoning_effort' must be a string"}
					}
					v := s
					cfrEffortLevel = &v
					continue
				}
				if key == "prompt_cache_key" && pol.dest == chatDestResponses {
					var s string
					if err := json.Unmarshal(top[key], &s); err != nil || s == "" {
						return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
							Msg: "'prompt_cache_key' must be a string"}
					}
					g.PromptCacheKey = s
					continue
				}
				if isChatSetting(key) {
					if rerr := pol.validateLoss(key, top[key], func(string, string) {}); rerr != nil {
						return nil, nil, rerr
					}
					if rerr := g.carryChatSetting(key, top[key], pol.dest.content(), lose, lim); rerr != nil {
						return nil, nil, rerr
					}
					continue
				}
				if rerr := pol.validateLoss(key, top[key], loseDrop); rerr != nil {
					return nil, nil, rerr
				}
				continue
			}
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: %q", key)}
		}
	}

	num := func(key string, min, max float64) (*float64, *RouterError) {
		raw, ok := top[key]
		if !ok || isNull(raw) {
			return nil, nil
		}
		if pol.dest != chatDestAnthropic {
			// Reject quoted numerics: encoding/json coerces some quoted
			// values into json.Number, so check the literal first. The
			// Anthropic entrypoint predates this guard and keeps its
			// historical behavior verbatim.
			lit := strings.TrimSpace(string(raw))
			if lit == "" {
				return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'%s' must be a number", key)}
			}
			if lit[0] == '"' || lit[0] == '\'' {
				return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'%s' must be a number", key)}
			}
			if lit[0] != '-' && lit[0] != '+' && (lit[0] < '0' || lit[0] > '9') && lit[0] != '.' {
				return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'%s' must be a number", key)}
			}
		}
		if pol.dest == chatDestAnthropic {
			var n json.Number
			if err := json.Unmarshal(raw, &n); err != nil {
				return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'%s' must be a number", key)}
			}
			f, err := n.Float64()
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: "'body' must contain finite JSON numbers"}
			}
			if f < min || f > max {
				return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'%s' is outside the supported numeric range", key)}
			}
			return &f, nil
		}
		f, rerr := jsonFinite(raw, fmt.Sprintf("'%s' must be a number", key))
		if rerr != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'%s' must be a number", key)}
		}
		if f < min || f > max {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'%s' is outside the supported numeric range", key)}
		}
		return &f, nil
	}
	intPos := func(key string) (*int, *RouterError) {
		raw, ok := top[key]
		if !ok || isNull(raw) {
			return nil, nil
		}
		i, rerr := jsonInt(raw, fmt.Sprintf("'%s' must be a positive integer", key))
		if rerr != nil || i <= 0 {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'%s' must be a positive integer", key)}
		}
		v := int(i)
		return &v, nil
	}
	var rerr *RouterError
	if g.Temperature, rerr = num("temperature", 0, 2); rerr != nil {
		return nil, nil, rerr
	}
	if pol.dest == chatDestAnthropic && g.Temperature != nil && *g.Temperature > 1 {
		loseDrop("temperature", "temperature above 1 has no Anthropic representation")
		g.Temperature = nil
	}
	if g.TopP, rerr = num("top_p", 0, 1); rerr != nil {
		return nil, nil, rerr
	}
	maxTok, rerr := intPos("max_tokens")
	if rerr != nil {
		return nil, nil, rerr
	}
	maxComp, rerr := intPos("max_completion_tokens")
	if rerr != nil {
		return nil, nil, rerr
	}
	if maxTok != nil && maxComp != nil {
		return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: "'max_tokens' cannot be combined with 'max_completion_tokens'"}
	}
	g.MaxTokens = maxTok
	if g.MaxTokens == nil {
		g.MaxTokens = maxComp
	}
	if rawN, ok := top["n"]; ok && !isNull(rawN) {
		i, rerr := jsonInt(rawN, "'n' must be a positive integer")
		if rerr != nil || i <= 0 {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'n' must be a positive integer"}
		}
		if i != 1 {
			loseDrop("n", "no reviewed bridge mapping")
		}
	}

	// stop: string or array of strings. The Anthropic destination preserves
	// it; Responses has no stop-sequence contract in the reviewed scope
	// (well-formed values are a diagnosed loss); Gemini maps it onto
	// generationConfig.stopSequences, which holds at most 5 entries: a
	// longer list is cut and diagnosed.
	if rawStop, ok := top["stop"]; ok && !isNull(rawStop) {
		var single string
		if err := json.Unmarshal(rawStop, &single); err == nil {
			g.Stop = []string{single}
		} else {
			var arr []json.RawMessage
			if err := json.Unmarshal(rawStop, &arr); err != nil {
				return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: "'stop' must be a string or array of strings"}
			}
			for _, e := range arr {
				var s string
				if err := json.Unmarshal(e, &s); err != nil {
					return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
						Msg: "'stop' must be a string or array of strings"}
				}
				g.Stop = append(g.Stop, s)
			}
		}
		switch pol.dest {
		case chatDestResponses:
			g.Stop = nil
			loseDrop("stop", "no reviewed bridge mapping")
		case chatDestGemini:
			if len(g.Stop) > 5 {
				lose("stop", "Gemini stopSequences supports at most 5 entries", true)
				g.Stop = g.Stop[:5]
			}
		case chatDestAnthropic:
			// Preserved exactly.
		}
	}

	// stream_options: only include_usage is bridged; include_obfuscation is
	// a diagnosed loss; anything else is a validation error in both modes.
	if rawSO, ok := top["stream_options"]; ok && !isNull(rawSO) {
		var so map[string]json.RawMessage
		if err := json.Unmarshal(rawSO, &so); err != nil {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'stream_options' must be an object"}
		}
		for k, v := range so {
			if isNull(v) {
				return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'stream_options.%s' must be bool", k)}
			}
			var b bool
			if err := json.Unmarshal(v, &b); err != nil {
				return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'stream_options.%s' must be bool", k)}
			}
			switch k {
			case "include_usage":
				g.StreamIncludeUsage = b
			case "include_obfuscation":
				loseDrop("stream_options."+k, "no reviewed bridge mapping")
			default:
				return nil, nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
					Msg: fmt.Sprintf("Unsupported or invalid request field for translation: %q", "stream_options."+k)}
			}
		}
	}

	// extra_body: closed generation extension. Known members are strictly
	// typed; unknown members are validation errors in both modes. A thinking
	// object is always a loss, so reasoning_effort wins when both are set.
	// SDKs merge extra_body into the request, so its members are also read
	// at the top level.
	extras := map[string]json.RawMessage{}
	for _, k := range []string{"top_k", "min_p", "repetition_penalty", "thinking"} {
		if v, ok := top[k]; ok && !isNull(v) {
			extras[k] = v
		}
	}
	if rawEB, ok := top["extra_body"]; ok && !isNull(rawEB) {
		var eb map[string]json.RawMessage
		if err := json.Unmarshal(rawEB, &eb); err != nil {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: "Unsupported or invalid extra_body generation extension"}
		}
		for k, v := range eb {
			extras["extra_body."+k] = v
		}
	}
	for path, v := range extras {
		k := strings.TrimPrefix(path, "extra_body.")
		switch k {
		case "top_k":
			i, rerr := jsonInt(v, "Unsupported or invalid extra_body generation extension")
			if rerr != nil || i < 0 {
				return nil, nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
					Msg: "Unsupported or invalid extra_body generation extension"}
			}
			if !g.carryTopK(int(i), pol.dest.content()) {
				loseDrop(path, "no reviewed bridge mapping")
			}
		case "min_p", "repetition_penalty":
			f, rerr := jsonFinite(v, "Unsupported or invalid extra_body generation extension")
			if rerr != nil {
				return nil, nil, rerr
			}
			_ = f
			loseDrop(path, "no reviewed bridge mapping")
		case "thinking":
			if rerr := validateThinking(v); rerr != nil {
				return nil, nil, rerr
			}
			loseDrop(path, "no reviewed bridge mapping")
		default:
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: "Unsupported or invalid extra_body generation extension"}
		}
	}

	// messages: destination-neutral text-plus-ordinary-tools scope.
	if cfrEffortLevel != nil {
		if intent, ok := NewChatEffort(*cfrEffortLevel); ok {
			g.Reasoning = intent
		} else {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'reasoning_effort' must be a string"}
		}
	}
	rawMsgs, ok := top["messages"]
	if !ok || isNull(rawMsgs) {
		return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: "'messages' must be an array"}
	}
	msgs, rerr := decodeChatMessages(rawMsgs, lose, lim, pol.dest)
	if rerr != nil {
		return nil, nil, rerr
	}
	g.Messages = msgs

	// tools: ordinary JSON-schema function tools, plus native freeform
	// custom tools for the Responses destination only. Any other tool type
	// is rejected specifically, in both modes.
	if rawTools, ok := top["tools"]; ok && !isNull(rawTools) {
		var arr []map[string]json.RawMessage
		if err := json.Unmarshal(rawTools, &arr); err != nil {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'tools' must contain objects"}
		}
		names := map[string]bool{}
		customKinds := map[string]bool{}
		for i, item := range arr {
			def, rerr := decodeChatTool(i, item, lim)
			if rerr != nil {
				return nil, nil, rerr
			}
			carryStrictTool(def, fmt.Sprintf("tools[%d].function.strict", i), pol.dest.content(), true, lose)
			if names[def.Name] {
				return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'tools[%d].function.name' conflicts with another tool definition", i)}
			}
			names[def.Name] = true
			customKinds[def.Name] = def.IsCustom()
			g.Tools = append(g.Tools, *def)
		}
		g.HasTools = true
		// stash kinds for choice kind-matching below
		_ = customKinds
	}

	// tool_choice.
	if rawTC, ok := top["tool_choice"]; ok && !isNull(rawTC) {
		choice, rerr := decodeChatToolChoiceForDest(rawTC, pol.dest)
		if rerr != nil {
			return nil, nil, rerr
		}
		g.Choice = choice
	}

	// parallel_tool_calls: explicit bool; null means absent. Gemini has no
	// parallel-disable mapping in the reviewed contract: false is a
	// diagnosed loss, true (or omitted) is exact.
	if rawPTC, ok := top["parallel_tool_calls"]; ok && !isNull(rawPTC) {
		var b bool
		if err := json.Unmarshal(rawPTC, &b); err != nil {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'parallel_tool_calls' must be bool"}
		}
		if pol.dest == chatDestGemini && !b {
			loseDrop("parallel_tool_calls", "no reviewed bridge mapping")
		} else {
			g.ParallelToolCalls = &b
		}
	}

	if (g.Choice != nil && (g.Choice.Mode == "specific" || g.Choice.Mode == "any")) && !g.HasTools {
		return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: "'tool_choice' requires 'tools'"}
	}

	// A named choice must reference a retained tool being sent, with a
	// matching family (custom choices reference custom tools, function
	// choices reference function tools). Reconciling to auto would
	// silently alter the request; reject instead.
	if g.Choice != nil && g.Choice.Mode == "specific" {
		found := false
		kindOK := false
		for _, t := range g.Tools {
			if t.Name == g.Choice.Name {
				found = true
				wantCustom := g.Choice.IsCustomChoice()
				if t.IsCustom() == wantCustom {
					kindOK = true
				}
				break
			}
		}
		if !found {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'tool_choice' names an unknown tool"}
		}
		if !kindOK {
			return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'tool_choice' names an unknown tool"}
		}
	}

	// Historical call/result identities must match: every tool result must
	// reference a known assistant call ID, and IDs must not collide.
	callIDs := map[string]bool{}
	for mi, m := range g.Messages {
		for ci, tc := range m.ToolCalls {
			if callIDs[tc.ID] {
				return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'messages[%d].tool_calls[%d]' uses a conflicting call identity", mi, ci)}
			}
			callIDs[tc.ID] = true
		}
	}
	seenResults := map[string]bool{}
	for mi, m := range g.Messages {
		for _, r := range m.Results {
			if !callIDs[r.CallID] {
				return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'messages[%d]' references an unmatched tool call identity", mi)}
			}
			if seenResults[r.CallID] {
				return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: fmt.Sprintf("'messages[%d]' has a conflicting tool result identity", mi)}
			}
			seenResults[r.CallID] = true
		}
	}

	// Chat -> Responses native custom plan: track custom definition and
	// history identities for the request-scoped plan. Native custom is
	// exact (no loss); history orphans without a current definition are
	// admitted with their own binding, mirroring the Python flattener.
	if pol.dest == chatDestResponses {
		builder := NewToolPlanBuilder(nil)
		for i, t := range g.Tools {
			if t.IsCustom() {
				builder.AddNativeCustom(t.Name, fmt.Sprintf("tools[%d]", i))
			}
		}
		for mi, m := range g.Messages {
			for ci, tc := range m.ToolCalls {
				if tc.IsCustom {
					builder.AddNativeCustom(tc.Name, fmt.Sprintf("messages[%d].tool_calls[%d]", mi, ci))
				}
			}
		}
		// An empty plan still declares that no custom replies are expected.
		g.ToolPlan = builder.Build()
	}
	// Chat -> Anthropic/Gemini emulated custom plan: freeform customs are
	// approximated as single {"content":string} functions upstream. Each
	// definition and each orphan history custom carries its own
	// approximation diagnostic so strict policy refuses pre-I/O; the
	// shared typed restore stage maps returned functions back to Chat
	// custom calls. Function/custom family mismatches fail closed.
	if pol.dest == chatDestAnthropic || pol.dest == chatDestGemini {
		hasCustomDef := false
		for _, t := range g.Tools {
			if t.IsCustom() {
				hasCustomDef = true
				break
			}
		}
		hasCustomHist := false
		for _, m := range g.Messages {
			for _, tc := range m.ToolCalls {
				if tc.IsCustom {
					hasCustomHist = true
					break
				}
			}
		}
		if hasCustomDef || hasCustomHist {
			funcNames := map[string]bool{}
			for _, t := range g.Tools {
				if !t.IsCustom() {
					funcNames[t.Name] = true
				}
			}
			plan := NewToolPlanBuilder(nil).Build()
			for i, t := range g.Tools {
				if t.IsCustom() {
					lose(fmt.Sprintf("tools[%d]", i), responsesCustomEmuReason, true)
					plan.addEmulatedCustom(t.Name, ToolIdentity{Name: t.Name})
				}
			}
			for mi, m := range g.Messages {
				for _, tc := range m.ToolCalls {
					if tc.IsCustom {
						if funcNames[tc.Name] {
							return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
								Msg: fmt.Sprintf("'messages[%d]' uses a conflicting tool identity", mi)}
						}
						if !plan.IsEmulatedCustom(tc.Name) {
							lose(fmt.Sprintf("messages[%d].tool_calls", mi), responsesCustomEmuReason, true)
							plan.addEmulatedCustom(tc.Name, ToolIdentity{Name: tc.Name})
						}
					} else {
						if plan.IsEmulatedCustom(tc.Name) {
							return nil, nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
								Msg: fmt.Sprintf("'messages[%d]' uses a conflicting tool identity", mi)}
						}
						funcNames[tc.Name] = true
					}
				}
			}
			if !plan.Empty() {
				g.ToolPlan = plan
			}
		}
	}
	return g, BoundLosses(losses), nil
}

// BoundLosses sorts losses by field path for deterministic diagnostics and
// caps the record count so headers and error text stay finite.
func BoundLosses(losses []Loss) []Loss {
	sort.SliceStable(losses, func(i, j int) bool { return losses[i].Field < losses[j].Field })
	if len(losses) <= maxLossRecords {
		return losses
	}
	kept := append([]Loss(nil), losses[:maxLossRecords-1]...)
	return append(kept, Loss{Field: "losses", Reason: "additional losses truncated at bound", Action: "dropped"})
}

func isNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// jsonInt parses a JSON integer literal strictly: no fractions, exponents,
// quoted strings, or non-numeric types, so 1.0 and "1" never satisfy an
// integer field. (encoding/json would otherwise coerce a JSON string into a
// json.Number.)
func jsonInt(raw json.RawMessage, msg string) (int64, *RouterError) {
	bad := &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: msg}
	lit := strings.TrimSpace(string(raw))
	if lit == "" {
		return 0, bad
	}
	digits := strings.TrimPrefix(lit, "-")
	digits = strings.TrimPrefix(digits, "+")
	if digits == "" {
		return 0, bad
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, bad
		}
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, bad
	}
	i, err := n.Int64()
	if err != nil {
		return 0, bad
	}
	return i, nil
}

func jsonFinite(raw json.RawMessage, msg string) (float64, *RouterError) {
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: msg}
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: msg}
	}
	return f, nil
}

// validateLossField strictly validates a known-but-unbridged field: a
// well-formed value becomes a loss, a malformed one is a 400 in both modes.
func validateLossField(key string, raw json.RawMessage, lose func(string, string)) *RouterError {
	bad := func(msg string) *RouterError {
		return &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: msg}
	}
	loss := func(reason string) *RouterError {
		lose(key, reason)
		return nil
	}
	mustStr := func(nonEmpty bool) *RouterError {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil || (nonEmpty && s == "") {
			return bad(fmt.Sprintf("'%s' must be a string", key))
		}
		return loss("no reviewed bridge mapping")
	}
	mustBool := func() *RouterError {
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return bad(fmt.Sprintf("'%s' must be bool", key))
		}
		return loss("no reviewed bridge mapping")
	}
	mustNum := func() *RouterError {
		if _, rerr := jsonFinite(raw, ""); rerr != nil {
			return bad(fmt.Sprintf("'%s' must be a number", key))
		}
		return loss("no reviewed bridge mapping")
	}
	mustInt := func() *RouterError {
		if _, rerr := jsonInt(raw, ""); rerr != nil {
			return bad(fmt.Sprintf("'%s' must be an integer", key))
		}
		return loss("no reviewed bridge mapping")
	}
	mustObj := func() (map[string]json.RawMessage, *RouterError) {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return nil, bad(fmt.Sprintf("'%s' must be an object", key))
		}
		return obj, nil
	}
	mustStrArray := func() *RouterError {
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return bad(fmt.Sprintf("'%s' must be an array of strings", key))
		}
		for _, e := range arr {
			var s string
			if err := json.Unmarshal(e, &s); err != nil {
				return bad(fmt.Sprintf("'%s' must be an array of strings", key))
			}
		}
		return loss("no reviewed bridge mapping")
	}
	switch key {
	case "audio", "prediction":
		if _, rerr := mustObj(); rerr != nil {
			return rerr
		}
		return loss("no reviewed bridge mapping")
	case "frequency_penalty", "presence_penalty":
		return mustNum()
	case "function_call":
		// String form ("none"/"auto") or an explicit function reference.
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if s != "none" && s != "auto" {
				return bad("'function_call' must be 'none', 'auto' or a function reference")
			}
			return loss("no reviewed bridge mapping")
		}
		obj, rerr := mustObj()
		if rerr != nil {
			return bad("'function_call' must be 'none', 'auto' or a function reference")
		}
		for k, v := range obj {
			if k != "name" {
				return bad(fmt.Sprintf("Unsupported or invalid request field for translation: %q", "function_call."+k))
			}
			var name string
			if err := json.Unmarshal(v, &name); err != nil || name == "" {
				return bad("'function_call.name' must be a non-empty string")
			}
		}
		return loss("no reviewed bridge mapping")
	case "functions":
		var arr []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			return bad("'functions' must contain objects")
		}
		for i, fn := range arr {
			prefix := fmt.Sprintf("'functions[%d]'", i)
			for k, v := range fn {
				switch k {
				case "name":
					var name string
					if err := json.Unmarshal(v, &name); err != nil || name == "" {
						return bad(prefix + ".name' must be a non-empty string")
					}
				case "description":
					var s string
					if err := json.Unmarshal(v, &s); err != nil {
						return bad(prefix + ".description' must be a string")
					}
				case "parameters":
					var obj map[string]json.RawMessage
					if err := json.Unmarshal(v, &obj); err != nil || obj == nil {
						return bad(prefix + ".parameters' must be an object")
					}
				default:
					return bad(fmt.Sprintf("Unsupported or invalid request field for translation: %q", fmt.Sprintf("functions[%d].%s", i, k)))
				}
			}
		}
		return loss("no reviewed bridge mapping")
	case "logit_bias":
		obj, rerr := mustObj()
		if rerr != nil {
			return rerr
		}
		for _, v := range obj {
			if _, rerr := jsonFinite(v, ""); rerr != nil {
				return bad("'logit_bias' values must be numbers")
			}
		}
		return loss("no reviewed bridge mapping")
	case "logprobs", "store":
		return mustBool()
	case "modalities":
		return mustStrArray()
	case "reasoning_effort", "verbosity", "prompt_cache_key", "prompt_cache_retention",
		"safety_identifier", "service_tier", "user":
		return mustStr(true)
	case "response_format":
		obj, rerr := mustObj()
		if rerr != nil {
			return rerr
		}
		var typ string
		rawT, ok := obj["type"]
		if !ok {
			return bad("'response_format.type' is required")
		}
		if err := json.Unmarshal(rawT, &typ); err != nil ||
			(typ != "text" && typ != "json_object" && typ != "json_schema") {
			return bad("'response_format.type' must be 'text', 'json_object' or 'json_schema'")
		}
		for k, v := range obj {
			switch k {
			case "type":
			case "json_schema":
				var schema map[string]json.RawMessage
				if err := json.Unmarshal(v, &schema); err != nil || schema == nil {
					return bad("'response_format.json_schema' must be an object")
				}
			default:
				return bad(fmt.Sprintf("Unsupported or invalid request field for translation: %q", "response_format."+k))
			}
		}
		return loss("no reviewed bridge mapping")
	case "seed", "top_logprobs":
		return mustInt()
	case "web_search_options":
		obj, rerr := mustObj()
		if rerr != nil {
			return rerr
		}
		for k, v := range obj {
			switch k {
			case "search_context_size":
				var s string
				if err := json.Unmarshal(v, &s); err != nil ||
					(s != "low" && s != "medium" && s != "high") {
					return bad("'web_search_options.search_context_size' must be 'low', 'medium' or 'high'")
				}
			case "user_location":
				var loc map[string]json.RawMessage
				if err := json.Unmarshal(v, &loc); err != nil || loc == nil {
					return bad("'web_search_options.user_location' must be an object")
				}
			default:
				return bad(fmt.Sprintf("Unsupported or invalid request field for translation: %q", "web_search_options."+k))
			}
		}
		return loss("no reviewed bridge mapping")
	default:
		lose(key, "no reviewed bridge mapping")
		return nil
	}
}

func validateThinking(raw json.RawMessage) *RouterError {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return &RouterError{Status: 400, Code: CodeInvalidGeneration,
			Msg: "Unsupported or invalid extra_body generation extension"}
	}
	for k, v := range obj {
		switch k {
		case "type":
			var s string
			if err := json.Unmarshal(v, &s); err != nil || s == "" {
				return &RouterError{Status: 400, Code: CodeInvalidGeneration,
					Msg: "Unsupported or invalid extra_body generation extension"}
			}
		case "budget_tokens":
			i, rerr := jsonInt(v, "Unsupported or invalid extra_body generation extension")
			if rerr != nil || i <= 0 {
				return &RouterError{Status: 400, Code: CodeInvalidGeneration,
					Msg: "Unsupported or invalid extra_body generation extension"}
			}
		default:
			return &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: "Unsupported or invalid extra_body generation extension"}
		}
	}
	return nil
}

// knownChatField is the closed universe of Chat request fields recognized by
// the Python router's generation contract. Fields here without a milestone-2
// bridge become diagnosed losses when well-formed; anything else is a
// validation error.
func knownChatField(key string) bool {
	switch key {
	case "messages", "audio", "frequency_penalty", "function_call", "functions",
		"logit_bias", "logprobs", "max_completion_tokens", "max_tokens",
		"modalities", "n", "parallel_tool_calls", "prediction",
		"presence_penalty", "reasoning_effort", "response_format", "seed",
		"stop", "store", "stream", "stream_options", "temperature", "tools",
		"tool_choice", "top_logprobs", "top_p", "verbosity",
		"web_search_options", "extra_body", "model",
		"prompt_cache_key", "prompt_cache_retention", "safety_identifier",
		"service_tier", "user":
		return true
	}
	return false
}

func decodeChatMessages(raw json.RawMessage, lose func(string, string, bool), lim Limits, dest chatDest) ([]Message, *RouterError) {
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: "'messages' must be an array"}
	}
	var out []Message
	for i, item := range arr {
		if item == nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'messages' must contain objects with string roles"}
		}
		m, rerr := decodeChatMessage(i, item, lose, lim, dest)
		if rerr != nil {
			return nil, rerr
		}
		out = append(out, *m)
	}
	return out, nil
}

func chatStringField(item map[string]json.RawMessage, key string) (string, bool, *RouterError) {
	raw, ok := item[key]
	if !ok || isNull(raw) {
		return "", false, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'messages.%s' must be a string", key)}
	}
	return s, true, nil
}

// chatMessageExtra admits the members clients send beside the ones the
// bridge translates. Most come from appending a response message to the
// history as received, where they are null or empty. known is false for a
// member the contract does not have.
func chatMessageExtra(path, key, role string, raw json.RawMessage, lose loseFunc) (known bool, rerr *RouterError) {
	switch key {
	case "cache_control":
		if !isNull(raw) {
			lose(path, "no reviewed bridge mapping", false)
		}
		return true, nil
	case "refusal":
		if role != "assistant" {
			return false, nil
		}
		var s string
		if !isNull(raw) && json.Unmarshal(raw, &s) != nil {
			return true, invalidContent("'%s' must be a string", path)
		}
		return true, nil // read as assistant text
	case "annotations", "audio":
		if role != "assistant" {
			return false, nil
		}
		if populated(raw) {
			lose(path, "output metadata has no equivalent on this destination", false)
		}
		return true, nil
	case "function_call":
		return role == "assistant" && isNull(raw), nil
	case "reasoning", "reasoning_content", "reasoning_text", "reasoning_details", "reasoning_signature", "reasoning_opaque":
		if role != "assistant" {
			return false, nil
		}
		if populated(raw) {
			lose(path, "earlier reasoning belongs to the model that produced it", false)
		}
		return true, nil
	}
	return false, nil
}

func decodeChatMessage(i int, item map[string]json.RawMessage, lose func(string, string, bool), lim Limits, dest chatDest) (*Message, *RouterError) {
	role, ok, rerr := chatStringField(item, "role")
	if rerr != nil {
		return nil, rerr
	}
	if !ok || strings.TrimSpace(role) == "" {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: "'messages' must contain objects with string roles"}
	}
	for key := range item {
		switch key {
		case "role", "content", "tool_calls", "tool_call_id", "name":
		default:
			if known, rerr := chatMessageExtra(fmt.Sprintf("messages[%d].%s", i, key), key, role, item[key], lose); rerr != nil {
				return nil, rerr
			} else if known {
				continue
			}
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: messages[%d].%s", i, key)}
		}
	}
	m := &Message{}
	switch role {
	case "system":
		m.Role = RoleSystem
	case "user":
		m.Role = RoleUser
	case "assistant":
		m.Role = RoleAssistant
	case "tool":
		m.Role = RoleTool
	case "developer":
		if dest == chatDestResponses {
			m.Role = RoleDeveloper
		} else {
			m.Role = RoleSystem
			lose(fmt.Sprintf("messages[%d].role", i), "target system instructions cannot preserve developer role precedence", true)
		}
	case "function":
		return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
			Msg: fmt.Sprintf("messages[%d].role %q requires a same-protocol route", i, role)}
	default:
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: "'messages' must contain objects with string roles"}
	}
	// name: an unmapped identity hint. Null means absent; a string becomes a
	// loss; any other type is malformed.
	if rawName, ok := item["name"]; ok && !isNull(rawName) {
		var s string
		if err := json.Unmarshal(rawName, &s); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'messages[%d].name' must be a string", i)}
		}
		lose(fmt.Sprintf("messages[%d].name", i), "no reviewed bridge mapping", false)
	}

	// content: string | array of blocks | null.
	if rawC, ok := item["content"]; ok && !isNull(rawC) {
		var s string
		if err := json.Unmarshal(rawC, &s); err == nil {
			if s != "" || m.Role == RoleUser || m.Role == RoleSystem || m.Role == RoleDeveloper {
				m.Texts = append(m.Texts, TextContent{Text: s})
			} else if m.Role == RoleAssistant && s != "" {
				m.Texts = append(m.Texts, TextContent{Text: s})
			}
		} else {
			var blocks []map[string]json.RawMessage
			if err := json.Unmarshal(rawC, &blocks); err != nil {
				return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: "'messages.content' must be a string, array or null"}
			}
			var content contentBuilder
			for bi, b := range blocks {
				if b == nil {
					return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
						Msg: "'messages.content' must contain content block objects"}
				}
				block, rerr := decodeChatContentBlock(i, bi, b, m.Role, lose, lim, dest)
				if rerr != nil {
					return nil, rerr
				}
				if block != nil {
					content.add(*block)
				}
			}
			m.Texts = append(m.Texts, content.texts()...)
			m.Blocks = content.media()
		}
	}

	if m.Role == RoleAssistant {
		// An answer that was refused is echoed with the text here.
		if refusal := memberString(item, "refusal"); refusal != "" {
			m.Texts = append(m.Texts, TextContent{Text: refusal})
		}
		if rawTC, ok := item["tool_calls"]; ok && !isNull(rawTC) {
			var calls []map[string]json.RawMessage
			if err := json.Unmarshal(rawTC, &calls); err != nil {
				return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
					Msg: "'messages.tool_calls' must be an array"}
			}
			for ci, c := range calls {
				if c == nil {
					return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
						Msg: fmt.Sprintf("'messages[%d].tool_calls[%d]' must be an object", i, ci)}
				}
				tc, rerr := decodeChatToolCallForDest(i, ci, c, lim, dest)
				if rerr != nil {
					return nil, rerr
				}
				m.ToolCalls = append(m.ToolCalls, *tc)
			}
		} else if _, ok := item["tool_calls"]; ok {
			// Explicit null: absent.
		}
	} else if rawTC, ok := item["tool_calls"]; ok && !isNull(rawTC) {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: "'messages.tool_calls' is only valid on assistant messages"}
	}

	if m.Role == RoleTool {
		id, ok, rerr := chatStringField(item, "tool_call_id")
		if rerr != nil {
			return nil, rerr
		}
		if !ok || id == "" {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'messages.tool_call_id' is required on tool messages"}
		}
		// Wrapped identities restore the provider identity so the
		// result pairs with the unwrapped assistant call; any other
		// value passes through untouched.
		if _, inner, isWrapped := unwrapGeminiSignatureID(id); isWrapped {
			id = inner
		}
		var content string
		for _, t := range m.Texts {
			content += t.Text
		}
		m.Results = append(m.Results, ToolResult{CallID: id, Content: content, Blocks: m.Blocks})
		m.Texts, m.Blocks = nil, nil
	}
	return m, nil
}

// decodeChatContentBlock decodes one content part. Media is carried on user
// and tool messages; elsewhere, and where the destination has no equivalent,
// it is a diagnosed loss and the result is nil.
func decodeChatContentBlock(mi, bi int, b map[string]json.RawMessage, role Role, lose loseFunc, lim Limits, dest chatDest) (*ContentBlock, *RouterError) {
	prefix := fmt.Sprintf("messages[%d].content[%d]", mi, bi)
	var typ string
	if raw, ok := b["type"]; ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &typ); err != nil {
			return nil, unknownContentField(prefix + ".type")
		}
	}
	for _, key := range []string{"cache_control", "prompt_cache_breakpoint"} {
		if raw, ok := b[key]; ok {
			if !isNull(raw) {
				if _, rerr := contentObject(prefix, b, key); rerr != nil {
					return nil, rerr
				}
				lose(prefix+"."+key, "no reviewed bridge mapping", false)
			}
			delete(b, key)
		}
	}
	if rerr := closedMembers(prefix, b, "type", "text", "image_url", "input_audio", "file", "refusal"); rerr != nil {
		return nil, rerr
	}
	switch typ {
	case "text":
		raw, ok := b["text"]
		if !ok || isNull(raw) {
			return nil, invalidContent("'messages.content' text blocks require a string 'text'")
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			// Structured text parts have no reviewed mapping: refuse.
			return nil, unknownContentField(prefix + ".text")
		}
		if s == "" && role != RoleUser {
			return nil, nil
		}
		b := textBlock(s)
		return &b, nil
	case "refusal":
		// Refusal text is assistant text; it has an exact representation.
		raw, ok := b["refusal"]
		var s string
		if !ok || isNull(raw) || json.Unmarshal(raw, &s) != nil {
			return nil, invalidContent("'messages.content' refusal blocks require a string 'refusal'")
		}
		if s == "" {
			return nil, nil
		}
		b := textBlock(s)
		return &b, nil
	case "image_url", "input_audio", "file":
		var block *ContentBlock
		var rerr *RouterError
		switch typ {
		case "image_url":
			block, rerr = decodeChatImage(prefix, b, lim)
		case "input_audio":
			block, rerr = decodeChatAudio(prefix, b, lim)
		default:
			block, rerr = decodeChatFile(prefix, b, lose, lim)
		}
		if rerr != nil {
			return nil, rerr
		}
		path := prefix + "." + typ
		if block == nil {
			lose(path, "media type has no established equivalent on this destination", false)
			return nil, nil
		}
		switch role {
		case RoleUser:
			return bridgeContentBlock(dest.content(), path, *block, lose), nil
		case RoleTool:
			return bridgeResultBlock(dest.content(), path, *block, lose), nil
		}
		lose(path, "only user and tool messages carry media on this destination", false)
		return nil, nil
	default:
		return nil, unknownContentField(prefix + ".type")
	}
}

// decodeChatImage reads an image_url part: a base64 data URL or a remote URL
// carried verbatim. A nil block is a well-formed but unlisted media type.
func decodeChatImage(prefix string, b map[string]json.RawMessage, lim Limits) (*ContentBlock, *RouterError) {
	if rerr := validateMediaBlock(prefix, b, "image_url", map[string]bool{"url": true, "detail": true}); rerr != nil {
		return nil, rerr
	}
	var ref, detail string
	if json.Unmarshal(b["image_url"], &ref) != nil {
		var obj struct {
			URL    string `json:"url"`
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(b["image_url"], &obj)
		ref, detail = obj.URL, obj.Detail
	}
	block, rerr := urlOrDataBlock(prefix+".image_url.url", ref, ContentKindImage, lim)
	if block != nil {
		block.Image.Detail = detail
	}
	return block, rerr
}

// decodeChatAudio reads an input_audio part.
func decodeChatAudio(prefix string, b map[string]json.RawMessage, lim Limits) (*ContentBlock, *RouterError) {
	if rerr := validateMediaBlock(prefix, b, "input_audio", map[string]bool{"data": true, "format": true}); rerr != nil {
		return nil, rerr
	}
	path := prefix + ".input_audio"
	var audio struct{ Data, Format string }
	if json.Unmarshal(b["input_audio"], &audio) != nil || audio.Data == "" {
		return nil, invalidContent("'%s' must be an object with data and format", path)
	}
	if audio.Format != "wav" && audio.Format != "mp3" {
		return nil, nil
	}
	return inlineBlock(path+".format", path+".data", "audio/"+audio.Format, audio.Data, lim)
}

// decodeChatFile reads a file part holding an inline PDF. A file_id names
// provider-held state no other provider can resolve.
func decodeChatFile(prefix string, b map[string]json.RawMessage, lose loseFunc, lim Limits) (*ContentBlock, *RouterError) {
	file, rerr := contentObject(prefix, b, "file")
	if rerr != nil {
		return nil, rerr
	}
	path := prefix + ".file"
	if rerr := closedMembers(path, file, "file_data", "file_id", "filename"); rerr != nil {
		return nil, rerr
	}
	return decodeOpenAIFile(path, file, lose, lim)
}

// decodeOpenAIFile reads the file members shared by Chat file and Responses
// input_file parts. A nil block is a well-formed but unlisted media type.
func decodeOpenAIFile(path string, file map[string]json.RawMessage, lose loseFunc, lim Limits) (*ContentBlock, *RouterError) {
	members := map[string]string{}
	for _, k := range []string{"file_data", "file_id", "file_url", "filename"} {
		s, rerr := optionalString(path, file, k)
		if rerr != nil {
			return nil, rerr
		}
		members[k] = s
	}
	if members["file_id"] != "" {
		return nil, unsupportedContent("'%s.file_id' refers to a file stored by the original provider and requires a same-protocol route", path)
	}
	if ref := members["file_url"]; ref != "" {
		if !isRemoteMediaURL(ref) {
			members["file_data"] = ref
		} else {
			return urlOrDataBlock(path+".file_url", ref, ContentKindFile, lim)
		}
	}
	data := members["file_data"]
	if data == "" {
		return nil, invalidContent("'%s' requires file data", path)
	}
	name := members["filename"]
	if !strings.HasPrefix(strings.ToLower(data), "data:") && strings.HasSuffix(strings.ToLower(name), ".pdf") {
		data = "data:" + pdfMIME + ";base64," + data
	}
	block, rerr := urlOrDataBlock(path+".file_data", data, ContentKindFile, lim)
	if rerr != nil || block == nil {
		return nil, rerr
	}
	nameDocument(path, "filename", name, block, lose)
	return block, nil
}

// validateMediaBlock checks a reviewed media wrapper: the member must be a
// string or an object of strings limited to the allowed keys.
func validateMediaBlock(prefix string, b map[string]json.RawMessage, member string, allowed map[string]bool) *RouterError {
	raw, ok := b[member]
	if !ok || isNull(raw) {
		return &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'%s' blocks require '%s'", prefix, member)}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'%s' blocks require '%s'", prefix, member)}
		}
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'%s' blocks require '%s'", prefix, member)}
	}
	for k, v := range obj {
		if !allowed[k] {
			return &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: %q", prefix+"."+member+"."+k)}
		}
		var vs string
		if err := json.Unmarshal(v, &vs); err != nil || vs == "" {
			return &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'%s' blocks require '%s'", prefix, member)}
		}
	}
	if _, ok := obj["url"]; allowed["url"] && !ok {
		if _, ok := obj["data"]; !ok {
			return &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'%s' blocks require '%s'", prefix, member)}
		}
	}
	return nil
}

func decodeChatToolCall(mi, ci int, c map[string]json.RawMessage, lim Limits) (*ToolCall, *RouterError) {
	prefix := fmt.Sprintf("messages[%d].tool_calls[%d]", mi, ci)
	for k := range c {
		switch k {
		case "id", "type", "function":
		default:
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: %q", prefix+"."+k)}
		}
	}
	var typ string
	if raw, ok := c["type"]; ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &typ); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: %q", prefix+".type")}
		}
	}
	if typ != "" && typ != "function" {
		return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
			Msg: fmt.Sprintf("Unsupported or invalid request field for translation: %q", prefix+".type")}
	}
	rawFn, ok := c["function"]
	if !ok || isNull(rawFn) {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'%s.function' is required", prefix)}
	}
	var fn map[string]json.RawMessage
	if err := json.Unmarshal(rawFn, &fn); err != nil {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'%s.function' must be an object", prefix)}
	}
	for k := range fn {
		switch k {
		case "name", "arguments":
		default:
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: %q", prefix+".function."+k)}
		}
	}
	var id string
	if rawID, ok := c["id"]; ok && !isNull(rawID) {
		if err := json.Unmarshal(rawID, &id); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'%s.id' must be a string", prefix)}
		}
	}
	if err := validateCallID(id, lim); err != nil {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'%s.id' %s", prefix, err.Error())}
	}
	// Router-minted wrapped identities (Gemini thought-signature
	// passback) restore the provider identity and the opaque signature;
	// any other value passes through untouched.
	sig := ""
	if s, inner, ok := unwrapGeminiSignatureID(id); ok {
		if err := validateCallID(inner, lim); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'%s.id' %s", prefix, err.Error())}
		}
		id, sig = inner, s
	}
	var name string
	if rawN, ok := fn["name"]; ok && !isNull(rawN) {
		_ = json.Unmarshal(rawN, &name)
	}
	if err := validateToolName(name); err != nil {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'%s.function.name' %s", prefix, err.Error())}
	}
	args, rerr := decodeToolArguments(prefix, fn["arguments"], lim)
	if rerr != nil {
		return nil, rerr
	}
	return &ToolCall{ID: id, Name: name, Arguments: args, Signature: sig}, nil
}

// decodeToolArguments validates a JSON-stringified tool argument value: it
// must decode to a JSON object (never a scalar or array) and is preserved
// as compact raw JSON without a float64 round-trip, so large integers and
// number literals survive exactly. Empty input means "no arguments".
func decodeToolArguments(prefix string, raw json.RawMessage, lim Limits) (json.RawMessage, *RouterError) {
	bad := &RouterError{Status: 400, Code: CodeInvalidRequest,
		Msg: fmt.Sprintf("'%s.function.arguments' must be a JSON string holding an object", prefix)}
	if len(raw) == 0 || isNull(raw) {
		return json.RawMessage("{}"), nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, bad
	}
	if strings.TrimSpace(s) == "" {
		return json.RawMessage("{}"), nil
	}
	if len(s) > lim.MaxArgsChars {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'%s.function.arguments' exceeds the size bound", prefix)}
	}
	trimmed := bytes.TrimSpace([]byte(s))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, bad
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(s)); err != nil {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'%s.function.arguments' must be valid JSON", prefix)}
	}
	return json.RawMessage(compact.Bytes()), nil
}

// validateToolName enforces the cross-dialect tool identity contract:
// Anthropic requires ^[A-Za-z0-9_-]{1,64}$, and the router must not invent
// identities that fail downstream.
func validateToolName(name string) error {
	if len(name) == 0 || len(name) > 64 {
		return fmt.Errorf("must be 1-64 characters")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return fmt.Errorf("must match [A-Za-z0-9_-]{1,64}")
		}
	}
	return nil
}

// validateCallID validates an opaque tool-call identity: any bounded
// nonempty string. Call IDs are client- or provider-minted opaque handles
// (the Chat completions contract requires a string id on every tool call
// and tool result; Gemini FunctionCall id is an optional string), so the
// tool-name grammar in validateToolName must never be imposed on them.
// The bound reuses the existing per-argument cap so identities stay
// inside framed budgets.
func validateCallID(id string, lim Limits) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("must be a nonempty string")
	}
	if len(id) > lim.MaxArgsChars {
		return fmt.Errorf("exceeds the size bound")
	}
	return nil
}

// decodeChatTool validates one Chat tool: an ordinary function, or a
// freeform custom tool that Responses carries natively and the other
// destinations emulate as a string-valued function.
func decodeChatTool(i int, item map[string]json.RawMessage, lim Limits) (*ToolDef, *RouterError) {
	if memberString(item, "type") == "custom" {
		for k := range item {
			if k != "type" && k != "custom" {
				return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
					Msg: fmt.Sprintf("Unsupported or invalid request field for translation: tools[%d].%s", i, k)}
			}
		}
		name, desc, format, rerr := parseChatCustomSpec(i, item, lim)
		if rerr != nil {
			return nil, rerr
		}
		return &ToolDef{Kind: ToolKindCustom, Name: name, Description: desc, Format: format}, nil
	}
	for k := range item {
		switch k {
		case "type", "function":
		default:
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: tools[%d].%s", i, k)}
		}
	}
	var typ string
	if raw, ok := item["type"]; ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &typ); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: tools[%d].type", i)}
		}
	}
	// Milestone 2 supports ordinary JSON-schema function tools only.
	// Anything else — custom tools, computer use, unknown types — has no
	// representation and is rejected specifically, in both modes.
	if typ != "" && typ != "function" {
		return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
			Msg: fmt.Sprintf("Tool type %q has no Chat bridge mapping; ordinary function tools only", typ)}
	}
	rawFn, ok := item["function"]
	if !ok || isNull(rawFn) {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'tools[%d].function' is required", i)}
	}
	var fn map[string]json.RawMessage
	if err := json.Unmarshal(rawFn, &fn); err != nil {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'tools[%d].function' must be an object", i)}
	}
	var name string
	if rawN, ok := fn["name"]; ok && !isNull(rawN) {
		_ = json.Unmarshal(rawN, &name)
	}
	if err := validateToolName(name); err != nil {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: fmt.Sprintf("'tools[%d].function.name' %s", i, err.Error())}
	}
	var desc string
	if rawD, ok := fn["description"]; ok && !isNull(rawD) {
		if err := json.Unmarshal(rawD, &desc); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'tools[%d].function.description' must be a string", i)}
		}
	}
	schema := json.RawMessage(`{"type":"object"}`)
	if rawP, ok := fn["parameters"]; ok && !isNull(rawP) {
		if len(rawP) > lim.MaxArgsChars {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'tools[%d].function.parameters' exceeds the size bound", i)}
		}
		var v any
		dec := json.NewDecoder(bytes.NewReader(rawP))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'tools[%d].function.parameters' must be valid JSON", i)}
		}
		if _, isObj := v.(map[string]any); !isObj {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'tools[%d].function.parameters' must be a JSON object", i)}
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, rawP); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'tools[%d].function.parameters' must be valid JSON", i)}
		}
		schema = append(json.RawMessage(nil), compact.Bytes()...)
	}
	for k := range fn {
		switch k {
		case "name", "description", "parameters", "strict":
		default:
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: tools[%d].function.%s", i, k)}
		}
	}
	var strict *bool
	if rawS, ok := fn["strict"]; ok && !isNull(rawS) {
		var b bool
		if err := json.Unmarshal(rawS, &b); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'tools[%d].function.strict' must be bool", i)}
		}
		strict = &b
	}
	return &ToolDef{Kind: ToolKindFunction, Name: name, Description: desc, Schema: schema, Strict: strict}, nil
}

func decodeChatToolChoice(raw json.RawMessage) (*ToolChoice, *RouterError) {
	return decodeChatToolChoiceForDest(raw, chatDestAnthropic)
}

// decodeChatToolChoiceForDest validates the tool_choice union with
// destination-aware custom support: every destination admits
// {"type":"custom","custom":{"name"}} exactly (Responses natively,
// Anthropic/Gemini as emulated functions); any other destination
// keeps the function-only contract for unknown shapes.
func decodeChatToolChoiceForDest(raw json.RawMessage, dest chatDest) (*ToolChoice, *RouterError) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "none":
			return &ToolChoice{Mode: "none"}, nil
		case "auto":
			return &ToolChoice{Mode: "auto"}, nil
		case "required":
			return &ToolChoice{Mode: "any"}, nil
		default:
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'tool_choice' must be 'none', 'auto', 'required' or a function reference"}
		}
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
			Msg: "'tool_choice' must be 'none', 'auto', 'required' or a function reference"}
	}
	for k := range obj {
		switch k {
		case "type", "function", "custom":
		default:
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: fmt.Sprintf("Unsupported or invalid request field for translation: %q", "tool_choice."+k)}
		}
	}
	var typ string
	if rawT, ok := obj["type"]; ok && !isNull(rawT) {
		_ = json.Unmarshal(rawT, &typ)
	}
	switch typ {
	case "function":
		if _, ok := obj["custom"]; ok && !isNull(obj["custom"]) {
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: "Unsupported or invalid request field for translation: \"tool_choice.type\""}
		}
		rawFn, ok := obj["function"]
		if !ok || isNull(rawFn) {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'tool_choice.function' must be an object"}
		}
		var fn map[string]json.RawMessage
		if err := json.Unmarshal(rawFn, &fn); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: "'tool_choice.function' must be an object"}
		}
		for k := range fn {
			if k != "name" {
				return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
					Msg: fmt.Sprintf("Unsupported or invalid request field for translation: %q", "tool_choice.function."+k)}
			}
		}
		var name string
		if rawN, ok := fn["name"]; ok && !isNull(rawN) {
			_ = json.Unmarshal(rawN, &name)
		}
		if err := validateToolName(name); err != nil {
			return nil, &RouterError{Status: 400, Code: CodeInvalidRequest,
				Msg: fmt.Sprintf("'tool_choice.function.name' %s", err.Error())}
		}
		return &ToolChoice{Mode: "specific", Name: name, Kind: ToolKindFunction}, nil
	case "custom":
		if _, ok := obj["function"]; ok && !isNull(obj["function"]) {
			return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
				Msg: "Unsupported or invalid request field for translation: \"tool_choice.type\""}
		}
		name, rerr := decodeChatCustomChoice(obj)
		if rerr != nil {
			return nil, rerr
		}
		return &ToolChoice{Mode: "specific", Name: name, Kind: ToolKindCustom}, nil
	default:
		return nil, &RouterError{Status: 400, Code: CodeInvalidGeneration,
			Msg: "Unsupported or invalid request field for translation: \"tool_choice.type\""}
	}
}

// decodeChatToolCallForDest validates one history tool call. Custom
// history is admitted on every destination (Responses natively,
// Anthropic/Gemini as emulated functions); the caller builds the
// emulated plan and records orphan losses.
func decodeChatToolCallForDest(mi, ci int, c map[string]json.RawMessage, lim Limits, dest chatDest) (*ToolCall, *RouterError) {
	var typ string
	if raw, ok := c["type"]; ok && !isNull(raw) {
		_ = json.Unmarshal(raw, &typ)
	}
	if typ == "custom" {
		return decodeChatCustomToolCall(mi, ci, c, lim)
	}
	return decodeChatToolCall(mi, ci, c, lim)
}
