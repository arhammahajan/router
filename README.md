# router

`router` is a Go gateway for OpenAI Chat Completions, OpenAI Responses, Anthropic Messages, Gemini, and local llama.cpp models. It forwards same-dialect requests natively and translates across all twelve cross-dialect pairs.

The repository builds with Go 1.27.4 or later. It embeds the CLIProxyAPI v8 SDK and the pure-Go Bifrost SDK (`github.com/maximhq/bifrost/core`) for optional in-process proxy startup, and uses `github.com/pelletier/go-toml/v2` for TOML configuration parsing.

This Go router daemon supersedes the previous Python implementation and is the production service.

## Install

On Linux or macOS, x86-64 or ARM64:

```bash
curl -fsSL https://raw.githubusercontent.com/arhammahajan/router/main/install.sh | sh
```

Then create a config and start the router, now and whenever you log in:

```bash
router setup
```

Setup prints the config's path and the API key your clients need. Add a provider to the config, run `router restart`, and check `router models`.

The script installs `routerd` and the `router` CLI in `~/.local/bin`, and example configs in `~/.local/share/router`. Run it again to upgrade; it never changes your config. Linux needs glibc 2.34 or newer (Ubuntu 22.04, Debian 12, RHEL 9), so Alpine is not supported. macOS needs version 13 or newer. See [Install and roll back](RELEASE.md) for versions, other locations, and removal.

## Build from source

Build and run the router binary from the repository root:

```bash
go build -o routerd ./cmd/routerd
./routerd --config router-dev.toml
./routerd --validate-config --config router-dev.toml
./routerd --check-readiness --config router-dev.toml
./routerd --version
```

The router reads TOML and JSON configuration files. For local tests, copy [config.example.toml](config.example.toml) and keep dummy keys rather than pointing at a file with real credentials. All providers use the unified `[providers.<name>]` schema (`[providers.cliproxyapi]`, `[providers.bifrost]`, `[providers.llama_cpp]`, `[providers.strata]`, `[providers.basalt]`, and custom `[providers.<name>]`). The default example fronts CLIProxyAPI: it needs only `[server]`, `[retry]`, and `[providers.cliproxyapi]` (`base_url`, `api_key`, optional `config_path`, optional `passthrough`), with no custom providers, `[[models]]`, or `[catalog]` sections. Alternatively, `[providers.bifrost]` fronts an external `bifrost-http` gateway or runs the embedded pure-Go Bifrost SDK from a Bifrost JSON config (see [bifrost.example.json](bifrost.example.json)). Model names are discovered from the proxy (for example as opaque `opencode-go/...` IDs); the generated proxy provider defaults to OpenAI Chat while model-router keeps cross-dialect translation (or forwards Chat, Responses, and Anthropic natively when `passthrough = true`). Upstream AI/OAuth credentials live only in the proxy config/env (see [cliproxyapi.example.yaml](cliproxyapi.example.yaml) and [bifrost.example.json](bifrost.example.json)), never in the router TOML.

Flags `--host` and `--port` override `server.host` and `server.port`. On `SIGINT` or `SIGTERM`, the server stops admitting new work, drains active requests for up to 10 seconds, and closes remaining connections. See [Configuration and CLI](docs/configuration.md) for config discovery, environment loading, exit codes, and all supported sections.

## Companion tools

The `router` CLI in `cmd/router` sets up, manages, and inspects the router daemon (through systemd or launchd, or directly without them), lists/picks models, validates configs offline, streams logs, and summarizes telemetry usage:

```bash
go build -o router ./cmd/router
./router setup
./router start [--config PATH] [--foreground] [--wait DURATION]
./router stop
./router restart [--wait DURATION]
./router status [--json]
./router models [--json] [--pick]
./router providers [--config PATH] [--json]
./router validate [--config PATH]
./router logs [--follow] [-n LINES]
./router usage [--days N] [--by day|model|provider] [--json] [PATH]
```

Run `router help` to print the full command list.

