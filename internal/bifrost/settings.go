package bifrost

import (
	"fmt"
	"net/url"
	"strings"
)

// Mode selects the lifecycle this package performs.
type Mode int

const (
	// Disabled means no [bifrost] settings were provided: no lifecycle,
	// no dialing, no behavior change.
	Disabled Mode = iota
	// External means base_url is set without config_path: a separately
	// running Bifrost gateway is dialed over HTTP and no SDK service is managed.
	External
	// Embedded means config_path is set: the Bifrost SDK client and its
	// HTTP adapter are built from the JSON file and supervised in-process.
	Embedded
)

// Settings mirrors Config.Bifrost{BaseURL, APIKey, ConfigPath} field for
// field so parent wiring stays a one-line translation. It carries no
// upstream provider credentials: provider keys live in the Bifrost JSON
// configuration file and environment variables, never here.
type Settings struct {
	// BaseURL is the Bifrost origin the router dials, e.g.
	// "http://127.0.0.1:8080/v1". Required in both External and Embedded
	// modes; in Embedded mode the in-process HTTP server binds to its host:port.
	BaseURL string
	// APIKey is the credential model-router presents to Bifrost (and in
	// Embedded mode, the bearer/API key enforced on all routes). It may use
	// ${ENV_VAR} expansion performed by the config layer; this package treats
	// it as opaque and never logs it.
	APIKey string
	// ConfigPath is the optional Bifrost JSON configuration file enabling the
	// embedded SDK lifecycle. Empty selects External (or Disabled).
	ConfigPath string
}

// FromFields builds Settings from the agreed [bifrost] contract fields:
//
//	bifrost.FromFields(cfg.Bifrost.BaseURL, cfg.Bifrost.APIKey, cfg.Bifrost.ConfigPath)
func FromFields(baseURL, apiKey, configPath string) Settings {
	return Settings{
		BaseURL:    strings.TrimSpace(baseURL),
		APIKey:     strings.TrimSpace(apiKey),
		ConfigPath: strings.TrimSpace(configPath),
	}
}

// Mode reports the lifecycle implied by s. ConfigPath set wins over
// BaseURL: an explicit embedded JSON config plus an explicit dial URL is
// Embedded mode with an operator-asserted address.
func (s Settings) Mode() Mode {
	if strings.TrimSpace(s.ConfigPath) != "" {
		return Embedded
	}
	if strings.TrimSpace(s.BaseURL) != "" {
		return External
	}
	return Disabled
}

// Validate enforces the agreed contract. Messages name fields, never values.
func (s Settings) Validate() error {
	base := strings.TrimSpace(s.BaseURL)
	key := strings.TrimSpace(s.APIKey)
	path := strings.TrimSpace(s.ConfigPath)
	if path == "" && base == "" {
		if key != "" {
			return fmt.Errorf("bifrost: 'api_key' requires 'base_url' or 'config_path'")
		}
		return nil
	}
	if path != "" && base == "" {
		return fmt.Errorf("bifrost: 'base_url' is required when 'config_path' is set")
	}
	if base != "" {
		if err := checkBaseURL(base); err != nil {
			return err
		}
	}
	// Existence and readability of config_path are checked at build time so
	// Validate stays free of I/O.
	return nil
}

// checkBaseURL mirrors the router's bare-origin policy: http(s), no userinfo,
// query, or fragment.
func checkBaseURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("bifrost: 'base_url' must start with http:// or https://")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("bifrost: 'base_url' must start with http:// or https://")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return fmt.Errorf("bifrost: 'base_url' must be a bare http(s) origin/path without userinfo, query or fragment")
	}
	return nil
}
