package router

import (
	"container/heap"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

// DefaultMaxStickySessions caps the in-memory sticky pin map so untrusted
// session headers can never cause unbounded memory growth. When at capacity,
// expired pins are pruned first and then the entry expiring soonest is evicted.
const DefaultMaxStickySessions = 10000

type stickyKey struct {
	route   string
	session string
}

type stickyEntry struct {
	key     stickyKey
	target  string
	expires time.Time
	index   int // position in the expiry min-heap
}

type stickyHeap []*stickyEntry

func (h stickyHeap) Len() int           { return len(h) }
func (h stickyHeap) Less(i, j int) bool { return h[i].expires.Before(h[j].expires) }
func (h stickyHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *stickyHeap) Push(x any) {
	e := x.(*stickyEntry)
	e.index = len(*h)
	*h = append(*h, e)
}
func (h *stickyHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.index = -1
	*h = old[:n-1]
	return e
}

// StickyStore remembers which target route last succeeded for a given
// (route, session) pair for a bounded TTL inside a bounded in-memory map.
// It is safe for concurrent use.
type StickyStore struct {
	mu       sync.Mutex
	entries  map[stickyKey]*stickyEntry
	expiries stickyHeap
	capacity int
	now      func() time.Time
}

// NewStickyStore builds a bounded StickyStore. If capacity <= 0,
// DefaultMaxStickySessions is used. If now is nil, time.Now is used.
func NewStickyStore(capacity int, now func() time.Time) *StickyStore {
	if capacity <= 0 {
		capacity = DefaultMaxStickySessions
	}
	if now == nil {
		now = time.Now
	}
	return &StickyStore{
		entries:  make(map[stickyKey]*stickyEntry),
		capacity: capacity,
		now:      now,
	}
}

// Get returns the pinned target route for (route, session) if present and not
// expired. Expired entries are removed lazily.
func (s *StickyStore) Get(route, session string) (string, bool) {
	if s == nil || route == "" || session == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := stickyKey{route: route, session: session}
	e, ok := s.entries[key]
	if !ok {
		return "", false
	}
	now := s.now()
	if !e.expires.After(now) {
		s.removeLocked(e)
		return "", false
	}
	return e.target, true
}

// Pin records (or refreshes) the sticky target for (route, session) with ttl.
// Non-positive ttl or empty arguments are no-ops.
func (s *StickyStore) Pin(route, session, target string, ttl time.Duration) {
	if s == nil || route == "" || session == "" || target == "" || ttl <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	expires := now.Add(ttl)
	key := stickyKey{route: route, session: session}
	if existing, ok := s.entries[key]; ok {
		existing.target = target
		existing.expires = expires
		heap.Fix(&s.expiries, existing.index)
		return
	}
	s.pruneExpiredLocked(now)
	for len(s.entries) >= s.capacity && len(s.expiries) > 0 {
		soonest := heap.Pop(&s.expiries).(*stickyEntry)
		delete(s.entries, soonest.key)
	}
	e := &stickyEntry{
		key:     key,
		target:  target,
		expires: expires,
	}
	s.entries[key] = e
	heap.Push(&s.expiries, e)
}

// Delete removes any pin for (route, session).
func (s *StickyStore) Delete(route, session string) {
	if s == nil || route == "" || session == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[stickyKey{route: route, session: session}]; ok {
		s.removeLocked(e)
	}
}

// Len returns the number of entries currently held (for tests/diagnostics).
func (s *StickyStore) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

func (s *StickyStore) removeLocked(e *stickyEntry) {
	delete(s.entries, e.key)
	if e.index >= 0 && e.index < len(s.expiries) {
		heap.Remove(&s.expiries, e.index)
	}
}

func (s *StickyStore) pruneExpiredLocked(now time.Time) {
	for len(s.expiries) > 0 && !s.expiries[0].expires.After(now) {
		e := heap.Pop(&s.expiries).(*stickyEntry)
		delete(s.entries, e.key)
	}
}

// StickySession extracts a best-effort validated session identity and its
// closed source classification from the request for sticky fallback routing
// and telemetry attribution. It never mutates the body and never rejects the
// request (per-target PrepareSession remains authoritative for provider
// affinity validation and rejection).
//
// Precedence mirrors PrepareSession:
//  1. primaryProv.SessionHeader (if configured)
//  2. primaryProv.SessionSourceHeaders (if primaryProv configures session_header),
//     otherwise defaultNativeSourceOrder
//  3. top-level body prompt_cache_key (when primaryProv.SessionPromptCacheKey is
//     true, or when primaryProv has no session_header policy and prompt_cache_key
//     is a valid session string)
//  4. compat fallback fb (Gemini bearer_session_compat), if present
func StickySession(primaryProv *config.Provider, hdr http.Header, body []byte, fb CompatFallback) Session {
	nominated := connectionNominated(hdr)
	var names []string
	seen := map[string]bool{}
	add := func(n string) {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" || seen[n] {
			return
		}
		seen[n] = true
		names = append(names, n)
	}
	useBodyPCK := false
	destHeader := ""
	if primaryProv != nil && primaryProv.SessionHeader != "" {
		destHeader = strings.ToLower(strings.TrimSpace(primaryProv.SessionHeader))
		add(destHeader)
		sources := primaryProv.SessionSourceHeaders
		if sources == nil {
			sources = defaultNativeSourceOrder[:]
		}
		for _, s := range sources {
			add(s)
		}
		useBodyPCK = primaryProv.SessionPromptCacheKey
	} else {
		for _, s := range defaultNativeSourceOrder {
			add(s)
		}
		useBodyPCK = true
	}
	for _, name := range names {
		if nominated[name] {
			continue
		}
		values := headerValues(hdr, name)
		if len(values) != 1 {
			continue
		}
		if validSessionValue(values[0]) {
			src := SessionSourceHeaderNative
			if destHeader != "" && name == destHeader {
				src = SessionSourceHeaderDest
			}
			return Session{ID: values[0], Has: true, Source: src}
		}
	}
	if useBodyPCK {
		if raw, ok := promptCacheKey(body); ok {
			var s string
			if json.Unmarshal(raw, &s) == nil && validSessionValue(s) {
				return Session{ID: s, Has: true, Source: SessionSourceBodyPromptCacheKey}
			}
		}
	}
	if fb.Has && validSessionValue(fb.ID) {
		return Session{ID: fb.ID, Has: true, Source: SessionSourceBearerCompat}
	}
	return Session{}
}

// StickySessionID returns the validated session identity selected by
// StickySession, or "" when none was found.
func StickySessionID(primaryProv *config.Provider, hdr http.Header, body []byte, fb CompatFallback) string {
	return StickySession(primaryProv, hdr, body, fb).ID
}
