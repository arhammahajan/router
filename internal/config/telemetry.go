// Telemetry table: optional [telemetry] unifying usage accounting and the
// embedded observability/monitor HTTP server. Absent table means disabled
// (nil): no SQLite store, no recorder, no extra listener, zero hot-path
// overhead.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// DefaultTelemetryRetentionDays keeps 90 days of request history by default.
	DefaultTelemetryRetentionDays = 90
	// DefaultTelemetrySnapshotIntervalSeconds takes target/quota snapshots every 5 minutes.
	DefaultTelemetrySnapshotIntervalSeconds = 300
	// DefaultTelemetryCurrency is the default display currency.
	DefaultTelemetryCurrency = "USD"
	// DefaultTelemetryBackupIntervalHours disables scheduled backups by default (0 = disabled).
	DefaultTelemetryBackupIntervalHours = 0
	// DefaultTelemetryBackupKeep keeps 7 rotated backups by default.
	DefaultTelemetryBackupKeep = 7
	// DefaultTelemetryPricingSyncIntervalHours refreshes synced pricing every 24 hours by default.
	DefaultTelemetryPricingSyncIntervalHours = 24
	// OpenRouterPricingSyncURL is the canonical OpenRouter models catalog URL.
	OpenRouterPricingSyncURL = "https://openrouter.ai/api/v1/models"
)

// ModelPriceOverride specifies custom per-1M-token USD rates for a model or prefix.
type ModelPriceOverride struct {
	InputPerM        float64
	OutputPerM       float64
	CacheReadPerM    float64
	CacheWritePerM   float64
	CacheWrite1hPerM float64
}

// ProviderBudget defines an optional operator-configured spend/usage budget
// window for any provider (useful for providers without native quota APIs).
type ProviderBudget struct {
	Window        string  // "daily" | "weekly" | "monthly"
	LimitUSD      float64 // > 0 if spend-budgeted
	LimitRequests int64   // optional request cap
	LimitTokens   int64   // optional token cap
	Priority      int     // optional display priority (default 1)
}

// TelemetryConfig is the validated [telemetry] table.
type TelemetryConfig struct {
	// DBPath is the required non-empty SQLite database file path.
	DBPath string
	// Listen is an optional "host:port" bind address for the separate
	// embedded monitor UI and API server (e.g. "127.0.0.1:4001").
	// Empty means headless SQLite recording only.
	Listen string
	// AdminKey optionally protects the telemetry UI/API. Required when
	// Listen binds a non-loopback address.
	AdminKey string
	// RetentionDays prunes request rows older than N days (0 = keep forever).
	RetentionDays int
	// SnapshotIntervalSeconds controls periodic target/quota snapshots (0 = disabled).
	SnapshotIntervalSeconds int
	// Currency is the ISO display currency code (default "USD").
	Currency string
	// KeyLabels maps 12-hex SHA-256 key fingerprint -> friendly display label.
	// Raw API keys are hashed at config load time and never stored in SQLite.
	KeyLabels map[string]string
	// RawKeySecrets retains raw key strings from key_labels for redaction only.
	RawKeySecrets []string
	// Pricing holds optional per-model USD/1M token rate overrides.
	Pricing map[string]ModelPriceOverride
	// Budgets holds optional per-provider budget windows.
	Budgets map[string]ProviderBudget
	// BackupDir is an optional directory for rotated SQLite backups.
	// When empty, BackupManager defaults to <dir(db_path)>/backups.
	BackupDir string
	// BackupIntervalHours controls periodic SQLite backups (0 = disabled).
	BackupIntervalHours int
	// BackupKeep is the number of rotated backups to retain (default 7, >= 1).
	BackupKeep int
	// PricingSyncURL optionally syncs API list pricing from an OpenRouter-compatible
	// models endpoint ("" = disabled, "openrouter" resolves to OpenRouterPricingSyncURL).
	PricingSyncURL string
	// PricingSyncIntervalHours controls periodic pricing catalog sync (0 = disabled, default 24).
	PricingSyncIntervalHours int
	// RecordSessions controls whether hashed session keys and closed session-source
	// metadata are recorded on telemetry request rows. Nil defaults to true so
	// per-session prompt-cache hit rates work out of the box when [telemetry] is enabled.
	RecordSessions *bool
}

// ShouldRecordSessions reports whether telemetry should record hashed session
// keys and closed session-source metadata. Defaults to true when omitted.
func (c *TelemetryConfig) ShouldRecordSessions() bool {
	if c != nil && c.RecordSessions != nil {
		return *c.RecordSessions
	}
	return true
}

// KeyFingerprint returns a stable 12-hex-char SHA-256 prefix for a client API
// key so telemetry can group by key without ever storing the secret itself.
func KeyFingerprint(rawKey string) string {
	rawKey = strings.TrimSpace(rawKey)
	if rawKey == "" {
		return "anonymous"
	}
	sum := sha256.Sum256([]byte(rawKey))
	return hex.EncodeToString(sum[:6])
}

