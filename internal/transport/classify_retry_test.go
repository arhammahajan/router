package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/upstreamerr"
)

func TestInsufficientQuota429NotRetried(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"You exceeded your current quota.","type":"insufficient_quota","code":"insufficient_quota"}}`))
	}))
	defer up.Close()

	p := testProvider(config.DialectOpenAIChat, up.URL)
	c := NewClient()
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{429, 500, 502, 503}

	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), false, 1<<20)
	if rerr == nil || res == nil || !res.Failed {
		t.Fatalf("expected Failed result, got res=%v err=%v", res, rerr)
	}
	if calls.Load() != 1 {
		t.Fatalf("429 insufficient_quota must not be retried, got %d calls", calls.Load())
	}
	if res.Status != 429 {
		t.Fatalf("status = %d, want 429", res.Status)
	}
	if res.Classification.Class != upstreamerr.ClassQuotaExhausted || !res.Classification.NonRetryable {
		t.Fatalf("unexpected classification: %+v", res.Classification)
	}
}

func TestPlainRateLimit429StillRetried(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached on RPM","type":"requests","code":"rate_limit_exceeded"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()

	p := testProvider(config.DialectOpenAIChat, up.URL)
	c := NewClient()
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{429}

	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), false, 1<<20)
	if rerr != nil || res == nil || res.Status != 200 {
		t.Fatalf("plain 429 should retry and succeed: res=%v err=%v", res, rerr)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", calls.Load())
	}
}

func TestProxyRewritten500ContextOverflowNotRetried(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 150000 tokens."}}`))
	}))
	defer up.Close()

	p := testProvider(config.DialectOpenAIChat, up.URL)
	c := NewClient()
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{429, 500, 502, 503}

	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), false, 1<<20)
	if rerr == nil || res == nil || !res.Failed {
		t.Fatalf("expected Failed result, got res=%v err=%v", res, rerr)
	}
	if calls.Load() != 1 {
		t.Fatalf("500 context_overflow must not be retried, got %d calls", calls.Load())
	}
	if res.Classification.Class != upstreamerr.ClassContextOverflow || !res.Classification.NonRetryable {
		t.Fatalf("unexpected classification: %+v", res.Classification)
	}
	if res.Classification.Overflow.PromptTokens != 150000 || res.Classification.Overflow.MaxTokens != 128000 {
		t.Fatalf("unexpected overflow counts: %+v", res.Classification.Overflow)
	}
}

func TestGoogleRetryInfoHonoredAsMinimumWait(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Resource has been exhausted","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.05s"}]}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()

	p := testProvider(config.DialectGemini, up.URL)
	c := NewClient()
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{429}
	retry.BackoffBase = 0.001
	retry.BackoffMax = 0.002

	start := time.Now()
	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), false, 1<<20)
	elapsed := time.Since(start)
	if rerr != nil || res == nil || res.Status != 200 {
		t.Fatalf("expected retry success, got res=%v err=%v", res, rerr)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", calls.Load())
	}
	if elapsed < 40*time.Millisecond {
		t.Fatalf("expected Google RetryInfo minimum wait (~50ms), elapsed=%v", elapsed)
	}
}

func TestGoogleRetryInfoUnaffordableReturns504(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Resource has been exhausted","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3600s"}]}}`))
	}))
	defer up.Close()

	p := testProvider(config.DialectGemini, up.URL)
	c := NewClient()
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{429}
	retry.Deadline = 1

	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), false, 1<<20)
	if rerr == nil || rerr.Status != 504 {
		t.Fatalf("unaffordable Google retryDelay must return 504, got res=%v err=%v", res, rerr)
	}
	if calls.Load() != 1 {
		t.Fatalf("must not retry unaffordable retryDelay, got %d calls", calls.Load())
	}
}

func TestRetryAfterHeaderTakesPrecedenceOverGoogleRetryInfo(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"code":429,"message":"Resource has been exhausted","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3600s"}]}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()

	p := testProvider(config.DialectGemini, up.URL)
	c := NewClient()
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{429}
	retry.Deadline = 1

	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), false, 1<<20)
	if rerr != nil || res == nil || res.Status != 200 {
		t.Fatalf("Retry-After: 0 must override Google retryDelay: res=%v err=%v", res, rerr)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", calls.Load())
	}
}

func TestHTMLProxy502StillRetried(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(502)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>502 Bad Gateway</title></head><body>Bad Gateway</body></html>`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()

	p := testProvider(config.DialectOpenAIChat, up.URL)
	c := NewClient()
	retry := testRetry()
	retry.MaxAttempts = 3
	retry.Statuses = []int{502}

	res, rerr := c.Do(context.Background(), p, retry, up.URL, map[string]string{}, []byte(`{}`), false, 1<<20)
	if rerr != nil || res == nil || res.Status != 200 {
		t.Fatalf("HTML 502 should retry and succeed: res=%v err=%v", res, rerr)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", calls.Load())
	}
}
