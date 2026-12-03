package bifrost

import (
	"fmt"
	"net/netip"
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
	var parsedBase *url.URL
	if base != "" {
		u, err := checkBaseURL(base)
		if err != nil {
			return err
		}
		parsedBase = u
	}
	if path != "" && parsedBase != nil {
		if parsedBase.Scheme != "http" {
			return fmt.Errorf("bifrost: 'base_url' must use http:// in embedded mode ('config_path' set)")
		}
		if key == "" && !isLoopbackHost(parsedBase.Hostname()) {
			return fmt.Errorf("bifrost: 'api_key' is required when 'config_path' is set with a non-loopback 'base_url'")
		}
	}
	// Existence and readability of config_path are checked at build time so
	// Validate stays free of I/O.
	return nil
}

// checkBaseURL mirrors the router's bare-origin policy: http(s), no userinfo,
// query, or fragment.
func checkBaseURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("bifrost: 'base_url' must start with http:// or https://")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("bifrost: 'base_url' must start with http:// or https://")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return nil, fmt.Errorf("bifrost: 'base_url' must be a bare http(s) origin/path without userinfo, query or fragment")
	}
	return u, nil
}

// isLoopbackHost reports whether host is a literal loopback IP (127.0.0.0/8 or
// ::1) or "localhost", without performing DNS I/O.
func isLoopbackHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.IsLoopback()
}
