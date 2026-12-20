package bifrost

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestFileAccountProviderSnapshotsMetadataAndNoSecretLeak(t *testing.T) {
	t.Parallel()

	const (
		secretOpenAIKey   = "sk-super-secret-openai-value-9999"
		secretHeaderToken = "x-secret-header-token-8888"
		secretCustomURL   = "https://private-proxy.internal.example/v1/secret-path"
		secretVertexCreds = `{"private_key":"-----BEGIN PRIVATE KEY-----\nSECRET\n-----END PRIVATE KEY-----"}`
	)

	cfgJSON := `{
		"providers": {
			"openai": {
				"keys": [
					{
						"id": "k1",
						"value": "` + secretOpenAIKey + `",
						"models": ["gpt-4o", "gpt-4o-mini"],
						"weight": 1.0
					},
					{
						"id": "k2",
						"value": "sk-second-secret-key",
						"models": ["gpt-4o", "o3"],
						"weight": 0.5,
						"enabled": false
					},
					{
						"id": "k3",
						"value": "",
						"models": ["o3"]
					}
				],
				"network_config": {
					"base_url": "` + secretCustomURL + `",
					"extra_headers": {
						"X-Custom-Auth": "` + secretHeaderToken + `"
					}
				},
				"concurrency_and_buffer_size": {
					"concurrency": 120,
					"buffer_size": 250
				}
			},
			"anthropic": {
				"keys": [
					{
						"id": "a1",
						"value": "sk-ant-secret-1",
						"models": ["*"]
					}
				],
				"concurrency_and_buffer_size": {
					"concurrency": 64,
					"buffer_size": 128
				}
			},
			"vertex": {
				"keys": [
					{
						"id": "v1",
						"value": "",
						"models": ["gemini-2.5-pro"],
						"vertex_key_config": {
							"project_id": "proj-123",
							"region": "us-central1",
							"auth_credentials": ` + mustJSONString(t, secretVertexCreds) + `
						}
					}
				]
			}
		}
	}`

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bifrost.json")
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	acc, err := loadAccount(cfgPath)
	if err != nil {
		t.Fatalf("loadAccount: %v", err)
	}

	svc := &embeddedService{
		account: acc,
		server:  &http.Server{},
	}

	snaps := svc.ProviderSnapshots()
	if len(snaps) != 3 {
		t.Fatalf("expected 3 provider snapshots, got %d: %+v", len(snaps), snaps)
	}

	// loadAccount sorts providerOrder alphabetically: anthropic, openai, vertex.
	anth := snaps[0]
	if anth.Name != "anthropic" || anth.TotalKeys != 1 || anth.ActiveKeys != 1 || anth.ModelCount != 0 ||
		anth.Concurrency != 64 || anth.BufferSize != 128 || anth.CustomBaseURL || !anth.Running {
		t.Fatalf("unexpected anthropic snapshot: %+v", anth)
	}

	oai := snaps[1]
	if oai.Name != "openai" || oai.TotalKeys != 3 || oai.ActiveKeys != 1 || oai.ModelCount != 3 ||
		oai.Concurrency != 120 || oai.BufferSize != 250 || !oai.CustomBaseURL || !oai.Running {
		t.Fatalf("unexpected openai snapshot: %+v", oai)
	}

	vtx := snaps[2]
	if vtx.Name != "vertex" || vtx.TotalKeys != 1 || vtx.ActiveKeys != 1 || vtx.ModelCount != 1 ||
		vtx.CustomBaseURL || !vtx.Running {
		t.Fatalf("unexpected vertex snapshot: %+v", vtx)
	}

	// Ensure no raw secrets or URLs appear anywhere in serialized snapshots.
	raw, err := json.Marshal(snaps)
	if err != nil {
		t.Fatalf("marshal snapshots: %v", err)
	}
	serialized := string(raw)
	for _, secret := range []string{secretOpenAIKey, "sk-second-secret-key", "sk-ant-secret-1", secretHeaderToken, secretCustomURL, "PRIVATE KEY"} {
		if strings.Contains(serialized, secret) {
			t.Fatalf("snapshot leaked secret %q in %s", secret, serialized)
		}
	}

	// When shutting down or server nil, Running should be false.
	svc.mu.Lock()
	svc.shuttingDown = true
	svc.mu.Unlock()
	stopped := svc.ProviderSnapshots()
	for _, ps := range stopped {
		if ps.Running {
			t.Fatalf("expected Running=false while shutting down, got %+v", ps)
		}
	}
}

func TestEmbeddedServiceProviderSnapshotsNilSafety(t *testing.T) {
	t.Parallel()

	var nilSvc *embeddedService
	if got := nilSvc.ProviderSnapshots(); got != nil {
		t.Fatalf("expected nil from nil embeddedService, got %+v", got)
	}

	emptySvc := &embeddedService{}
	if got := emptySvc.ProviderSnapshots(); got != nil {
		t.Fatalf("expected nil from nil account, got %+v", got)
	}
}

