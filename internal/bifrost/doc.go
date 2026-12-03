// Package bifrost starts and stops an optional embedded Bifrost SDK service.
// Bifrost owns upstream provider API keys, custom provider routing, and
// protocol translation through github.com/maximhq/bifrost/core.
// Credentials live in the Bifrost JSON configuration file and environment
// variables, never in model-router's TOML configuration.
// Without config_path, Bifrost runs as an external service dialed over HTTP.
// Embedded mode is pure Go and requires no CGO.
package bifrost