// MaskKeyHint returns a non-reversible short hint like "sk-...f3a1" for UI
// display without exposing the secret. Very short keys return "***".
func MaskKeyHint(rawKey string) string {
	rawKey = strings.TrimSpace(rawKey)
	if rawKey == "" {
		return "anonymous"
	}
	if len(rawKey) <= 8 {
		return "***"
	}
	prefix := rawKey[:3]
	if idx := strings.IndexByte(rawKey, '-'); idx > 0 && idx <= 6 {
		prefix = rawKey[:idx+1]
	}
	return prefix + "..." + rawKey[len(rawKey)-4:]
}

var telemetryKeys = map[string]bool{
	"db_path":                     true,
	"listen":                      true,
	"admin_key":                   true,
	"admin_key_env":               true,
	"admin_key_file":              true,
	"retention_days":              true,
	"snapshot_interval_seconds":   true,
	"currency":                    true,
	"key_labels":                  true,
	"pricing":                     true,
	"budgets":                     true,
	"backup_dir":                  true,
	"backup_interval_hours":       true,
	"backup_keep":                 true,
	"pricing_sync_url":            true,
	"pricing_sync_interval_hours": true,
	"record_sessions":             true,
}

var telemetryCurrencies = map[string]bool{
	"USD": true, "EUR": true, "GBP": true, "INR": true, "JPY": true,
	"CNY": true, "CAD": true, "AUD": true, "CHF": true, "KRW": true, "SGD": true,
}

