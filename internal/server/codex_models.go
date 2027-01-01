// Model catalog for Codex CLI, which reads it from a provider's
// model_catalog_url. The shape is Codex's own ModelInfo, not OpenAI's
// /v1/models. Codex discards the whole catalog when one entry fails to
// decode, so every field its releases have required is always present.
package server

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/arhammahajan/router/internal/capability"
	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/provider"
	"github.com/arhammahajan/router/internal/router"
)

// codexInstructions is the system prompt Codex sends for these models. Codex
// requires one per entry and adds its own sandbox, approval, and AGENTS.md
// context, and each tool carries its own description.
const codexInstructions = `You are a coding agent running in the Codex CLI on the user's computer. Work with the user to complete their task.

- Keep going until the task is done. Use the tools to read files and run commands instead of guessing.
- Read the relevant code before you change it. Follow the style and conventions already in the project, and obey AGENTS.md files that apply to the files you touch.
- Prefer rg and rg --files for searching.
- Fix the root cause with the smallest change that solves the problem. Leave unrelated code alone.
- Never revert or overwrite changes you did not make unless the user asks. Do not commit or push unless asked.
- When tests or a build exist, run the ones that cover your change, and report failures honestly.
- Before a group of tool calls, say in one short sentence what you are about to do.
- Finish with a brief summary of what you changed and anything the user still needs to do. Refer to code as path:line.`

// codexRoute records how a route carries Codex requests.
type codexRoute struct {
	usable      bool // the route accepts what Codex always sends
	customTools bool // freeform tools such as apply_patch reach the model
}

// codexRouteFor checks the route's destination for Responses, the only
// protocol Codex speaks. Codex always sends client_metadata, include, and
// developer messages, which strict translation refuses.
func codexRouteFor(lm router.ListedModel) codexRoute {
	native := lm.Provider.ResolveDialect(config.DialectOpenAIResponses, lm.Model.Dialect) == config.DialectOpenAIResponses
	if !native {
		lossy := lm.Provider.IsLossy()
		return codexRoute{usable: lossy, customTools: lossy}
	}
	// Of the local servers, only Basalt is known to take freeform tools on its
	// own /v1/responses.
	return codexRoute{usable: true, customTools: lm.Source != "llama" || lm.Provider.Kind == provider.KindBasalt}
}

type codexEffort struct {
	Effort      string `json:"effort"`
	Description string `json:"description"`
}

type codexTruncation struct {
	Mode  string `json:"mode"`
	Limit int    `json:"limit"`
}

type codexModel struct {
	Slug                       string          `json:"slug"`
	DisplayName                string          `json:"display_name"`
	Description                string          `json:"description"`
	DefaultReasoningLevel      string          `json:"default_reasoning_level,omitempty"`
	SupportedReasoningLevels   []codexEffort   `json:"supported_reasoning_levels"`
	ShellType                  string          `json:"shell_type"`
	Visibility                 string          `json:"visibility"`
	SupportedInAPI             bool            `json:"supported_in_api"`
	Priority                   int             `json:"priority"`
	AvailabilityNux            *string         `json:"availability_nux"`
	Upgrade                    *string         `json:"upgrade"`
	BaseInstructions           string          `json:"base_instructions"`
	SupportsReasoningSummaries bool            `json:"supports_reasoning_summaries"`
	SupportsReasoningSummary   bool            `json:"supports_reasoning_summary_parameter"`
	SupportVerbosity           bool            `json:"support_verbosity"`
	DefaultVerbosity           *string         `json:"default_verbosity"`
	ApplyPatchToolType         *string         `json:"apply_patch_tool_type"`
	TruncationPolicy           codexTruncation `json:"truncation_policy"`
	SupportsParallelToolCalls  bool            `json:"supports_parallel_tool_calls"`
	ContextWindow              int64           `json:"context_window"`
	MaxContextWindow           int64           `json:"max_context_window"`
	ExperimentalSupportedTools []string        `json:"experimental_supported_tools"`
	InputModalities            []string        `json:"input_modalities"`
}

func codexModelFor(row listingRow, priority int) codexModel {
	caps := capability.ReasoningFor(row.contract)
	reports := func(path string, want bool) bool {
		v, ok := row.contract.Get(path)
		if !ok {
			return false
		}
		b, ok := v.Bool()
		return ok && b == want
	}
	limit := func(path string) int64 {
		if v, ok := row.contract.Get(path); ok {
			if n, ok := v.Int(); ok && n > 0 {
				return n
			}
		}
		return 0
	}

	m := codexModel{
		Slug:                       row.name,
		DisplayName:                row.display,
		Description:                fmt.Sprintf("%s via %s", row.name, row.providerName),
		SupportedReasoningLevels:   []codexEffort{},
		ShellType:                  "shell_command",
		Visibility:                 "list",
		SupportedInAPI:             true,
		Priority:                   priority,
		BaseInstructions:           codexInstructions,
		TruncationPolicy:           codexTruncation{Mode: "tokens", Limit: 10000},
		SupportsParallelToolCalls:  !reports("tools.parallel", false),
		ExperimentalSupportedTools: []string{},
		InputModalities:            []string{"text"},
	}
	// Hidden models stay in the catalog so that naming one with --model still
	// finds its limits.
	if !row.codex.usable || reports("tools.supported", false) ||
		!isTextGenerationModel(row.contract) || notForChat(row.name) {
		m.Visibility = "hide"
	}
	if row.codex.customTools {
		freeform := "freeform"
		m.ApplyPatchToolType = &freeform
	}
	if reports("modalities.input.image", true) {
		m.InputModalities = append(m.InputModalities, "image")
	}

	// Codex compacts against context_window, so a smaller input limit wins.
	m.ContextWindow = 128000
	if n := limit("limits.context_window"); n > 0 {
		m.ContextWindow = n
	}
	if n := limit("limits.max_input_tokens"); n > 0 && n < m.ContextWindow {
		m.ContextWindow = n
	}
	m.MaxContextWindow = m.ContextWindow

	reasons := caps.Supported == nil || *caps.Supported ||
		(caps.EffortSupported != nil && *caps.EffortSupported)
	m.SupportsReasoningSummaries, m.SupportsReasoningSummary = reasons, reasons
	if efforts := codeAssistEffortVariants(caps); reasons && len(efforts) > 0 {
		for _, e := range efforts {
			m.SupportedReasoningLevels = append(m.SupportedReasoningLevels,
				codexEffort{Effort: e.level, Description: e.label + " reasoning effort"})
		}
		// Codex reads a missing default as "none", which many routes refuse.
		m.DefaultReasoningLevel = defaultEffort(efforts, caps)
	}
	return m
}

// handleCodexModels serves GET /codex/models and /v1/codex/models.
// Headers-only auth, like the other non-Gemini lists.
func (s *Server) handleCodexModels(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		s.writeChatError(w, protocol.RouterError{Status: 401, Code: protocol.CodeUnauthorized, Msg: "Invalid API key"})
		return
	}
	rows, _ := s.buildListing()
	labels := make(map[string]int, len(rows))
	for _, row := range rows {
		labels[row.display]++
	}
	models := make([]codexModel, 0, len(rows))
	for i, row := range rows {
		if labels[row.display] > 1 {
			row.display = row.name
		}
		models = append(models, codexModelFor(row, i))
	}
	body, _ := json.Marshal(map[string]any{"models": models})
	s.writeJSON(w, 200, body)
}
