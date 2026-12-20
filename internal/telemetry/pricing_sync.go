package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultOpenRouterModelsURL is the OpenRouter public models catalog endpoint.
	DefaultOpenRouterModelsURL = "https://openrouter.ai/api/v1/models"

	maxPricingSyncBodyBytes   = 16 << 20 // 16 MiB
	defaultPricingSyncTimeout = 15 * time.Second
)

// PricingSyncStatus captures the latest state of the pricing catalog syncer.
type PricingSyncStatus struct {
	SyncedCount int    `json:"synced_count"`
	LastSyncTS  int64  `json:"last_sync_ts"`
	SourceURL   string `json:"source_url"`
	LastError   string `json:"last_error,omitempty"`
}

type openRouterModelsResponse struct {
	Data []openRouterModelEntry `json:"data"`
}

type openRouterModelEntry struct {
	ID      string                  `json:"id"`
	Pricing *openRouterModelPricing `json:"pricing"`
}

type openRouterModelPricing struct {
	Prompt          json.RawMessage `json:"prompt"`
	Completion      json.RawMessage `json:"completion"`
	InputCacheRead  json.RawMessage `json:"input_cache_read"`
	InputCacheWrite json.RawMessage `json:"input_cache_write"`
}

func resolvePricingSyncURL(rawURL string) (string, error) {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return "", fmt.Errorf("pricing sync URL is empty")
	}
	if strings.EqualFold(s, "openrouter") {
		return DefaultOpenRouterModelsURL, nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid pricing sync URL %q: must be \"openrouter\" or an http(s) URL", rawURL)
	}
	return s, nil
}

// parseFlexFloat parses a JSON number or quoted decimal string into a finite float64.
// Returns (value, true) if present and valid, or (0, false) if absent, null, or invalid.
func parseFlexFloat(raw json.RawMessage) (float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(trimmed, &f); err == nil {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

// FetchOpenRouterPricing fetches an OpenRouter-compatible /api/v1/models catalog
// and converts per-token USD prices into per-1M-token PriceRate entries.
func FetchOpenRouterPricing(ctx context.Context, rawURL string, client *http.Client) (map[string]PriceRate, error) {
	targetURL, err := resolvePricingSyncURL(rawURL)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		client = &http.Client{Timeout: defaultPricingSyncTimeout}
	} else if client.Timeout == 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, defaultPricingSyncTimeout)
			defer cancel()
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("pricing sync request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("pricing sync fetch: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("pricing sync HTTP %d from %s", resp.StatusCode, targetURL)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPricingSyncBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("pricing sync read: %w", err)
	}
	if len(body) > maxPricingSyncBodyBytes {
		return nil, fmt.Errorf("pricing sync response exceeds %d bytes", maxPricingSyncBodyBytes)
	}

	var payload openRouterModelsResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("pricing sync decode: %w", err)
	}

	type parsedItem struct {
		fullID string
		rate   PriceRate
	}
	parsed := make([]parsedItem, 0, len(payload.Data))
	rates := make(map[string]PriceRate, len(payload.Data)*2)

	for _, entry := range payload.Data {
		fullID := strings.ToLower(strings.TrimSpace(entry.ID))
		if fullID == "" || entry.Pricing == nil {
			continue
		}
		prompt, okPrompt := parseFlexFloat(entry.Pricing.Prompt)
		completion, okCompletion := parseFlexFloat(entry.Pricing.Completion)
		if !okPrompt || !okCompletion || prompt < 0 || completion < 0 {
			continue
		}
		rate := PriceRate{
			InputPerM:  prompt * 1_000_000.0,
			OutputPerM: completion * 1_000_000.0,
		}
		if cacheRead, ok := parseFlexFloat(entry.Pricing.InputCacheRead); ok && cacheRead >= 0 {
			rate.CacheReadPerM = cacheRead * 1_000_000.0
		}
		if cacheWrite, ok := parseFlexFloat(entry.Pricing.InputCacheWrite); ok && cacheWrite >= 0 {
			rate.CacheWritePerM = cacheWrite * 1_000_000.0
		}
		rates[fullID] = rate
		parsed = append(parsed, parsedItem{fullID: fullID, rate: rate})
	}

	// Also index stripped suffix (after last "/") when not already occupied by an
	// exact full ID or an earlier catalog entry.
	for _, item := range parsed {
		if idx := strings.LastIndex(item.fullID, "/"); idx >= 0 && idx+1 < len(item.fullID) {
			shortID := item.fullID[idx+1:]
			if _, exists := rates[shortID]; !exists {
				rates[shortID] = item.rate
			}
		}
	}

	return rates, nil
}

// PricingSyncer periodically fetches model pricing from an OpenRouter-compatible
// catalog and updates a Pricer's synced layer without touching user overrides.
type PricingSyncer struct {
	url      string
	interval time.Duration
	pricer   *Pricer
	client   *http.Client

	mu     sync.RWMutex
	status PricingSyncStatus

	runMu   sync.Mutex
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewPricingSyncer creates a new PricingSyncer. If url is "openrouter", it resolves
// to DefaultOpenRouterModelsURL. If client is nil, a 15s-timeout HTTP client is used.
func NewPricingSyncer(rawURL string, interval time.Duration, pricer *Pricer, client *http.Client) *PricingSyncer {
	resolved := strings.TrimSpace(rawURL)
	if strings.EqualFold(resolved, "openrouter") {
		resolved = DefaultOpenRouterModelsURL
	}
	if client == nil {
		client = &http.Client{Timeout: defaultPricingSyncTimeout}
	}
	return &PricingSyncer{
		url:      resolved,
		interval: interval,
		pricer:   pricer,
		client:   client,
		status: PricingSyncStatus{
			SourceURL: resolved,
		},
	}
}

// SyncOnce performs a single synchronous catalog fetch and applies the synced
// rates to the Pricer.
func (s *PricingSyncer) SyncOnce(ctx context.Context) (PricingSyncStatus, error) {
	if s == nil {
		return PricingSyncStatus{}, fmt.Errorf("pricing syncer is nil")
	}
	rates, err := FetchOpenRouterPricing(ctx, s.url, s.client)
	if err != nil {
		s.mu.Lock()
		s.status.LastError = err.Error()
		st := s.status
		s.mu.Unlock()
		return st, err
	}
	if s.pricer != nil {
		s.pricer.SetSyncedRates(rates)
	}
	s.mu.Lock()
	s.status.SyncedCount = len(rates)
	s.status.LastSyncTS = time.Now().UTC().UnixMilli()
	s.status.LastError = ""
	st := s.status
	s.mu.Unlock()
	return st, nil
}

// Status returns a snapshot of the syncer's latest status.
func (s *PricingSyncer) Status() PricingSyncStatus {
	if s == nil {
		return PricingSyncStatus{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.status
}

// Start launches the periodic background sync loop if a URL is configured and
// interval > 0. It performs an initial sync immediately, then refreshes on each
// interval tick. Calling Start more than once without Stop is a no-op.
func (s *PricingSyncer) Start(ctx context.Context) {
	if s == nil || s.url == "" || s.interval <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.runMu.Lock()
	if s.started {
		s.runMu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.started = true
	s.wg.Add(1)
	s.runMu.Unlock()

	go func() {
		defer s.wg.Done()
		_, _ = s.SyncOnce(runCtx)
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				_, _ = s.SyncOnce(runCtx)
			}
		}
	}()
}

// Stop halts the background sync loop and waits for it to exit. Safe to call
// multiple times or when never started.
func (s *PricingSyncer) Stop() {
	if s == nil {
		return
	}
	s.runMu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.started = false
	s.runMu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}
