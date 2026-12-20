package telemetry

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestAccountAttributorAttributionBeforeRecord(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	a := NewAccountAttributor(0, 0) // defaults: 15s, 256

	if recID, ok := a.OfferAttribution("cliproxyapi", "gpt-5.4", "", "codex-acct-1.json", t0); ok || recID != "" {
		t.Fatalf("OfferAttribution before record = (%q, %v), want (\"\", false)", recID, ok)
	}

	acctID, ok := a.ClaimForRecord("rec-1", "CLIProxyAPI", "GPT-5.4", "", t0.Add(2*time.Second))
	if !ok || acctID != "codex-acct-1.json" {
		t.Fatalf("ClaimForRecord = (%q, %v), want (\"codex-acct-1.json\", true)", acctID, ok)
	}

	// Attribution was consumed; a second claim must not reuse it.
	if acctID2, ok2 := a.ClaimForRecord("rec-2", "cliproxyapi", "gpt-5.4", "", t0.Add(3*time.Second)); ok2 || acctID2 != "" {
		t.Fatalf("second ClaimForRecord = (%q, %v), want (\"\", false)", acctID2, ok2)
	}
}

func TestAccountAttributorRecordBeforeAttribution(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	a := NewAccountAttributor(15*time.Second, 256)

	if acctID, ok := a.ClaimForRecord("rec-100", "cliproxyapi", "claude-sonnet-5-5", "", t0); ok || acctID != "" {
		t.Fatalf("ClaimForRecord before attribution = (%q, %v), want (\"\", false)", acctID, ok)
	}

	// Attribution arrives slightly later (or slightly earlier timestamp within ±window).
	recID, ok := a.OfferAttribution("cliproxyapi", "claude-sonnet-5-5", "", "claude-acct-a.json", t0.Add(1500*time.Millisecond))
	if !ok || recID != "rec-100" {
		t.Fatalf("OfferAttribution = (%q, %v), want (\"rec-100\", true)", recID, ok)
	}

	// Record was popped; another attribution must not match it again.
	if recID2, ok2 := a.OfferAttribution("cliproxyapi", "claude-sonnet-5-5", "", "claude-acct-b.json", t0.Add(2*time.Second)); ok2 || recID2 != "" {
		t.Fatalf("second OfferAttribution = (%q, %v), want (\"\", false)", recID2, ok2)
	}
}

func TestAccountAttributorModelPrefixAndAliasMatching(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	t.Run("attribution model matches suffix of requestedModel", func(t *testing.T) {
		a := NewAccountAttributor(15*time.Second, 32)
		a.OfferAttribution("cliproxyapi", "deepseek-v4.1-flash", "", "acct-ds-1", t0)

		acct, ok := a.ClaimForRecord("rec-1", "cliproxyapi", "claude-sonnet-5-5", "opencode-go/deepseek-v4.1-flash", t0.Add(500*time.Millisecond))
		if !ok || acct != "acct-ds-1" {
			t.Fatalf("ClaimForRecord = (%q, %v), want (\"acct-ds-1\", true)", acct, ok)
		}
	})

	t.Run("attribution alias matches requestedModel", func(t *testing.T) {
		a := NewAccountAttributor(15*time.Second, 32)
		a.ClaimForRecord("rec-2", "cliproxyapi", "claude-sonnet-5-5", "opencode-go/deepseek-v4.1-flash", t0)

		recID, ok := a.OfferAttribution("cliproxyapi", "internal-backend-id", "OpenCode-Go/DeepSeek-v4.1-Flash", "acct-ds-2", t0.Add(500*time.Millisecond))
		if !ok || recID != "rec-2" {
			t.Fatalf("OfferAttribution = (%q, %v), want (\"rec-2\", true)", recID, ok)
		}
	})

	t.Run("different provider never matches", func(t *testing.T) {
		a := NewAccountAttributor(15*time.Second, 32)
		a.OfferAttribution("bifrost", "deepseek-v4.1-flash", "", "acct-other", t0)

		if acct, ok := a.ClaimForRecord("rec-3", "cliproxyapi", "deepseek-v4.1-flash", "", t0.Add(100*time.Millisecond)); ok || acct != "" {
			t.Fatalf("cross-provider ClaimForRecord = (%q, %v), want (\"\", false)", acct, ok)
		}
	})
}

