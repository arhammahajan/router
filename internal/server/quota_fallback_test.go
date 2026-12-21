package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/telemetry"
)

func f64p(v float64) *float64 { return &v }
func i64p(v int64) *int64     { return &v }

func TestQuotaSelectorOrdersTargetsAndSkipsExhausted(t *testing.T) {
	var hitsA, hitsB, hitsC atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m-a", "from-a")))
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m-b", "from-b")))
	}))
	defer srvB.Close()

	srvC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsC.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m-c", "from-c")))
	}))
	defer srvC.Close()

	dbPath := filepath.Join(t.TempDir(), "quota.db")
	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[telemetry]
db_path = %q

[providers.pa]
dialect = "openai-chat"
base_url = %q
api_key = "ka"

[providers.pb]
dialect = "openai-chat"
base_url = %q
api_key = "kb"

[providers.pc]
dialect = "openai-chat"
base_url = %q
api_key = "kc"

[[models]]
name = "route-a"
provider = "pa"
model = "m-a"
fallbacks = ["route-b", "route-c"]
fallback_strategy = "quota"

[[models]]
name = "route-b"
provider = "pb"
model = "m-b"

[[models]]
name = "route-c"
provider = "pc"
model = "m-c"
`, dbPath, srvA.URL+"/v1", srvB.URL+"/v1", srvC.URL+"/v1"))

	srv := New(cfg)
	defer srv.CloseTelemetry(context.Background())

	now := time.Now().UTC()
	in1h := now.Add(1 * time.Hour).UnixMilli()
	in5h := now.Add(5 * time.Hour).UnixMilli()

	// pa: 50% in 5h (score ~0.100)
	// pb: 80% in 1h (score ~0.800 -> highest!)
	// pc: 0% in 1h (zero_headroom -> skipped!)
	qs := telemetry.NewStaticQuotaSource(
		telemetry.TargetSnapshot{TargetID: "pa", Provider: "pa", Status: "healthy", WindowKind: "5h", RemainingPct: f64p(50), ResetAt: i64p(in5h)},
		telemetry.TargetSnapshot{TargetID: "pb", Provider: "pb", Status: "healthy", WindowKind: "5h", RemainingPct: f64p(80), ResetAt: i64p(in1h)},
		telemetry.TargetSnapshot{TargetID: "pc", Provider: "pc", Status: "warning", WindowKind: "5h", RemainingPct: f64p(0), ResetAt: i64p(in1h)},
	)
	srv.SetQuotaSource(qs)

	rec := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"route-a","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "from-b") {
		t.Fatalf("expected route-b to win by quota score, got %d %s", rec.Code, rec.Body.String())
	}
	if hitsA.Load() != 0 || hitsB.Load() != 1 || hitsC.Load() != 0 {
		t.Fatalf("hits A=%d B=%d C=%d, want 0/1/0", hitsA.Load(), hitsB.Load(), hitsC.Load())
	}
	hdr := rec.Header().Get(AttemptsHeaderName)
	if !strings.Contains(hdr, "route-c;skipped=zero_headroom") || !strings.Contains(hdr, "route-b;status=200;score=") {
		t.Fatalf("unexpected attempts header: %q", hdr)
	}

	// Verify telemetry recorded the winning quota target and score chain.
	if err := srv.Telemetry().Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	var prov, fbFrom, fbChain string
	if err := srv.Telemetry().Store().DB().QueryRow(`SELECT provider, fallback_from, fallback_chain FROM requests LIMIT 1`).Scan(&prov, &fbFrom, &fbChain); err != nil {
		t.Fatalf("query telemetry: %v", err)
	}
	if prov != "pb" || fbFrom != "route-a" || !strings.Contains(fbChain, "score=") {
		t.Fatalf("telemetry prov=%q fbFrom=%q fbChain=%q", prov, fbFrom, fbChain)
	}

	// Now mark ALL three targets over budget / zero headroom -> must fall back
	// to configured order (route-a first!).
	qs.Set(
		telemetry.TargetSnapshot{TargetID: "pa", Provider: "pa", Status: "healthy", UsedValue: 100, LimitValue: 100, ResetAt: i64p(in1h)},
		telemetry.TargetSnapshot{TargetID: "pb", Provider: "pb", Status: "warning", RemainingPct: f64p(0), ResetAt: i64p(in1h)},
		telemetry.TargetSnapshot{TargetID: "pc", Provider: "pc", Status: "warning", RemainingPct: f64p(0), ResetAt: i64p(in1h)},
	)
	rec2 := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"route-a","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), "from-a") {
		t.Fatalf("when all skipped, expected configured primary route-a, got %d %s", rec2.Code, rec2.Body.String())
	}
	if hitsA.Load() != 1 {
		t.Fatalf("hitsA = %d, want 1", hitsA.Load())
	}
}

func TestQuotaSelectorStickyPrecedenceAndUnhealthyDemotion(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m-a", "from-a")))
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m-b", "from-b")))
	}))
	defer srvB.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"

[providers.pa]
dialect = "openai-chat"
base_url = %q
api_key = "ka"

[providers.pb]
dialect = "openai-chat"
base_url = %q
api_key = "kb"

[[models]]
name = "route-a"
provider = "pa"
model = "m-a"
fallbacks = ["route-b"]
fallback_strategy = "quota"
sticky_session = true
sticky_session_ttl = 600

[[models]]
name = "route-b"
provider = "pb"
model = "m-b"
`, srvA.URL+"/v1", srvB.URL+"/v1"))

	srv := New(cfg)
	now := time.Now().UTC()
	in1h := now.Add(1 * time.Hour).UnixMilli()
	in5h := now.Add(5 * time.Hour).UnixMilli()

	// Turn 1: pa has higher quota score -> picks route-a and pins sess-sticky -> route-a.
	qs := telemetry.NewStaticQuotaSource(
		telemetry.TargetSnapshot{TargetID: "pa", Provider: "pa", Status: "healthy", RemainingPct: f64p(90), ResetAt: i64p(in1h)},
		telemetry.TargetSnapshot{TargetID: "pb", Provider: "pb", Status: "healthy", RemainingPct: f64p(50), ResetAt: i64p(in5h)},
	)
	srv.SetQuotaSource(qs)

	r1 := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"route-a","messages":[{"role":"user","content":"1"}]}`,
		map[string]string{"X-Session-Id": "sess-sticky"})
	if r1.Code != 200 || !strings.Contains(r1.Body.String(), "from-a") {
		t.Fatalf("turn 1: %d %s", r1.Code, r1.Body.String())
	}

	// Turn 2: pb now has MUCH higher quota score, but pa is still healthy (40% remaining).
	// Sticky MUST beat quota ordering to keep prompt cache warm!
	qs.Set(
		telemetry.TargetSnapshot{TargetID: "pa", Provider: "pa", Status: "healthy", RemainingPct: f64p(40), ResetAt: i64p(in5h)},
		telemetry.TargetSnapshot{TargetID: "pb", Provider: "pb", Status: "healthy", RemainingPct: f64p(95), ResetAt: i64p(in1h)},
	)
	r2 := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"route-a","messages":[{"role":"user","content":"2"}]}`,
		map[string]string{"X-Session-Id": "sess-sticky"})
	if r2.Code != 200 || !strings.Contains(r2.Body.String(), "from-a") {
		t.Fatalf("turn 2: sticky must beat quota when healthy, got %d %s", r2.Code, r2.Body.String())
	}
	if !strings.Contains(r2.Header().Get(AttemptsHeaderName), "sticky=1") {
		t.Fatalf("turn 2 attempts missing sticky=1: %q", r2.Header().Get(AttemptsHeaderName))
	}
	if hitsA.Load() != 2 || hitsB.Load() != 0 {
		t.Fatalf("turn 2 hits A=%d B=%d, want 2/0", hitsA.Load(), hitsB.Load())
	}

	// Turn 3: pa hits 0% remaining (zero headroom -> no longer healthy).
	// Quota skips pa and routes to pb, re-pinning the session to route-b!
	qs.Set(
		telemetry.TargetSnapshot{TargetID: "pa", Provider: "pa", Status: "warning", RemainingPct: f64p(0), ResetAt: i64p(in1h)},
		telemetry.TargetSnapshot{TargetID: "pb", Provider: "pb", Status: "healthy", RemainingPct: f64p(95), ResetAt: i64p(in1h)},
	)
	r3 := doJSONPost(t, srv, "/v1/chat/completions",
		`{"model":"route-a","messages":[{"role":"user","content":"3"}]}`,
		map[string]string{"X-Session-Id": "sess-sticky"})
	if r3.Code != 200 || !strings.Contains(r3.Body.String(), "from-b") {
		t.Fatalf("turn 3: exhausted sticky target must yield to healthy target, got %d %s", r3.Code, r3.Body.String())
	}
	if hitsB.Load() != 1 {
		t.Fatalf("turn 3 hitsB = %d, want 1", hitsB.Load())
	}
}