func fillTelemetry(tab map[string]any, configDir string) (*TelemetryConfig, error) {
	if err := rejectUnknown(tab, telemetryKeys, "telemetry",
		" (supported: db_path, listen, admin_key, admin_key_env, admin_key_file, retention_days, snapshot_interval_seconds, currency, key_labels, pricing, budgets, backup_dir, backup_interval_hours, backup_keep, pricing_sync_url, pricing_sync_interval_hours, record_sessions)"); err != nil {
		return nil, err
	}
	rawPath, ok := tab["db_path"]
	if !ok {
		return nil, fmt.Errorf("telemetry.db_path is required")
	}
	dbPath, ok := asString(rawPath)
	if !ok || strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("telemetry.db_path must be a nonempty path")
	}
	out := &TelemetryConfig{
		DBPath:                   strings.TrimSpace(dbPath),
		RetentionDays:            DefaultTelemetryRetentionDays,
		SnapshotIntervalSeconds:  DefaultTelemetrySnapshotIntervalSeconds,
		Currency:                 DefaultTelemetryCurrency,
		KeyLabels:                map[string]string{},
		Pricing:                  map[string]ModelPriceOverride{},
		Budgets:                  map[string]ProviderBudget{},
		BackupIntervalHours:      DefaultTelemetryBackupIntervalHours,
		BackupKeep:               DefaultTelemetryBackupKeep,
		PricingSyncIntervalHours: DefaultTelemetryPricingSyncIntervalHours,
	}
	if v, ok := tab["listen"]; ok {
		s, ok := asString(v)
		if !ok {
			return nil, fmt.Errorf("telemetry.listen must be a host:port string")
		}
		s = strings.TrimSpace(s)
		if s != "" {
			host, portStr, err := net.SplitHostPort(s)
			if err != nil {
				return nil, fmt.Errorf("telemetry.listen must be a valid host:port (%v)", err)
			}
			port, err := strconv.Atoi(portStr)
			if err != nil || port < 0 || port > 65535 {
				return nil, fmt.Errorf("telemetry.listen port must be between 0 and 65535")
			}
			out.Listen = net.JoinHostPort(host, portStr)
		}
	}
	adminKey, err := resolveTelemetryAdminKey(tab, configDir)
	if err != nil {
		return nil, err
	}
	out.AdminKey = adminKey
	if out.Listen != "" && out.AdminKey == "" && !isLoopbackListen(out.Listen) {
		return nil, fmt.Errorf("telemetry: non-loopback listen address %q requires admin_key (or admin_key_env/admin_key_file)", out.Listen)
	}
	if v, ok := tab["retention_days"]; ok {
		n, ok := asInt(v)
		if !ok || n < 0 {
			return nil, fmt.Errorf("telemetry.retention_days must be an integer >= 0")
		}
		out.RetentionDays = int(n)
	}
	if v, ok := tab["snapshot_interval_seconds"]; ok {
		n, ok := asInt(v)
		if !ok || n < 0 {
			return nil, fmt.Errorf("telemetry.snapshot_interval_seconds must be an integer >= 0")
		}
		out.SnapshotIntervalSeconds = int(n)
	}
	if v, ok := tab["currency"]; ok {
		s, ok := asString(v)
		if !ok {
			return nil, fmt.Errorf("telemetry.currency must be a string")
		}
		cur := strings.ToUpper(strings.TrimSpace(s))
		if !telemetryCurrencies[cur] {
			return nil, fmt.Errorf("telemetry.currency %q is unsupported", cur)
		}
		out.Currency = cur
	}
	if raw, ok := tab["key_labels"]; ok {
		kt, ok := asTable(raw)
		if !ok {
			return nil, fmt.Errorf("telemetry.key_labels must be a table")
		}
		for k, val := range kt {
			label, ok := asString(val)
			if !ok || strings.TrimSpace(label) == "" {
				return nil, fmt.Errorf("telemetry.key_labels.%s must be a nonempty string", k)
			}
			rawKey := strings.TrimSpace(k)
			if rawKey == "" {
				return nil, fmt.Errorf("telemetry.key_labels keys must be nonempty")
			}
			out.RawKeySecrets = append(out.RawKeySecrets, rawKey)
			out.KeyLabels[KeyFingerprint(rawKey)] = strings.TrimSpace(label)
			// Also allow referencing by fingerprint directly if the operator supplied one.
			out.KeyLabels[rawKey] = strings.TrimSpace(label)
		}
	}
	if raw, ok := tab["pricing"]; ok {
		pt, ok := asTable(raw)
		if !ok {
			return nil, fmt.Errorf("telemetry.pricing must be a table")
		}
		priceAllowed := map[string]bool{"input": true, "output": true, "cache_read": true, "cache_write": true, "cache_write_1h": true}
		for model, mraw := range pt {
			mt, ok := asTable(mraw)
			if !ok {
				return nil, fmt.Errorf("telemetry.pricing.%s must be a table", model)
			}
			if err := rejectUnknown(mt, priceAllowed, "telemetry.pricing."+model,
				" (supported: input, output, cache_read, cache_write, cache_write_1h)"); err != nil {
				return nil, err
			}
			var r ModelPriceOverride
			if v, ok := mt["input"]; ok {
				f, ok := asNum(v)
				if !ok || f < 0 {
					return nil, fmt.Errorf("telemetry.pricing.%s.input must be >= 0", model)
				}
				r.InputPerM = f
			}
			if v, ok := mt["output"]; ok {
				f, ok := asNum(v)
				if !ok || f < 0 {
					return nil, fmt.Errorf("telemetry.pricing.%s.output must be >= 0", model)
				}
				r.OutputPerM = f
			}
			if v, ok := mt["cache_read"]; ok {
				f, ok := asNum(v)
				if !ok || f < 0 {
					return nil, fmt.Errorf("telemetry.pricing.%s.cache_read must be >= 0", model)
				}
				r.CacheReadPerM = f
			}
			if v, ok := mt["cache_write"]; ok {
				f, ok := asNum(v)
				if !ok || f < 0 {
					return nil, fmt.Errorf("telemetry.pricing.%s.cache_write must be >= 0", model)
				}
				r.CacheWritePerM = f
			}
			if v, ok := mt["cache_write_1h"]; ok {
				f, ok := asNum(v)
				if !ok || f < 0 {
					return nil, fmt.Errorf("telemetry.pricing.%s.cache_write_1h must be >= 0", model)
				}
				r.CacheWrite1hPerM = f
			}
			out.Pricing[strings.TrimSpace(model)] = r
		}
	}
	if raw, ok := tab["budgets"]; ok {
		bt, ok := asTable(raw)
		if !ok {
			return nil, fmt.Errorf("telemetry.budgets must be a table")
		}
		budgetAllowed := map[string]bool{
			"window": true, "limit_usd": true, "limit_requests": true, "limit_tokens": true, "priority": true,
		}
		for prov, braw := range bt {
			mt, ok := asTable(braw)
			if !ok {
				return nil, fmt.Errorf("telemetry.budgets.%s must be a table", prov)
			}
			if err := rejectUnknown(mt, budgetAllowed, "telemetry.budgets."+prov,
				" (supported: window, limit_usd, limit_requests, limit_tokens, priority)"); err != nil {
				return nil, err
			}
			b := ProviderBudget{Window: "monthly", Priority: 1}
			if v, ok := mt["window"]; ok {
				s, ok := asString(v)
				if !ok {
					return nil, fmt.Errorf("telemetry.budgets.%s.window must be a string", prov)
				}
				w := strings.ToLower(strings.TrimSpace(s))
				if w != "daily" && w != "weekly" && w != "monthly" {
					return nil, fmt.Errorf("telemetry.budgets.%s.window must be daily, weekly, or monthly", prov)
				}
				b.Window = w
			}
			if v, ok := mt["limit_usd"]; ok {
				f, ok := asNum(v)
				if !ok || f < 0 {
					return nil, fmt.Errorf("telemetry.budgets.%s.limit_usd must be >= 0", prov)
				}
				b.LimitUSD = f
			}
			if v, ok := mt["limit_requests"]; ok {
				n, ok := asInt(v)
				if !ok || n < 0 {
					return nil, fmt.Errorf("telemetry.budgets.%s.limit_requests must be >= 0", prov)
				}
				b.LimitRequests = n
			}
			if v, ok := mt["limit_tokens"]; ok {
				n, ok := asInt(v)
				if !ok || n < 0 {
					return nil, fmt.Errorf("telemetry.budgets.%s.limit_tokens must be >= 0", prov)
				}
				b.LimitTokens = n
			}
			if v, ok := mt["priority"]; ok {
				n, ok := asInt(v)
				if !ok || n < 1 {
					return nil, fmt.Errorf("telemetry.budgets.%s.priority must be >= 1", prov)
				}
				b.Priority = int(n)
			}
			if b.LimitUSD <= 0 && b.LimitRequests <= 0 && b.LimitTokens <= 0 {
				return nil, fmt.Errorf("telemetry.budgets.%s requires at least one positive limit (limit_usd, limit_requests, or limit_tokens)", prov)
			}
			out.Budgets[strings.TrimSpace(prov)] = b
		}
	}
	if v, ok := tab["backup_dir"]; ok {
		s, ok := asString(v)
		if !ok {
			return nil, fmt.Errorf("telemetry.backup_dir must be a string")
		}
		out.BackupDir = strings.TrimSpace(s)
	}
	if v, ok := tab["backup_interval_hours"]; ok {
		n, ok := asInt(v)
		if !ok || n < 0 {
			return nil, fmt.Errorf("telemetry.backup_interval_hours must be an integer >= 0")
		}
		out.BackupIntervalHours = int(n)
	}
	if v, ok := tab["backup_keep"]; ok {
		n, ok := asInt(v)
		if !ok || n < 1 {
			return nil, fmt.Errorf("telemetry.backup_keep must be an integer >= 1")
		}
		out.BackupKeep = int(n)
	}
	if v, ok := tab["pricing_sync_url"]; ok {
		s, ok := asString(v)
		if !ok {
			return nil, fmt.Errorf("telemetry.pricing_sync_url must be a string")
		}
		s = strings.TrimSpace(s)
		if s != "" {
			if strings.EqualFold(s, "openrouter") {
				out.PricingSyncURL = OpenRouterPricingSyncURL
			} else {
				u, err := url.Parse(s)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return nil, fmt.Errorf("telemetry.pricing_sync_url must be \"openrouter\" or a valid http:// or https:// URL")
				}
				out.PricingSyncURL = s
			}
		}
	}
	if v, ok := tab["pricing_sync_interval_hours"]; ok {
		n, ok := asInt(v)
		if !ok || n < 0 {
			return nil, fmt.Errorf("telemetry.pricing_sync_interval_hours must be an integer >= 0")
		}
		out.PricingSyncIntervalHours = int(n)
	}
	if v, ok := tab["record_sessions"]; ok {
		b, ok := asBool(v)
		if !ok {
			return nil, fmt.Errorf("telemetry.record_sessions must be a boolean")
		}
		out.RecordSessions = &b
	}
	return out, nil
}

