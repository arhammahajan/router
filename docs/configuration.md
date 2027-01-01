# Configuration and CLI

This reference documents the CLI flags, exit codes, configuration sections, discovery behavior, usage accounting, opt-in search replacement, and operational checks for the Go model router.

## First-run setup

`router setup` prepares a new installation:

1. It writes `~/.config/router/router.toml` with a random API key and commented provider examples. The router accepts only clients that send the key, because otherwise any web page you open could send requests to it.
2. It creates a service that starts the router when you log in and restarts it after a crash: the systemd user unit `router.service` on Linux, or the launchd agent `io.github.arhammahajan.router` on macOS. On Linux without systemd it creates none, and you run `router start` yourself.
3. It starts the router.

Setup never changes a config or service that exists, so you can run it again. It follows `ROUTER_CONFIG` and `ROUTER_BIN` when they are set.

The service does not see variables from your shell. Put provider keys in `~/.config/ai/credentials.env`, one `NAME=value` per line, and name them with `api_key_env`.

On a server, systemd stops your services when you log out. To keep the router running, and start it at boot, run `loginctl enable-linger`.

`router start`, `stop`, `restart`, `status`, and `logs` use the service when there is one. They find the router through the host, port, and key in the config, unless `ROUTER_URL` or `ROUTER_API_KEY` is set.

## CLI flags and exit codes

Build and run the router binary from the repository root:

```bash
go build -o routerd ./cmd/routerd
./routerd --config router-dev.toml
./routerd --validate-config --config router-dev.toml
./routerd --check-readiness --config router-dev.toml
./routerd --version
```

Running the binary without a check flag starts the HTTP server. Do not point a quick test at a configuration file that holds real credentials. Use fixtures shaped like `config.example.toml` with dummy keys.

The loader accepts TOML and JSON configuration files and preserves integer tokens exactly. When neither `--config` nor `-c` is passed, the router checks filenames in this order:

1. `router.toml`
2. `router.json`
3. `config.toml`
4. `config.json`
5. YAML filenames

YAML configuration files trigger an explicit migration error. Convert YAML files to TOML or JSON before running the router. For unknown filename suffixes, the loader tries JSON first and then TOML. Passing `--config` and `-c` together uses last-value precedence across both flags.

| Flag | Behavior |
| --- | --- |
| `--config`, `-c` | Sets the configuration file path. Both flags share last-value behavior. An explicit empty value exits with code 2. |
| `--host` | Overrides `server.host`. An explicit empty value exits with code 2. |
| `--port` | Overrides `server.port`. Zero or out-of-range ports exit with code 2. |
| `--validate-config` | Validates configuration offline without discovery cache or network I/O, prints JSON on the final stdout line, and exits. |
| `--check-readiness`, `--check` | Makes one bounded attempt per configured discovery source, prints JSON on the final stdout line, and exits with readiness status. |
| `--offline` | Skips cache and discovery during `--check-readiness` or `--check`, reports indeterminate readiness, and exits with code 4. `--offline --validate-config` is allowed. Combining `--offline` with serve mode is a usage error and exits with code 2. |
| `--version` | Prints version output and exits without loading configuration. Help flags also exit without loading configuration. |
| `--env-file` | Loads environment variables from a file before optional default credential files. This flag is repeatable. Existing process environment values win, including present-empty values. Across multiple files, the first file wins. |
| `--no-default-env` | Disables automatic loading of default credential files. |
| `--api-key` | Overrides configured ingress keys after trimming whitespace and removing duplicates. This flag cannot be combined with `server.bearer_session_compat = true`. |
| `--verbose` | Logs bounded router configuration counts. It does not enable provider, dependency, or request-body logging. |

Unexpected positional arguments exit with code 2.

When the server receives `SIGINT` or `SIGTERM`, it stops admitting new work, cancels and joins discovery workers, and drains active requests for up to 10 seconds. During that drain window, the discovery cache runs a best-effort flush. After the 10-second bound, the server force-closes remaining connections and closes idle upstream pools before exiting.

| Exit code | Meaning |
| --- | --- |
| `0` | Success. Returned by a clean serve exit, a valid `--validate-config`, or a ready `--check-readiness`. |
| `1` | Runtime or bind failure during serve mode. |
| `2` | Configuration error or flag misuse, including explicit empty host or config values, zero or out-of-range ports, unexpected positional arguments, and offline serve mode. |
| `3` | Not ready during online `--check-readiness` or `--check`. |
| `4` | Indeterminate readiness during `--offline --check-readiness` or `--offline --check`. |

## Server settings

Configure the HTTP listener, ingress authentication, limits, and timeouts in `[server]`.

