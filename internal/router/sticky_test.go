package router

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

func TestStickyStorePinExpireAndEvict(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	store := NewStickyStore(2, func() time.Time { return now })

	store.Pin("route-a", "s1", "target-1", 10*time.Second)
	store.Pin("route-a", "s2", "target-2", 30*time.Second)

	if got, ok := store.Get("route-a", "s1"); !ok || got != "target-1" {
		t.Fatalf("Get(s1) = (%q, %v), want (target-1, true)", got, ok)
	}

	// Capacity is 2; inserting s3 must evict s1 (expiring soonest at +10s).
	store.Pin("route-a", "s3", "target-3", 20*time.Second)
	if store.Len() != 2 {
		t.Fatalf("Len() = %d, want 2", store.Len())
	}
	if _, ok := store.Get("route-a", "s1"); ok {
		t.Fatalf("expected s1 to be evicted as soonest-expiring")
	}
	if got, ok := store.Get("route-a", "s2"); !ok || got != "target-2" {
		t.Fatalf("Get(s2) = (%q, %v), want (target-2, true)", got, ok)
	}
	if got, ok := store.Get("route-a", "s3"); !ok || got != "target-3" {
		t.Fatalf("Get(s3) = (%q, %v), want (target-3, true)", got, ok)
	}

	// Advance past s3's expiry (+20s) but before s2's (+30s).
	now = now.Add(25 * time.Second)
	if _, ok := store.Get("route-a", "s3"); ok {
		t.Fatalf("expected s3 to be expired")
	}
	if got, ok := store.Get("route-a", "s2"); !ok || got != "target-2" {
		t.Fatalf("expected s2 to remain valid, got (%q, %v)", got, ok)
	}

	// Refreshing s2 moves its target and extends its expiry.
	store.Pin("route-a", "s2", "target-2b", 60*time.Second)
	now = now.Add(30 * time.Second)
	if got, ok := store.Get("route-a", "s2"); !ok || got != "target-2b" {
		t.Fatalf("expected refreshed s2 = target-2b, got (%q, %v)", got, ok)
	}

	store.Delete("route-a", "s2")
	if _, ok := store.Get("route-a", "s2"); ok {
		t.Fatalf("expected deleted s2 to be absent")
	}
}

func TestStickyStoreConcurrent(t *testing.T) {
	store := NewStickyStore(64, nil)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				sess := fmt.Sprintf("sess-%d-%d", id, i%20)
				store.Pin("route-a", sess, fmt.Sprintf("t-%d", i%3), time.Minute)
				_, _ = store.Get("route-a", sess)
			}
		}(g)
	}
	wg.Wait()
	if store.Len() > 64 {
		t.Fatalf("Len() = %d exceeded capacity 64", store.Len())
	}
}

func TestStickySessionIDExtraction(t *testing.T) {
	hdr := http.Header{}
	hdr.Set("X-Session-Id", "sess-abc")
	hdr.Set("X-Claude-Code-Session-Id", "claude-123")
	if got := StickySessionID(nil, hdr, nil, NoCompatFallback()); got != "claude-123" {
		t.Fatalf("default precedence = %q, want claude-123", got)
	}

	// Connection-nominated header is ignored.
	hdr2 := hdr.Clone()
	hdr2.Set("Connection", "X-Claude-Code-Session-Id")
	if got := StickySessionID(nil, hdr2, nil, NoCompatFallback()); got != "sess-abc" {
		t.Fatalf("nominated skip = %q, want sess-abc", got)
	}

	// Provider destination header wins first when configured.
	p := &config.Provider{SessionHeader: "x-custom-session"}
	hdr3 := hdr.Clone()
	hdr3.Set("X-Custom-Session", "custom-999")
	if got := StickySessionID(p, hdr3, nil, NoCompatFallback()); got != "custom-999" {
		t.Fatalf("provider destination = %q, want custom-999", got)
	}

	// Body prompt_cache_key fallback.
	if got := StickySessionID(nil, http.Header{}, []byte(`{"prompt_cache_key":"pck-42"}`), NoCompatFallback()); got != "pck-42" {
		t.Fatalf("body prompt_cache_key = %q, want pck-42", got)
	}
}
