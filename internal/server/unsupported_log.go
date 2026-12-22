package server

import (
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/telemetry"
)

const (
	unsupportedLogInterval = time.Minute
	unsupportedLogMaxKeys  = 256
	maxUnsupportedPathSegs = 8
	maxUnsupportedPathLen  = 128
	maxUnsupportedClient   = 48
)

var allowedUnsupportedMethods = map[string]bool{
	http.MethodGet:     true,
	http.MethodHead:    true,
	http.MethodPost:    true,
	http.MethodPut:     true,
	http.MethodPatch:   true,
	http.MethodDelete:  true,
	http.MethodOptions: true,
	http.MethodConnect: true,
	http.MethodTrace:   true,
}

var allowedUnsupportedPathSegments = map[string]bool{
	"v1":             true,
	"v1beta":         true,
	"responses":      true,
	"messages":       true,
	"compact":        true,
	"input_tokens":   true,
	"input_items":    true,
	"cancel":         true,
	"batches":        true,
	"count_tokens":   true,
	"chat":           true,
	"completions":    true,
	"embeddings":     true,
	"images":         true,
	"generations":    true,
	"edits":          true,
	"audio":          true,
	"speech":         true,
	"transcriptions": true,
	"translations":   true,
	"files":          true,
	"moderations":    true,
	"fine_tuning":    true,
	"jobs":           true,
	"conversations":  true,
	"items":          true,
	"assistants":     true,
	"threads":        true,
	"runs":           true,
	"vector_stores":  true,
	"realtime":       true,
	"models":         true,
	"tunedModels":    true,
	"cachedContents": true,
	"interactions":   true,
	"rerank":         true, "reranking": true, "variations": true,
	"uploads": true, "upload": true, "download": true, "videos": true,
	"containers": true, "evals": true, "skills": true, "sessions": true,
	"client_secrets": true, "calls": true, "transcription_sessions": true,
	"operations": true, "fileSearchStores": true, "ws": true,
	"v1beta1": true, "projects": true, "locations": true, "publishers": true,
	"google": true, "anthropic": true,
}

type unsupportedEndpointKey struct {
	method string
	path   string
	status int
	client string
}

type unsupportedEndpointEntry struct {
	lastLogged time.Time
	suppressed int
}

// unsupportedEndpointLimiter rate-limits repeated unsupported_endpoint journal
// lines per (method, path, status, client) key with strictly bounded memory,
// no background goroutines, and an injectable clock.
type unsupportedEndpointLimiter struct {
	mu       sync.Mutex
	now      func() time.Time
	interval time.Duration
	maxKeys  int
	entries  map[unsupportedEndpointKey]unsupportedEndpointEntry

	overflowLastLogged time.Time
	overflowSuppressed int
}

var defaultUnsupportedLogLimiter = newUnsupportedEndpointLimiter(nil, 0, 0)

func newUnsupportedEndpointLimiter(now func() time.Time, interval time.Duration, maxKeys int) *unsupportedEndpointLimiter {
	if now == nil {
		now = time.Now
	}
	if interval <= 0 {
		interval = unsupportedLogInterval
	}
	if maxKeys <= 0 {
		maxKeys = unsupportedLogMaxKeys
	}
	return &unsupportedEndpointLimiter{
		now:      now,
		interval: interval,
		maxKeys:  maxKeys,
		entries:  make(map[unsupportedEndpointKey]unsupportedEndpointEntry),
	}
}

func (l *unsupportedEndpointLimiter) allow(key unsupportedEndpointKey) (emit bool, repeated int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	if l.entries == nil {
		l.entries = make(map[unsupportedEndpointKey]unsupportedEndpointEntry)
	}
	if e, ok := l.entries[key]; ok {
		if now.Sub(e.lastLogged) < l.interval {
			e.suppressed++
			l.entries[key] = e
			return false, 0
		}
		repeated = e.suppressed
		e.lastLogged = now
		e.suppressed = 0
		l.entries[key] = e
		return true, repeated
	}
	if len(l.entries) >= l.maxKeys {
		for k, v := range l.entries {
			if now.Sub(v.lastLogged) >= l.interval {
				delete(l.entries, k)
			}
		}
	}
	if len(l.entries) >= l.maxKeys {
		// All slots are active in the current window: coalesce extra distinct
		// keys into one overflow bucket so memory stays capped and logs cannot
		// flood under high-cardinality requests.
		if !l.overflowLastLogged.IsZero() && now.Sub(l.overflowLastLogged) < l.interval {
			l.overflowSuppressed++
			return false, 0
		}
		repeated = l.overflowSuppressed
		l.overflowLastLogged = now
		l.overflowSuppressed = 0
		return true, repeated
	}
	l.entries[key] = unsupportedEndpointEntry{lastLogged: now}
	return true, 0
}

func normalizeUnsupportedMethod(method string) string {
	if allowedUnsupportedMethods[method] {
		return method
	}
	return "OTHER"
}

