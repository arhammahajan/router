package cliproxy

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arhammahajan/router/internal/capability"
	sdkcliproxy "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func decodeInfos(t *testing.T, raw string) []*sdkcliproxy.ModelInfo {
	t.Helper()
	var infos []*sdkcliproxy.ModelInfo
	if err := json.Unmarshal([]byte(raw), &infos); err != nil {
		t.Fatal(err)
	}
	return infos
}

func obsContract(o *capability.CLIProxyModelObs) capability.Contract {
	c := capability.Empty("openai-chat")
	c.ApplyCLIProxyObs(o, 1)
	return c
}

// SDK records translate field by field, keyed by catalog-stripped ID; the
// configured context override wins and blank IDs are skipped.
func TestObservationsFromRegistryRecords(t *testing.T) {
	infos := decodeInfos(t, `[
		{"id": " gpt-6-luna ", "context_length": 272000, "max_completion_tokens": 128000,
		 "supported_parameters": ["tools"], "supportedInputModalities": ["text", "image"],
		 "supportedOutputModalities": ["text"],
		 "thinking": {"levels": ["low", "high"], "zero_allowed": true}},
		{"id": "opencode-go/kimi-k3", "context_length": 1048576, "max_completion_tokens": 1048576,
		 "supportedInputModalities": ["text", "video/mp4"]},
		{"id": "  "},
		null
	]`)
	infos[1].MaxContextLength = 500000

	got := observationsFrom(infos)
	if len(got) != 2 {
		t.Fatalf("observations = %d, want 2", len(got))
	}
	luna := obsContract(got["gpt-6-luna"])
	if v, _ := luna.Get("limits.context_window"); !v.Equal(capability.IntValue(272000)) {
		t.Fatalf("luna context_window = %v", v)
	}
	if v, _ := luna.Get("tools.supported"); !v.Equal(capability.BoolValue(true)) {
		t.Fatalf("luna tools = %v", v)
	}
	if v, _ := luna.Get("reasoning.toggle.supported"); !v.Equal(capability.BoolValue(true)) {
		t.Fatalf("luna toggle = %v", v)
	}
	levels, _ := luna.Get("reasoning.effort.values")
	if list, ok := levels.StringList(); !ok || len(list) != 2 || list[0] != "low" || list[1] != "high" {
		t.Fatalf("luna levels = %v", levels)
	}

	kimi := obsContract(got["opencode-go/kimi-k3"])
	if v, _ := kimi.Get("limits.context_window"); !v.Equal(capability.IntValue(500000)) {
		t.Fatalf("configured override must win, got %v", v)
	}
	if v, _ := kimi.Get("modalities.input.video"); !v.Equal(capability.BoolValue(true)) {
		t.Fatalf("kimi video = %v", v)
	}
	if v, _ := kimi.Get("reasoning.supported"); !v.IsNull() {
		t.Fatalf("no thinking object must stay unknown, got %v", v)
	}
}

// Without a running embedded service nothing is observed, and the shared
// registry is never read.
func TestObservationsRequireRunningService(t *testing.T) {
	orig := registrySource
	defer func() { registrySource = orig }()
	registrySource = func() modelInfoSource {
		t.Fatal("registry must not be read without a running service")
		return nil
	}
	if got := New(Settings{}).Observations(); got != nil {
		t.Fatalf("observations = %v, want nil", got)
	}
	var nilMgr *Manager
	if got := nilMgr.Observations(); got != nil {
		t.Fatalf("nil manager observations = %v, want nil", got)
	}
}