## Endpoints

| Endpoint | Behavior |
| --- | --- |
| `POST /v1/chat/completions`, `/chat/completions` | Chat Completions native passthrough or translation to Anthropic, Responses, or Gemini |
| `POST /v1/responses`, `/responses` | Responses native passthrough or translation to Chat, Anthropic, or Gemini |
| `POST /v1/messages`, `/messages` | Anthropic Messages native passthrough or translation to Chat, Responses, or Gemini |
| `POST /v1/messages/count_tokens`, `/v1/responses/input_tokens`, Gemini `:countTokens` | Token counting for every upstream dialect, local servers included |
| `POST /v1/embeddings`, `/v1/images/*`, `/v1/audio/*`, `/v1/moderations`, `/v1/rerank`, Gemini `:embedContent` and similar | Relayed to the provider of the named model |
| `/v1/files`, `/v1/batches`, `/v1/messages/batches`, `/v1beta/files`, and other account resources | Relayed to providers with `account_apis = true` |
| `/v1/realtime`, Gemini Live | WebSocket relay |
| `/v1/projects/.../publishers/...` | Vertex AI paths for Gemini and Claude models |
| `POST /v1beta/models/{name}:generateContent`, `:streamGenerateContent` | Gemini native passthrough or translation to Chat, Responses, or Anthropic |
| `GET /v1/models`, `/models` | Header-authenticated canonical model list with `metadata.router` |
| `GET /muse-code/models`, `/v1/muse-code/models` | Header-authenticated Muse model projection from cached snapshots |
| `GET /codex/models`, `/v1/codex/models` | Header-authenticated model catalog for [Codex CLI](docs/features.md#codex-cli) |
| `GET /v1beta/models`, `/v1beta/models/{id}` | Gemini model discovery with header or `?key=` authentication |
| `GET /`, `/livez`, `/readyz`, `/diagnostics` | Build info, liveness check, readiness check, and authenticated diagnostics |

See [Endpoints and protocol translation](docs/endpoints-and-translation.md) for versioned path aliases, Gemini query rules, strict and lossy translation policies, reasoning controls, and streaming guarantees.

## Documentation

- [Configuration and CLI](docs/configuration.md) documents CLI flags, exit codes, `[server]`, `[retry]`, unified `[providers.*]` (`[providers.cliproxyapi]`, `[providers.bifrost]`, `[providers.llama_cpp]`, `[providers.strata]`, `[providers.basalt]`, and custom providers), `[[models]]`, `[aliases]`, capability overrides, `[catalog]`, `[discovery_cache]`, `[telemetry]`, `[search]`, and diagnostics. Start with `[providers.cliproxyapi]` and [cliproxyapi.example.yaml](cliproxyapi.example.yaml) for the default setup, or `[providers.bifrost]` and [bifrost.example.json](bifrost.example.json) for Bifrost.
- [Endpoints and protocol translation](docs/endpoints-and-translation.md) documents the shared IR architecture, HTTP endpoints, Gemini 4 extensions, reasoning translation, and all six bidirectional dialect pairs.
- [Transport, security, and scope](docs/transport-and-security.md) documents client and upstream authentication, header isolation, retries, admission bounds, behavior changes compared to Python, known limits, and deferred milestones.
- [Verification and release archives](docs/verification-and-releases.md) documents Go test commands and development release builds.
- [Feature tracker](docs/features.md) tracks shipped and planned work for orchestration and the router.
- [Install and roll back](RELEASE.md) documents archive verification, staged cutover from Python, and rollback.

## Verification

```bash
go build -o /tmp/routerd ./cmd/routerd
go vet ./... && gofmt -l internal cmd
go test -count=1 ./...
go test -race -count=1 ./...
```

See [Verification and release archives](docs/verification-and-releases.md) for local checks and release archive builds.

## License

`router` is licensed under the [GNU General Public License v3.0 or later](LICENSE) (`SPDX-License-Identifier: GPL-3.0-or-later`).