func TestAccountAttributorFIFOMatchingForConcurrentRequests(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	t.Run("FIFO when attributions arrive first", func(t *testing.T) {
		a := NewAccountAttributor(15*time.Second, 32)
		a.OfferAttribution("cliproxyapi", "gpt-5.4", "", "acct-1", t0)
		a.OfferAttribution("cliproxyapi", "other-model", "", "acct-other", t0.Add(10*time.Millisecond))
		a.OfferAttribution("cliproxyapi", "gpt-5.4", "", "acct-2", t0.Add(20*time.Millisecond))
		a.OfferAttribution("cliproxyapi", "gpt-5.4", "", "acct-3", t0.Add(30*time.Millisecond))

		// Pop middle model first to ensure relative FIFO order of gpt-5.4 is preserved.
		if acct, ok := a.ClaimForRecord("rec-other", "cliproxyapi", "other-model", "", t0.Add(40*time.Millisecond)); !ok || acct != "acct-other" {
			t.Fatalf("other-model claim = (%q, %v), want (\"acct-other\", true)", acct, ok)
		}

		want := []string{"acct-1", "acct-2", "acct-3"}
		for i, w := range want {
			got, ok := a.ClaimForRecord(fmt.Sprintf("rec-%d", i), "cliproxyapi", "gpt-5.4", "", t0.Add(50*time.Millisecond))
			if !ok || got != w {
				t.Fatalf("claim #%d = (%q, %v), want (%q, true)", i, got, ok, w)
			}
		}
	})

	t.Run("FIFO when records arrive first", func(t *testing.T) {
		a := NewAccountAttributor(15*time.Second, 32)
		a.ClaimForRecord("rec-1", "cliproxyapi", "gpt-5.4", "", t0)
		a.ClaimForRecord("rec-other", "cliproxyapi", "other-model", "", t0.Add(10*time.Millisecond))
		a.ClaimForRecord("rec-2", "cliproxyapi", "gpt-5.4", "", t0.Add(20*time.Millisecond))
		a.ClaimForRecord("rec-3", "cliproxyapi", "gpt-5.4", "", t0.Add(30*time.Millisecond))

		if recID, ok := a.OfferAttribution("cliproxyapi", "other-model", "", "acct-other", t0.Add(40*time.Millisecond)); !ok || recID != "rec-other" {
			t.Fatalf("other-model offer = (%q, %v), want (\"rec-other\", true)", recID, ok)
		}

		want := []string{"rec-1", "rec-2", "rec-3"}
		for i, w := range want {
			got, ok := a.OfferAttribution("cliproxyapi", "gpt-5.4", "", fmt.Sprintf("acct-%d", i), t0.Add(50*time.Millisecond))
			if !ok || got != w {
				t.Fatalf("offer #%d = (%q, %v), want (%q, true)", i, got, ok, w)
			}
		}
	})
}

func TestAccountAttributorExpirationAndBoundedEviction(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	t.Run("expired attribution outside window does not match", func(t *testing.T) {
		a := NewAccountAttributor(5*time.Second, 16)
		a.OfferAttribution("cliproxyapi", "gpt-5.4", "", "acct-old", t0)

		if acct, ok := a.ClaimForRecord("rec-late", "cliproxyapi", "gpt-5.4", "", t0.Add(6*time.Second)); ok || acct != "" {
			t.Fatalf("ClaimForRecord outside +window = (%q, %v), want (\"\", false)", acct, ok)
		}
	})

	t.Run("expired record outside window does not match", func(t *testing.T) {
		a := NewAccountAttributor(5*time.Second, 16)
		a.ClaimForRecord("rec-old", "cliproxyapi", "gpt-5.4", "", t0)

		if recID, ok := a.OfferAttribution("cliproxyapi", "gpt-5.4", "", "acct-late", t0.Add(6*time.Second)); ok || recID != "" {
			t.Fatalf("OfferAttribution outside +window = (%q, %v), want (\"\", false)", recID, ok)
		}
	})

	t.Run("negative timestamp delta outside window does not match", func(t *testing.T) {
		a := NewAccountAttributor(5*time.Second, 16)
		a.OfferAttribution("cliproxyapi", "gpt-5.4", "", "acct-future", t0.Add(10*time.Second))

		if acct, ok := a.ClaimForRecord("rec-early", "cliproxyapi", "gpt-5.4", "", t0); ok || acct != "" {
			t.Fatalf("ClaimForRecord outside -window = (%q, %v), want (\"\", false)", acct, ok)
		}
	})

	t.Run("bounded attribution queue evicts oldest", func(t *testing.T) {
		a := NewAccountAttributor(15*time.Second, 2)
		a.OfferAttribution("cliproxyapi", "m1", "", "acct-1", t0)
		a.OfferAttribution("cliproxyapi", "m2", "", "acct-2", t0.Add(1*time.Second))
		a.OfferAttribution("cliproxyapi", "m3", "", "acct-3", t0.Add(2*time.Second))

		if acct, ok := a.ClaimForRecord("r1", "cliproxyapi", "m1", "", t0.Add(3*time.Second)); ok || acct != "" {
			t.Fatalf("evicted m1 matched (%q, %v), want (\"\", false)", acct, ok)
		}
		if acct, ok := a.ClaimForRecord("r2", "cliproxyapi", "m2", "", t0.Add(3*time.Second)); !ok || acct != "acct-2" {
			t.Fatalf("retained m2 = (%q, %v), want (\"acct-2\", true)", acct, ok)
		}
		if acct, ok := a.ClaimForRecord("r3", "cliproxyapi", "m3", "", t0.Add(3*time.Second)); !ok || acct != "acct-3" {
			t.Fatalf("retained m3 = (%q, %v), want (\"acct-3\", true)", acct, ok)
		}
	})

	t.Run("bounded pending records queue evicts oldest", func(t *testing.T) {
		a := NewAccountAttributor(15*time.Second, 2)
		a.ClaimForRecord("rec-1", "cliproxyapi", "m1", "", t0)
		a.ClaimForRecord("rec-2", "cliproxyapi", "m2", "", t0.Add(1*time.Second))
		a.ClaimForRecord("rec-3", "cliproxyapi", "m3", "", t0.Add(2*time.Second))

		if recID, ok := a.OfferAttribution("cliproxyapi", "m1", "", "acct-1", t0.Add(3*time.Second)); ok || recID != "" {
			t.Fatalf("evicted rec-1 matched (%q, %v), want (\"\", false)", recID, ok)
		}
		if recID, ok := a.OfferAttribution("cliproxyapi", "m2", "", "acct-2", t0.Add(3*time.Second)); !ok || recID != "rec-2" {
			t.Fatalf("retained rec-2 = (%q, %v), want (\"rec-2\", true)", recID, ok)
		}
		if recID, ok := a.OfferAttribution("cliproxyapi", "m3", "", "acct-3", t0.Add(3*time.Second)); !ok || recID != "rec-3" {
			t.Fatalf("retained rec-3 = (%q, %v), want (\"rec-3\", true)", recID, ok)
		}
	})
}