func TestAuthSnapshotsFromExtractsNonSecretFieldsAndCooldowns(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	recoverAt := now.Add(15 * time.Minute)
	retryAt := now.Add(10 * time.Minute)
	observedAt := now.Add(-2 * time.Minute)
	expiredAt := now.Add(-1 * time.Hour).Format(time.RFC3339)
	validAt := now.Add(2 * time.Hour).Format(time.RFC3339)

	origSignals := map[string]string{
		"X-Codex-Primary-Used-Percent": "42",
		"X-Codex-Plan-Type":            "pro",
	}

	secrets := []string{
		"SECRET_ACCESS_TOKEN_XYZ",
		"SECRET_REFRESH_TOKEN_ABC",
		"SECRET_ID_TOKEN_DEF",
		"SECRET_COOKIE_SESSION_999",
		"sk-live-secret-api-key-12345",
		"SUPER_SECRET_PASSWORD",
		"Bearer SECRET_AUTH_HEADER",
		"CLIENT_SECRET_VALUE",
	}

	auths := []*coreauth.Auth{
		nil,
		{
			ID:            "codex-main.json",
			Provider:      "codex",
			Label:         "Codex Primary",
			Prefix:        "teamA",
			Status:        coreauth.StatusActive,
			StatusMessage: "ok",
			Unavailable:   false,
			Attributes: map[string]string{
				"api_key": secrets[4],
				"plan":    "pro",
			},
			Metadata: map[string]any{
				"email":         "dev@example.com",
				"access_token":  secrets[0],
				"refresh_token": secrets[1],
				"id_token":      secrets[2],
				"cookie":        secrets[3],
				"password":      secrets[5],
				"authorization": secrets[6],
				"secret":        secrets[7],
				"token":         "RAW_TOKEN_LEAK",
				"expired":       validAt,
			},
			Quota: coreauth.QuotaState{
				Exceeded:      true,
				Reason:        "credential_quota",
				NextRecoverAt: recoverAt,
				ObservedAt:    observedAt,
				Signals:       origSignals,
			},
			NextRetryAfter: retryAt,
			ModelStates: map[string]*coreauth.ModelState{
				"gpt-5.4": {
					Status:      coreauth.StatusActive,
					Unavailable: false,
				},
				"o3-pro": {
					Status:         coreauth.StatusError,
					Unavailable:    true,
					NextRetryAfter: now.Add(5 * time.Minute),
				},
				"gpt-5-mini": {
					// Expired past retry timer should not count as unavailable.
					Status:         coreauth.StatusActive,
					Unavailable:    true,
					NextRetryAfter: now.Add(-1 * time.Minute),
				},
			},
		},
		{
			ID:       "claude-expired.json",
			Provider: "claude",
			Status:   coreauth.StatusActive,
			Metadata: map[string]any{
				"service_account": map[string]any{
					"client_email": "svc@project.iam.gserviceaccount.com",
				},
				"access_token": secrets[0],
				"expired":      expiredAt,
			},
		},
		{
			ID:       "apikey-no-expiry",
			Provider: "openai",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				"api_key": secrets[4],
			},
		},
	}

	got := authSnapshotsFrom(auths, now)
	if len(got) != 3 {
		t.Fatalf("authSnapshotsFrom len = %d, want 3", len(got))
	}

	// Sorted deterministically by ID: apikey-no-expiry, claude-expired.json, codex-main.json
	if got[0].ID != "apikey-no-expiry" || got[1].ID != "claude-expired.json" || got[2].ID != "codex-main.json" {
		t.Fatalf("unexpected sort order: %v, %v, %v", got[0].ID, got[1].ID, got[2].ID)
	}

	// API-key auth has no expiry -> TokenExpired must be false, AccountHint must NOT contain api_key.
	if got[0].TokenExpired {
		t.Fatalf("apikey-no-expiry TokenExpired = true, want false")
	}
	if got[0].AccountHint != "" {
		t.Fatalf("apikey-no-expiry AccountHint = %q, want empty", got[0].AccountHint)
	}

	// Expired OAuth auth -> TokenExpired true, service_account email extracted.
	if !got[1].TokenExpired {
		t.Fatalf("claude-expired TokenExpired = false, want true")
	}
	if got[1].AccountHint != "svc@project.iam.gserviceaccount.com" {
		t.Fatalf("claude-expired AccountHint = %q, want service_account email", got[1].AccountHint)
	}

	// Codex auth -> all non-secret fields, cloned signals, cooldowns, model counts.
	c := got[2]
	if c.Provider != "codex" || c.Label != "Codex Primary" || c.Prefix != "teamA" || c.Plan != "pro" {
		t.Fatalf("codex identity mismatch: %+v", c)
	}
	if c.AccountHint != "dev@example.com" {
		t.Fatalf("codex AccountHint = %q, want dev@example.com", c.AccountHint)
	}
	if c.TokenExpired {
		t.Fatalf("codex TokenExpired = true, want false")
	}
	if !c.QuotaExceeded || c.QuotaReason != "credential_quota" || !c.NextRecoverAt.Equal(recoverAt) || !c.ObservedAt.Equal(observedAt) {
		t.Fatalf("codex quota fields mismatch: %+v", c)
	}
	if c.TotalModels != 3 || c.UnavailableModels != 1 {
		t.Fatalf("codex models = (%d total, %d unavail), want (3, 1)", c.TotalModels, c.UnavailableModels)
	}
	if len(c.Cooldowns) < 1 || c.Cooldowns[0].Scope != "credential" || c.Cooldowns[0].Reason != "credential_quota" {
		t.Fatalf("codex cooldowns = %+v, want credential_quota cooldown", c.Cooldowns)
	}

	// Mutating original signals map must not affect snapshot.
	origSignals["X-Codex-Primary-Used-Percent"] = "99"
	if c.Signals["X-Codex-Primary-Used-Percent"] != "42" {
		t.Fatalf("signals were not cloned: got %q, want 42", c.Signals["X-Codex-Primary-Used-Percent"])
	}

	// Verify NO secret material leaked anywhere in serialized snapshots.
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal(got) failed: %v", err)
	}
	blob := string(raw)
	for _, sec := range append(secrets, "RAW_TOKEN_LEAK") {
		if strings.Contains(blob, sec) {
			t.Fatalf("secret %q leaked into AuthSnapshot JSON: %s", sec, blob)
		}
	}
}

