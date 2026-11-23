# model-router

`model-router` is a Go gateway for OpenAI Chat Completions, OpenAI Responses, Anthropic Messages, Gemini, and local llama.cpp models. It forwards same-dialect requests natively and translates across all twelve cross-dialect pairs.

The repository builds with Go 1.26.10 or later. It embeds the CLIProxyAPI v8 SDK for optional proxy startup and uses `github.com/pelletier/go-toml/v2` for TOML configuration parsing.

The previous Python implementation lives in [model-router-legacy](https://github.com/arhammahajan/model-router-legacy) and remains the production baseline while milestones 4 through 6 are in progress.

## Quick start

Build and run the router binary from the repository root:

```bash
go build -o model-router-go ./cmd/model-router
./model-router-go --config router-dev.toml
./model-router-go --validate-config --config router-dev.toml
./model-router-go --check-readiness --config router-dev.toml
./model-router-go --version
```

The router reads TOML and JSON configuration files. For local tests, copy [config.example.toml](config.example.toml) and keep dummy keys rather than pointing at a file with real credentials. The default example fronts CLIProxyAPI: it needs only `[server]`, `[retry]`, and `[cliproxyapi]` (`base_url`, `api_key`, optional `config_path`), with no `[providers.*]`, `[[models]]`, or `[catalog]` sections. Model names are discovered from the proxy as opaque `opencode-go/...` IDs; the generated `cliproxyapi` provider speaks OpenAI Chat while model-router keeps cross-dialect translation. Upstream AI/OAuth credentials live only in the CLIProxyAPI YAML/env (see [cliproxyapi.example.yaml](cliproxyapi.example.yaml)), never in the router TOML.

Flags `--host` and `--port` override `server.host` and `server.port`. On `SIGINT` or `SIGTERM`, the server stops admitting new work, drains active requests for up to 10 seconds, and closes remaining connections. See [Configuration and CLI](docs/configuration.md) for config discovery, environment loading, exit codes, and all supported sections.

## Companion tools

The `router` CLI in `cmd/router` manages and inspects the model-router daemon (systemd-first with direct-spawn fallback), lists/picks models, validates configs offline, streams logs, and summarizes accounting usage:

```bash
go build -o router ./cmd/router
./router start [--config PATH] [--foreground] [--wait DURATION]
./router stop
./router restart [--wait DURATION]
./router status [--json]
./router models [--json] [--pick]
./router validate [--config PATH]
./router logs [--follow] [-n LINES]
./router usage [--days N] [--by day|model] [--json] [PATH]
./router proxy status [--json]
./router proxy models [--json]
./router proxy plugins [--json]
./router proxy plugin enable|disable --id ID [--json]
./router proxy accounts [--json]
```

Run `router help` to print the full command list. The `router proxy` family inspects the CLIProxyAPI proxy: mode (disabled/external/embedded from `[cliproxyapi]`), sanitized endpoint, live reachability and model count, the model inventory with opaque IDs, the plugin inventory, and a sanitized credential summary. Plugin enable/disable uses the proxy management API and needs `CLIPROXYAPI_MANAGEMENT_KEY`, which is separate from the proxy inference key in the router config (no fallback is attempted).

The `harness` CLI in `cmd/harness` launches coding tools against the router, manages provider profiles in `internal/harness/profiles`, controls the router service, and provides the `spaces` helper commands used by [tmux-spaces](plugins/tmux-spaces/README.md).

```bash
go build -o harness ./cmd/harness
./harness claude                     # launch the default profile or pick when two or more exist
./harness claude profile default     # launch the unmodified default profile
./harness profile list               # list defaults, custom profiles, and native Antigravity profiles
./harness profile list --agent claude
./harness profile create claude_alt --agent claude --seed-from claude
./harness profile claude/claude_alt  # qualify a profile name shared by multiple agents
./harness router status              # systemd-first router control
./harness models                     # interactive model picker over /v1/models
./harness usage --by model           # token and cost rollups from the optional accounting log
./harness doctor                     # whole-stack health report
./harness spaces hooks status        # spaces helper entry point
```

Run `harness help` to print the full command list.

## Endpoints

| Endpoint | Behavior |
| --- | --- |
| `POST /v1/chat/completions`, `/chat/completions` | Chat Completions native passthrough or translation to Anthropic, Responses, or Gemini |
| `POST /v1/responses`, `/responses` | Responses native passthrough or translation to Chat, Anthropic, or Gemini |
| `POST /v1/messages`, `/messages` | Anthropic Messages native passthrough or translation to Chat, Responses, or Gemini |
| `POST /v1/messages/count_tokens`, `/messages/count_tokens` | Anthropic token-count passthrough when declared or first-party |
| `POST /v1beta/models/{name}:generateContent`, `:streamGenerateContent` | Gemini native passthrough or translation to Chat, Responses, or Anthropic |
| `GET /v1/models`, `/models` | Header-authenticated canonical model list with `metadata.router` |
| `GET /muse-code/models`, `/v1/muse-code/models` | Header-authenticated Muse model projection from cached snapshots |
| `GET /v1beta/models`, `/v1beta/models/{id}` | Gemini model discovery with header or `?key=` authentication |
| `GET /`, `/livez`, `/readyz`, `/diagnostics` | Build info, liveness check, readiness check, and authenticated diagnostics |

See [Endpoints and protocol translation](docs/endpoints-and-translation.md) for versioned path aliases, Gemini query rules, strict and lossy translation policies, reasoning controls, and streaming guarantees.

## Documentation

- [Configuration and CLI](docs/configuration.md) documents CLI flags, exit codes, `[server]`, `[retry]`, `[cliproxyapi]`, `[providers.*]`, `[[models]]`, capability overrides, `[catalog]`, `[llama_cpp]`, `[discovery_cache]`, `[accounting]`, `[search]`, and diagnostics. Start with the `[cliproxyapi]` section and [cliproxyapi.example.yaml](cliproxyapi.example.yaml) for the default setup.
- [Endpoints and protocol translation](docs/endpoints-and-translation.md) documents the shared IR architecture, HTTP endpoints, Gemini 4 extensions, reasoning translation, and all six bidirectional dialect pairs.
- [Transport, security, and scope](docs/transport-and-security.md) documents client and upstream authentication, header isolation, retries, admission bounds, behavior changes compared to Python, known limits, and deferred milestones.
- [Verification and release archives](docs/verification-and-releases.md) documents test commands, conformance coverage, recorded Python baseline divergences, and development release builds.
- [Feature tracker](docs/features.md) tracks shipped and planned work for `tmux-spaces`, orchestration, `harness`, and the router.
- [Install and roll back](RELEASE.md) documents archive verification, staged cutover from Python, and rollback.
- [tmux-spaces](plugins/tmux-spaces/README.md) documents the tmux navigator plugin and Attention Inbox.

## Verification

```bash
go build -o /tmp/model-router-go ./cmd/model-router
go vet ./... && gofmt -l internal cmd
go test -count=1 ./...
go test -race -count=1 ./...
python3 conformance/run.py --backend go --go-bin /tmp/model-router-go
python3 conformance/test_run.py
```

See [Verification and release archives](docs/verification-and-releases.md) for conformance details, Python baseline comparisons, and release archive builds.
