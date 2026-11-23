// Package cliproxy owns the CLIProxyAPI SDK lifecycle for model-router.
//
// # Design comparison
//
// Two structural designs were compared for integrating CLIProxyAPI
// (github.com/router-for-me/CLIProxyAPI), which owns all upstream API
// keys and OAuth credentials (including OpenCode via the
// massiveits/opencode-go-cliproxyapi dynamic extension), while
// model-router owns inter-API-spec translation:
//
//  1. HTTP-only wrapper: model-router treats CLIProxyAPI as an ordinary
//     upstream provider and dials a separately running proxy over HTTP.
//     No SDK dependency, no in-process lifecycle, minimal coupling — but
//     operators must always run, supervise and upgrade a second process,
//     and single-binary deployments are impossible.
//
//  2. Embedded service SDK (selected): model-router embeds the CLIProxyAPI
//     Service through its public SDK (sdk/config for YAML loading,
//     sdk/cliproxy for Service construction and lifecycle). The embedded
//     service owns proxy listening, auth and plugins exactly as configured
//     by its YAML file; model-router only supervises startup, cancellation
//     and shutdown. A separately running proxy stays supported: when no
//     embedded config path is set, this package performs no process
//     management and the proxy is dialed over HTTP like any other upstream.
//
// The selected design is (2) with the external-proxy case reduced to (1):
// Settings selects Disabled (nothing configured), External (base_url set,
// no config_path: dial a separately running proxy, no SDK lifecycle) or
// Embedded (config_path set: build and supervise the SDK Service).
// model-router never imports upstream internal packages and never stores
// upstream credentials: only the public sdk/config and sdk/cliproxy APIs
// are used, and credential files remain owned by the CLIProxyAPI YAML and
// its auth store.
//
// # Ownership boundary
//
//   - This package owns SDK lifecycle only: settings validation, embedded
//     Service build/run/shutdown, cancellation and startup-error handling.
//   - Config parsing is NOT owned here. The agreed contract is the
//     [cliproxyapi] table with base_url, api_key and config_path, surfaced
//     as Config.CLIProxyAPI{BaseURL, APIKey, ConfigPath} by the config
//     worker. This package mirrors those three fields verbatim in Settings
//     (see FromFields) so the parent wiring is a one-line translation and
//     never a second parser.
//   - The generated "cliproxyapi" provider entry and its discovery are
//     owned by the config/router workers: config synthesizes cfg.Catalog
//     (proxy /v1/models + bearer auth + catch-all rule) so the existing
//     catalog worker performs discovery with no extra pipeline. No proxy
//     discovery worker is needed or provided here. ProviderName aliases
//     the config worker's canonical spelling so the two can never diverge.
//   - CI toolchain and release-script changes are owned by the parent.
//
// # CGO posture
//
// External mode compiles and runs with CGO_ENABLED=0: the SDK packages
// used here build without CGO. Embedded dynamic-plugin support (loading
// .so extensions such as the OpenCode provider) requires CGO_ENABLED=1 at
// build time, like any plugin host. No CGO is used by this package itself.
package cliproxy