func TestAuthSnapshotsRequireRunningServiceWithCoreManager(t *testing.T) {
	var nilMgr *Manager
	if got := nilMgr.AuthSnapshots(time.Now()); got != nil {
		t.Fatalf("nil manager AuthSnapshots = %v, want nil", got)
	}
	if got := New(Settings{}).AuthSnapshots(time.Now()); got != nil {
		t.Fatalf("disabled manager AuthSnapshots = %v, want nil", got)
	}
	if got := New(FromFields("http://127.0.0.1:8317/v1", "k", "")).AuthSnapshots(time.Now()); got != nil {
		t.Fatalf("external manager AuthSnapshots = %v, want nil", got)
	}
}

func TestUsageAttributionPluginConvertsRecordAndSkipsEmptyAuthID(t *testing.T) {
	fixedNow := time.Date(2026, 12, 20, 15, 30, 0, 0, time.UTC)
	reqAt := time.Date(2026, 12, 20, 15, 29, 55, 0, time.FixedZone("UTC+2", 2*3600))

	var got []UsageAttribution
	plugin := &usageAttributionPlugin{
		onUsage: func(attr UsageAttribution) {
			got = append(got, attr)
		},
		now: func() time.Time { return fixedNow },
	}

	// Empty and whitespace AuthID records must be ignored.
	plugin.HandleUsage(context.Background(), sdkusage.Record{
		AuthID:   "",
		Provider: "codex",
		Model:    "gpt-5.4",
	})
	plugin.HandleUsage(context.Background(), sdkusage.Record{
		AuthID:   "   \t ",
		Provider: "codex",
		Model:    "gpt-5.4",
	})
	if len(got) != 0 {
		t.Fatalf("empty AuthID produced %d events, want 0", len(got))
	}

	// Record with RequestedAt + Latency and populated secrets must project only secret-free fields.
	plugin.HandleUsage(context.Background(), sdkusage.Record{
		AuthID:            " codex-main.json ",
		Provider:          " codex ",
		Model:             " deepseek-v4.1-flash ",
		Alias:             " opencode-go/deepseek-v4.1-flash ",
		RequestedAt:       reqAt,
		Latency:           2500 * time.Millisecond,
		APIKey:            "sk-secret-api-key-999",
		AccessTokenSHA256: "deadbeefsha256tokenhash",
		ResponseHeaders: http.Header{
			"Authorization": []string{"Bearer SECRET_HEADER_TOKEN"},
			"Set-Cookie":    []string{"session=SECRET_COOKIE"},
		},
	})

	// Record with zero RequestedAt falls back to now().UTC().
	plugin.HandleUsage(context.Background(), sdkusage.Record{
		AuthID:   "claude-pro.json",
		Provider: "claude",
		Model:    "claude-sonnet-5-5",
	})

	if len(got) != 2 {
		t.Fatalf("got %d attribution events, want 2", len(got))
	}

	first := got[0]
	wantCompleted := reqAt.Add(2500 * time.Millisecond).UTC()
	if first.AuthID != "codex-main.json" ||
		first.Provider != "codex" ||
		first.Model != "deepseek-v4.1-flash" ||
		first.Alias != "opencode-go/deepseek-v4.1-flash" ||
		!first.CompletedAt.Equal(wantCompleted) ||
		first.CompletedAt.Location() != time.UTC {
		t.Fatalf("first attribution = %+v, want AuthID=codex-main.json Provider=codex Model=deepseek-v4.1-flash Alias=opencode-go/deepseek-v4.1-flash CompletedAt=%v", first, wantCompleted)
	}

	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("json.Marshal(first) failed: %v", err)
	}
	blob := string(raw)
	for _, secret := range []string{"sk-secret-api-key-999", "deadbeefsha256tokenhash", "SECRET_HEADER_TOKEN", "SECRET_COOKIE"} {
		if strings.Contains(blob, secret) {
			t.Fatalf("secret %q leaked into UsageAttribution: %s", secret, blob)
		}
	}

	second := got[1]
	if second.AuthID != "claude-pro.json" || !second.CompletedAt.Equal(fixedNow) {
		t.Fatalf("second attribution = %+v, want AuthID=claude-pro.json CompletedAt=%v", second, fixedNow)
	}

	// Nil plugin and nil callback must not panic.
	var nilPlugin *usageAttributionPlugin
	nilPlugin.HandleUsage(context.Background(), sdkusage.Record{AuthID: "x"})
	(&usageAttributionPlugin{}).HandleUsage(context.Background(), sdkusage.Record{AuthID: "x"})
}

