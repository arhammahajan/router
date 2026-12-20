package telemetry

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/bifrost"
)

// Compile-time check that *bifrost.Manager satisfies BifrostProviderSource.
var _ BifrostProviderSource = (*bifrost.Manager)(nil)

type stubBifrostSource struct {
	snaps []bifrost.ProviderSnapshot
}

func (s stubBifrostSource) ProviderSnapshots() []bifrost.ProviderSnapshot {
	return s.snaps
}

func TestBifrostQuotaAdapterNameAndEmptyStates(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	nilSrcAdapter := NewBifrostQuotaAdapter("bifrost", nil)
	if nilSrcAdapter.Name() != "bifrost" {
		t.Fatalf("Name() = %q, want %q", nilSrcAdapter.Name(), "bifrost")
	}
	got, err := nilSrcAdapter.Collect(context.Background(), now)
	if err != nil || got != nil {
		t.Fatalf("nil src Collect() = (%+v, %v), want (nil, nil)", got, err)
	}

	emptyAdapter := NewBifrostQuotaAdapter("", stubBifrostSource{})
	got, err = emptyAdapter.Collect(context.Background(), now)
	if err != nil || got != nil {
		t.Fatalf("empty src Collect() = (%+v, %v), want (nil, nil)", got, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = emptyAdapter.Collect(ctx, now)
	if err == nil {
		t.Fatalf("expected error on canceled context, got nil")
	}
}

func TestBifrostQuotaAdapterCollectStatesAndSorting(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 20, 12, 30, 0, 0, time.UTC)
	src := stubBifrostSource{
		snaps: []bifrost.ProviderSnapshot{
			{
				Name:        "vertex",
				TotalKeys:   2,
				ActiveKeys:  2,
				ModelCount:  4,
				Concurrency: 100,
				BufferSize:  200,
				Running:     false, // stopped -> unavailable
			},
			{
				Name:        "openai",
				TotalKeys:   2,
				ActiveKeys:  2,
				ModelCount:  0,
				Concurrency: 100,
				BufferSize:  500,
				Running:     true, // healthy
			},
			{
				Name:        "anthropic",
				TotalKeys:   2,
				ActiveKeys:  1,
				ModelCount:  3,
				Concurrency: 50,
				BufferSize:  100,
				Running:     true, // degraded
			},
			{
				Name:        "cohere",
				TotalKeys:   2,
				ActiveKeys:  0,
				ModelCount:  2,
				Concurrency: 20,
				BufferSize:  40,
				Running:     true, // warning (0 active keys)
			},
			{
				Name:        "ollama",
				TotalKeys:   0,
				ActiveKeys:  0,
				ModelCount:  0,
				Concurrency: 10,
				BufferSize:  20,
				Running:     true, // healthy, no keys window
			},
		},
	}

	adapter := NewBifrostQuotaAdapter("gateway", src)
	snaps, err := adapter.Collect(context.Background(), now)
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if len(snaps) != 5 {
		t.Fatalf("expected 5 snapshots, got %d", len(snaps))
	}

	// Must be sorted deterministically by TargetID:
	// gateway:anthropic, gateway:cohere, gateway:ollama, gateway:openai, gateway:vertex
	wantOrder := []string{
		"gateway:anthropic",
		"gateway:cohere",
		"gateway:ollama",
		"gateway:openai",
		"gateway:vertex",
	}
	for i, wantID := range wantOrder {
		if snaps[i].TargetID != wantID {
			t.Fatalf("snaps[%d].TargetID = %q, want %q", i, snaps[i].TargetID, wantID)
		}
		if snaps[i].TS != now.UnixMilli() {
			t.Fatalf("snaps[%d].TS = %d, want %d", i, snaps[i].TS, now.UnixMilli())
		}
		if snaps[i].Provider != "gateway" || snaps[i].ProviderKind != "bifrost" {
			t.Fatalf("snaps[%d] provider/kind = %q/%q, want gateway/bifrost", i, snaps[i].Provider, snaps[i].ProviderKind)
		}
	}

	// 1. Degraded: anthropic (1/2 keys active)
	anth := snaps[0]
	if anth.Label != "anthropic" || anth.Tier != "BIFROST · ANTHROPIC" {
		t.Fatalf("anthropic label/tier = %q/%q", anth.Label, anth.Tier)
	}
	if anth.Status != "degraded" || anth.StatusDetail != "1/2 keys active · conc 50" {
		t.Fatalf("anthropic status/detail = %q/%q", anth.Status, anth.StatusDetail)
	}
	if anth.WindowKind != "keys" || anth.RemainingPct == nil || *anth.RemainingPct != 50.0 {
		t.Fatalf("anthropic window/pct = %q/%v, want keys/50", anth.WindowKind, anth.RemainingPct)
	}

	// 2. Warning: cohere (0/2 keys active)
	coh := snaps[1]
	if coh.Status != "warning" || coh.StatusDetail != "0/2 keys active" {
		t.Fatalf("cohere status/detail = %q/%q", coh.Status, coh.StatusDetail)
	}
	if coh.WindowKind != "keys" || coh.RemainingPct == nil || *coh.RemainingPct != 0.0 {
		t.Fatalf("cohere window/pct = %q/%v, want keys/0", coh.WindowKind, coh.RemainingPct)
	}

	// 3. Zero total keys: ollama
	oll := snaps[2]
	if oll.Status != "healthy" || oll.WindowKind != "" || oll.RemainingPct != nil {
		t.Fatalf("ollama status/window/pct = %q/%q/%v", oll.Status, oll.WindowKind, oll.RemainingPct)
	}

	// 4. Healthy: openai (2/2 keys active)
	oai := snaps[3]
	if oai.Status != "healthy" || oai.StatusDetail != "2/2 keys active · conc 100" {
		t.Fatalf("openai status/detail = %q/%q", oai.Status, oai.StatusDetail)
	}
	if oai.WindowKind != "keys" || oai.RemainingPct == nil || *oai.RemainingPct != 100.0 {
		t.Fatalf("openai window/pct = %q/%v, want keys/100", oai.WindowKind, oai.RemainingPct)
	}
	var meta map[string]int
	if err := json.Unmarshal([]byte(oai.MetaJSON), &meta); err != nil {
		t.Fatalf("unmarshal openai MetaJSON %q: %v", oai.MetaJSON, err)
	}
	if meta["total_keys"] != 2 || meta["active_keys"] != 2 || meta["concurrency"] != 100 || meta["buffer_size"] != 500 || meta["model_count"] != 0 {
		t.Fatalf("unexpected openai meta: %+v", meta)
	}

	// 5. Stopped: vertex (unavailable)
	vtx := snaps[4]
	if vtx.Status != "unavailable" || vtx.StatusDetail != "Bifrost stopped" {
		t.Fatalf("vertex status/detail = %q/%q", vtx.Status, vtx.StatusDetail)
	}
	if vtx.Tier != "BIFROST · VERTEX" {
		t.Fatalf("vertex tier = %q", vtx.Tier)
	}
}
