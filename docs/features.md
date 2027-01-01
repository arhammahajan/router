# Feature tracker

Tracks shipped and planned work for `router`. Check the code for current behavior.

| Status | Meaning |
| --- | --- |
| Shipped | Available in the current code |
| Partial | Some of the work is available |
| Proposed | Planned work with a design below |
| Deferred | Set aside for later |

## Where things live

| Area | Path or section |
| --- | --- |
| Router and engine behavior | Code, `internal/protocol/*_test.go` (including the vendored agentgateway translation corpus in `internal/protocol/agentgateway_corpus_test.go` and `internal/protocol/testdata/agentgateway/`), and `internal/server/*_test.go` |
| Standalone `router` CLI | `cmd/router`, `internal/routercli/routerctl` |
| Router diagnostics | §1 |
| Harness plugins | `integrations/`, §2 |

## Tracker

| ID | Area | Item | Status | Section |
| --- | --- | --- | --- | --- |
| RTR-1 | router | Explain model routing and effective capabilities | Shipped | §1 |
| RTR-2 | integrations | Rich coding agent harness plugins | Shipped | §2 |
| RTR-3 | context-archive | Context Archive (lossless compaction + history replay MCP) | Proposed | §3 |
| RTR-4 | telemetry | Live stream experience metrics (tok/s, TTFT vs. first-text, stall jitter) | Proposed | §4 |
| RTR-5 | protocol | Codex `multi_agent_v1` namespace tool bridge | Shipped | §5 |
| RTR-6 | search | Unified hosted web search bridge and pluggable search backends | Proposed | §6 |
| RTR-7 | router | OpenRouter session-sticky cheapest-endpoint routing | Proposed | §7 |
| RTR-8 | server | Google Code Assist `v1internal` ingress | Shipped | §8 |

## 0. Shipped baseline

- The router accepts and emits multiple API dialects. It supports versioned tool
  boundaries, optional Responses-to-Chat search replacement for streaming and
  non-streaming requests, keyless bearer compatibility, and metadata-only usage
  accounting. The `internal/server` regression tests cover this
  behavior.
- The standalone `router` CLI (`cmd/router`) provides first-run `setup`, daemon
  lifecycle control through systemd or launchd (`start`, `stop`, `restart`, `status`,
  `logs`), model listing/picking, offline config validation, and accounting usage
  rollups.

## 1. Explain model routing and effective capabilities (RTR-1)

**Shipped.**

`router models explain <model> [--ingress responses] [--body FILE|-] [--header K=V] [--user-agent UA] [--stream] [--json]`
calls the authenticated `GET`/`POST /diagnostics/explain` endpoint against one
pinned router snapshot and clock sample, using the exact same routing rule
evaluation (`[[routing.rules]]`), `[aliases]`, `Snapshot.Resolve`, dialect
dispatch, and capability contract functions as request handling.