func TestManagerOnUsageAttributionCallbackSafety(t *testing.T) {
	// Nil manager must not panic.
	var nilMgr *Manager
	nilMgr.OnUsageAttribution(func(UsageAttribution) {})
	nilMgr.emitUsageAttribution(UsageAttribution{AuthID: "a"})

	m := newTestManager(
		FromFields("http://127.0.0.1:8317/v1", "", "cliproxy.yaml"),
		WithBuilder(func(string) (service, error) { return &fakeService{}, nil }),
		WithStartupGrace(200*time.Millisecond),
	)

	// Register before Start.
	var mu sync.Mutex
	var firstHits []string
	m.OnUsageAttribution(func(attr UsageAttribution) {
		mu.Lock()
		firstHits = append(firstHits, attr.AuthID)
		mu.Unlock()
	})

	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer func() { _ = m.Shutdown(context.Background()) }()

	plugin := newUsageAttributionPlugin(m.emitUsageAttribution)
	plugin.HandleUsage(context.Background(), sdkusage.Record{AuthID: "acct-1", Provider: "codex", Model: "gpt-5.4"})

	// Replace callback after Start and test concurrent emission/registration under -race.
	var secondHits []string
	m.OnUsageAttribution(func(attr UsageAttribution) {
		// Calling Running() inside callback must not deadlock on m.mu.
		_ = m.Running()
		mu.Lock()
		secondHits = append(secondHits, attr.AuthID)
		mu.Unlock()
	})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				plugin.HandleUsage(context.Background(), sdkusage.Record{
					AuthID:   "acct-2",
					Provider: "codex",
					Model:    "gpt-5.4",
				})
			}
		}()
	}
	wg.Wait()

	// Clearing callback with nil suppresses subsequent deliveries.
	m.OnUsageAttribution(nil)
	plugin.HandleUsage(context.Background(), sdkusage.Record{AuthID: "acct-3", Provider: "codex", Model: "gpt-5.4"})

	mu.Lock()
	defer mu.Unlock()
	if len(firstHits) != 1 || firstHits[0] != "acct-1" {
		t.Fatalf("firstHits = %v, want [acct-1]", firstHits)
	}
	if len(secondHits) != 160 {
		t.Fatalf("secondHits len = %d, want 160", len(secondHits))
	}
}
