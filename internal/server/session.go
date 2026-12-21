package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
	"github.com/arhammahajan/router/internal/router"
	"github.com/arhammahajan/router/internal/telemetry"
)

// prepareSession is the single shared affinity prep for all sixteen
// generation paths (four native, twelve bridged). It selects the
// request-scoped identity and, on translated routes with an enabled
// prompt_cache_key fallback, consumes that top-level body field before
// protocol validation. Native bodies pass through byte-identical. fb is
// the final typed Gemini compat fallback, selected only when no earlier
// candidate won.
//
// translated must reflect the dispatched mode (mode != "native"). The
// caller renders rerr in its ingress envelope; no upstream I/O has happened
// when rerr is non-nil. Token counting never calls this: counting is not
// generation and keeps its current behavior.
func prepareSession(p *config.Provider, hdr http.Header, body []byte, translated bool, fb router.CompatFallback) (router.Session, []byte, *protocol.RouterError) {
	return router.PrepareSession(p, hdr, body, translated, fb)
}

// observeSession records the hashed, domain-separated telemetry session key
// and closed session-source enum on the active RequestProbe when telemetry
// session recording is enabled. Raw session IDs are hashed immediately and
// never enter RequestProbe or SQLite.
func (s *Server) observeSession(ctx context.Context, providerName string, sess router.Session) {
	if s == nil || s.tel == nil || !sess.Has || sess.ID == "" {
		return
	}
	if s.cfg != nil && s.cfg.Telemetry != nil && !s.cfg.Telemetry.ShouldRecordSessions() {
		return
	}
	if probe := telemetry.ProbeFromContext(ctx); probe != nil {
		probe.SetSession(telemetry.SessionKey(providerName, sess.ID), string(sess.Source))
	}
}

// chatCompatInjectedSession returns the bearer-compat token injected into
// compatHdr as x-session-id by router.PrepareChatCompat when origHdr had no
// x-session-id header of its own. Used only to classify telemetry
// session_source as "bearer_compat" instead of "header_native".
func chatCompatInjectedSession(origHdr, compatHdr http.Header) string {
	if compatHdr == nil || len(compatHdr) == 0 {
		return ""
	}
	for k := range origHdr {
		if strings.EqualFold(k, "x-session-id") {
			return ""
		}
	}
	return compatHdr.Get("x-session-id")
}

func applyChatCompatSessionSource(sess router.Session, injectedToken string) router.Session {
	if sess.Has && injectedToken != "" && sess.ID == injectedToken &&
		(sess.Source == router.SessionSourceHeaderNative || sess.Source == router.SessionSourceHeaderDest) {
		sess.Source = router.SessionSourceBearerCompat
	}
	return sess
}

// applySessionPromptCacheKey populates gen.PromptCacheKey from the selected
// session identity on translated OpenAI Chat and Responses requests when
// p.SessionBodyPromptCacheKey is enabled. An existing non-empty client
// prompt_cache_key always wins. Native routes never call this helper.
func applySessionPromptCacheKey(gen *protocol.Generation, p *config.Provider, sess router.Session) {
	if gen == nil || strings.TrimSpace(gen.PromptCacheKey) != "" {
		return
	}
	if key := router.SessionPromptCacheKey(p, sess); key != "" {
		gen.PromptCacheKey = key
	}
}
