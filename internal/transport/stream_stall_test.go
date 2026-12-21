package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/telemetry"
)

func TestStreamStallBodyIdleNotArmedBeforeFirstByte(t *testing.T) {
	pr, pw := io.Pipe()
	var stalled atomic.Bool
	body := wrapStreamStall(pr, context.Background(), 40*time.Millisecond, nil, func() {
		stalled.Store(true)
	})
	defer body.Close()

	go func() {
		// Longer than idleTimeout before the first byte (simulates thinking).
		time.Sleep(110 * time.Millisecond)
		_, _ = pw.Write([]byte("first"))
		time.Sleep(10 * time.Millisecond)
		_, _ = pw.Write([]byte("second"))
		_ = pw.Close()
	}()

	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("unexpected error before-first-byte pause: %v", err)
	}
	if string(got) != "firstsecond" {
		t.Fatalf("got %q, want %q", got, "firstsecond")
	}
	if stalled.Load() {
		t.Fatal("onStall must not fire when waiting for first byte without first_byte_timeout")
	}
}

func TestStreamStallBodySlowConsumerDoesNotTripIdleTimer(t *testing.T) {
	pr, pw := io.Pipe()
	var stalled atomic.Bool
	body := wrapStreamStall(pr, context.Background(), 40*time.Millisecond, nil, func() {
		stalled.Store(true)
	})
	defer body.Close()

	go func() {
		_, _ = pw.Write([]byte("chunk1"))
		_, _ = pw.Write([]byte("chunk2"))
		_, _ = pw.Write([]byte("chunk3"))
		_ = pw.Close()
	}()

	var out []byte
	buf := make([]byte, 6)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
			// Consumer pauses much longer than idleTimeout between Reads.
			time.Sleep(90 * time.Millisecond)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("slow consumer must not trip idle timer, got err=%v", err)
		}
	}
	if string(out) != "chunk1chunk2chunk3" {
		t.Fatalf("got %q, want %q", out, "chunk1chunk2chunk3")
	}
	if stalled.Load() {
		t.Fatal("onStall must not fire for slow consumer")
	}
}

func TestStreamStallBodyIdleFiresAfterFirstByte(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	var stalled atomic.Bool
	body := wrapStreamStall(pr, context.Background(), 50*time.Millisecond, nil, func() {
		stalled.Store(true)
	})
	defer body.Close()

	go func() {
		_, _ = pw.Write([]byte("hello"))
		// Never write again; pipe stays open until body closes it.
	}()

	buf := make([]byte, 16)
	n, err := body.Read(buf)
	if err != nil || string(buf[:n]) != "hello" {
		t.Fatalf("first read = (%q, %v), want (hello, nil)", buf[:n], err)
	}
	start := time.Now()
	_, err = body.Read(buf)
	if !errors.Is(err, ErrStreamStalled) {
		t.Fatalf("second read err = %v, want ErrStreamStalled", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("idle stall took too long: %v", time.Since(start))
	}
	if !stalled.Load() {
		t.Fatal("expected onStall callback to fire")
	}
}

func TestStreamStallBodyConcurrentCloseDoesNotReportStall(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	var stalled atomic.Bool
	body := wrapStreamStall(pr, context.Background(), 200*time.Millisecond, nil, func() {
		stalled.Store(true)
	})

	go func() {
		_, _ = pw.Write([]byte("a"))
	}()
	buf := make([]byte, 4)
	if _, err := body.Read(buf); err != nil {
		t.Fatalf("first read: %v", err)
	}

	readDone := make(chan error, 1)
	go func() {
		_, err := body.Read(buf)
		readDone <- err
	}()
	time.Sleep(20 * time.Millisecond)
	_ = body.Close()

	err := <-readDone
	if err == nil {
		t.Fatal("expected read error after Close")
	}
	if errors.Is(err, ErrStreamStalled) || stalled.Load() {
		t.Fatalf("Close during Read must not report stall: err=%v stalled=%v", err, stalled.Load())
	}
}

func TestTransportFirstByteTimeoutBeforeHeadersNoRetry(t *testing.T) {
	var calls atomic.Int32
	unblock := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer up.Close()
	defer close(unblock)

	p := testProvider(config.DialectOpenAIChat, up.URL)
	p.Timeout = 5
	p.FirstByteTimeout = 0.06
	retry := testRetry()
	retry.MaxAttempts = 3

	probe := &telemetry.RequestProbe{}
	ctx := telemetry.WithProbe(context.Background(), probe)

	c := NewClient()
	res, rerr := c.Do(ctx, p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if rerr == nil || rerr.Status != 504 || rerr.Code != CodeUpstreamStreamStalled {
		t.Fatalf("want 504 %s, got res=%v err=%+v", CodeUpstreamStreamStalled, res, rerr)
	}
	if calls.Load() != 1 {
		t.Fatalf("stalled first-byte attempt must never retry, got %d calls", calls.Load())
	}
	if !probe.IsStreamStalled() {
		t.Fatal("telemetry probe must record stream stall")
	}
}

func TestTransportFirstByteTimeoutAfterHeadersBeforeBodyByte(t *testing.T) {
	var calls atomic.Int32
	upCanceled := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(upCanceled)
		case <-time.After(5 * time.Second):
		}
	}))
	defer up.Close()

	p := testProvider(config.DialectOpenAIChat, up.URL)
	p.Timeout = 5
	p.FirstByteTimeout = 0.06
	retry := testRetry()
	retry.MaxAttempts = 3

	probe := &telemetry.RequestProbe{}
	ctx := telemetry.WithProbe(context.Background(), probe)

	c := NewClient()
	// Stream-start inspection waits for the first event before Do returns,
	// so a first-byte stall after headers surfaces pre-commit from Do.
	res, rerr := c.Do(ctx, p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if rerr == nil || rerr.Status != 504 || rerr.Code != CodeUpstreamStreamStalled {
		t.Fatalf("expected pre-commit 504 %s, got res=%v err=%v", CodeUpstreamStreamStalled, res, rerr)
	}
	select {
	case <-upCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream was not canceled promptly after first_byte_timeout")
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", calls.Load())
	}
	if !probe.IsStreamStalled() {
		t.Fatal("telemetry probe must record stream stall")
	}
}