func isAllowedGeminiMethod(method string) bool {
	if _, relayed := geminiModelMethods[method]; relayed {
		return true
	}
	switch method {
	case "generateContent", "streamGenerateContent", "countTokens", "bidiGenerateContent":
		return true
	}
	return false
}

// normalizeUnsupportedPath builds a safe, bounded path representation from
// r.URL.EscapedPath(). Splitting before decoding keeps encoded slashes (%2F)
// and newlines (%0A) inside a single segment, and only allowlisted API words
// (and Gemini :method suffixes) are emitted verbatim.
func normalizeUnsupportedPath(escapedPath string) string {
	if escapedPath == "" || escapedPath == "/" {
		return "/"
	}
	hasTrailingSlash := strings.HasSuffix(escapedPath, "/")
	rawParts := strings.Split(escapedPath, "/")
	var nonEmpty []string
	for _, part := range rawParts {
		if part != "" {
			nonEmpty = append(nonEmpty, part)
		}
	}
	if len(nonEmpty) == 0 {
		return "/"
	}

	isGeminiResource := false
	for _, part := range nonEmpty[:len(nonEmpty)-1] {
		if part == "models" || part == "tunedModels" {
			isGeminiResource = true
			break
		}
	}

	var b strings.Builder
	truncated := false
	limit := len(nonEmpty)
	if limit > maxUnsupportedPathSegs {
		limit = maxUnsupportedPathSegs
		truncated = true
	}

	for i := 0; i < limit; i++ {
		var seg string
		switch {
		case nonEmpty[0] == "ca" && i == 0:
			seg = "ca"
		case nonEmpty[0] == "ca" && i == 1:
			// Never log a /ca/{key} segment, even if it matches an allowlisted word.
			seg = "{id}"
		case (i == 0 || (nonEmpty[0] == "ca" && i == 2)) && strings.HasPrefix(nonEmpty[i], "v1internal:"):
			method := nonEmpty[i][len("v1internal:"):]
			if isAllowedGeminiMethod(method) {
				seg = "v1internal:" + method
			} else {
				seg = "v1internal:{id}"
			}
		default:
			seg = normalizeUnsupportedSegment(nonEmpty[i], isGeminiResource && i == len(nonEmpty)-1)
		}
		// Reserve space for "/..." when more segments remain or we might truncate.
		need := 1 + len(seg)
		maxLen := maxUnsupportedPathLen
		if truncated || i < len(nonEmpty)-1 {
			maxLen -= 4
		}
		if b.Len()+need > maxLen {
			truncated = true
			break
		}
		b.WriteByte('/')
		b.WriteString(seg)
	}

	if truncated {
		if b.Len()+4 <= maxUnsupportedPathLen {
			b.WriteString("/...")
		}
	} else if hasTrailingSlash && b.Len()+1 <= maxUnsupportedPathLen {
		b.WriteByte('/')
	}

	if b.Len() == 0 {
		return "/"
	}
	out := b.String()
	if len(out) > maxUnsupportedPathLen {
		out = out[:maxUnsupportedPathLen]
	}
	return out
}

func normalizeUnsupportedSegment(seg string, allowGeminiMethod bool) string {
	if allowGeminiMethod {
		if idx := strings.LastIndex(seg, ":"); idx > 0 && idx < len(seg)-1 {
			base := seg[:idx]
			method := seg[idx+1:]
			normBase := "{id}"
			if allowedUnsupportedPathSegments[base] {
				normBase = base
			}
			if isAllowedGeminiMethod(method) {
				return normBase + ":" + method
			}
			return normBase + ":{id}"
		}
	}
	if allowedUnsupportedPathSegments[seg] {
		return seg
	}
	return "{id}"
}

func normalizeUnsupportedClient(ua string) string {
	client := telemetry.SanitizeClientName(ua)
	if len(client) > maxUnsupportedClient {
		client = client[:maxUnsupportedClient]
	}
	return client
}

func (s *Server) logUnsupportedEndpoint(r *http.Request, status int) {
	if r == nil {
		return
	}
	escapedPath := "/"
	if r.URL != nil {
		escapedPath = r.URL.EscapedPath()
	}
	key := unsupportedEndpointKey{
		method: normalizeUnsupportedMethod(r.Method),
		path:   normalizeUnsupportedPath(escapedPath),
		status: status,
		client: normalizeUnsupportedClient(r.Header.Get("User-Agent")),
	}
	limiter := defaultUnsupportedLogLimiter
	if s != nil && s.unsupportedLog != nil {
		limiter = s.unsupportedLog
	}
	emit, repeated := limiter.allow(key)
	if !emit {
		return
	}
	if repeated > 0 {
		log.Printf("unsupported_endpoint method=%s path=%s status=%d client=%q repeated=%d",
			key.method, key.path, key.status, key.client, repeated)
		return
	}
	log.Printf("unsupported_endpoint method=%s path=%s status=%d client=%q",
		key.method, key.path, key.status, key.client)
}