It reports the requested name, any matched or skipped routing rules and which
conditions held, any matched alias and scope, the canonical route, upstream
model ID, selected provider, upstream dialect, native vs. translated mode,
fallback configuration (strategy, sticky-session settings, first-byte timeout
fallback, resolved targets and context-window targets, health, and live quota
scores for `strategy = "quota"`), effective capabilities with every fact's
provenance source and kind, operator overrides, and explicit failure reasons
when resolution fails — with no credentials, prompt text, or header values in
the output.
[TUIOS config origin](https://github.com/Gaurav-Gosain/tuios/blob/main/docs/CONFIGURATION.md#find-where-a-key-comes-from) ·
[route resolution](../internal/router/snapshot.go) ·
[routing rules & explain](../internal/router/explain.go) ·
[effective capabilities](../internal/router/reasoning.go) ·
[router diagnostics](configuration.md#diagnostics-endpoint)

## 2. Rich coding agent harness plugins (RTR-2)

**Shipped** for [Pi](../integrations/pi/router.ts) and
[OpenCode](../integrations/opencode/server.ts).

Both install from npm, and their READMEs list the settings:

- Pi: `pi install npm:pi-llm-router` ([README](../integrations/pi/README.md))
- OpenCode: `opencode plugin add opencode-llm-router@latest`
  ([README](../integrations/opencode/README.md))

The plugins read the live model list from `/v1/models`, so neither harness needs
a hand-written one. Each model gets its real display name, context and output
limits, input types, and only the thinking levels its route accepts. Requests use
the model's native protocol and carry the session ID for upstream affinity.

Both plugins re-read the list every 60 seconds, so local models appear, and
their context size changes, as servers load them. Set `ROUTER_REFRESH_SECONDS`
to change the interval; `0` turns it off.

### Codex CLI

Codex plugins cannot add model providers, so the router serves Codex's own
catalog format at `GET /codex/models` instead. Add this to
`~/.codex/config.toml`:

```toml
model_provider = "router"

[model_providers.router]
name = "Model Router"
base_url = "http://127.0.0.1:4000/v1"
model_catalog_url = "http://127.0.0.1:4000/codex/models"
wire_api = "responses"
# env_key = "ROUTER_API_KEY"  # only when the router requires a key
```

The catalog replaces Codex's built-in model list. It needs Codex 0.174.0 or
later; older releases ignore the URL and use generic settings for every model.
Both URLs must share an origin, and Codex accepts plain HTTP only on loopback.
Codex caches the list for five minutes.

- Codex speaks only Responses, so models on other protocols are translated.
  That needs `compatibility = "lossy"`: Codex always sends `client_metadata`,
  `include`, and developer messages, which strict translation refuses.
- Models that cannot serve Codex are marked hidden: strict translated routes,
  models that report no tool support, `gpt-image-*`, and `codex-auto-review`.
- `apply_patch` is offered except on local servers, other than Basalt, that use
  their own `/v1/responses`. Those are not known to take freeform tools, so the
  model edits files through the shell there.
- An unknown context window is given as 128000. A known input limit below the
  context window is used instead, because Codex compacts against it.
- The default effort is the published one, else medium, high, or the lowest.
- Each entry carries a short router-written system prompt, because Codex
  requires one.
- Translated routes drop Codex's hosted web search tool in every mode (cached,
  live, and indexed) and report the loss, so the model cannot search there. If a
  native Responses upstream rejects the tool, set `web_search = "disabled"` in
  `config.toml`.

## 3. Context Archive (lossless compaction + history replay MCP) (RTR-3)

**Proposed.**

An opt-in companion service (mirroring `[telemetry]` and `[design]`, with zero
overhead and zero prompt storage when disabled) that prevents detail loss across
long coding sessions when clients compact conversation history:

- Intercepts client compaction triggers (Claude Code auto-compact prompts and
  OpenAI Responses `/responses/compact` requests) and snapshots the full
  pre-compaction conversation into a local SQLite store, chaining compaction
  generations by session lineage.
- Appends a compact handoff footer containing the `archive_id` (and generation
  number) to the compacted summary so the continuing agent knows archived
  history exists.
- Exposes a local MCP tool (e.g. `history_ask(archive_id, question)`) that
  replays a targeted question against the archived pre-compaction turns using a
  configured cheap or long-context route in `routerd`, returning exact file
  paths, stack traces, or earlier decisions on demand without re-injecting the
  full transcript.

## 4. Live stream experience metrics (RTR-4)

**Proposed.**

Extend [internal/telemetry](../internal/telemetry/recorder.go) and its embedded
usage UI with metadata-only streaming quality signals (still storing no prompt
or completion content):

- **Live throughput:** Rolling 2-second output tokens/sec tracker across active
  streams so the UI shows real-time generation speed per provider/model.
- **Split first-token latency:** Separate **time-to-first-signal** (first
  reasoning delta or tool-call start) from **time-to-first-visible-text** so
  long-thinking models are measured accurately.
- **Inter-event stall/jitter visibility:** Record `p95` and `max` inter-event
  gaps per stream to surface silent throttling and stuttering upstreams alongside
  existing `stream_stalled` failure classification.

## 5. Codex `multi_agent_v1` namespace tool bridge (RTR-5)

**Shipped.**

Codex sends its multi-agent tools (`spawn_agent`, `wait_agent`, `send_input`,
`resume_agent`, `close_agent`) inside a `type: "namespace"` tool, which only the
Responses API has. Translated routes handle every namespace, not just
`multi_agent_v1` ([toolplan.go](../internal/protocol/toolplan.go)):

- Each function goes upstream as a plain function tool named `ns_<hash>`, which
  cannot collide with another tool.
- `tool_choice` and earlier calls in the history use the same name. Calls in the
  answer, streamed or not, return under their original namespace and name.
- Only the namespace's own description is lost, and it is reported. Each
  function keeps its description.

Checked on 2027-01-01 with Codex 0.180.0 on a translated Chat route to
`opencode-go/deepseek-v4.1-flash`: one agent spawned, awaited, and reported. The
request fixture is in `internal/server/testdata/codex/`.

## 6. Unified hosted web search bridge and pluggable search backends (RTR-6)

**Proposed.**

Generalize the current opt-in SearXNG replacement
([responses_search.go](../internal/server/responses_search.go),
[searxng.go](../internal/searxng/searxng.go))—which currently only supports
single-tool `web_search_preview` on `lossy` Responses-to-Chat routes—into a
unified hosted web search layer across ingress dialects and backends.

### Protocol scope

- Bridge hosted search tools across **Anthropic `/v1/messages`**
  (`web_search_*` server tools), **OpenAI Responses** (`web_search` /
  `web_search_preview`), and **Gemini** (`google_search`) when routing to a
  model or dialect without native hosted search.
- Relax the single-tool restriction so coding agents that send workspace tools
  (`Bash`, `Read`, `Edit`, MCP tools, etc.) alongside hosted `web_search` can
  execute search turns transparently while passing client tools through
  untouched.
- Optionally expose the same configured search backends through a local MCP
  endpoint for harnesses that prefer explicit tool calls over hosted-tool
  interception.

### Unified search backend model

Replace the SearXNG-only assumption under `[search.backends.<name>]` with a
pluggable `SearchBackend` interface keyed by `type`, supporting ordered fallback
chains (for example `brave -> searxng` or `model -> searxng`) and normalized
result records (`title`, `url`, `snippet`, optional `markdown`/`content`
extracts, and source citations):

| Backend `type` | Examples / mechanism | Self-hostable? | Trade-offs |
| --- | --- | --- | --- |
| `model` | Delegate search sub-calls to a search-capable route already in `router.toml` (e.g. Gemini Flash with `google_search` grounding or Perplexity Sonar), mirroring `[vision_fallback]`'s `descriptor_model` | Uses existing router upstreams | Zero new accounts or containers; stays 100% inside `routerd`'s trusted-provider boundary; returns synthesized context plus verified grounding URLs in one sub-call; adds ~1–3s latency and a small model call. |
| `tavily` / `exa` | Managed LLM-focused search APIs | No (proprietary web/embedding indexes; free tiers available) | Highest out-of-the-box quality for agents: returns clean Markdown page extracts, relevance ranking, and `include_domains`/`exclude_domains` filters; requires API key and paid tiers at scale. |
| `brave` / `serper` | Managed SERP APIs | No (proprietary index / Google SERP infrastructure; free/cheap tiers) | Fast and reliable without scraper rate-limiting; mostly SERP snippets unless paired with agent `WebFetch` or a sidecar fetcher. |
| `searxng` | Local SearXNG instance (`?format=json`) | Yes (single container) | Free, private, zero API keys; aggregates multiple engines, but returns thin SERP snippets only and is subject to upstream engine rate limits/blocks. Best paired with agent `WebFetch`, a sidecar extractor, or used as a fallback. |
| `sidecar` | Standalone local HTTP search+extraction service (`POST /search` → normalized JSON with optional Markdown extracts), backed by SearXNG + a Go readability/Markdown fetcher, Crawl4AI, or self-hosted Firecrawl + SearXNG | Yes | Delivers Tavily-like Markdown extracts 100% locally while keeping `routerd` isolated from untrusted web traffic. |

### Security and process boundary

`routerd` itself must **not** fetch arbitrary result URLs or parse untrusted
web HTML in-process:

- `routerd` holds upstream credentials and shares loopback reachability with
  local services (`cliproxyapi`, `bifrost`, `llama.cpp`, `telemetry`, `design`);
  arbitrary URL fetching and redirect following create an SSRF surface right
  next to those assets.
- Untrusted HTML/DOM parsing, slow tarpits, pathological pages, and JS-rendering
  workarounds introduce memory/GC spikes and scraper maintenance creep into the
  inference hot path.
- All `routerd` search backends therefore speak **only** to explicitly
  configured, trusted endpoints (an upstream provider route, a configured search
  API, or a dedicated loopback sidecar) using bounded JSON responses, strict
  timeouts, and no redirects. Page fetching and HTML-to-Markdown extraction live
  either in an isolated sidecar or in the client agent's own `WebFetch` tool.

## 7. OpenRouter session-sticky cheapest-endpoint routing (RTR-7)

**Proposed.**

An opt-in cost optimizer for OpenRouter routes:

- Periodically fetches per-model `/endpoints` metadata (prompt, completion, and
  cache-read pricing, 5-minute uptime, implicit prompt-caching support, and
  supported parameters) into a short-TTL cache.
- Scores candidate upstream providers by estimated effective cost under a
  configurable assumed cache-hit rate and minimum uptime/savings thresholds,
  filtering out providers that lack required parameters or appear on a
  denylist.
- Injects OpenRouter `provider.order` and **pins the selected provider per
  session** so multi-turn coding sessions get cheaper endpoints without
  thrashing prompt caches across providers mid-session.

## 8. Google Code Assist `v1internal` ingress (RTR-8)

**Shipped.**

Lets Antigravity (`agy`) and gemini-cli use the router. It is an adapter in
front of the Gemini ingress, not a new dialect: `config.Dialect*`, providers and
`internal/protocol` do not change. The wire facts below come from `agy` 1.6.2
against a local mock; request fixtures are in
`internal/server/testdata/codeassist/`.

### Client setup

`CLOUD_CODE_URL=http://127.0.0.1:PORT/ca/<router key>`. The client keeps the
path prefix. Its `Authorization` header holds a Google OAuth token, which the
router must never forward, log, or fingerprint.

### Paths and authentication

- `POST /v1internal:{method}` and `POST /ca/{key}/v1internal:{method}`.
- A path key is checked like a header key. Without one, the normal header
  check applies. After authentication the adapter replaces all client
  credential headers with the path key, or removes them when there is none and
  they did not authenticate.
- The key never reaches logs, telemetry or error text. Telemetry records the
  endpoint as `/v1internal:{method}`.
- Unknown methods return 404. Errors use the `google.rpc.Status` shape and are
  never wrapped.

### Generation

Request: `{model, project, requestId, userAgent, requestType, request: {...}}`.
`request` is a Gemini body. gemini-cli sends `user_prompt_id` and
`request.session_id` instead of `requestId` and `request.sessionId`.

The adapter reads the body, then calls `handleGemini` with
`/v1beta/models/{model}:{method}` and `request` as the body, after:

1. Removing `sessionId`, `session_id` and `labels`. The session identity is
   `labels.cascade_id`, else the session ID with a leading `-` replaced by `n`.
   It is sent as `X-Session-Id` unless the client already sent a session header.
2. Changing `role` to `user` on a content entry whose parts are all
   `functionResponse`. `agy` sends `model`, which the decoder rejects.
3. For `userAgent: "antigravity"` only, removing `thinkingConfig.thinkingBudget`.
   It echoes the router's model list and is not a user choice. If the model ID
   is `name-<effort>`, the full ID is not a route and `name` is, the suffix is
   removed and the effort applies to each upstream attempt. Translated
   upstreams get the exact effort. Gemini gets `thinkingBudget: 0` for `none`
   and `thinkingLevel` otherwise; it has no `max`, so `XHIGH` is sent if the
   model publishes `xhigh`, else `HIGH`. A `thinkingConfig` left empty or with
   only `includeThoughts: false` is removed.

Everything else in `request` keeps its original bytes.

Response: `{"response": <Gemini response>, "traceId": "<hex>"}`, for JSON and
for each SSE `data:` event. SSE comments and `{"error": ...}` payloads pass
through unwrapped. `streamGenerateContent` requires `alt=sse`.

`countTokens` takes `{"request": {"model": "models/X", "contents": [...]}}` and
returns the Gemini count response unwrapped.

### Startup calls

Answered locally; nothing is sent to Google.

| Method | Response |
| --- | --- |
| `loadCodeAssist` | A fixed tier as `currentTier` and in `allowedTiers`, with `cloudaicompanionProject: "router-local"` |
| `onboardUser` | A finished operation naming the same project (gemini-cli) |
| `fetchAvailableModels` | Built from the current snapshot, see below |
| `fetchUserInfo`, `fetchAdminControls`, `listExperiments`, `retrieveUserQuotaSummary`, `writeTrajectoryAcls`, `recordCodeAssistMetrics` | `{}` |
| `GET /v1internal/cascadeNuxes`, `GET /v1internal/buildWithGooglePlugins` (desktop app) | `{}` |

`fetchAvailableModels` returns `models` (keyed by model ID),
`defaultAgentModelId`, `agentModelSorts` (`[{displayName, groups: [{modelIds}]}]`)
and the helper lists `commandModelIds`, `tabModelIds`, `mqueryModelIds`,
`webSearchModelIds` and `commitMessageModelIds`.

- Each model needs `displayName` and a unique `model` enum
  `MODEL_PLACEHOLDER_M<n>`. The client rejects unknown enums; values up to
  M1500 were tested, so the list stops at 1500 entries.
  The number is derived from the model ID, because the client saves the
  selected model as this enum and catalog order changes between restarts.
- `maxTokens` and `maxOutputTokens` are omitted when unknown.
- A model with known efforts gets one entry per published effort among none,
  minimal, low, medium, high, xhigh and max: ID `name-high`, display name
  `name (High)`. The desktop app folds these into one row with an effort
  selector, except Minimal, which keeps its own row. There is no plain entry,
  because the app would show it as a duplicate. The client's `--effort` finds
  variants by this ID pattern; it does not work with another separator.
  Selecting `name` by itself still works and picks `name-medium`, or the lowest
  effort when there is no medium.
- `defaultAgentModelId` is the first model at its published default effort, else
  medium, else high, else its lowest.
- `tieredModelIds` (`flashLite`, `flash`, `pro`) names models for the client's
  background work. Chat titles use `flashLite`; without the field the desktop
  app sends them to the last listed model. `flashLite` comes from
  `server.code_assist_light_model`.
- `gpt-image-*` and `codex-auto-review` are left out of the list. Requests that
  name them still work.

### Limits

- The `cliproxyapi` provider gets the inner Gemini request natively only for
  `gemini-*` models with `passthrough = true`; other models are translated to
  Chat. A custom provider with `dialect = "gemini"` always gets it natively.
- Requests are read before they queue for a generation slot, because the model
  is in the body.
- Live checks covered `agy` 1.6.2 only, with efforts `none`, `low`, `high` and
  `max` on translated routes, and one tool-call chat in the Antigravity
  desktop app 2.42.0. gemini-cli and images are covered by unit tests or not
  at all.
