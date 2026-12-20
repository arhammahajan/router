package telemetry

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/config"
)

func TestStoreAndRecorderLifecycle(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sub", "telemetry.db")
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()

	pricer := NewPricer(map[string]config.ModelPriceOverride{
		"custom/my-model": {InputPerM: 2.0, OutputPerM: 8.0, CacheReadPerM: 0.2, CacheWritePerM: 2.5},
	})
	rec := NewRecorder(st, pricer)
	defer rec.Close(context.Background())

	sub, unsub := rec.Subscribe()
	defer unsub()

	now := time.Now().UTC()
	rec.Record(RequestRecord{
		TS:               now.UnixMilli(),
		Model:            "opencode-go/claude-sonnet-4-5",
		Provider:         "cliproxyapi",
		ProviderKind:     "cliproxyapi",
		Ingress:          "anthropic",
		Upstream:         "anthropic",
		Endpoint:         "/v1/messages",
		Stream:           true,
		Status:           200,
		APIKeyID:         config.KeyFingerprint("sk-secret-key"),
		APIKeyLabel:      "laptop",
		ClientName:       "claude-code 1.0",
		RoutingMS:        2,
		ConnectMS:        45,
		TTFTMS:           320,
		DurationMS:       1320,
		InputTokens:      10000,
		CacheReadTokens:  8000,
		CacheWriteTokens: 500,
		OutputTokens:     400,
		ReasoningTokens:  100,
	})
	rec.Record(RequestRecord{
		TS:           now.UnixMilli(),
		Model:        "local-qwen",
		Provider:     "llama_cpp",
		ProviderKind: "llama_cpp",
		Ingress:      "openai-chat",
		Upstream:     "openai-chat",
		Status:       200,
		InputTokens:  5000,
		OutputTokens: 500,
		DurationMS:   800,
	})

	select {
	case ev := <-sub:
		if ev.Model != "opencode-go/claude-sonnet-4-5" {
			t.Fatalf("unexpected live event model: %q", ev.Model)
		}
		if ev.CostUSD <= 0 {
			t.Fatalf("expected positive computed cost, got %f", ev.CostUSD)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live event")
	}

	if err := rec.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	live := rec.Live(now)
	if live.RPM != 2 {
		t.Fatalf("live RPM = %v, want 2", live.RPM)
	}

	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("rows = %d, want 2", count)
	}

	// Local llama_cpp provider must price at $0 unless explicitly overridden.
	var localCost float64
	if err := st.DB().QueryRow(`SELECT cost_usd FROM requests WHERE provider = 'llama_cpp'`).Scan(&localCost); err != nil {
		t.Fatalf("local cost query: %v", err)
	}
	if localCost != 0 {
		t.Fatalf("expected local cost 0, got %f", localCost)
	}

	// Backup works online.
	backupPath := filepath.Join(dir, "backup.db")
	if err := st.BackupTo(context.Background(), backupPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	if fi, err := os.Stat(backupPath); err != nil || fi.Size() == 0 {
		t.Fatalf("expected non-empty backup: %v", err)
	}
}

func TestImportJSONLAndRetention(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	jsonl := filepath.Join(dir, "usage.jsonl")
	oldTS := time.Now().UTC().AddDate(0, 0, -100).Unix()
	newTS := time.Now().UTC().Unix()
	content := `{"ts":` + itoa(oldTS) + `,"model":"gpt-4o","provider":"openai","ingress":"openai-chat","upstream":"openai-chat","status":200,"input_tokens":1000,"output_tokens":200,"cached_tokens":500,"duration_ms":400,"stream":true}
not-valid-json
{"ts":` + itoa(newTS) + `,"model":"claude-sonnet-4-5","provider":"cliproxyapi","ingress":"anthropic","upstream":"anthropic","status":429,"input_tokens":0,"output_tokens":0,"cached_tokens":0,"duration_ms":120,"stream":false}
`
	if err := os.WriteFile(jsonl, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := st.ImportJSONL(context.Background(), jsonl, NewPricer(nil))
	if err != nil {
		t.Fatalf("ImportJSONL: %v", err)
	}
	if n != 2 {
		t.Fatalf("imported = %d, want 2", n)
	}

	pruned, err := st.PruneOlderThan(context.Background(), time.Now().UTC().AddDate(0, 0, -30).UnixMilli())
	if err != nil {
		t.Fatalf("PruneOlderThan: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}
}

func itoa(v int64) string {
	return time.Unix(v, 0).Format("1136239445")[:0] + func() string {
		if v == 0 {
			return "0"
		}
		var buf [32]byte
		i := len(buf)
		neg := v < 0
		if neg {
			v = -v
		}
		for v > 0 {
			i--
			buf[i] = byte('0' + v%10)
			v /= 10
		}
		if neg {
			i--
			buf[i] = '-'
		}
		return string(buf[i:])
	}()
}