type fakeBasicService struct {
	stopCh chan struct{}
}

func (f *fakeBasicService) Run(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.stopCh:
		return nil
	}
}

func (f *fakeBasicService) Shutdown(context.Context) error {
	select {
	case <-f.stopCh:
	default:
		close(f.stopCh)
	}
	return nil
}

type fakeObservableService struct {
	fakeBasicService
	snaps []ProviderSnapshot
}

func (f *fakeObservableService) ProviderSnapshots() []ProviderSnapshot {
	return append([]ProviderSnapshot(nil), f.snaps...)
}

func TestManagerProviderSnapshotsLifecycle(t *testing.T) {
	t.Parallel()

	// Nil manager returns nil.
	var nilMgr *Manager
	if got := nilMgr.ProviderSnapshots(); got != nil {
		t.Fatalf("expected nil for nil Manager, got %+v", got)
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "bifrost.json")
	if err := os.WriteFile(cfgPath, []byte(`{"providers":{}}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	settings := Settings{
		BaseURL:    "http://127.0.0.1:18080/v1",
		ConfigPath: cfgPath,
	}

	// 1. Fake service without providerSnapshotSource -> returns nil even while running.
	basicMgr := New(settings, WithBuilder(func(Settings) (service, error) {
		return &fakeBasicService{stopCh: make(chan struct{})}, nil
	}), WithStartupGrace(time.Second))
	basicMgr.ready = func(context.Context) error { return nil }

	if got := basicMgr.ProviderSnapshots(); got != nil {
		t.Fatalf("expected nil before Start, got %+v", got)
	}
	if err := basicMgr.Start(context.Background()); err != nil {
		t.Fatalf("basicMgr.Start: %v", err)
	}
	if got := basicMgr.ProviderSnapshots(); got != nil {
		t.Fatalf("expected nil for non-observable fake service, got %+v", got)
	}
	if err := basicMgr.Shutdown(context.Background()); err != nil {
		t.Fatalf("basicMgr.Shutdown: %v", err)
	}

	// 2. Observable service -> returns snapshots while running, nil before Start and after Shutdown.
	want := []ProviderSnapshot{
		{Name: "openai", TotalKeys: 2, ActiveKeys: 2, Concurrency: 100, Running: true},
	}
	obsMgr := New(settings, WithBuilder(func(Settings) (service, error) {
		return &fakeObservableService{
			fakeBasicService: fakeBasicService{stopCh: make(chan struct{})},
			snaps:            want,
		}, nil
	}), WithStartupGrace(time.Second))
	obsMgr.ready = func(context.Context) error { return nil }

	if got := obsMgr.ProviderSnapshots(); got != nil {
		t.Fatalf("expected nil before Start, got %+v", got)
	}
	if err := obsMgr.Start(context.Background()); err != nil {
		t.Fatalf("obsMgr.Start: %v", err)
	}
	got := obsMgr.ProviderSnapshots()
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("expected %+v while running, got %+v", want, got)
	}
	if err := obsMgr.Shutdown(context.Background()); err != nil {
		t.Fatalf("obsMgr.Shutdown: %v", err)
	}
	if got := obsMgr.ProviderSnapshots(); got != nil {
		t.Fatalf("expected nil after Shutdown, got %+v", got)
	}
}

func TestIsKeyActiveWeightAndEnabled(t *testing.T) {
	t.Parallel()

	enabledTrue := true
	enabledFalse := false

	cases := []struct {
		name string
		key  schemas.Key
		want bool
	}{
		{
			name: "default enabled with value",
			key:  schemas.Key{Value: schemas.SecretVar{Val: "sk-1"}, Weight: 1},
			want: true,
		},
		{
			name: "explicitly enabled with zero weight",
			key:  schemas.Key{Value: schemas.SecretVar{Val: "sk-1"}, Weight: 0, Enabled: &enabledTrue},
			want: true,
		},
		{
			name: "explicitly disabled",
			key:  schemas.Key{Value: schemas.SecretVar{Val: "sk-1"}, Weight: 1, Enabled: &enabledFalse},
			want: false,
		},
		{
			name: "negative weight",
			key:  schemas.Key{Value: schemas.SecretVar{Val: "sk-1"}, Weight: -1},
			want: false,
		},
		{
			name: "empty value and no provider config",
			key:  schemas.Key{Weight: 1},
			want: false,
		},
		{
			name: "empty value with azure config",
			key:  schemas.Key{Weight: 1, AzureKeyConfig: &schemas.AzureKeyConfig{}},
			want: true,
		},
	}

	for _, tc := range cases {
		if got := isKeyActive(tc.key); got != tc.want {
			t.Errorf("%s: isKeyActive() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}