| Key | Description |
| --- | --- |
| `host` | Bind address for the HTTP listener. |
| `port` | Bind port for the HTTP listener. |
| `auth_mode` | Ingress authentication mode. Accepted values are `none` and `required`. |
| `api_keys` | List of ingress API keys accepted by the router. |
| `allow_dynamic_routes` | Enables or disables dynamic routing. |
| `max_body_bytes` | Maximum request body size in bytes. |
| `max_connections` | Maximum concurrent ingress connections. |
| `max_generations` | Maximum concurrent generation requests. |
| `generation_queue_timeout` | Maximum time in seconds a generation request waits for a free `max_generations` slot before returning HTTP 503 with `Retry-After: 1`. Defaults to `30`. Must be a finite number `>= 0`; `0` disables queuing and returns HTTP 503 immediately. Waiting counts against the request's absolute `retry.deadline`, and queued requests read the bounded request body first so client disconnects cancel the wait. |
| `header_read_timeout` | Timeout for reading request headers. |
| `body_read_timeout` | Timeout for reading request bodies. |
| `write_timeout` | Timeout for writing responses. |
| `stream_keepalive_interval` | Optional interval in seconds between WHATWG SSE keepalive comments (`: keepalive\n\n`) emitted to downstream clients during long silent pauses on committed `2xx` `text/event-stream` streams. Defaults to `0` (disabled, zero wrapper overhead). Must be a finite number `>= 0`. Never commits HTTP 200 early, never writes to non-SSE or error responses, and waits for a clean SSE event boundary on native passthrough streams. |
| `response_store_ttl` | Seconds to keep answers of translated Responses requests, so that `previous_response_id` works on them. Defaults to `0` (off). The store holds prompts and answers in memory only. See [Stored responses](endpoints-and-translation.md#stored-responses). |
| `response_store_max_bytes` | Memory bound of that store. The oldest answers go first. Defaults to 64 MiB. |
| `code_assist_light_model` | Model that Code Assist clients use for small background work such as chat titles, for example `opencode-go/hy4-flash-none`. Use an ID from the `fetchAvailableModels` list. Defaults to the first listed model at its lowest effort, which also applies when the named model is not listed. |
| `bearer_session_compat` | Enables keyless bearer session compatibility on Chat and Gemini generation ingress. Defaults to `false`. Setting this key to `true` requires zero effective ingress API keys. |

`ROUTER_API_KEY` and `ROUTER_API_KEYS` supply environment variable fallback for ingress API keys. The former `MODEL_ROUTER_API_KEY` and `MODEL_ROUTER_API_KEYS` names remain supported as legacy aliases. When `auth_mode = "none"`, the router ignores those environment variables, while configured `api_keys` still conflict with `auth_mode = "none"`. When `auth_mode = "required"`, the router requires at least one effective ingress key.

## Retry policy

Configure upstream retries and absolute request deadlines in `[retry]`.

| Key | Description |
| --- | --- |
| `max_attempts` | Maximum upstream attempts, from 1 to 20. |
| `statuses` | List of retryable HTTP status codes. Only `429` and `5xx` codes are allowed. |
| `connect_errors` | Controls retries on upstream connection errors. |
| `backoff_base` | Base delay between retry attempts. |
| `backoff_max` | Maximum backoff delay between retry attempts. |
| `deadline` | Absolute deadline covering request preparation, attempts, backoff, and full stream consumption. The clock starts at handler entry. |

## CLIProxyAPI upstream (default)

The default setup fronts CLIProxyAPI under `[providers.cliproxyapi]` instead of
configuring upstream providers directly. Upstream AI/OAuth credentials live
only in the CLIProxyAPI YAML file and environment, never in the router TOML.

```toml
[providers.cliproxyapi]
base_url = "http://127.0.0.1:8317/v1"
api_key = "replace-this-proxy-key"
# api_key_env = "CLIPROXYAPI_API_KEY"  # alternative: read the key from env
# config_path = "/path/to/cliproxyapi-config.yaml"  # optional embedded mode
# passthrough = true  # forward Chat, Responses, and Anthropic natively
```

`[providers.cliproxyapi]` accepts all shared `[providers.<name>]` common fields
(`base_url`, `api_key`, `api_key_env`, `api_key_file`, `auth_header`, `headers`,
`compatibility`, `timeout`, `stream_idle_timeout`, `first_byte_timeout`,
`anthropic_beta`, `anthropic_beta_allow`, `prompt_cache_hints`,
`strip_claude_billing_header`) plus these CLIProxyAPI-specific keys:

| Key | Description |
| --- | --- |
| `base_url` | Proxy base URL. Defaults to `http://127.0.0.1:8317/v1`. |
| `api_key`, `api_key_env`, `api_key_file` | Proxy access key supplied inline, from an environment variable, or from a file. This is the client key in the proxy's `access.api-keys` list, not an upstream provider credential. |
| `auth_header` | Optional custom upstream authentication header name. When omitted, follows the effective egress dialect (`Authorization: Bearer` for OpenAI, `x-api-key` for Anthropic, `x-goog-api-key` for Gemini). |
| `headers` | Trusted static headers sent on proxy discovery probes and generation requests. |
| `compatibility` | Translation compatibility mode, either `strict` (default) or `lossy`. |
| `timeout` | Generation request timeout in seconds. Defaults to `600` (`600s`). Separate from `probe_timeout`. |
| `config_path` | Optional path to a CLIProxyAPI YAML file. When set, model-router runs the SDK service embedded in-process; when omitted, it dials an external proxy listener. |
| `passthrough` | When `true`, natively forwards OpenAI Chat, OpenAI Responses, and Anthropic Messages requests to CLIProxyAPI. Gemini requests are also forwarded natively for upstream models named `gemini-*`; other Gemini ingress and explicit `[[models]]` overrides still translate. The proxy account behind a Gemini model must accept Gemini format (for OpenCode Go, plugin builds after 2026-12-23). Defaults to `false` (all non-Chat dialects translate through OpenAI Chat). |
| `refresh_seconds` | Periodic model discovery interval in seconds. Defaults to `30.0`. Setting `0` runs only the initial startup fetch. |
| `probe_timeout` | Discovery probe timeout in seconds for fetching `{base_url}/models`. Defaults to `30.0`. Separate from the generation `timeout`. |

A default external-wrapper config needs no custom `[providers.<name>]`,
`[[models]]`, or `[catalog]` sections. Model names are discovered from the
proxy as opaque `opencode-go/...` IDs. Discovery refreshes every 30 seconds by
default (configurable via `refresh_seconds`) so newly loaded plugins and OAuth
accounts become available promptly. By default the generated `cliproxyapi`
provider speaks OpenAI Chat on the wire while model-router retains
cross-dialect translation for all ingress dialects; setting `passthrough = true`
adds native OpenAI Responses and Anthropic Messages passthrough, and native
Gemini passthrough for `gemini-*` models.

In embedded mode, each discovery refresh also reads the proxy's in-process
model registry and publishes what it reports under `metadata.router` for the
proxy's catalog routes: context, input and output limits, input and output
modalities, thinking effort levels, thinking budgets, whether thinking can be
turned off, and tool support. These facts carry kind `reported`, a
`cliproxy.registry.*` source and a `cliproxy` provenance source stamped with
the catalog success time. Fields the registry does not report stay unknown,
and capability overrides still apply afterward. Published effort levels also
gate requests: a level outside the list is dropped with a diagnosed loss
(refused for strict providers). Registry facts are not cached, so routes
restored from the discovery cache show availability only until the first live
refresh. External mode publishes availability only.

External mode: start CLIProxyAPI separately (see
[cliproxyapi.example.yaml](../cliproxyapi.example.yaml) for the proxy-side
access key and `plugins.configs.opencode-go-cliproxyapi` setup with secrets
from env), then start model-router with the wrapper config. Embedded mode:
set `config_path` and model-router starts the SDK service itself. The proxy
`base_url` must match the YAML listener and include `/v1`. Startup waits up
to 30 seconds for the authenticated model endpoint. It then waits up to 10
seconds for the models that enabled `[[models]]` routes name, because the proxy
opens its port before it loads accounts and plugins. After that the router logs
the models still missing and starts without them.
In embedded mode the router also refreshes discovery whenever the proxy adds or
removes models, even with `refresh_seconds = 0`.
`--check-readiness` queries the configured proxy endpoint without starting
an embedded listener. Run the service before using an online readiness check.

The `harness` OpenCode agent launcher is unrelated: it starts the local
OpenCode coding tool and is unaffected by this upstream change. The
`metadata_source = "opencode-go-v1"` catalog option below selects frozen
historical capability provenance only; it carries no credentials and never
contacts `opencode.ai`.

## Bifrost upstream

Alternatively, model-router can front a Bifrost gateway under
`[providers.bifrost]`. As with CLIProxyAPI, upstream provider credentials live
only in the Bifrost JSON configuration and environment (via `env.*`
references), never in the router TOML.

```toml
[providers.bifrost]
base_url = "http://127.0.0.1:8080/v1"
# api_key = "replace-this-bifrost-key"
# api_key_env = "BIFROST_API_KEY"  # alternative: read the key from env
# config_path = "/path/to/bifrost.json"  # optional embedded pure-Go SDK mode
# passthrough = true  # forward Chat, Responses, and Anthropic natively
```

`[providers.bifrost]` accepts all shared `[providers.<name>]` common fields
(`base_url`, `api_key`, `api_key_env`, `api_key_file`, `auth_header`, `headers`,
`compatibility`, `timeout`, `stream_idle_timeout`, `first_byte_timeout`,
`anthropic_beta`, `anthropic_beta_allow`, `prompt_cache_hints`,
`strip_claude_billing_header`) plus these Bifrost-specific keys:

| Key | Description |
| --- | --- |
| `base_url` | Bifrost gateway base URL. Defaults to `http://127.0.0.1:8080/v1`. |
| `api_key`, `api_key_env`, `api_key_file` | Optional gateway access key supplied inline, from an environment variable, or from a file. |
| `auth_header` | Optional custom upstream authentication header name. When omitted, follows the effective egress dialect (`Authorization: Bearer` for OpenAI, `x-api-key` for Anthropic, `x-goog-api-key` for Gemini). |
| `headers` | Trusted static headers sent on Bifrost discovery probes and generation requests. |
| `compatibility` | Translation compatibility mode, either `strict` (default) or `lossy`. |
| `timeout` | Generation request timeout in seconds. Defaults to `600` (`600s`). Separate from `probe_timeout`. |
| `config_path` | Optional path to a Bifrost JSON configuration file. When set, model-router runs the Bifrost Go SDK (`github.com/maximhq/bifrost/core`) embedded in-process in pure Go (no CGO required); when omitted, it dials a separately running `bifrost-http` gateway. |
| `passthrough` | When `true`, natively forwards OpenAI Chat, OpenAI Responses, and Anthropic Messages requests to Bifrost — routing Anthropic Messages to `/anthropic/v1/messages` — while Gemini ingress and explicit `[[models]]` overrides still translate. Defaults to `false` (all non-Chat dialects translate through OpenAI Chat). |
| `refresh_seconds` | Periodic model discovery interval in seconds. Defaults to `30.0`. Setting `0` runs only the initial startup fetch. |
| `probe_timeout` | Discovery probe timeout in seconds for fetching `{base_url}/models`. Defaults to `30.0`. Separate from the generation `timeout`. |

`[providers.bifrost]` is mutually exclusive with `[providers.cliproxyapi]` and
`[catalog]`. A top-level `[bifrost]` table is rejected at startup with a
migration hint to move it under `[providers.bifrost]`.

External mode: start `bifrost-http` separately (see
[bifrost.example.json](../bifrost.example.json) for the Bifrost `providers`
JSON layout using `env.*` references), then start model-router with
`[providers.bifrost]`. Embedded mode: set `config_path` and model-router starts
the pure-Go Bifrost SDK in-process without needing a separate gateway process
or CGO. The configured `base_url` must match the listener address and include
`/v1`. `--check-readiness` queries the configured Bifrost endpoint without
starting an embedded listener. Run the service before using an online readiness
check.

## Providers

All upstream integrations use the unified `[providers.<name>]` table schema:

- `[providers.cliproxyapi]` — built-in CLIProxyAPI proxy provider (see [CLIProxyAPI upstream](#cliproxyapi-upstream-default)).
- `[providers.bifrost]` — built-in Bifrost gateway provider (see [Bifrost upstream](#bifrost-upstream)).
- `[providers.llama_cpp]`, `[providers.strata]`, `[providers.basalt]`, and `[providers.llama_swap]` — built-in local discovery fleets (see [Local llama.cpp, Strata, and Basalt discovery](#local-llamacpp-strata-and-basalt-discovery) and [llama-swap discovery](#llama-swap-discovery)).
- `[providers.<name>]` — custom direct providers for non-proxy upstreams and local fixtures.

Top-level `[cliproxyapi]`, `[bifrost]`, `[llama_cpp]`, and `[llama_swap]` tables are rejected at startup with
a migration hint to move them under `[providers.*]`.

### Shared common fields

Every `[providers.<name>]` table (built-in or custom) accepts these common fields:

| Key | Description |
| --- | --- |
| `base_url` | Upstream base URL. Required for custom providers; optional for `[providers.cliproxyapi]` (defaults to `http://127.0.0.1:8317/v1`), `[providers.bifrost]` (defaults to `http://127.0.0.1:8080/v1`), `[providers.llama_cpp]`, `[providers.strata]`, `[providers.basalt]`, and `[providers.llama_swap]` (cannot be combined with `servers` or `ports`). |
| `api_key`, `api_key_env`, `api_key_file` | Upstream credential supplied inline, from an environment variable, or from a file. At most one form may be set per provider. |
| `auth_header` | Optional override for the upstream authentication header name (for example `bearer`, `x-api-key`, `api-key`, `x-goog-api-key`, or a custom header token). When omitted, the default auth header follows the effective egress dialect (`x-api-key` for `anthropic`, `x-goog-api-key` for `gemini`, and `Authorization: Bearer` for OpenAI dialects). |
| `headers` | Trusted static headers sent to the upstream provider. |
| `compatibility` | Translation compatibility mode, either `strict` (default) or `lossy`. Custom providers also accept the legacy `drop_params = true` alias for `lossy`. |
| `timeout` | Upstream generation request timeout in seconds. Defaults to `600` (`600s`). For discovery-backed providers (`cliproxyapi`, `bifrost`, `llama_cpp`, `strata`, `basalt`, `llama_swap`), `timeout` bounds generation requests while `probe_timeout` separately bounds discovery probes. |
| `stream_idle_timeout` | Optional per-read idle timeout in seconds for streaming responses once the upstream body has produced its first byte. Defaults to `0` (disabled). When set, must be a positive finite number not larger than `timeout`. The timer runs only while blocked waiting on an upstream read, so slow downstream consumers and long pre-first-byte reasoning pauses never trip it. |
| `first_byte_timeout` | Optional timeout in seconds from dispatch until the first byte of a streaming response body (including response headers), clamped to the remaining absolute `[retry] deadline`. Defaults to `0` (disabled). When set, must be a positive finite number not larger than `timeout`. |
| `anthropic_beta` | Optional policy for filtering inbound `anthropic-beta` request headers. Supported values are `passthrough` (default, leaves existing behavior unchanged), `drop` (removes inbound `anthropic-beta`), and `allowlist` (keeps only tokens listed in `anthropic_beta_allow`, filtering the comma-separated header value token-by-token, trimming whitespace, deduplicating in first-seen order, and omitting the header when nothing remains). Applies on native Anthropic passthrough, translated requests targeting Anthropic, route-level `dialect = "anthropic"` overrides, and `count_tokens`. Static provider `headers` still override inbound headers. |
| `anthropic_beta_allow` | Required non-empty array of beta token strings when `anthropic_beta = "allowlist"`; rejected at startup with any other `anthropic_beta` mode (or when `anthropic_beta` is omitted). Each token must be unique and match `^[A-Za-z0-9][A-Za-z0-9._-]*$` (up to 256 characters, no whitespace, commas, or wildcards). |
| `prompt_cache_hints` | Optional boolean opting this provider into automatic prompt-cache hints on **translated** requests (default `false`; overridable per route on `[[models]]`). Never modifies native same-protocol passthrough requests or Gemini destinations. See [Prompt-cache hints on translated routes](#prompt-cache-hints-on-translated-routes). |
| `strip_claude_billing_header` | Optional boolean controlling whether **translated** non-Anthropic routes (`Anthropic -> Chat`, `Anthropic -> Responses`, `Anthropic -> Gemini`, and translated Anthropic `count_tokens`) strip Claude Code's leading `system[0]` text block when its text starts with `x-anthropic-billing-header:`. Defaults to `true` (overridable per route on `[[models]]`). Native Anthropic passthrough is never modified, and routing rules (`claude_code_subagent`) still evaluate on the raw ingress body before translation. Set to `false` to preserve `system[0]` verbatim on translated routes. |
| `defaults`, `force` | Optional nested tables (`[providers.<name>.defaults]` and `[providers.<name>.force]`) supplying provider-wide default and forced generation parameters for every route of this provider (including catalog-discovered, local fleet, and dynamic routes). Route-level `[models.defaults]` and `[models.force]` win per parameter. See [Default and forced request parameters](#default-and-forced-request-parameters). |

### Custom provider fields

Custom `[providers.<name>]` entries also accept:

| Key | Description |
| --- | --- |
| `dialect` | Upstream protocol dialect. Supported values are `openai-chat`, `openai-responses`, `anthropic`, and `gemini`. All four dialects execute natively. |
| `count_tokens` | Allows [token counting](endpoints-and-translation.md#token-counting) on this provider. Defaults to on for the exact hosts `api.anthropic.com`, `api.openai.com`, and `generativelanguage.googleapis.com`, and off elsewhere. `false` always turns it off. Also accepted on `cliproxyapi` and `bifrost`. |
| `account_apis` | Relays the provider's [account resources](endpoints-and-translation.md#account-resources): files, batches, stored responses, and similar. Defaults to `false`, because every router client then shares that upstream account's data. Also accepted on `cliproxyapi` and `bifrost`. |

### Session affinity

Configure provider-scoped session affinity on generation requests using `session_header`, `session_source_headers`, `session_prompt_cache_key`, `session_body_prompt_cache_key`, and `session_missing`.

The router selects a session identity in this precedence order:

1. The configured destination header wins first.
2. Ordered reviewed native source headers come next (`x-claude-code-session-id` has highest default priority, followed by `session-id`, `session_id`, `thread-id`, `conversation_id`, `x-session-id`, and `x-mavis-session-id`).
3. The optional body fallback through `prompt_cache_key` applies if enabled.
4. When `server.bearer_session_compat = true`, keyless bearer compatibility provides the final fallback on Gemini generation requests.

Session affinity obeys these rules:

- Setting `session_source_headers` to an explicit empty list disables native source header selection.
- The router validates all reviewed native source values, including losing values. Duplicate or invalid identities return HTTP 400 before upstream I/O.
- When no identity is found, the router either omits the header or rejects the request according to `session_missing`.
- When the router selects an identity, it emits only that identity upstream under `session_header` (for example `session_header = "session_id"` for Codex backends).
- Without a configured affinity policy, the Go router strips native session headers. The Python router forwards them on native routes.
- Native request bodies retain `prompt_cache_key` and stay byte-identical regardless of `session_body_prompt_cache_key`. Translated request bodies consume `prompt_cache_key` only when the body fallback (`session_prompt_cache_key = true`) is enabled.
- Setting `session_body_prompt_cache_key = true` (opt-in, default `false`; requires `session_header`) carries the selected session identity into the top-level `prompt_cache_key` body field on **translated** requests whose effective destination dialect is `openai-responses` or `openai-chat` (including route-level `dialect` overrides). It never modifies native requests or non-OpenAI destinations, and omits the field when no session identity is selected. When a translated OpenAI request already carries a non-empty client `prompt_cache_key` (and `session_prompt_cache_key` is disabled so the field was not consumed as an inbound fallback), the client's `prompt_cache_key` wins.
- Rather than placing raw session identities into translated JSON bodies, `session_body_prompt_cache_key` emits a deterministic, provider-namespaced SHA-256 prefix: `rtr-pck-<48-lowercase-hex>` (56 ASCII characters, 192 bits of entropy, computed over `router:prompt_cache_key:v1\x00<provider>\x00<session_id>`). Hashing guarantees keys stay within OpenAI's 64-character `prompt_cache_key` bound even for 256-character session IDs or 72-character `agy-acp-*` compatibility hashes, prevents raw client session tokens from leaking into upstream JSON bodies, and isolates keys across providers while staying identical across turns and retries.
- Token counting does not perform affinity selection.
- Session affinity maintains no session store.

### Prompt-cache hints on translated routes

Set `prompt_cache_hints = true` on any `[providers.<name>]` table (or override per route on `[[models]]` with `prompt_cache_hints = true` / `false`; defaults to `false`) to automatically attach additive prompt-caching hints on **translated** requests:

- **Anthropic destinations** (Chat, Responses, or Gemini ingress translated to an `anthropic` destination, including route-level `dialect = "anthropic"` overrides): when the translated request carries no `cache_control` anywhere, the encoder inserts up to 4 `cache_control: {"type": "ephemeral"}` breakpoints directly into the structured request before serialization — on the last tool definition, the last non-empty system block, the last cacheable block of the last message before the newest turn, and (on multi-turn histories when within the 4-breakpoint cap) the prior-turn anchor.
- **OpenAI Chat and Responses destinations** (translated to `openai-chat` or `openai-responses`): when neither a client `prompt_cache_key` nor a session-derived key (`session_body_prompt_cache_key = true`) is present, the router emits a deterministic, provider-namespaced prefix hash `rtr-pfx-<48-lowercase-hex>` (56 ASCII characters, within OpenAI's 64-character bound; never contains raw prompt text) computed over the provider name, upstream model ID, tools, system/developer instructions, and opening turn so the key stays stable across turns of the same conversation. Precedence is strictly: client `prompt_cache_key` > session-derived key (`rtr-pck-...`) > prefix-hash key (`rtr-pfx-...`).
- **Gemini destinations:** out of scope (explicit Gemini context caching requires stateful `cachedContents` API calls); Gemini-destination requests are never modified.
- **Eligibility and thresholds:** hints apply only when the model is not explicitly marked `supports_prompt_caching = false` in the bundled LiteLLM snapshot and when the estimated cacheable prefix (4 bytes per token over tools + system/developer instructions + prior turns) meets the model's `prompt_cache_min_tokens` (defaulting to `1024` tokens when unknown).
- **Native passthrough and loss policy:** native same-protocol request bodies are never touched and remain byte-identical even when `prompt_cache_hints = true`. Hints are additive and never produce a translation loss or `X-Model-Router-Loss` header (so they work in both `strict` and `lossy` compatibility modes).
- **Telemetry:** when `[telemetry]` is enabled, the `requests` table records a metadata-only `prompt_cache_hint` enum (`""`, `"anthropic_breakpoints"`, or `"openai_prefix_key"`) so operators can compare `cache_read_tokens` hit rates without storing prompt text or cache keys.

### Keyless bearer session compatibility

Setting `server.bearer_session_compat = true` enables keyless bearer compatibility on Chat and Gemini generation ingress. This mode requires no effective ingress API keys and cannot be combined with `--api-key`. Provider credentials remain the only upstream credential.

On Chat generation ingress, the router applies these rules:

- The router consumes an exact marked `Authorization: Bearer router-session-*` header and uses it as an `x-session-id` candidate only when no reviewed native session header is present.
- On marked bodies, the router merges leading plain system messages with a blank line between them. Null, structured, or named content stops the merge.
- Marked bodies validate minimal message shapes. Unmarked bodies keep standard native behavior.

On Gemini generation ingress, the router applies these rules:

- The router consumes `sessionId` and collects exact lowercase UUID4 `router-session-*` tokens from reviewed key headers or the `?key=` query parameter.
- A nonempty `sessionId` becomes an `agy-acp-*` identity using SHA256 over Python-compatible `ensure_ascii` JSON string bytes, including lone surrogates.
- That derived identity or collected token is the final affinity fallback, after the configured destination header, native source headers, and body fallback.
- Conflicting distinct tokens return HTTP 400 even when another identity would win.
- The router emits only the selected identity upstream, under the provider's configured session header.

On Gemini generation ingress only, `server.bearer_session_compat = true` also enables the `x-model-router-reasoning-effort` compatibility header:

- The literal value must appear in the canonical model's normalized, trusted `effort.values`. Raw `metadata.router` cannot admit it.
- Native Gemini maps `none` to thinking budget zero and maps `minimal`, `low`, `medium`, and `high` to uppercase levels.
- Other literals or requests with existing body reasoning controls return HTTP 400.
- Cross-dialect bridges (including Anthropic routes) use the shared typed planner and the provider's `strict` or `lossy` compatibility policy.

Keyless bearer compatibility does not run on read endpoints, token counting, Responses ingress, or Anthropic ingress. The router always strips `x-model-router-reasoning-effort`, including when compatibility is disabled.

### Legacy LiteLLM compatibility

Providers accept a restricted subset of legacy LiteLLM keys:

- `litellm_kwargs.headers` and `litellm_kwargs.extra_headers` apply to translated traffic only. Native forwarding and native Anthropic token counting ignore both legacy header maps.
- Header precedence is case-insensitive. From lowest priority to highest priority, the order is `litellm_kwargs.headers`, `litellm_kwargs.extra_headers`, provider `headers`, and finally the selected credential and session header.
- The router validates all configured header values even when overridden. Static session identities remain forbidden.
- When `litellm_provider` is present, it must match the dialect default. Valid values are `openai` for both `openai-chat` and `openai-responses`, `anthropic` for `anthropic`, and `gemini` for `gemini`. This field does not load an adapter.
- The router accepts a redundant `litellm_kwargs.api_base` only when its suffix-expanded generation URL matches the provider's generation URL for the default dialect and for every configured route destination, including disabled routes.
- `litellm_kwargs.timeout` must equal the effective provider timeout, including the default timeout.
- Neither `litellm_kwargs.api_base` nor `litellm_kwargs.timeout` creates a separate runtime endpoint or timeout. Divergent values fail startup. The declared provider `base_url` remains unchanged for token-count capability checks.
- Other legacy kwargs, including credentials, retries, and SDK controls, fail startup with migration hints.
- Unsupported tables and unknown keys fail startup. The router never ignores them silently.

## Models and route overrides

Configure explicit model routes with `[[models]]` tables.

| Key | Description |
| --- | --- |
| `name` | Canonical public model name. |
| `provider` | Configured provider name. |
| `model` | Upstream model identifier. |
| `aliases` | Optional list of alias names sharing the route destination. For aliases that can target discovered routes or apply to one ingress endpoint only, use [`[aliases]`](#model-aliases). |
| `metadata` | Retained metadata table served on `GET /v1/models`. |
| `enabled` | Boolean controlling route availability. Defaults to `true`. |
| `dialect` | Optional upstream dialect override. Supported values are `openai-chat`, `openai-responses`, `anthropic`, and `gemini`. |
| `prompt_cache_hints` | Optional boolean overriding the provider's `prompt_cache_hints` setting for this route (omitted inherits from the provider). |
| `strip_claude_billing_header` | Optional boolean overriding the provider's `strip_claude_billing_header` setting for this route (omitted inherits from the provider, which defaults to `true`). |
| `defaults` | Optional nested table (`[models.defaults]`) applied only when the client omitted the parameter (or sent explicit `null`). Overrides provider-level `defaults`/`force` for the configured keys. |
| `force` | Optional nested table (`[models.force]`) always applied, replacing any client-supplied value. Overrides provider-level `defaults`/`force` for the configured keys. |
| `fallbacks` | Optional ordered list of fallback route names (resolved via `router.Snapshot.Resolve`) tried only on eligible pre-commit failures. Targets may live on different providers and different upstream dialects. Non-transitive (a fallback's own `fallbacks` are not followed). |
| `context_window_fallbacks` | Optional ordered list of fallback route names used **only** when a pre-commit failure classifies as `context_overflow`. |
| `fallback_strategy` | Optional target ordering strategy for the route's pool (`[primary, fallbacks...]`): `"ordered"` (default) or `"quota"` (orders targets at request time from already-collected telemetry quota snapshots and `[telemetry.budgets]`). |
| `sticky_session` | Optional boolean (default `false`). When `true` and a session identity is available, remembers the last succeeding target for `(session, route)` in a bounded in-memory map (max 10,000 entries, evicting soonest-expiring first) for `sticky_session_ttl` seconds and starts there. |
| `sticky_session_ttl` | Optional positive finite number of seconds bounding sticky pin lifetime (default `1800` when `sticky_session = true`). Rejected at startup unless `sticky_session = true`. |
| `fallback_on_first_byte_timeout` | Optional boolean (default `false`). Opts into falling back when `providers.*.first_byte_timeout` fires before any upstream byte arrives. Disabled by default to prevent double-billing slow-thinking upstreams; `stream_idle_timeout` never triggers fallback. |
| `vision_fallback` | Optional opt-in lossy image-to-text preprocessing mode: `"off"` (default), `"auto"` (runs only when the target's capability contract reports `modalities.input.image = false`), or `"always"` (runs whenever the request contains images). Allowed **only** on routes whose provider sets `compatibility = "lossy"`, and requires `[vision_fallback]` with a non-empty `descriptor_model`. |

Setting `enabled = false` reserves the model `name` and all `aliases` and returns HTTP 404 for requests to them, even when dynamic routing is enabled. The router omits disabled entries from the model list and from the readiness count.

Route `dialect` selects the actual upstream protocol for the route. Omitting `dialect` or setting it equal to the provider dialect inherits the provider default. Aliases share the route destination. Catalog, llama.cpp, and dynamic routes inherit their provider's default dialect.

The effective route destination controls dispatch, URL construction, codecs, native forwarding, translated headers, and session-body consumption. Credentials remain provider-owned. When `auth_header` is omitted, the auth header follows the destination dialect when the provider natively supports it (for example `x-api-key` for Anthropic on a multi-dialect provider) and otherwise follows the provider's default dialect (for example a single-dialect Chat provider still sends its Bearer credential on an Anthropic route override); setting `auth_header` always pins the header explicitly. A route dialect override does not grant token-count support: the destination dialect, the provider's default dialect, and the provider's natively supported dialects must all allow token counting (for single-dialect generic providers, `count_tokens = true` only authorizes the provider's default dialect and never overrides away from it), and first-party Anthropic host auto-detection applies only when both provider default and route destination are `anthropic`. Diagnostics continue to report the configured provider default dialect.

### Cross-provider fallbacks, sticky sessions, and quota selection

Any `[[models]]` route can declare cross-provider, cross-dialect pre-commit fallbacks:

```toml
[[models]]
name = "smart"
provider = "openai"
model = "gpt-5"
fallbacks = ["smart-anthropic", "smart-gemini"]
context_window_fallbacks = ["smart-long-context"]
fallback_strategy = "quota"
sticky_session = true
sticky_session_ttl = 1800
```

Startup validation rules:

- Self-references (naming the route itself or any of its `[[models]].aliases`), duplicates within a list, disabled explicit targets (`enabled = false`), and `[aliases]` names are rejected at startup.
- Static cycles across `fallbacks` and `context_window_fallbacks` are rejected at startup. At runtime, fallback chains are strictly one-hop (non-transitive): a fallback target's own `fallbacks` are not followed.
- When no discovery sources (`[catalog]`, `[providers.cliproxyapi]`, `[providers.bifrost]`, `[providers.llama_cpp]`, `[providers.strata]`, `[providers.basalt]`) are configured, target names must exist as explicit `[[models]]` routes (or as valid `provider/model-id` dynamic routes when `server.allow_dynamic_routes = true`).
- `fallback_strategy` accepts only `"ordered"` (default) or `"quota"`. `sticky_session_ttl` requires `sticky_session = true` and must be a finite positive number of seconds.

Runtime behavior and precedence:

- **Single-target routes:** Routes without `fallbacks`, `context_window_fallbacks`, or `fallback_strategy = "quota"` bypass the fallback loop completely and do not emit `X-Model-Router-Attempts`.
- **Per-target planning:** Each target is planned and encoded independently from the original unmutated ingress request body, applying its own destination dialect, capability contract, `strict`/`lossy` policy (`X-Model-Router-Loss`), `[models.defaults]`/`[models.force]` parameters, `anthropic_beta` filter, and provider session affinity policy. A `strict` target that would refuse pre-I/O with `translation_loss` is skipped without making an upstream call.
- **Sticky sessions:** When `sticky_session = true` and a valid session identity is present (via the primary provider's `session_header` / `session_source_headers` / `prompt_cache_key`, the reviewed native session headers, or Gemini bearer compat), the router pins `(session, route) -> target` for `sticky_session_ttl` seconds (default 1800s) in a bounded 10,000-entry in-memory map on success within the normal pool (`primary` + `fallbacks`). Sticky pins are **not** updated for `context_window_fallbacks` targets.
- **Quota target selector (`fallback_strategy = "quota"`):** Orders targets at request time using already-collected in-memory telemetry `TargetSnapshot`s (from `QuotaAdapter`s such as CLIProxyAPI, Bifrost, and local fleets), live passive rate-limit headers, and `[telemetry.budgets]` — never making an upstream HTTP call or SQLite query on the request path. Each active (unexpired) resetting window is scored as `headroom / max(hours_until_reset, 1/60)` (taking the tightest window when multiple exist, ignoring expired windows); non-resetting capacities such as local `/slots` rank after resetting quotas by `headroom`; unknown targets rank last in configured order. Targets that are over budget, report `<= 0%` headroom until reset, or have terminal unhealthy status (`disabled`, `unavailable`, `auth_required`, or unreachable) are skipped unless **all** targets are skipped, in which case the router falls back to configured order.
- **Sticky vs. quota precedence:** Sticky sessions win over quota ordering **only while the pinned target is healthy** (reachable, not over budget, not at zero headroom, and not unhealthy). If the pinned target becomes exhausted or unhealthy, quota ordering selects a healthy target and re-pins the session upon success.
- **Visibility & telemetry:** Multi-target/quota responses emit a sanitized, metadata-only `X-Model-Router-Attempts` header (for example `route-a;status=429;class=quota_exhausted, route-b;status=200` or `route-c;skipped=zero_headroom, route-b;status=200;score=0.600`). When `[telemetry]` is enabled, the router records **one final row per client request** in `requests` attributed to the winning (or final) target's `model`, `provider`, and `upstream` dialect, plus `attempt_count`, `fallback_from`, and metadata-only `fallback_chain`.

See [Transport, security, and scope](transport-and-security.md#cross-provider-fallbacks) for the exact pre-commit failure-class table.

### Default and forced request parameters

Operators can configure typed default and forced generation parameters at the provider level (`[providers.<name>.defaults]` / `[providers.<name>.force]`, supported on every built-in and custom provider, plus per-server entries in local fleets) and at the route level (`[models.defaults]` / `[models.force]`, which TOML attaches to the preceding `[[models]]` entry).

```toml
[providers.opencode]
dialect = "openai-chat"
base_url = "https://opencode.ai/zen/v1"
api_key_env = "OPENCODE_API_KEY"

# Applied to every route of this provider (including catalog/dynamic routes)
# when the client omits the parameter.
[providers.opencode.defaults]
reasoning_effort = "low"

[[models]]
name = "opencode/kimi"
provider = "opencode"
model = "kimi-k2.5"

[models.defaults]
max_tokens = 8192

[models.force]
temperature = 0.2
reasoning_effort = "medium"
```

Only the closed typed allowlist below is accepted (unknown keys, wrong types, out-of-range values, and setting the same parameter in both `defaults` and `force` on the same provider or route fail startup):

| Parameter | Type and bounds | Behavior |
| --- | --- | --- |
| `reasoning_effort` | String, normalized (trimmed and lowercased) to one of `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`. | Sets reasoning intent on the typed IR for translated routes (mapped through the destination planner), or maps directly to the native dialect field (`reasoning_effort` on Chat, `reasoning.effort` on Responses, `thinking`/`output_config` on Anthropic per capability contract, falling back to the shared Anthropic budget table (`thinking.budget_tokens` 1024–16384, fitted below `max_tokens`) when the contract declares no native control, `generationConfig.thinkingConfig` on Gemini). |
| `max_tokens` | Positive integer (`1` to `2147483647`). | Maps to each dialect's output-token field (`max_tokens` on Chat and Anthropic, `max_output_tokens` on Responses, `generationConfig.maxOutputTokens` on Gemini). On Chat, a client-supplied `max_completion_tokens` counts as present for `defaults` and is stripped when `force.max_tokens` applies. |
| `temperature` | Finite number in `[0, 2]`. | Applied within destination bounds (`[0, 1]` on Anthropic; values above `1` become a diagnosed loss on Anthropic routes rather than being clamped). |
| `top_p` | Finite number in `[0, 1]`. | Maps to `top_p` on Chat, Responses, and Anthropic, and `generationConfig.topP` on Gemini. |

Precedence and runtime rules:

- **Defaults vs. force:** `defaults` apply only when the client omitted the parameter (or sent explicit `null`). `force` always applies and replaces any client-supplied value.
- **Route over provider:** Route-level settings override provider-level settings per parameter across both sets. For example, a route `[models.defaults]` entry for `temperature` overrides a provider `[providers.<name>.force]` entry for `temperature` on that route while inheriting all other provider-level settings. Catalog-discovered, local fleet, and dynamic routes inherit their provider's settings; `[aliases]` inherit the target route's effective settings.
- **Capabilities:** Parameters that the route's capability contract explicitly marks unsupported (such as `sampling.temperature.supported = false`, `sampling.top_p.supported = false`, `reasoning.supported = false`, excluded `reasoning.effort.values`, or unmappable native Anthropic/Gemini effort levels) are never sent upstream. Strict routes refuse pre-I/O with HTTP 400 `translation_loss`, and lossy routes drop the unsupported parameter and report it in `X-Model-Router-Loss`. When `reasoning.supported = false`, a configured `reasoning_effort = "none"` strips cleanly with no loss record.
- **Native passthrough:** When nothing applies, native same-dialect request bodies remain byte-identical. When a default or forced parameter changes the body, the router performs minimal `RawMessage` edits that preserve untouched subvalues and exact large integers.
- **Telemetry:** When `[telemetry]` is enabled, applied parameter names and mode (`default:<name>`, `force:<name>`) are recorded in `params_applied` and the effective effort enum is recorded in `effort`. Numeric parameter values are never recorded.

## Model aliases

Configure static, router-level model aliases in `[aliases]`. An alias maps a client-facing model name to another public route name. It never names a provider, upstream model ID, or dialect, so aliases keep working when you switch the upstream (for example from CLIProxyAPI to Bifrost) as long as the target route name exists.

```toml
# Applies on every ingress endpoint.
[aliases.global]
sonnet = "opencode-go/claude-sonnet-4-5"
fast   = "opencode-go/gpt-5-mini"

# Applies only to Anthropic Messages ingress (/v1/messages, count_tokens).
[aliases.anthropic]
"claude-sonnet-4-5" = "opencode-go/claude-sonnet-4-5"
fast                = "opencode-go/glm-4.6"   # overrides the global "fast" here

[aliases.openai-responses]   # /v1/responses
"gpt-5-codex" = "opencode-go/gpt-5-codex"

# [aliases.openai-chat]      # /v1/chat/completions
# [aliases.gemini]           # /v1beta/models/{model}:...
```

| Scope | Applies to |
| --- | --- |
| `global` | Every ingress endpoint. |
| `openai-chat` | OpenAI Chat Completions ingress. |
| `openai-responses` | OpenAI Responses ingress. |
| `anthropic` | Anthropic Messages ingress, including `count_tokens`. |
| `gemini` | Gemini `generateContent` and `streamGenerateContent` ingress (the alias is the model segment of the URL path). |

Resolution order for a requested model name:

1. The alias table for the request's ingress endpoint.
2. The `global` alias table.
3. Normal route resolution: explicit `[[models]]` routes, then local llama.cpp, Strata, and Basalt routes, then catalog routes, then dynamic `provider/model-id` routes.

When an alias matches, the router resolves its target exactly as if the client had requested the target. The request inherits the target's provider, destination dialect, passthrough behavior, capability facts, effort gating, and session affinity, and the upstream request body carries the target's upstream model ID. Translated responses report the target's public route name. Native passthrough responses are forwarded unchanged.

Rules:

- Aliases resolve one hop. A target may not itself be an alias name in any scope. This is rejected at startup.
- An ingress-scoped alias overrides a `global` alias of the same name on that ingress only.
- Alias names may not collide with explicit `[[models]]` names or `[[models]].aliases`, including disabled entries. This is rejected at startup.
- Aliases take precedence over discovered llama.cpp, Strata, Basalt, and catalog routes with the same name. A discovery refresh can never silently change what an alias means. Diagnostics report the shadowing.
- Targets are not required to exist at startup, because discovered routes appear at runtime. A request for an alias whose target is not served returns HTTP 404 `model_not_found` naming both the alias and the target.
- Alias names must be non-empty without leading or trailing whitespace. Targets are trimmed. An alias may not target itself. Unknown scopes and alias entries outside a scope table fail startup.
- Aliases add no routes. They do not appear on `GET /v1/models` or other listings, do not count toward readiness, and do not change capability override keys, which remain keyed by canonical route name.
- Usage accounting records the resolved route name in `model`.

When `[aliases]` is configured, `GET /diagnostics` adds an `aliases` array with one row per alias: `name`, `scope`, `target`, `status` (`resolved`, `dangling`, `unmapped`, or `disabled`), `shadows` (whether the alias hides a discovered route of the same name), and for resolved rows the current `route` and `provider`.

`[[models]].aliases` remains supported. It adds extra names for one explicit route and follows that route's rules, including reservation when `enabled = false`.

## Routing rules

Configure ordered, request-property routing rules under `[routing]` and `[[routing.rules]]`. Rules run **before** route resolution and only choose which target route name to resolve (via `Snapshot.Resolve`) plus an explanation; they never mutate request bodies beyond the normal model-alias rewrite when a route is selected. When no enabled rules are configured, the request path performs zero extra parsing and emits no routing header.

```toml
[routing]
# Default pre-call context-window check inherited by rules:
# "off" (default), "skip" (skip rule if estimated input > target context_window),
# or "refuse" (reject generation pre-I/O with HTTP 400 context_length_exceeded).
context_window_check = "skip"
# Request headers rules are allowed to inspect (case-insensitive; sensitive
# auth/cookie headers are rejected at startup).
allowed_headers = ["x-routing-tier"]

[[routing.rules]]
name = "claude-subagent"
models = ["claude-sonnet-4-5", "claude-*"]
target = "opencode-go/claude-haiku-4-5"

[routing.rules.match]
ingress = ["anthropic"]
claude_code_subagent = true

[[routing.rules]]
name = "long-context"
models = ["claude-sonnet-4-5"]
target = "opencode-go/gemini-2.5-pro"

[routing.rules.match]
min_estimated_tokens = 100000
has_tools = true

[[routing.rules]]
name = "tier-fast"
models = ["claude-sonnet-4-5"]
target = "opencode-go/gpt-5-mini"
context_window_check = "refuse"

[routing.rules.match]
client = ["claude-cli", "codex-*"]
header = { "x-routing-tier" = "fast" }
```

### `[routing]` keys

| Key | Description |
| --- | --- |
| `context_window_check` | Default pre-call check mode for rules: `"off"` (default), `"skip"`, or `"refuse"`. |
| `allowed_headers` | Optional list of request header names rules may inspect via `header_present` or `header`. Matched case-insensitively. Sensitive headers (`authorization`, `proxy-authorization`, `x-api-key`, `api-key`, `x-goog-api-key`, `cookie`, `set-cookie`) fail startup. |
| `[[routing.rules]]` | Ordered list of routing rules. First matching enabled rule wins. |

### `[[routing.rules]]` keys

| Key | Description |
| --- | --- |
| `name` | Required unique rule identifier matching `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`. Reported in `X-Model-Router-Route`, telemetry `matched_rule`, and `/diagnostics/explain`. |
| `models` | Required non-empty array of requested model names or glob patterns (`*` and `?`, including `/` matches). Every pattern must include at least one literal non-wildcard character (bare `*` is rejected) so rules never silently hijack unrelated model names. |
| `target` | Required target route name resolved through normal `Snapshot.Resolve` at request time. Validated statically at startup: disabled explicit `[[models]]` entries and `[aliases]` names are rejected; when discovery is disabled, targets must resolve to an enabled explicit `[[models]]` entry or (when `allow_dynamic_routes = true`) a configured `provider/model` route. |
| `enabled` | Optional boolean (default `true`). Disabled rules are still validated at startup and skipped at request time. |
| `context_window_check` | Optional per-rule override of `[routing].context_window_check` (`"off"`, `"skip"`, or `"refuse"`). |
| `[routing.rules.match]` | Optional condition table. Every specified condition must hold (logical AND). When omitted, only `models` scope applies. |

### `[routing.rules.match]` conditions

| Key | Type | Matching semantics |
| --- | --- | --- |
| `ingress` | String or array of dialects | Request ingress dialect (`openai-chat`, `openai-responses`, `anthropic`, `gemini`). |
| `client` | String or array of globs | Case-insensitive glob against the sanitized User-Agent product token (e.g. `claude-cli`) or full sanitized client string (`claude-cli 2.1.0`), using the same sanitizer as telemetry `client_name`. |
| `min_estimated_tokens`, `max_estimated_tokens` | Positive integers (`min <= max`) | Inclusive bounds on a cheap, deterministic **routing-only heuristic**: `ceil(text_runes / 4)` summed across system prompts, conversation/input text, tool calls/results, and tool definitions in the already-read request body (skipping base64 media payloads). Never returned as a `count_tokens` response. |
| `min_body_bytes`, `max_body_bytes` | Positive integers (`min <= max`) | Inclusive bounds on the decoded request body length in bytes. |
| `has_tools` | Boolean | Whether the request defines at least one tool (`tools` non-empty array). |
| `has_images` | Boolean | Whether the request includes image input parts (`image_url`/`input_image`/`image` blocks or Gemini `image/*` inline/file data). |
| `has_thinking` | Boolean | Whether the request asks for reasoning/thinking (`reasoning_effort` != `none`, `reasoning.effort` != `none`, Anthropic `thinking.type` in `enabled`/`adaptive` or `output_config.effort` != `none`, Gemini `thinkingBudget > 0` / non-unspecified `thinkingLevel` / `includeThoughts = true`). |
| `stream` | Boolean | Whether streaming is requested (body `stream` on Chat/Responses/Anthropic; `:streamGenerateContent` on Gemini; always `false` on `count_tokens`). |
| `claude_code_subagent` | Boolean | Matches Claude Code subagent requests detected via any of: `<CCR-SUBAGENT-MODEL>` in system prompt or first two user messages, Anthropic first system block `x-anthropic-billing-header:` containing `cc_is_subagent=true` (semicolon `k=v` or JSON), or header `X-Claude-Code-Subagent: true`/`1`. Routing evaluation inspects the raw ingress body without modifying it (native Anthropic passthrough remains byte-identical; translated non-Anthropic routes may subsequently strip `system[0]` per `strip_claude_billing_header`). |
| `system_contains` | Non-empty string | Literal substring match against extracted system prompt text across any ingress dialect. |
| `header_present` | String or array of header names | Every listed header (must appear in `routing.allowed_headers`) is present with a non-empty trimmed value. |
| `header` | Table `{ name = "exact_value" }` | Every listed header (must appear in `routing.allowed_headers`) equals the exact string value. Header values are never logged, stored in telemetry, or returned by explain. |

### Evaluation, pre-call context-window check, headers, and telemetry

- **Precedence:** Routing rules run before `[aliases]` and normal route resolution across all four generation ingresses (OpenAI Chat, OpenAI Responses, Anthropic Messages, Gemini) and `POST /v1/messages/count_tokens`. The first enabled matching rule wins and selects its `target` route name (resolved via `Snapshot.Resolve`). When no rule matches, normal `[aliases]` + `Snapshot.Resolve` runs unchanged.
- **Context-window pre-call check:** When a matched rule's effective `context_window_check` is `"skip"` or `"refuse"`, the router looks up `limits.context_window` for the target route from the pinned snapshot's capability contract. Unknown limits are neutral. When `estimated_input_tokens > limits.context_window`:
  - `"skip"` skips the rule (recorded in `/diagnostics/explain`) and continues evaluating subsequent rules (or falls back to normal resolution). Applies identically on generation and `count_tokens`.
  - `"refuse"` rejects generation requests pre-I/O with HTTP 400 in the ingress's native context-overflow envelope (never embedding the heuristic estimate as a token count). On `count_tokens`, `"refuse"` does not heuristically block counting so the upstream can report an exact count.
- **Response header:** When a routing rule matches, the router sets `X-Model-Router-Route: <rule-name>` on the response (and strips any upstream-supplied `X-Model-Router-Route`). The header is omitted when no rule matched or no rules are configured, matching `X-Model-Router-Loss`.
- **Telemetry:** When `[telemetry]` is enabled, the matched rule's `name` is stored in the metadata-only `matched_rule` column of `requests` (empty when no rule matched). Matched header values and prompt text are never recorded.

## Capability overrides

Configure sparse validated capability assertions under `[capabilities.overrides.<canonical-public-name>]`.

- `GET /v1/models` renders a canonical `metadata.router` contract from configured routing facts and these overrides, with source freshness taken from the pinned snapshot.
- Unknown upstream support remains `null`. Explicit `false` is distinct from `null`.
- The router overwrites raw display `metadata.router` while preserving exact numeric values in other metadata.
- Alias keys do not override their canonical route.
- Overrides for absent model names still validate at startup so they can apply to later discovered routes.

## Catalog discovery

Configure remote catalog discovery under `[catalog]` and `[[catalog.rules]]`.

| Key | Description |
| --- | --- |
| `url` | Remote catalog URL. |
| `headers` | Trusted fetch-only HTTP headers. Catalog credentials never enter generation headers. |
| `timeout` | Fetch timeout. Defaults to 30 seconds. |
| `refresh_seconds` | Periodic refresh interval in seconds. Defaults to 300 seconds. Setting `refresh_seconds = 0` runs only the initial startup fetch. |
| `model_providers` | Map from exact model ID to a configured provider name. |
| `[[catalog.rules]]` | Ordered rules with `match` and `provider` fields. |
| `metadata_source` | Optional bundled metadata selector. `"opencode-go-v1"` explicitly selects the frozen bundled review. Other non-null values fail startup. |

### Matching and precedence

- An exact `model_providers` mapping wins over the first matching rule in `[[catalog.rules]]`.
- Rule patterns use the reviewed portable Python and Go regex subset. Unsupported regex constructs fail startup rather than changing routing meaning.
- Explicit `[[models]]` names and aliases, including disabled ones, take precedence over catalog routes. Local llama.cpp routes also win over catalog routes.
- Catalog rows supply model IDs and metadata only. They never supply endpoints or credentials.

### Bundled review metadata

When `metadata_source = "opencode-go-v1"` is configured, the router applies reviewed facts under these rules:

- Both the exact model ID and the dialect must match before reviewed facts apply.
- Unknown IDs stay unknown. Dialect mismatches retain provenance with `applicable: false`.
- Operator capability overrides apply afterward.
- Review age and TTL use the fixed bundled observation time, independently of catalog refreshes.
- Availability carries its own source and original catalog success timestamp, including after cache restore.
- Review timestamps render as epoch seconds in Go.
- Catalog metadata acquisition does not enable effort controls.

### Bundled LiteLLM fallback metadata

Below explicit configuration, `[capabilities.overrides]`, live probes (such as embedded CLIProxyAPI registry observations), and the reviewed `opencode-go-v1` asset, the router embeds a checked-in, trimmed offline snapshot of LiteLLM's `model_prices_and_context_window.json` (`mode: chat` and `responses` entries only; never fetched at runtime).

- For discovered catalog routes that still lack them, the snapshot fills `limits.context_window` (from `max_input_tokens`), `limits.max_output_tokens`, and `reasoning.supported` (from `supports_reasoning`) with kind `fallback` and `litellm.*` sources. It never overrides higher-priority sources and never invents effort enums, defaults, budgets, or modalities. The snapshot also retains `supports_prompt_caching` and `prompt_cache_min_tokens` to gate automatic translated prompt-cache hints (`prompt_cache_hints = true`).
- Matching is conservative and namespace-aware in strict precedence order:
  1. Exact upstream model ID.
  2. Documented gateway-prefix to LiteLLM provider-namespace mapping (`opencode-go` → `opencode_go`, `openrouter` → `openrouter`, `together-ai` → `together_ai`, `fireworks-ai` → `fireworks_ai`, `vertex-ai` → `vertex_ai`, `azure-ai` → `azure_ai`, `github-copilot` → `github_copilot`, `nvidia-nim` → `nvidia_nim`, `vercel-ai-gateway` → `vercel_ai_gateway`; transparent transports `cliproxyapi` and `bifrost` are not mapped as namespaces).
  3. Only when neither matches, exact match after stripping at most one documented gateway/transport prefix (`opencode-go/`, `cliproxyapi/`, `bifrost/`, `openrouter/`) and/or one documented vendor prefix (`openai/`, `anthropic/`, `google/`, `gemini/`, `deepseek/`, `xai/`, `mistral/`, `groq/`, `cohere/`, `perplexity/`, `together_ai/`, `fireworks_ai/`, `dashscope/`, `moonshot/`, `minimax/`, `zhipu/`, `zai/`). No fuzzy matching is performed.
- Provenance (`source`, `repository_revision`, `reviewed_on`, `snapshot_sha256`, `model_source`, `litellm_provider`, and optional `deprecation_date` on exact/namespace matches) is surfaced under `metadata.router.sources.litellm` when applied, and snapshot provenance appears under `catalog.litellm_snapshot` in `GET /diagnostics` and `litellm` in `GET /api/pricing`.
- Configured and discovered routes whose **exact or namespace-mapped** LiteLLM entry has a `deprecation_date` in the past or within 30 days emit a metadata-only warning at startup and appear under `deprecations` in `GET /diagnostics` (omitted when none match). Prefix-stripped bare-name fallback matches are skipped for deprecation warnings (and omit `deprecation_date` on `sources.litellm`) because LiteLLM `deprecation_date` is per-reseller and a different reseller's deprecation does not apply.
- To regenerate the checked-in snapshot offline from a reviewed local copy of LiteLLM's JSON, run `go run ./cmd/litellm-snapshot -in /path/to/model_prices_and_context_window.json`.

### Snapshots, bounds, and lifecycle

- One bounded catalog `GET` runs before the server starts listening.
- Periodic refresh publishes immutable complete snapshots. A failed refresh retains the previous routes, while a valid empty catalog replaces them.
- Fetches disable HTTP redirects, accept `identity` and `gzip` encodings only, and cap both encoded and decoded bodies at 4 MiB.
- Readiness and model listing read cached snapshots without network I/O. Catalog staleness does not remove usable routes.
- `--validate-config` remains offline. `--check-readiness` makes one bounded attempt per configured discovery source.
- On shutdown, the server closes admission, cancels and joins the catalog worker, drains active requests within the 10-second bound, and closes idle upstream pools.

## Local llama.cpp, Strata, and Basalt discovery

Configure local llama.cpp discovery in `[providers.llama_cpp]`, Strata
discovery in `[providers.strata]`, and Basalt discovery in `[providers.basalt]`.
All three tables share the same schema and can coexist in one config. Local-only
configurations need no custom `[providers.<name>]` entries.

`[providers.llama_cpp]` falls back to the `LLAMA_SERVER_URL` environment
variable (and then `http://127.0.0.1:9931`) when `base_url`, `servers`, and
`ports` are all omitted. `[providers.strata]` falls back directly to
`http://127.0.0.1:9931`, and `[providers.basalt]` falls back to
`BASALT_SERVER_URL` (and then `http://127.0.0.1:8080`) when no server address is
given.

| Key | Description |
| --- | --- |
| `base_url` | Single local server URL. Cannot be combined with `servers` or `ports`. |
| `servers`, `ports` | Configured local servers and ports to probe. Each server entry accepts `url`, `name`, `headers`, `auth_header`, `timeout`, `stream_idle_timeout`, `first_byte_timeout`, `anthropic_beta`, `anthropic_beta_allow`, `prompt_cache_hints`, `strip_claude_billing_header`, `api_key`, `api_key_env`, and `api_key_file`. |
| `headers`, `auth_header`, `api_key`, `api_key_env`, `api_key_file` | Trusted fleet-wide headers, auth header override, and credentials applied to all probes and generation requests unless overridden per server. |
| `prefix` | Optional prefix added to discovered model names. Defaults to `""` (empty) for `llama_cpp`, `strata`, and `basalt`. |
| `aliases` | Optional boolean exposing unprefixed aliases for discovered models. Defaults to `true`. |
| `compatibility` | Translation compatibility mode, either `strict` (default) or `lossy`. |
| `timeout` | Generation request timeout in seconds for generated providers (also overridable per server). Defaults to `600` (`600s`). Separate from `probe_timeout`. |
| `probe_timeout` | Discovery probe timeout in seconds (whole-probe bound per server). Defaults to `2.0` (`2.0s`). |
| `refresh_seconds` | Periodic refresh interval in seconds. Defaults to `30.0`. Setting `0` runs only the initial startup probe. |
| `context_fallback` | Context window published when discovery has no value. If omitted, an unobserved context window stays unknown. |
| `[providers.llama_cpp.limit_overrides.<upstream-model-id>]`, `[providers.strata.limit_overrides.<upstream-model-id>]`, `[providers.basalt.limit_overrides.<upstream-model-id>]` | Overrides reported limits for an exact upstream model ID before the router applies a prefix or alias. |

### Native Responses on local servers

Recent llama.cpp servers, also behind llama-swap, have their own `/v1/responses`.
By default the router does not use it and translates Responses requests to Chat,
which also covers custom tools, namespaced tools, and search replacement. Set
`native_responses = true` in `[providers.llama_cpp]`, `[providers.strata]`, or
`[providers.llama_swap]` to forward Responses requests unchanged instead. Basalt
uses its own endpoint by default; set `false` to translate.

### Probes and generated providers

- The router probes each server at `/health`, `/v1/models`, and optional `/props?autoload=false`.
- Every valid model ID is eligible regardless of load status.
- Canonical rows precede aliases within each server. Aliases resolve without adding listing rows.
- Route precedence puts explicit `[[models]]` reservations first, llama.cpp/Strata/Basalt routes second, and catalog routes third.
- Generated providers use trusted configuration, support OpenAI Chat (default) and Anthropic Messages natively (plus OpenAI Responses on Basalt), and default to a 600-second generation `timeout`. The discovery `probe_timeout` (default `2.0s`) is separate from the generation `timeout`.
- Trusted server headers override fleet-wide headers case-insensitively and apply to generation requests as well as probes.
- A first failed probe does not activate dynamic routing. A successful probe returning an empty model list does activate it.
- Later probe failures retain existing routes while excluding the unreachable provider from readiness.

### Metadata observations and engine detection

- Listings preserve row display metadata while replacing `metadata.router` with trusted reported or inferred observations and operator overrides.
- Valid architecture lists, partial input modality flags, template tool and effort reports, sampling defaults, and reported limits retain their provenance.
- Empty modality lists report `false`. Missing or invalid reports stay unknown.
- Router and swap modes ignore global model properties. The router performs no per-model `/props` fan-out.
- Output defaults retain zero or the `unlimited` and `until_context` markers. Positive `fit-ctx` arguments retain constraint evidence.
- Failed refreshes retain the last observations and their original timestamp. Restored route-only cache entries remain unobserved until a successful probe completes.
- Listings record whether each limit value came from observation, `context_fallback`, or `limit_overrides`. Both `context_fallback` and `limit_overrides` affect published capability facts.
- Server engine identity is distinct from per-model observations. A live probe identifies Strata (`strata`/`polystrata`) or Basalt (`basalt`) from the first build-info token and otherwise defaults to `llama.cpp`. Router and swap modes can use that engine identity while continuing to ignore global model-property evidence.

### Reasoning effort mapper

- Confirmed `llama.cpp` native Chat requests consume `reasoning_effort`.
- Recognized levels supply a default thinking budget. Setting `reasoning_effort` to `none` defaults `enable_thinking = false` inside `chat_template_kwargs`.
- Explicit native values win, including `null` budgets. The router treats a `null` `chat_template_kwargs` value as absent and leaves other non-object `chat_template_kwargs` values untouched.
- The router consumes unknown, `max`, `null`, and non-string effort values without adding validation or loss headers.
- Strata, Basalt, and ordinary native providers retain raw passthrough.
- Responses named effort routed to known local runtimes uses the same literal mapper and existing capability policy before I/O. `llama.cpp` emits budgets or disables thinking, while Strata and Basalt emit the literal effort.
- Published mapper facts record the configured or inferred enum values or native shape with distinct provenance. They do not claim that the model supports reasoning, and they do not invent budget support or defaults.
- Cache-only runtimes stay unknown until a live probe succeeds. Native requests pass through, translated effort stays refused, and mapper facts remain absent.

### Concurrency pool and refresh ordering

- Startup and CLI readiness refresh catalog discovery first and llama.cpp discovery second.
- A fixed pool probes at most 8 llama.cpp servers concurrently under whole-probe deadlines. The fleet bound covers all waves plus scheduling overhead.
- Catalog and llama.cpp discovery publish complete snapshots without overwriting each other's layer.
- Shutdown cancels and joins both discovery workers.

## llama-swap discovery

Configure [llama-swap](https://github.com/mostlygeek/llama-swap) proxy discovery in
`[providers.llama_swap]`. It can coexist with `[providers.llama_cpp]`,
`[providers.strata]`, `[providers.basalt]`, and custom `[providers.<name>]`
tables. When `base_url`, `servers`, and `ports` are all omitted,
`[providers.llama_swap]` falls back to `LLAMA_SWAP_URL` and then
`http://127.0.0.1:8080`.

```toml
[providers.llama_swap]
base_url = "http://127.0.0.1:8080"
prefix = "swap/"
aliases = true
compatibility = "strict"
timeout = 600
load_timeout = 180
probe_timeout = 2.0
refresh_seconds = 30.0
probe_loaded_props = true
# telemetry_slots = false  # opt-in; polling /upstream/<model>/slots resets llama-swap TTL
# api_key_env = "LLAMA_SWAP_API_KEY"
```

`[providers.llama_swap]` accepts all shared local-fleet keys (`base_url`,
`servers`, `ports`, `api_key`, `api_key_env`, `api_key_file`, `auth_header`,
`headers`, `prefix`, `aliases`, `compatibility`, `timeout`,
`stream_idle_timeout`, `first_byte_timeout`, `probe_timeout`,
`refresh_seconds`, `anthropic_beta`, `anthropic_beta_allow`,
`prompt_cache_hints`, `strip_claude_billing_header`, `defaults`,
`force`, `context_fallback`, and `[providers.llama_swap.limit_overrides.<id>]`),
plus these llama-swap-specific keys (also overridable per entry in `servers`):

| Key | Description |
| --- | --- |
| `load_timeout` | Cold-start dispatch-to-first-byte timeout in seconds for streaming requests (finite non-negative, must not exceed `timeout`). Defaults to `180` seconds (clamped to `timeout` when `timeout < 180`). Setting `0` disables the first-byte timeout. Cannot be combined with `first_byte_timeout` on the same table or server entry. |
| `probe_loaded_props` | Boolean controlling whether discovery enriches **already-loaded** local models via `GET /upstream/<model>/props` (and `GET /upstream/<model>/slots` when `/props` omits `n_ctx`) once per observed load. Defaults to `true`. Unloaded, starting, stopping, and non-local models are never probed regardless of this setting. |
| `telemetry_slots` | Opt-in boolean enabling telemetry polling of `GET /upstream/<model>/slots` for loaded models. Defaults to `false` (telemetry reads `/v1/models` and `/running` only so llama-swap's TTL idle timer is unaffected). **TTL caveat:** setting `telemetry_slots = true` bumps llama-swap's `lastUse` timestamp on every `telemetry.snapshot_interval_seconds` tick and will prevent TTL unloading whenever `snapshot_interval_seconds` is shorter than the model's `ttl`. |

### Load-aware discovery, TTL interaction, dialects, and loading-state handling

- **Probes without triggering loads or defeating TTL:** Discovery calls
  `GET /health`, `GET /v1/models`, and optional `GET /running`, and never hits
  global `/props`. None of those endpoints touch llama-swap's
  `ProcessCommand.ServeHTTP` or reset its per-process `lastUse` TTL timer.
  Because llama-swap's `/upstream/<model>/...` passthrough both triggers a
  model swap for unloaded models and updates `lastUse` on every proxied
  request, the router probes `/upstream/<model>/props` (and
  `/upstream/<model>/slots` when `/props` has no `n_ctx`) **at most once per
  observed load** when `probe_loaded_props = true`:
  - Only local models transitioning into `ready` in `/running` (falling back to
    `status.value == "loaded"` from `/v1/models` when `/running` is unavailable)
    are probed. Models in `unloaded`, `starting`, or `stopping` states — and
    `peer`, `selector`, `profile`, or `alias` rows — are never probed.
  - The enrichment result is cached for as long as the model remains
    continuously loaded across subsequent refreshes (even if `/props` returned
    empty or non-2xx) and dropped when the model leaves `ready`, so a later
    reload is re-probed once.
  - Because `/running` exposes no load timestamp, transitions are detected from
    the router's own previous observation; a full unload and reload occurring
    entirely between two refresh cycles may reuse the cached enrichment.
  - A router restart while a model is already loaded probes it at most once.
    That single probe bumps llama-swap's `lastUse` once (extending TTL by at
    most one probe after load), after which idle models unload normally once
    their llama-swap `ttl` expires.
- **Metadata & capability mapping:** Unloaded models stay routable using
  `/v1/models` metadata (`meta.n_ctx`, `context_window`, `context_length`,
  `meta.llamaswap.max_input_tokens` / `max_output_tokens`, `architecture`,
  `capabilities.vision`, `capabilities.function_calling`, `reasoning`,
  `reasoning_options`, `meta.llamaswap.reasoning`). Explicit effort values
  reported by llama-swap are preserved; models without reported effort values
  inherit the llama.cpp runtime effort mapper (`none`, `minimal`, `low`,
  `medium`, `high`, `xhigh`). Loaded models layer per-model
  `/upstream/<model>/props` evidence on top, and `context_fallback`,
  `limit_overrides`, and `[capabilities.overrides]` apply afterward.
- **Aliases:** Both `meta.llamaswap.aliases` and standalone alias rows emitted
  when llama-swap runs with `includeAliasesInList: true`
  (`meta.llamaswap.type == "alias"` with `meta.llamaswap.modelID`) attach as
  aliases to their canonical model without duplicating listing rows when
  `aliases = true`.
- **Dialects:** Because llama-swap routes `POST /v1/chat/completions` and
  `POST /v1/messages` directly to its managed backend processes, generated
  `llama_swap` providers support OpenAI Chat (default) and Anthropic Messages
  natively, and translate OpenAI Responses and Gemini ingress through OpenAI
  Chat. See [Native Responses on local servers](#native-responses-on-local-servers)
  to use the server's own Responses endpoint. Native Chat requests apply the llama.cpp `reasoning_effort` mapper when
  `reasoning_effort` is present and stay byte-identical otherwise.
- **`sendLoadingState` streams:** When llama-swap has `sendLoadingState: true`,
  it emits pre-start `chat.completion.chunk` frames carrying only
  `delta.reasoning_content` (with no `id` or `model`) while a model loads.
  Native Chat passthrough forwards these bytes untouched; translated routes
  (Responses, Gemini, and Anthropic-to-Chat overrides) ignore those pre-start
  loading chunks before response commit so loading banners never appear as
  model output, and any in-band loading error fails cleanly pre-commit.
- **Telemetry:** When `[telemetry]` is enabled, the local fleet quota adapter
  reports per-model loaded/unloaded/starting/stopping state for `llama_swap`
  servers from `/v1/models` and `/running` only (without hitting `/upstream/*`
  or resetting llama-swap's TTL). Slot utilization via
  `/upstream/<model>/slots` is polled for loaded models only when
  `telemetry_slots = true` is explicitly opted in. Local `llama_swap` inference
  defaults to `$0` list cost.

## Discovery cache

Configure optional route caching in `[discovery_cache]`.

| Key | Description |
| --- | --- |
| `path` | Filesystem path for the cache file. |
| `max_age_seconds` | Positive integer maximum cache age in seconds. Defaults to 86400. |

The discovery cache stores route IDs, aliases, and original source success timestamps in a Go-owned v2 format. The router ignores Python v1 files as incompatible and excludes endpoints, credentials, headers, metadata, and capabilities. It omits unsafe IDs on save, rejects files containing unsafe IDs on load, and never rewrites destinations.

Cache files must be regular files, owned by the current user, private, and at most 8 MiB. Writes use a private temporary file and atomic replacement.

Cache restore runs as a single transaction before live probes begin, with a 2-second handoff deadline on startup reads. Restored catalog routes count toward readiness, while restored llama.cpp routes remain stale and unready until verified by a live probe. Failed probes preserve original timestamps, and an empty successful probe replaces the prior inventory. Restored listing metadata stays empty until a live refresh completes.

`--validate-config` touches neither the cache nor the network. One background writer coalesces saves. Shutdown runs a best-effort flush within the existing 10-second drain budget. Already-issued filesystem calls may finish during drain because kernel file I/O cannot be canceled. A hard exit can leave behind a private temporary file.

## Telemetry and embedded usage monitor

Configure unified SQLite usage telemetry and the optional embedded dot-matrix monitor in `[telemetry]` (which replaces the retired `[accounting]` table). When `[telemetry]` is omitted, the router creates no store, recorder, or extra listener and leaves the request path untouched.

| Key | Description |
| --- | --- |
| `db_path` | Required non-empty SQLite database path (WAL mode, pure Go). Supports `${ENV}` expansion. |
| `listen` | Optional separate `host:port` bind address for the embedded monitor UI and JSON/SSE API (for example `"127.0.0.1:4001"`). Omit for headless SQLite recording only. |
| `admin_key` / `admin_key_env` / `admin_key_file` | Optional admin key protecting the telemetry UI and API. Required when `listen` binds a non-loopback address. |
| `retention_days` | Prune request and snapshot rows older than `N` days (`0` keeps forever; default `90`). |
| `snapshot_interval_seconds` | Periodic target health/quota snapshot interval (`0` disables background snapshots; default `300`). |
| `currency` | Display currency code (`USD`, `EUR`, `GBP`, `INR`, `JPY`, `CNY`, `CAD`, `AUD`, `CHF`, `KRW`, `SGD`; default `USD`). |
| `backup_dir` | Optional directory for `VACUUM INTO` SQLite backups (defaults to `<db_path dir>/backups`). |
| `backup_interval_hours` | Make a backup once the newest one is this many hours old (`0` = manual backups only; default `0`). Restarts do not reset the interval: an overdue backup runs about a minute after startup. |
| `backup_keep` | Number of most recent backup files retained during rotation (default `7`). |
| `pricing_sync_url` | Optional OpenRouter-compatible pricing catalog URL (`"openrouter"` expands to `https://openrouter.ai/api/v1/models`; default disabled). |
| `pricing_sync_interval_hours` | Periodic pricing catalog refresh interval in hours when `pricing_sync_url` is set (default `24`). |
| `record_sessions` | Optional boolean controlling whether hashed session keys (`session_key`) and closed session-source labels (`session_source`) are recorded on `requests` rows. Defaults to `true` when `[telemetry]` is enabled (because `[telemetry]` is itself opt-in and only stores non-reversible hashes, letting per-session prompt-cache hit metrics work out of the box). Set `record_sessions = false` to omit even hashed session keys while keeping route, provider, hint, and fallback cache-hit metrics. |
| `[telemetry.key_labels]` | Optional map of router API key (or 12-char SHA-256 fingerprint) to human display label. Raw keys are hashed at load time and never stored in SQLite. |
| `[telemetry.pricing."<model>"]` | Optional USD per-1M-token overrides (`input`, `output`, `cache_read`, `cache_write`, `cache_write_1h`). Precedence: built-in defaults < bundled LiteLLM fallback (including long-context tiers and 1-hour cache-write rates) < synced < config < UI/SQLite overrides. |
| `[telemetry.budgets.<provider>]` | Optional cycle budget (`window = "daily"|"weekly"|"monthly"`, `limit_usd`, `limit_requests`, `limit_tokens`, `priority`) for provider-invariant burn-down tracking. |

Telemetry is strictly metadata-only across all four ingress dialects (OpenAI Chat, OpenAI Responses, Anthropic Messages, Gemini) and every configured provider. Records capture route/provider metadata, timings (`routing_ms`, `connect_ms`, `ttft_ms`, `duration_ms`), normalized 5-part token mix (`input`, `cache_read`, `cache_write`, `output`, `reasoning`), normalized error class, API list cost, non-reversible key fingerprints, and (unless `record_sessions = false`) a one-way hashed session key and closed session-source enum — never prompts, completions, bodies, raw session IDs, or raw credentials. Router-local overload `503` rejections on generation endpoints (`max_generations` and handler-level `max_connections`) also write a metadata-only row with `error_class = "overloaded"`, a fixed `error_detail` naming the limit, empty `provider`/`model`/`upstream`/`account_id`, and zero tokens/cost; raw-socket `LimitListener` rejections emit no telemetry row and log a rate-limited summary instead.

### Prompt-cache hit metrics and session attribution

When `[telemetry]` is enabled, the router records two metadata-only session columns on `requests` (migrated automatically on existing databases):

- `session_key`: a 16-lowercase-hex-character (64-bit) prefix of `SHA-256("router:telemetry_session:v1\x00" + provider + "\x00" + session_id)` for the session identity the router actually selected (via provider session affinity or `sticky_session` fallback routing), or `""` when no session was selected or `record_sessions = false`. The domain-separation prefix `router:telemetry_session:v1` is distinct from `session_body_prompt_cache_key`'s `router:prompt_cache_key:v1` (`rtr-pck-*`), so stored telemetry keys cannot be correlated with outbound `prompt_cache_key` values.
- `session_source`: a closed metadata-only enum naming where the selected identity originated: `header_destination` (provider `session_header`), `header_native` (reviewed native source header), `body_prompt_cache_key` (`prompt_cache_key` body fallback), `bearer_compat` (`server.bearer_session_compat`), or `""` (`none` in aggregates).

Prompt-cache hit ratios are normalized consistently across all four dialects without double-counting:

- At capture time, `input_tokens` already includes `cache_read_tokens` across every dialect (for Anthropic: `uncached input_tokens + cache_read_input_tokens`; for OpenAI Chat, OpenAI Responses, and Gemini: the provider's prompt/input total, which already includes cached tokens), while `cache_write_tokens` stores Anthropic cache-creation tokens separately.
- Total prompt tokens per request are `prompt_tokens = max(input_tokens, cache_read_tokens) + cache_write_tokens`, and the cache-hit ratio is `cache_read_tokens / prompt_tokens` (token-weighted across aggregations).
- Rows with `prompt_tokens == 0` (such as failed requests or streaming Chat requests without `stream_options.include_usage`) are excluded from hit-rate denominators and reported separately as `no_usage_requests`.

The telemetry HTTP API exposes prompt-cache analytics (respecting `range` = `24h|7d|30d|90d`, `end`, `provider`, `model`, `api_key`, `session_key`, and scoped viewer auth):

- `GET /api/cache` — summary (overall hit ratio, usage vs. no-usage counts, distinct/multi-turn sessions) plus breakdowns `by_route`, `by_provider`, `by_session` (top `limit` sessions by request count, default `25`, max `200`, including first/last seen and whether turns after the first hit the cache), `by_hint` (`prompt_cache_hint`), `by_session_source`, and `by_routing_mode` (`direct`, `sticky_pin`, `sticky_fallback`, `fallback`).
- `GET /api/cache/routes` — route and provider cache-hit tables.
- `GET /api/cache/sessions` — top-N per-session cache-hit table (hashed keys only).

The Analytics view in the embedded telemetry UI includes a **Prompt cache (by route & session)** section displaying these tables alongside hint and sticky/fallback breakdowns.

Built-in provider-invariant `QuotaAdapter`s enrich the Targets view automatically when enabled: embedded CLIProxyAPI surfaces per-account health, cooldowns, passive Codex/Claude/Devin quota windows, and per-account request attribution; local fleets (`llama_cpp`, `strata`, `basalt`, `llama_swap`) report `/slots` utilization and `/props`/`/health` status (with `llama_swap` reporting per-model loaded/unloaded state from `/running` by default, and `/upstream/<model>/slots` only when `telemetry_slots = true`); embedded Bifrost surfaces per-upstream key-pool status. When router client API keys are configured alongside `admin_key`, clients can also sign into the monitor with their own API key for a scoped read-only view filtered to their hashed key fingerprint.

Recording is async and fail-open: write errors or queue saturation never fail or stall a generation. `router usage` reads `telemetry.db` directly (and remains compatible with legacy `.jsonl` files) with `--by day|model|provider` and `--import-jsonl FILE`.

## Opt-in search replacement

An explicit search binding allows OpenAI Responses requests to use SearXNG on a configured `lossy` Chat route. The router waits for the upstream model to request a search, sends one search request to the backend, and resumes the same model with the result. The response reports the substitution as a translation loss and accounts for both model rounds when search runs.

Configure a backend under `[search.backends.<name>]` and bind it to the canonical public model name under `[search.bindings."<canonical-public-model>"]`. The optional backend `headers` table is separate from the model provider's headers and credentials.

```toml
[search.backends.internal]
endpoint = "https://search.example.invalid/searxng"
count = 5

[search.bindings."public-search-model"]
tool = "web_search_preview"
backend = "internal"
```

The translated path behaves according to these rules:

- It accepts one `web_search_preview` tool without options.
- Set `include: ["web_search_call.action.sources"]` to return the consulted result URLs. Inline annotations refer to actual result labels in the answer.
- For streamed requests, the first model round decides whether to search. When search runs, the router sends a search output item before streaming the final answer deltas.
- The terminal streaming event carries usage for both model rounds and annotations for verified sources.
- The router refuses additional tools, search filters, and stateful requests.
- Native Responses routes forward hosted search directly to the provider.
- The `internal/server` regressions pin the accepted behavior.

## Opt-in lossy vision fallback

Configure `[vision_fallback]` and opt in per route with `[[models]].vision_fallback` to preprocess image inputs into text descriptions via a vision-capable descriptor model before dispatching to a non-vision target. Because replacing images with text descriptions is inherently lossy, it is disabled by default (`"off"`) with zero overhead and byte-identical passthrough, and startup validation rejects `"auto"` or `"always"` on any route whose provider is not `compatibility = "lossy"`.

```toml
[vision_fallback]
descriptor_model = "vision-helper" # any router route, alias, or discovered model ID
prompt = "Describe this image concisely, preserving visible text, code, and errors."
cache_size = 500                   # in-memory LRU cache entries; 0 disables caching
max_images = 16                    # per-request cap; exceeding fails pre-commit with HTTP 400
timeout = 60.0                     # seconds, clamped to the parent request deadline

[[models]]
name = "text-only-route"
provider = "lossy_provider"
model = "deepseek-reasoner"
vision_fallback = "auto"           # "off" | "auto" | "always"
```

| Key | Default | Description |
| --- | --- | --- |
| `descriptor_model` | *(required)* | Any router route name, `[aliases]` entry, discovered model (for example `cliproxyapi/...` or `llama_swap/...`), or dynamic `provider/model` resolved against the request's pinned snapshot. |
| `prompt` | Concise factual description prompt | Text prompt paired with each image when calling `descriptor_model`. |
| `cache_size` | `500` | Bounded per-server in-memory LRU cache size (`>= 0`, keyed by descriptor model + SHA-256 of prompt and image identity). Set `0` to disable caching. |
| `max_images` | `16` | Maximum images allowed per request (`> 0`). Requests above this cap fail pre-commit with HTTP 400. |
| `timeout` | `60.0` | Timeout in seconds for descriptor preprocessing, clamped to the parent request context deadline. |

Runtime guarantees:

- **Modes:** `"off"` leaves requests byte-identical; `"auto"` triggers only when the request contains images **and** the target's capability contract reports `modalities.input.image = false`; `"always"` triggers whenever the request contains images (useful when vision modality is unknown/unobserved).
- **Per-target execution:** Preprocessing runs immediately before each target dispatch, so cross-provider fallbacks naturally send raw images to a vision primary and described text to a text-only fallback route.
- **No SSRF fetching:** The router never fetches remote image URLs itself; data URIs and remote URLs are forwarded verbatim to `descriptor_model` via an internal in-process Chat Completions dispatch on the same pinned snapshot, protected by a recursion guard.
- **Fail closed & loss diagnostics:** Any descriptor resolution error, non-2xx status, empty description, or timeout fails closed before calling the target upstream with a sanitized HTTP 502 (`vision_fallback_failed`) or HTTP 504 (`vision_fallback_timeout`) in the ingress dialect's error envelope. Whenever images are replaced, `X-Model-Router-Loss` records `vision_fallback` (`images replaced with text descriptions`) and merges with any other translation losses.

## Diagnostics and readiness

### Diagnostics endpoint

`GET /diagnostics` reports readiness, providers, catalog and llama.cpp refresh state, and cache outcomes from one pinned snapshot and one clock sample. It performs no network or filesystem I/O.

- Without configured router keys, `GET /diagnostics` returns HTTP 403 with `diagnostics_disabled`.
- When router keys are configured, the endpoint requires header authentication. Bearer scheme matching is case-insensitive, and any matching presented header credential authenticates the request.
- `GET /diagnostics` and the Chat model list do not accept query keys.
- Reports redact configured secrets and credential-shaped text. They contain no model metadata, request bodies, headers, or session IDs.
- Diagnostic `models` counts public canonical models.
- When `[aliases]` is configured, the report adds an `aliases` array with each alias's target and current resolution status. See [Model aliases](#model-aliases). The key is absent otherwise.
- When `[[routing.rules]]` is configured, the report adds a `routing_rules` integer count. The key is absent otherwise.
- When any configured or discovered route maps to a LiteLLM snapshot entry with a `deprecation_date` in the past or within 30 days, the report adds a metadata-only `deprecations` array. The key is absent otherwise. `catalog.litellm_snapshot` reports the bundled snapshot's provenance.

#### Route explanation endpoint (`GET` / `POST /diagnostics/explain`)

`/diagnostics/explain` shares the exact authentication and redaction rules as `GET /diagnostics` (HTTP 403 `diagnostics_disabled` without router keys, headers-only HTTP 401 otherwise, no `?key=`, no network or filesystem I/O). Against one pinned snapshot and one clock sample, it runs the exact same rule evaluation, `[aliases]`, route resolution, dialect dispatch, and capability rendering functions as request handling:

- `GET /diagnostics/explain?model=<name>&ingress=<dialect>[&user_agent=<ua>][&stream=true|false]` explains static/alias/header-free routing for `<name>`.
- `POST /diagnostics/explain` accepts a JSON object with `model` (optional when `body.model` is present), `ingress` (`openai-chat`, `openai-responses`, `anthropic`, `gemini`, plus `chat`/`responses` shorthands; default `openai-chat`), and optional `body` (sample request JSON object), `headers` (header map; sensitive auth/cookie headers are ignored), `user_agent`, and `stream`. Unknown top-level keys return HTTP 400.
- Returns JSON reporting `requested_model`, `ingress`, `resolved` (and `error_code`/`error_reason` on failure), `canonical_model`, `upstream_model`, `route_source`, `provider`, `provider_dialect`, `upstream_dialect`, `mode` (`native` or `translated`), `alias`, `routing` (matched rule, matched conditions, skipped rules, per-rule outcomes, and metadata-only `request_properties`), `fallbacks` (when the resolved route has fallback or sticky-session settings: `strategy`, `sticky_session`, `sticky_session_ttl` when enabled, `fallback_on_first_byte_timeout`, `targets`, and `context_window_targets` with provider/model/dialect/mode/health and, for `"quota"`, current `quota_score`/`quota_skipped` from the request-path selector), `capabilities` (effective capability contract with every fact's `source` and `kind`), and `capability_overrides`. No credentials, prompt text, or header values appear in the output.
- The standalone CLI exposes this endpoint as `router models explain <model> [--ingress DIALECT] [--body FILE|-] [--header K=V] [--user-agent UA] [--stream] [--json]`.

### Readiness endpoint and refresh deadlines

`GET /readyz` returns `ready` with HTTP 200 or `not_ready` with HTTP 503. It reads cached snapshots without network I/O. Readiness counts effective named routes including `[[models]]` and local-discovery aliases (but not `[aliases]` entries), whereas diagnostic `models` counts public canonical models.

Each refresh attempt publishes its deadline once, and the scheduler waits for that same deadline. A busy manual attempt wakes its waiting scheduler on completion.

### CLI JSON output contract

CLI check commands print JSON on their final stdout line:

- `--validate-config` exits with code 0 without cache or network I/O. Configuration or usage errors exit with code 2.
- Online `--check-readiness` and its alias `--check` exit with code 0 when ready or code 3 when unready.
- `--offline --check` skips cache and discovery, reports indeterminate readiness, and exits with code 4.
- `--offline --validate-config` is allowed. Offline serve is a usage error and exits with code 2.
- Serve and runtime failures exit with code 1.