func resolveTelemetryAdminKey(tab map[string]any, configDir string) (string, error) {
	if v, ok := tab["admin_key"]; ok {
		s, ok := asString(v)
		if !ok {
			return "", fmt.Errorf("telemetry.admin_key must be a string")
		}
		if s = strings.TrimSpace(s); s != "" {
			return s, nil
		}
	}
	if v, ok := tab["admin_key_env"]; ok {
		name, ok := asString(v)
		if !ok || strings.TrimSpace(name) == "" {
			return "", fmt.Errorf("telemetry.admin_key_env must be a nonempty string")
		}
		val, found := os.LookupEnv(strings.TrimSpace(name))
		if !found || strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("telemetry.admin_key_env %q is unset or empty", strings.TrimSpace(name))
		}
		return strings.TrimSpace(val), nil
	}
	if v, ok := tab["admin_key_file"]; ok {
		p, ok := asString(v)
		if !ok || strings.TrimSpace(p) == "" {
			return "", fmt.Errorf("telemetry.admin_key_file must be a nonempty path")
		}
		path := strings.TrimSpace(p)
		if !filepath.IsAbs(path) && configDir != "" {
			path = filepath.Join(configDir, path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("telemetry: cannot read admin_key_file")
		}
		s := strings.TrimSpace(string(data))
		if s == "" {
			return "", fmt.Errorf("telemetry: admin_key_file is empty")
		}
		return s, nil
	}
	return "", nil
}

func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
