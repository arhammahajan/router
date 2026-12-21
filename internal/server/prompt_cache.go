package server

import (
	"context"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
)

// promptCacheOptions builds protocol prompt-cache options for one translated
// route from the resolved provider/route settings and pinned LiteLLM metadata.
// Native passthrough paths never call this helper.
func promptCacheOptions(p *config.Provider, model *config.Model, snap *router.Snapshot) protocol.PromptCacheOptions {
	if !model.EffectivePromptCacheHints(p) {
		return protocol.PromptCacheOptions{}
	}
	caps := snap.PromptCacheCapabilities(model)
	provName := ""
	if p != nil {
		provName = p.Name
	}
	upstreamModel := ""
	if model != nil {
		upstreamModel = model.Upstream
	}
	return protocol.PromptCacheOptions{
		Enabled:          true,
		Provider:         provName,
		UpstreamModel:    upstreamModel,
		KnownUnsupported: caps.KnownUnsupported(),
		MinTokens:        caps.MinTokens,
	}
}

// observePromptCacheHint attaches the closed metadata-only hint kind applied on
// a translated route to the active telemetry probe (never prompt text or keys).
func observePromptCacheHint(ctx context.Context, kind protocol.PromptCacheHintKind) {
	if kind == protocol.PromptCacheHintNone {
		return
	}
	if probe := telemetry.ProbeFromContext(ctx); probe != nil {
		probe.SetPromptCacheHint(string(kind))
	}
}

// applyOpenAIPromptCacheKey applies prompt_cache_key precedence on translated
// OpenAI Chat and Responses routes:
//
//	client key > session-derived key > deterministic prefix-hash key.
//
// Native passthrough routes never call this helper.
func applyOpenAIPromptCacheKey(ctx context.Context, gen *protocol.Generation, p *config.Provider, model *config.Model, sess router.Session, snap *router.Snapshot) {
	applySessionPromptCacheKey(gen, p, sess)
	kind := protocol.ApplyOpenAIPromptCacheHint(gen, promptCacheOptions(p, model, snap))
	observePromptCacheHint(ctx, kind)
}