func TestAccountAttributorNilAndEmptySafety(t *testing.T) {
	var nilAttr *AccountAttributor
	if recID, ok := nilAttr.OfferAttribution("p", "m", "", "a", time.Now()); ok || recID != "" {
		t.Fatalf("nil OfferAttribution = (%q, %v), want (\"\", false)", recID, ok)
	}
	if acctID, ok := nilAttr.ClaimForRecord("r", "p", "m", "", time.Now()); ok || acctID != "" {
		t.Fatalf("nil ClaimForRecord = (%q, %v), want (\"\", false)", acctID, ok)
	}

	a := NewAccountAttributor(15*time.Second, 16)
	if recID, ok := a.OfferAttribution("p", "m", "", "   ", time.Now()); ok || recID != "" {
		t.Fatalf("empty accountID OfferAttribution = (%q, %v), want (\"\", false)", recID, ok)
	}
	if recID, ok := a.OfferAttribution("p", "", "", "acct-1", time.Now()); ok || recID != "" {
		t.Fatalf("empty model OfferAttribution = (%q, %v), want (\"\", false)", recID, ok)
	}
}

func TestAccountAttributorConcurrentRaceSafety(t *testing.T) {
	a := NewAccountAttributor(15*time.Second, 256)
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	const pairs = 200
	var (
		wg             sync.WaitGroup
		mu             sync.Mutex
		matchedTotal   int
		matchedRecords = make(map[string]bool)
		matchedAccts   = make(map[string]bool)
	)

	// Half arrive attribution-first, half record-first, all concurrently under -race.
	for i := 0; i < pairs; i++ {
		i := i
		model := fmt.Sprintf("model-%d", i%10)
		ts := base.Add(time.Duration(i) * time.Millisecond)

		wg.Add(2)
		go func() {
			defer wg.Done()
			acct := fmt.Sprintf("acct-%d", i)
			if recID, ok := a.OfferAttribution("cliproxyapi", model, "", acct, ts); ok {
				mu.Lock()
				matchedTotal++
				if matchedRecords[recID] {
					t.Errorf("duplicate matched recordID %q", recID)
				}
				matchedRecords[recID] = true
				matchedAccts[acct] = true
				mu.Unlock()
			}
		}()
		go func() {
			defer wg.Done()
			recID := fmt.Sprintf("rec-%d", i)
			if acct, ok := a.ClaimForRecord(recID, "cliproxyapi", model, "", ts); ok {
				mu.Lock()
				matchedTotal++
				if matchedAccts[acct] {
					t.Errorf("duplicate matched accountID %q", acct)
				}
				matchedAccts[acct] = true
				matchedRecords[recID] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if matchedTotal != pairs {
		t.Fatalf("matchedTotal = %d, want %d (every concurrent pair should correlate exactly once)", matchedTotal, pairs)
	}
}
