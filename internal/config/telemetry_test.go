package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const telemetryBase = `
[server]
host = "127.0.0.1"
port = 4000
auth_mode = "none"

[providers.up]
dialect = "openai-chat"
base_url = "https://api.example.com/v1"
api_key = "up-secret"
`

func TestTelemetryAbsentIsNil(t *testing.T) {
	cfg, err := Load(writeTOML(t, telemetryBase+`
[[models]]
name = "a"
provider = "up"
`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Telemetry != nil {
		t.Fatalf("expected nil Telemetry when table absent, got %+v", cfg.Telemetry)
	}
}

func TestTelemetryPresentDefaults(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "telemetry.db")
	cfg, err := Load(writeTOML(t, telemetryBase+`
[[models]]
name = "a"
provider = "up"

[telemetry]
db_path = "`+db+`"
`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Telemetry == nil {
		t.Fatal("expected Telemetry config")
	}
	if cfg.Telemetry.DBPath != db {
		t.Fatalf("db_path = %q, want %q", cfg.Telemetry.DBPath, db)
	}
	if cfg.Telemetry.Listen != "" {
		t.Fatalf("expected empty listen by default, got %q", cfg.Telemetry.Listen)
	}
	if cfg.Telemetry.RetentionDays != DefaultTelemetryRetentionDays {
		t.Fatalf("retention_days = %d, want %d", cfg.Telemetry.RetentionDays, DefaultTelemetryRetentionDays)
	}
	if cfg.Telemetry.SnapshotIntervalSeconds != DefaultTelemetrySnapshotIntervalSeconds {
		t.Fatalf("snapshot_interval_seconds = %d, want %d", cfg.Telemetry.SnapshotIntervalSeconds, DefaultTelemetrySnapshotIntervalSeconds)
	}
	if cfg.Telemetry.Currency != DefaultTelemetryCurrency {
		t.Fatalf("currency = %q, want %q", cfg.Telemetry.Currency, DefaultTelemetryCurrency)
	}
	if cfg.Telemetry.BackupDir != "" {
		t.Fatalf("backup_dir = %q, want empty", cfg.Telemetry.BackupDir)
	}
	if cfg.Telemetry.BackupIntervalHours != DefaultTelemetryBackupIntervalHours {
		t.Fatalf("backup_interval_hours = %d, want %d", cfg.Telemetry.BackupIntervalHours, DefaultTelemetryBackupIntervalHours)
	}
	if cfg.Telemetry.BackupKeep != DefaultTelemetryBackupKeep {
		t.Fatalf("backup_keep = %d, want %d", cfg.Telemetry.BackupKeep, DefaultTelemetryBackupKeep)
	}
	if cfg.Telemetry.PricingSyncURL != "" {
		t.Fatalf("pricing_sync_url = %q, want empty", cfg.Telemetry.PricingSyncURL)
	}
	if cfg.Telemetry.PricingSyncIntervalHours != DefaultTelemetryPricingSyncIntervalHours {
		t.Fatalf("pricing_sync_interval_hours = %d, want %d", cfg.Telemetry.PricingSyncIntervalHours, DefaultTelemetryPricingSyncIntervalHours)
	}
	if !cfg.Telemetry.ShouldRecordSessions() {
		t.Fatal("record_sessions should default to true")
	}
}

func TestTelemetryFullConfigAndSecretsRedaction(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TEL_DIR", dir)
	keyFile := filepath.Join(dir, "admin.key")
	if err := os.WriteFile(keyFile, []byte("super-admin-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(writeTOML(t, telemetryBase+`
[[models]]
name = "a"
provider = "up"

[telemetry]
db_path = "${TEL_DIR}/t.db"
listen = "0.0.0.0:4001"
admin_key_file = "`+keyFile+`"
retention_days = 30
snapshot_interval_seconds = 60
currency = "eur"

[telemetry.key_labels]
"sk-local-secret-1234" = "laptop"

[telemetry.pricing."my-model"]
input = 2.5
output = 10.0
cache_read = 0.25
cache_write = 3.125
cache_write_1h = 5.0

[telemetry.budgets.up]
window = "weekly"
limit_usd = 50.0
priority = 2
`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tc := cfg.Telemetry
	if tc.DBPath != filepath.Join(dir, "t.db") {
		t.Fatalf("db_path = %q", tc.DBPath)
	}
	if tc.Listen != "0.0.0.0:4001" {
		t.Fatalf("listen = %q", tc.Listen)
	}
	if tc.AdminKey != "super-admin-secret" {
		t.Fatalf("admin_key = %q", tc.AdminKey)
	}
	if tc.Currency != "EUR" {
		t.Fatalf("currency = %q", tc.Currency)
	}
	if got := tc.KeyLabels[KeyFingerprint("sk-local-secret-1234")]; got != "laptop" {
		t.Fatalf("key label = %q, want laptop", got)
	}
	if tc.Pricing["my-model"].OutputPerM != 10.0 || tc.Pricing["my-model"].CacheWrite1hPerM != 5.0 {
		t.Fatalf("pricing wrong: %+v", tc.Pricing["my-model"])
	}
	if tc.Budgets["up"].Window != "weekly" || tc.Budgets["up"].LimitUSD != 50.0 || tc.Budgets["up"].Priority != 2 {
		t.Fatalf("budget wrong: %+v", tc.Budgets["up"])
	}
	secrets := ConfigSecrets(cfg)
	hasAdmin, hasKey := false, false
	for _, s := range secrets {
		if s == "super-admin-secret" {
			hasAdmin = true
		}
		if s == "sk-local-secret-1234" {
			hasKey = true
		}
	}
	if !hasAdmin || !hasKey {
		t.Fatalf("ConfigSecrets missing telemetry secrets: %v", secrets)
	}
}

func TestTelemetryValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"missing-db-path", "[telemetry]\nlisten = \"127.0.0.1:4001\"\n", "db_path"},
		{"empty-db-path", "[telemetry]\ndb_path = \"   \"\n", "db_path"},
		{"unknown-key", "[telemetry]\ndb_path = \"/tmp/t.db\"\nbogus = 1\n", "telemetry"},
		{"bad-listen", "[telemetry]\ndb_path = \"/tmp/t.db\"\nlisten = \"not-a-hostport\"\n", "listen"},
		{"remote-requires-admin-key", "[telemetry]\ndb_path = \"/tmp/t.db\"\nlisten = \"0.0.0.0:4001\"\n", "admin_key"},
		{"bad-currency", "[telemetry]\ndb_path = \"/tmp/t.db\"\ncurrency = \"DOGE\"\n", "currency"},
		{"bad-retention", "[telemetry]\ndb_path = \"/tmp/t.db\"\nretention_days = -1\n", "retention_days"},
		{"bad-budget-window", "[telemetry]\ndb_path = \"/tmp/t.db\"\n[telemetry.budgets.up]\nwindow = \"hourly\"\nlimit_usd = 10\n", "window"},
		{"budget-needs-limit", "[telemetry]\ndb_path = \"/tmp/t.db\"\n[telemetry.budgets.up]\nwindow = \"daily\"\n", "limit"},
		{"legacy-accounting-hint", "[accounting]\npath = \"/tmp/u.jsonl\"\n", "move [accounting] to [telemetry]"},
		{"bad-backup-interval", "[telemetry]\ndb_path = \"/tmp/t.db\"\nbackup_interval_hours = -1\n", "backup_interval_hours"},
		{"bad-backup-keep-zero", "[telemetry]\ndb_path = \"/tmp/t.db\"\nbackup_keep = 0\n", "backup_keep"},
		{"bad-backup-keep-neg", "[telemetry]\ndb_path = \"/tmp/t.db\"\nbackup_keep = -3\n", "backup_keep"},
		{"bad-backup-dir-type", "[telemetry]\ndb_path = \"/tmp/t.db\"\nbackup_dir = 123\n", "backup_dir"},
		{"bad-pricing-sync-interval", "[telemetry]\ndb_path = \"/tmp/t.db\"\npricing_sync_interval_hours = -2\n", "pricing_sync_interval_hours"},
		{"bad-pricing-sync-scheme-ftp", "[telemetry]\ndb_path = \"/tmp/t.db\"\npricing_sync_url = \"ftp://example.com/models\"\n", "pricing_sync_url"},
		{"bad-pricing-sync-scheme-file", "[telemetry]\ndb_path = \"/tmp/t.db\"\npricing_sync_url = \"file:///etc/passwd\"\n", "pricing_sync_url"},
		{"bad-pricing-sync-no-host", "[telemetry]\ndb_path = \"/tmp/t.db\"\npricing_sync_url = \"https://\"\n", "pricing_sync_url"},
		{"bad-pricing-sync-not-url", "[telemetry]\ndb_path = \"/tmp/t.db\"\npricing_sync_url = \"not-a-url\"\n", "pricing_sync_url"},
		{"bad-pricing-sync-type", "[telemetry]\ndb_path = \"/tmp/t.db\"\npricing_sync_url = 42\n", "pricing_sync_url"},
		{"bad-record-sessions-type", "[telemetry]\ndb_path = \"/tmp/t.db\"\nrecord_sessions = \"false\"\n", "record_sessions"},
		{"bad-record-sessions-int", "[telemetry]\ndb_path = \"/tmp/t.db\"\nrecord_sessions = 0\n", "record_sessions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeTOML(t, telemetryBase+"[[models]]\nname = \"a\"\nprovider = \"up\"\n"+tc.body))
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestTelemetryBackupAndPricingSyncConfig(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "telemetry.db")
	backupDir := filepath.Join(dir, "my-backups")

	t.Run("openrouter-shorthand-and-backup-settings", func(t *testing.T) {
		cfg, err := Load(writeTOML(t, telemetryBase+`
[[models]]
name = "a"
provider = "up"

[telemetry]
db_path = "`+db+`"
backup_dir = "`+backupDir+`"
backup_interval_hours = 12
backup_keep = 14
pricing_sync_url = "openrouter"
pricing_sync_interval_hours = 6
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		tc := cfg.Telemetry
		if tc.BackupDir != backupDir {
			t.Fatalf("backup_dir = %q, want %q", tc.BackupDir, backupDir)
		}
		if tc.BackupIntervalHours != 12 {
			t.Fatalf("backup_interval_hours = %d, want 12", tc.BackupIntervalHours)
		}
		if tc.BackupKeep != 14 {
			t.Fatalf("backup_keep = %d, want 14", tc.BackupKeep)
		}
		if tc.PricingSyncURL != OpenRouterPricingSyncURL {
			t.Fatalf("pricing_sync_url = %q, want %q", tc.PricingSyncURL, OpenRouterPricingSyncURL)
		}
		if tc.PricingSyncIntervalHours != 6 {
			t.Fatalf("pricing_sync_interval_hours = %d, want 6", tc.PricingSyncIntervalHours)
		}
	})

	t.Run("custom-http-and-https-urls", func(t *testing.T) {
		for _, rawURL := range []string{"https://catalog.example.com/v1/models", "http://127.0.0.1:8080/models"} {
			cfg, err := Load(writeTOML(t, telemetryBase+`
[[models]]
name = "a"
provider = "up"

[telemetry]
db_path = "`+db+`"
pricing_sync_url = "`+rawURL+`"
pricing_sync_interval_hours = 0
`))
			if err != nil {
				t.Fatalf("url %q: unexpected error: %v", rawURL, err)
			}
			if cfg.Telemetry.PricingSyncURL != rawURL {
				t.Fatalf("pricing_sync_url = %q, want %q", cfg.Telemetry.PricingSyncURL, rawURL)
			}
			if cfg.Telemetry.PricingSyncIntervalHours != 0 {
				t.Fatalf("pricing_sync_interval_hours = %d, want 0", cfg.Telemetry.PricingSyncIntervalHours)
			}
		}
	})
}

func TestTelemetryRecordSessionsConfig(t *testing.T) {
	db := filepath.Join(t.TempDir(), "telemetry.db")
	for _, tc := range []struct {
		name string
		line string
		want bool
	}{
		{"default-omitted", "", true},
		{"explicit-true", "record_sessions = true\n", true},
		{"explicit-false", "record_sessions = false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeTOML(t, telemetryBase+`
[[models]]
name = "a"
provider = "up"

[telemetry]
db_path = "`+db+`"
`+tc.line))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := cfg.Telemetry.ShouldRecordSessions(); got != tc.want {
				t.Fatalf("ShouldRecordSessions() = %v, want %v", got, tc.want)
			}
		})
	}
}