func TestQuotaSelectorConcurrentAccess(t *testing.T) {
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m-a", "a")))
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChatResponse("m-b", "b")))
	}))
	defer srvB.Close()

	cfg := loadTestConfig(t, fmt.Sprintf(`
[server]
auth_mode = "none"
max_connections = 64
max_generations = 32

[providers.pa]
dialect = "openai-chat"
base_url = %q
api_key = "ka"

[providers.pb]
dialect = "openai-chat"
base_url = %q
api_key = "kb"

[[models]]
name = "route-a"
provider = "pa"
model = "m-a"
fallbacks = ["route-b"]
fallback_strategy = "quota"
sticky_session = true

[[models]]
name = "route-b"
provider = "pb"
model = "m-b"
`, srvA.URL+"/v1", srvB.URL+"/v1"))

	srv := New(cfg)
	now := time.Now().UTC()
	in1h := now.Add(1 * time.Hour).UnixMilli()
	qs := telemetry.NewStaticQuotaSource(
		telemetry.TargetSnapshot{TargetID: "pa", Provider: "pa", Status: "healthy", RemainingPct: f64p(50), ResetAt: i64p(in1h)},
		telemetry.TargetSnapshot{TargetID: "pb", Provider: "pb", Status: "healthy", RemainingPct: f64p(80), ResetAt: i64p(in1h)},
	)
	srv.SetQuotaSource(qs)

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				if id == 0 && i%2 == 0 {
					qs.Set(
						telemetry.TargetSnapshot{TargetID: "pa", Provider: "pa", Status: "healthy", RemainingPct: f64p(float64(20 + i*5)), ResetAt: i64p(in1h)},
						telemetry.TargetSnapshot{TargetID: "pb", Provider: "pb", Status: "healthy", RemainingPct: f64p(float64(90 - i*5)), ResetAt: i64p(in1h)},
					)
				}
				rec := doJSONPost(t, srv, "/v1/chat/completions",
					`{"model":"route-a","messages":[{"role":"user","content":"concurrent"}]}`,
					map[string]string{"X-Session-Id": fmt.Sprintf("s-%d", id%3)})
				if rec.Code != 200 {
					t.Errorf("concurrent request failed: %d %s", rec.Code, rec.Body.String())
				}
			}
		}(g)
	}
	wg.Wait()
}