func TestTransportFirstByteTimeoutCoversHeadersPlusBodyCombined(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(55 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(200 * time.Millisecond):
			_, _ = w.Write([]byte("data: late\n\n"))
		}
	}))
	defer up.Close()

	p := testProvider(config.DialectOpenAIChat, up.URL)
	p.Timeout = 5
	p.FirstByteTimeout = 0.09 // 90ms total: 55ms headers + >35ms body must stall

	c := NewClient()
	res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if rerr != nil {
		if rerr.Status != 504 || rerr.Code != CodeUpstreamStreamStalled {
			t.Fatalf("unexpected Do error: %+v", rerr)
		}
		return
	}
	defer res.Stream.Close()
	_, err := io.ReadAll(res.Stream)
	if !errors.Is(err, ErrStreamStalled) {
		t.Fatalf("combined header+body wait err = %v, want ErrStreamStalled", err)
	}
}

func TestTransportFirstByteTimeoutClampedToAbsoluteDeadline(t *testing.T) {
	unblock := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer up.Close()
	defer close(unblock)

	p := testProvider(config.DialectOpenAIChat, up.URL)
	p.Timeout = 5
	p.FirstByteTimeout = 2.0
	retry := testRetry()
	retry.Deadline = 0.07

	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
	defer cancel()

	start := time.Now()
	c := NewClient()
	_, rerr := c.Do(ctx, p, retry, up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	elapsed := time.Since(start)
	if rerr == nil || rerr.Status != 504 || rerr.Code != "request_deadline_exceeded" {
		t.Fatalf("clamped deadline must report request_deadline_exceeded, got %+v", rerr)
	}
	if elapsed > time.Second {
		t.Fatalf("did not clamp to absolute deadline: elapsed=%v", elapsed)
	}
}

func TestTransportStreamIdleTimeoutCancelsUpstream(t *testing.T) {
	upCanceled := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("data: first\n\n"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(upCanceled)
		case <-time.After(5 * time.Second):
		}
	}))
	defer up.Close()

	p := testProvider(config.DialectOpenAIChat, up.URL)
	p.Timeout = 5
	p.StreamIdleTimeout = 0.06

	probe := &telemetry.RequestProbe{}
	ctx := telemetry.WithProbe(context.Background(), probe)

	c := NewClient()
	res, rerr := c.Do(ctx, p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), true, 1<<20)
	if rerr != nil {
		t.Fatalf("Do: %+v", rerr)
	}
	defer res.Stream.Close()

	buf := make([]byte, 64)
	n, err := res.Stream.Read(buf)
	if err != nil || string(buf[:n]) != "data: first\n\n" {
		t.Fatalf("first read = (%q, %v)", buf[:n], err)
	}
	_, err = res.Stream.Read(buf)
	if !errors.Is(err, ErrStreamStalled) {
		t.Fatalf("second read err = %v, want ErrStreamStalled", err)
	}
	select {
	case <-upCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream connection was not released promptly on idle stall")
	}
	if !probe.IsStreamStalled() {
		t.Fatal("telemetry probe must record stream stall")
	}
}

func TestTransportNonStreamingIgnoresStreamStallTimeouts(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(90 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()

	p := testProvider(config.DialectOpenAIChat, up.URL)
	p.Timeout = 5
	p.FirstByteTimeout = 0.03
	p.StreamIdleTimeout = 0.03

	c := NewClient()
	res, rerr := c.Do(context.Background(), p, testRetry(), up.URL, map[string]string{}, []byte(`{}`), false, 1<<20)
	if rerr != nil || res == nil || res.Status != 200 {
		t.Fatalf("non-streaming request should ignore stream stall timeouts: res=%v err=%+v", res, rerr)
	}
}
