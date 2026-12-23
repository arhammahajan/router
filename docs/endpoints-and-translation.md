# Endpoints and protocol translation

This document describes the HTTP endpoints, ingress dispatch rules, intermediate representation, reasoning translation, and dialect translation scopes in `router`.

## Architecture

Translated requests use the shared `Generation` intermediate representation. Complete translated responses from all four upstream dialects decode once into the shared `Response` representation and encode through shared typed target encoders. Compatibility wrappers select only the source decoder and target encoder.

Native passthrough bypasses translation. All translated streams from all four upstream dialects use shared framing, shared source events, a shared pipeline, and reusable target encoders. Compatibility wrappers select only the source framing, source decoder, and destination encoder.

Gemini JSON-array stream completion waits for the closing bracket. SSE streams return at the source terminal. Reported initial usage stays distinct from authoritative terminal accounting. These architecture guarantees do not establish full feature parity or production readiness.

## HTTP endpoints

| Endpoint | Behavior |
| --- | --- |
| `POST /v1/chat/completions`, `POST /chat/completions` | Accepts OpenAI Chat ingress. Routes natively when the upstream dialect matches, or translates to Anthropic, Responses, or Gemini according to ingress dispatch. |
| `POST /v1/responses`, `POST /responses` | Accepts OpenAI Responses ingress. Routes as native passthrough, or translates to Chat, Anthropic, or Gemini. `previous_response_id` works on translated routes when the [response store](#stored-responses) is on. |
| `POST /v1/messages`, `POST /messages` | Accepts Anthropic ingress. Routes as native passthrough, or translates to Chat, Responses, or Gemini. |
| `POST /v1/messages/count_tokens`, `POST /v1/responses/input_tokens`, `POST /v1beta/models/{name}:countTokens` | Counts input tokens for any ingress, natively or translated. See [Token counting](#token-counting). |
| `POST /v1beta/models/{name}:generateContent`, `POST /v1beta/models/{name}:streamGenerateContent`, and the `/v1/`, versionless `/models/`, and `tunedModels` forms | Accepts Gemini ingress. Routes natively or translates to Chat, Responses, or Anthropic according to ingress dispatch. Reads the model and method from the URL, accepts only `?alt=sse`, `?alt=json`, and auth-only `?key=` query parameters, and rejects `model` and `stream` in the request body. Unknown methods return HTTP 404. `:bidiGenerateContent` over plain HTTP returns HTTP 501 and names the WebSocket path. Downstream framing follows the requested `alt` parameter. It sends `text/event-stream` for `alt=sse` and an incremental JSON array otherwise. Native passthrough preserves the upstream content type for both JSON-array and SSE streams. |
| `POST /v1internal:{method}`, `POST /ca/{key}/v1internal:{method}` | Accepts Google Code Assist ingress from Antigravity and gemini-cli. Unwraps the envelope, then routes as Gemini ingress. See [Code Assist](#code-assist). |
| `GET /v1/models`, `GET /models`, and `/{id}` under each | Returns the canonical model list, or one model, in OpenAI shape. Requests with an `anthropic-version` header also get the Anthropic members; requests with `x-goog-api-key` or `x-goog-api-client` get the Gemini shape. Includes trusted `metadata.router` fields. Omits aliases and disabled routes. Query keys do not authenticate these paths. |
| `GET /muse-code/models`, `GET /v1/muse-code/models` | Returns the header-authenticated Muse projection with typed reasoning variants and display-limit defaults. Serves cached reads only. |
| `GET /v1beta/models`, `GET /v1beta/models/{id}` | Serves Gemini model discovery with canonical resources, pagination, and known limits. Omits unknown limits. Authenticates with headers or `?key=`. |
| Model endpoints, account resources, Vertex AI paths, and WebSockets | Relayed without translation. See [Relayed APIs](#relayed-apis). |
| `GET /` | Returns the public Go executable name, build version, and endpoint index. |
| `GET /livez`, `GET /health`, `GET /healthz` | Returns `{"status":"ok"}` with no network calls. |
| `GET /readyz` | Returns HTTP 200 when at least one enabled named route exists, and HTTP 503 otherwise. Dynamic-only routes do not satisfy readiness. |
| `GET /diagnostics` | Reports readiness, providers, discovery refresh state, cache outcomes, and (when configured) `[aliases]` resolution status and `routing_rules` count from a pinned snapshot. Requires header authentication when router keys are configured. See [Configuration and CLI](configuration.md#diagnostics-endpoint). |
| `GET /diagnostics/explain`, `POST /diagnostics/explain` | Authenticated read-only route and capability explanation (`RTR-1`): evaluates configured `[[routing.rules]]`, `[aliases]`, route resolution, native vs. translated mode, and effective capabilities with provenance sources against one pinned snapshot without credentials or request data in the output. |
| Any other path | Returns HTTP 404 in the closest ingress error shape. Gemini-like paths use the `google.rpc.Status` shape. |

## Relayed APIs

The router relays these vendor APIs without interpreting them. It picks a provider, swaps the credentials, rewrites the model name, and copies bytes. The provider must speak the same vendor API. Only the listed paths are relayed.

### Model endpoints

The model in the body or path picks the provider, as it does for a generation. These are always available, under `/v1/` and without a prefix for the OpenAI paths:

| API | Paths |
| --- | --- |
| OpenAI | `completions`, `embeddings`, `moderations`, `rerank`, `reranking`, `images/generations`, `images/edits`, `images/variations`, `audio/speech`, `audio/transcriptions`, `audio/translations`, `responses/compact` |
| Gemini | `:embedContent`, `:batchEmbedContents`, `:asyncBatchEmbedContent`, `:countMessageTokens`, `:batchGenerateContent`, `:predict`, `:predictLongRunning`, `:generateAnswer`, and `POST /v1beta/interactions` |

The model may sit in a JSON body or a multipart form. `responses/compact` needs a Responses upstream. All of them take a generation slot except embeddings, moderations, reranking, and the Gemini embedding, batch, and counting methods.

### Account resources

Files, batches, and stored objects belong to an upstream account, and may hold other clients' data. A provider serves them only with [`account_apis = true`](configuration.md#custom-provider-fields).

| API | Paths |
| --- | --- |
| OpenAI | `files`, `uploads`, `batches`, `fine_tuning`, `vector_stores`, `conversations`, `videos`, `containers`, `assistants`, `threads`, `evals`, `skills`, `realtime/client_secrets`, `realtime/calls`, `realtime/sessions`, `realtime/transcription_sessions`, `chat/completions/{id}`, `responses/{id}` |
| Anthropic | `/v1/messages/batches`; `/v1/files` and `/v1/skills` when `anthropic-version` is sent |
| Gemini | `/v1beta/files`, `cachedContents`, `batches`, `operations`, `fileSearchStores`, `interactions`, plus the `/upload/v1beta/` and `/download/v1beta/` file paths |

The router picks the provider in this order:

1. The `X-Model-Router-Provider` request header.
2. The model named in the body.
3. The only provider of that vendor that opted in.

With several candidates and no hint it returns HTTP 400 `provider_required`. With none it returns HTTP 404 `account_api_unavailable`. Every client key that can reach the router can reach these objects.

### Vertex AI

Vertex paths (`/v1/projects/.../publishers/google/models/{model}:{method}`, the `v1beta1` and `/publishers/` forms, and `publishers/anthropic` with `:rawPredict`, `:streamRawPredict`, and `count-tokens:rawPredict`) map onto the Gemini and Anthropic handlers, so they route and translate like any other request. A `gemini` provider may use a Vertex `base_url` ending in `/publishers/google`. The router does not mint Google access tokens; supply one as the credential.

### Code Assist

Point Antigravity's CLI at the router with the router key in the URL:

```sh
CLOUD_CODE_URL=http://127.0.0.1:4000/ca/YOUR_ROUTER_KEY agy
```

The Antigravity desktop app reads the same variable. Unset any `AGY_LLM_GATEWAY_*`
variables when using it.

With `auth_mode = "none"`, leave out `/ca/YOUR_ROUTER_KEY`. You still need to be
signed in to `agy`; the router discards the Google token it sends. Startup calls
are answered locally, so quota and account screens show placeholder data. Models
with known efforts also appear as `name-low`, `name-high` and so on, which
`--effort` selects. The wire contract and limits are in
[features.md](features.md#8-google-code-assist-v1internal-ingress-rtr-8).

### WebSockets

- `/v1/realtime?model=...` relays OpenAI Realtime to the provider of the named model.
- `/ws/google.ai.generativelanguage.*.GenerativeService.BidiGenerateContent` relays Gemini Live. The model is named inside the socket, so the provider is picked like an account resource and needs `account_apis = true`. Use the upstream model ID: the router does not rewrite frames.

## Token counting

Every ingress can count against every upstream dialect. The request goes through the same translation as a generation, and the upstream does the counting. The router never estimates. Counting takes no generation slot.

| Upstream | Counted with |
| --- | --- |
| Anthropic | `/v1/messages/count_tokens` |
| Responses, and Chat providers that also offer Responses | `/v1/responses/input_tokens` |
| CLIProxyAPI Chat routes | `/v1/messages/count_tokens` |
| Gemini | `:countTokens` |
| llama.cpp, Strata, Basalt, llama-swap | The server's own counting endpoint, or `/apply-template` plus `/tokenize` on older servers. That fallback refuses images and audio. |

Counting is on for local servers and for the exact hosts `api.anthropic.com`, `api.openai.com`, and `generativelanguage.googleapis.com`. Other providers need `count_tokens = true`. `count_tokens = false` always turns it off. When off, the router returns HTTP 400 `count_tokens_unsupported`.

## Stored responses

Native Responses routes use the upstream's own storage. Translated routes have none, so `previous_response_id` returns HTTP 400 there by default.

Set [`server.response_store_ttl`](configuration.md#server-settings) to keep translated answers in memory. The router then expands `previous_response_id` into the full conversation, honors `store`, and serves `GET` and `DELETE /v1/responses/{id}` and `/input_items`. An unknown or expired ID returns HTTP 400 `previous_response_not_found`.

- Entries are visible only to the client key that created them, and vanish on restart.
- As with OpenAI, `instructions` do not carry over. Reasoning items are not carried over either, because no other provider can read them.
- `conversation`, `prompt`, and `background` stay refused on translated routes.

## Not supported by design

- **Anything not listed above** returns HTTP 404 in the closest ingress error shape. This includes OpenAI and Anthropic organization administration, and Gemini tuned-model management.
- **Relayed APIs are never translated.** An embeddings request for an Anthropic model fails, because there is no equivalent.
- **On translated routes**, these have no equivalent the router could honor:
  - Hosted tools that run on the original provider's servers, except the opt-in [search replacement](configuration.md#opt-in-search-replacement).
  - References to stored objects: `file_id`, `conversation`, `prompt`, `background`, Gemini `cachedContent` and `continuationToken`.
  - Chat's deprecated `functions`, `function_call`, and `function` role. Use `tools`.
  - Gemini partial call arguments (`partialArgs`, `willContinue`). `streamFunctionCallArguments` is accepted, but arguments arrive whole.
  - Gemini `safetySettings`, a reported loss.
  - Prompt-cache hints toward Gemini, which caches repeated prefixes on its own.

## Ingress dispatch

When `[[routing.rules]]` are configured, route resolution evaluates enabled rules in config order first against the requested model scope and request properties (across all four generation ingresses and `count_tokens`). The first matching rule selects its target route name (resolved via `Snapshot.Resolve`) and emits `X-Model-Router-Route: <rule-name>` on the response without mutating request bodies beyond the normal model-alias rewrite. When no rule matches (or no rules are configured), route resolution applies the router-level [`[aliases]`](configuration.md#model-aliases) table for the request's ingress endpoint, then the `global` alias table, then normal route resolution. An alias or rule target resolves to its target route, so the selected dialect, passthrough, and capability facts are the target's.

After resolving the route, the router selects native passthrough, cross-dialect translation, or rejection.

When the ingress dialect matches the upstream route dialect, the router uses native passthrough. Native passthrough is byte-identical unless the public model alias differs from the upstream model ID, a confirmed generated llama.cpp Chat request carries `reasoning_effort`, or a configured provider/route `defaults` or `force` request parameter changes the body. In that llama.cpp case, the narrow mapper consumes `reasoning_effort`. Body mutations preserve `RawMessage` subvalues and exact large integers, and native bodies remain byte-identical whenever no default or forced parameter applies.

For Gemini URLs, the router decodes `EscapedPath` once, the same way Python decodes `urlsplit().path` with a single `unquote`. Raw `/` and `%2F` resolve to the same `/` model, while `%252F` decodes to a literal `%2F` and routes to the percent alias. Traversal and query encodings cannot escape the route. The router maps the public name to the upstream model path segment with traversal and query escaping.

These rules hold for generation. The router supports 12 translated dialect pairs through the typed intermediate representation with strict or lossy policy enforcement.

| Client ingress | Upstream route | Dispatch behavior |
| --- | --- | --- |
| Chat | `anthropic` | Translates through the typed IR with strict or lossy policy and commitment-aware SSE. |
| Anthropic | `openai-chat` | Translates through the typed IR with strict or lossy policy and commitment-aware SSE. |
| Chat | `openai-responses` | Translates with the Responses-destination loss plan, commitment-aware SSE into Chat chunks, and `store: false` forced on the wire. |
| Responses | `openai-chat` | Translates with the Chat-destination loss plan, commitment-aware SSE into Responses events, and pre-I/O refusal of `conversation`, `prompt`, and `background`. |
| Responses | `anthropic` | Translates with the Anthropic-destination loss plan, commitment-aware SSE into Responses events, and pre-I/O refusal of `conversation`, `prompt`, and `background`. |
| Anthropic | `openai-responses` | Translates with the Responses-destination loss plan and commitment-aware SSE into Anthropic events. |
| Chat | `gemini` | Translates with the Gemini-destination loss plan, commitment-aware SSE into Chat chunks, and SSE or JSON-array decoder selection from the reviewed upstream `Content-Type`. |
| Gemini | `openai-chat` | Translates with the Chat-destination loss plan and commitment-aware SSE or incremental JSON-array downstream framing following the requested `alt` parameter. |
| Responses | `gemini` | Translates with the Gemini-destination loss plan, URL-owned `generateContent` or `streamGenerateContent?alt=sse`, decoder selection from upstream `Content-Type`, diagnosis of source `store: true` as a loss, and pre-I/O refusal of `conversation`, `prompt`, and `background`. |
| Gemini | `openai-responses` | Translates with the Responses-destination loss plan, URL-owned model and method, `store: false` forced on the wire, and downstream framing following `alt`, where `alt=sse` sends SSE and other values send an incremental JSON array. |
| Anthropic | `gemini` | Translates with the Gemini-destination loss plan and URL-owned `generateContent` or `streamGenerateContent?alt=sse`. |
| Gemini | `anthropic` | Translates with the Anthropic-destination loss plan and downstream framing following the requested `alt` parameter. |

Any other dialect pair, including an unknown dialect, returns HTTP 400 with `unsupported_route` in the ingress error envelope before any upstream I/O.

## Gemini 4 response extensions

Gemini 4 upstreams attach three routine response extensions that no translated client dialect defines:

- A `thoughtSignature` field on ordinary parts.
- A `finishMessage` field on tool-call finishes.
- TEXT-modality `usageMetadata` breakdowns along with the gateway `cost` and `opencode` billing envelope.

Strict Gemini routes refuse all three extensions with HTTP 502 and value-free error paths. Lossy routes configured with `compatibility = "lossy"` validate each extension after bounded checks and drop it. Dropped extensions never override authoritative provider counters.

Gemini 4 default thinking reports `thoughtsTokenCount`. Strict Gemini routes refuse nonzero `thoughtsTokenCount` with HTTP 502. On lossy Gemini routes, the router validates the wire total equation and folds `thoughtsTokenCount` into the canonical completion total. Chat and Responses downstream render the folded share through `reasoning_tokens`, while Anthropic downstream keeps the aggregate `output_tokens` and omits the reasoning breakdown.

Because the Gemini upstream rejects `functionCall` history parts that lack their original signature, lossy bridges mint a wrapped public tool-call identity in the format `gts1_<base64url({"s","i"})>`. This identity carries the opaque signature across the stateless client round trip. Every ingress decoder restores the provider identity and signature before identity matching, and the Gemini encoder emits the signed part again on the next turn. Non-canonical identities, including provider-supplied lookalikes, pass through untouched.

Thought parts, hosted-tool parts, and per-modality token breakdowns follow the [upstream extras](#typed-ir-and-strict-or-lossy-policy) rule. Malformed extensions fail in both modes.

## Shared translation rules

All six bidirectional dialect pairs share the core translation, compatibility, streaming, bound, and header isolation contracts described below.

### Typed IR and strict or lossy policy

Every translator uses the typed intermediate representation in `internal/protocol` and never uses a `map[string]any` semantic model. The router evaluates destination-specific loss plans against the provider compatibility setting only, and clients cannot select lossy mode.

Strict mode is the default. In strict mode, the router refuses any planned loss before upstream I/O with HTTP 400 and `translation_loss`. In lossy mode, the router drops or approximates reviewed mappings and emits the `x-model-router-loss` compatibility header on JSON and SSE responses. Each loss entry reports `field`, `reason`, and `action`, and never includes request values or prompt text.

Unknown request fields fail validation with HTTP 400 and are never silently accepted. A truncated stream never produces a synthetic success marker.

**Upstream extras.** An upstream answer may carry things the client dialect cannot express: citations, hosted-tool blocks, visible reasoning, log probabilities, extra candidates, or unknown members and event types. Strict routes fail with HTTP 502. Lossy routes remove them, keep the text, tool calls, and token totals, and report each removal. Broken data (malformed JSON, contradictory IDs, truncated streams) fails with HTTP 502 in both modes.

**Where losses are reported.** Losses known before the response starts are in the `X-Model-Router-Loss` header. Losses met later in a stream arrive in an HTTP trailer of the same name, which clients that ignore trailers never see.

**Refusals.** A model refusal survives between Chat and Responses. On lossy routes toward Anthropic and Gemini it becomes ordinary text with the dialect's refusal finish, which is `SAFETY` on Gemini.

### Request settings

| Setting | Chat | Responses | Anthropic | Gemini |
| --- | --- | --- | --- | --- |
| Answer matching a JSON schema | exact | exact | schema subset | exact |
| Any JSON object | exact | exact | loss | exact |
| Strict tools | exact | exact | schema subset | loss |
| `top_k` | loss | loss | exact | exact |
| `seed` | exact | loss | loss | exact within 32 bits |
| Presence and frequency penalties | exact | loss | loss | exact |
| Verbosity | exact | exact | loss | loss |
| Stop sequences | up to 4 | loss | exact | first 5 |
| Request `metadata` | loss | loss | loss | loss |

"Schema subset" means the router closes every object and moves limits Anthropic does not enforce, such as `minimum`, into descriptions. It reports an approximated loss when it changes the schema. Toward OpenAI, a schema that breaks OpenAI's strict rules is sent with `strict: false` and reported.

When an Anthropic request sets both `thinking` with a mode of `enabled` or `disabled` and `output_config.effort`, `thinking` wins and the effort is a loss. Otherwise the effort carries over as the named level.

### Per-route default and forced parameters

Provider-level (`[providers.<name>.defaults]` / `[providers.<name>.force]`) and route-level (`[models.defaults]` / `[models.force]`) parameter overrides apply across all four ingress dialects with route-level settings winning per parameter across both sets:

- **Translated routes:** Defaults (when omitted or null) and forces (replacing client values) are applied onto the decoded typed `Generation` IR before reasoning planning and policy enforcement. Downstream encoders and `PlanEffort` then map `reasoning_effort`, `max_tokens`, `temperature`, and `top_p` into the destination dialect using the exact same rules and capability checks as client-supplied controls.
- **Native passthrough:** When nothing changes (no parameters configured, or all defaulted parameters are already present in the client request), native bodies are forwarded byte-identical. When a parameter applies, the router minimally edits the native JSON object via `RawMessage`, preserving untouched fields and exact large integers:
  - OpenAI Chat: `reasoning_effort` (or confirmed llama.cpp native `thinking_budget_tokens` / `chat_template_kwargs.enable_thinking`), `max_tokens` (treating `max_completion_tokens` as present for defaults and stripping it on force), `temperature`, `top_p`.
  - OpenAI Responses: `reasoning.effort` (preserving sibling `reasoning` members), `max_output_tokens`, `temperature`, `top_p`.
  - Anthropic Messages: `thinking` / `output_config.effort` per the route's capability contract (`none` -> `thinking: {"type":"disabled"}`; `output_config.effort` + adaptive thinking or `thinking.budget_tokens` when supported by capabilities, otherwise diagnosed as a loss), `max_tokens`, `temperature` (capped at `1` via loss policy), `top_p`.
  - Gemini: `generationConfig.thinkingConfig` (`thinkingLevel` uppercase for `minimal`/`low`/`medium`/`high`/`xhigh`, `thinkingBudget: 0` for `none`, preserving existing `generationConfig`/`generation_config` and `thinkingConfig`/`thinking_config` container spellings), `maxOutputTokens`, `temperature`, `topP`.
- **Capability enforcement:** Explicit unsupported facts in the pinned capability contract (`sampling.temperature.supported = false`, `sampling.top_p.supported = false`, `reasoning.supported = false`, `reasoning.effort.supported = false`, excluded `reasoning.effort.values`, or unmappable native effort levels) prevent sending the parameter. Strict providers reject pre-I/O with HTTP 400 `translation_loss`; lossy providers drop the parameter and emit `X-Model-Router-Loss`.

### Prompt-cache hints on translated routes

When `prompt_cache_hints = true` is opted in at the provider or route level (default `false`), the router attaches additive caching hints solely on **translated** requests (never on native same-protocol passthrough, which remains byte-identical):

- **Translated requests targeting Anthropic** (Chat, Responses, or Gemini ingress translated to an `anthropic` destination, including route-level `dialect = "anthropic"` overrides): when the IR carries no client `cache_control` anywhere, the model is not known to lack prompt caching (`supports_prompt_caching = false`), and the estimated cacheable prefix meets the model's `prompt_cache_min_tokens` (from the bundled LiteLLM snapshot; default `1024` tokens when unknown), the encoder inserts up to 4 `cache_control: {"type": "ephemeral"}` breakpoints into the structured wire payload (last tool definition, last non-empty system block, last cacheable block of the last message before the newest turn, and when within the 4-breakpoint limit on multi-turn histories, the prior-turn anchor).
- **Translated requests targeting OpenAI Chat or Responses**: when no client `prompt_cache_key` and no session-derived key (`session_body_prompt_cache_key = true`) is present, the model is not known to lack prompt caching, and the estimated cacheable prefix meets the minimum token threshold, the router sets `prompt_cache_key` to a deterministic provider-namespaced SHA-256 prefix `rtr-pfx-<48-lowercase-hex>` (56 ASCII characters, within OpenAI's 64-character limit, with no raw prompt text) hashed over provider name, upstream model ID, tools, system/developer instructions, and the opening conversation turn. Precedence is client key > session-derived key (`rtr-pck-...`) > prefix-hash key (`rtr-pfx-...`).
- **Translated requests targeting Gemini**: out of scope because explicit Gemini caching requires stateful `cachedContents` API calls; Gemini-destination bodies are unchanged.
- **Loss policy**: hints are additive and never diagnose a translation loss or emit `X-Model-Router-Loss`.

### Claude Code billing-header stripping on translated routes

Claude Code prepends a leading `system[0]` text block beginning with `x-anthropic-billing-header:` (carrying per-prompt/per-turn attribution metadata such as `cc_version=<ver>.<hash>;`, `cc_entrypoint=...;`, and `cc_is_subagent=true;`). On non-Anthropic upstreams that hash system prompts for prefix caching, leaving this client attribution block in place can pollute the system prompt and destabilize prompt-cache prefix keys.

- **Translated non-Anthropic routes (`Anthropic -> Chat`, `Anthropic -> Responses`, `Anthropic -> Gemini`, and translated Anthropic `count_tokens`)**: by default (`strip_claude_billing_header = true`), the Anthropic decoder strips `system[0]` only when `system` is a JSON array whose first element is a `"type": "text"` block whose `text` starts with `x-anthropic-billing-header:`. If that block was the only system block, the system message is omitted rather than emitting an empty system prompt. Non-first blocks (`system[1+]`), non-matching text blocks, and plain-string `system` values are never stripped.
- **Native Anthropic passthrough**: native `Anthropic -> Anthropic` generation and `count_tokens` requests are never modified and remain 100% byte-identical regardless of `strip_claude_billing_header`.
- **Routing rules and prefix hashing**: routing rules (including `claude_code_subagent`) evaluate against the raw ingress body before translation, so `cc_is_subagent=true` continues matching even when the block is stripped for the translated upstream. Stripping runs during IR decode before `prompt_cache_hints` computes OpenAI `prompt_cache_key` prefix hashes, keeping `rtr-pfx-...` keys stable across turns whose billing-header metadata changes.
- **Loss policy and opt-out**: stripping this attribution block is not a `translation_loss` and works in both `strict` and `lossy` compatibility modes (with no `X-Model-Router-Loss` header). Set `strip_claude_billing_header = false` at the provider or `[[models]]` route level (route overrides provider) to preserve `system[0]` verbatim on translated routes.

### Opt-in lossy vision fallback

When a `compatibility = "lossy"` route enables `vision_fallback = "auto"` (and its capability contract reports `modalities.input.image = false`) or `vision_fallback = "always"`, the router preprocesses image blocks in place before native forwarding or cross-dialect translation using `json.RawMessage` so all unrelated fields and large integers stay exact:

- **OpenAI Chat** (`messages[].content[]` with `type: "image_url"`): replaced with `{"type":"text","text":"[Image Description: ...]"}`.
- **OpenAI Responses** (`input[].content[]` / `input[].output[]` with `type: "input_image"`): replaced with `{"type":"input_text","text":"[Image Description: ...]"}`. An `input_image` referencing only `file_id` without `image_url` fails closed with HTTP 400.
- **Anthropic Messages** (`messages[].content[]` and nested `tool_result.content[]` with `type: "image"` and `source.type` of `"base64"` or `"url"`): replaced with `{"type":"text","text":"[Image Description: ...]"}`.
- **Gemini** (`contents[].parts[]` with `inlineData` whose `mimeType` begins with `"image/"`): replaced with `{"text":"[Image Description: ...]"}`; non-image `inlineData` parts remain untouched.

Images in a single request are described concurrently (bounded to 4 in-flight descriptor calls, capped by `vision_fallback.max_images`) in exact order via internal in-process Chat dispatch on the pinned snapshot with a recursion guard and bounded per-server LRU cache. Failures fail closed pre-commit with a sanitized HTTP 502 (`vision_fallback_failed`) or HTTP 504 (`vision_fallback_timeout`) in the ingress error envelope without calling the target upstream. On success, `X-Model-Router-Loss` records `vision_fallback` (`action: "approximated"`) and merges with any other translation losses on both JSON and streaming responses.

### Streaming commitment and failure handling

Translated streams use lazy commitment before the first valid downstream write. If an upstream stream fails or truncates before commit, the router returns HTTP 502 for invalid or truncated responses, or HTTP 504 for a typed deadline expiry. It never returns an empty HTTP 200.

After commit, the router keeps HTTP 200 and terminates without a synthetic success marker using dialect-native failure behavior:

- Chat downstream terminates silently with no `[DONE]` marker, no error frame, and no fabricated finish chunk.
- Responses downstream emits one framed `response.failed` event. Reviewed paths emit this event from the translator. When it is missing, the boundary emits it once and reuses the committed response ID and the next unique sequence number. Responses downstream never fabricates `response.completed` or a duplicate codec error.
- Anthropic downstream emits a single framed error with no `message_stop`.
- Gemini SSE downstream emits one sanitized `data: {error: google.rpc.Status}` frame with no `[DONE]` marker and no fabricated `STOP` or usage. Gemini JSON-array downstream stops without writing the closing `]` and does not repair or retry.

Only a framed `event:` line counts as an SSE event. Model text containing `event: error` inside a data payload stays payload data and never acts as framing.

A downstream write or flush failure is sticky. The router closes the upstream body immediately, cancels upstream work, and releases the generation slot. The router attempts no raw writes after a downstream failure, and the write deadline resets on every exit path, including the fallback error path. Translators spawn no goroutines, do not buffer whole generations, and do not run dry-run encodes.

### Bounded retained output and size limits

Stream deltas flush downstream immediately. Only terminal reconstruction retains output, subject to fixed limits:

- `max_body_bytes` caps request and response bodies. Gemini bridges check translated JSON bodies against `max_body_bytes` again after translation because escaping can expand a fitting upstream body past the limit. Oversize translations fail closed pre-commit with a sanitized ingress-native HTTP 502. JSON downstream bodies also stay within the per-frame, per-argument, aggregate, and tool-call bounds below.
- `MaxFrameBytes` caps a single SSE frame or JSON-array element at 8 MiB.
- Each accumulated tool-argument field has a 1 MiB limit.
- `MaxStreamArgsChars` caps total accumulated tool arguments, or combined retained text and arguments on Responses and Anthropic paths, at 8 MiB per stream. This cap limits retained arguments rather than total stream bytes. `max_body_bytes` caps non-stream bodies, and the absolute deadline bounds total streams.
- Each stream allows at most 1024 tool calls or content blocks.

### Header, authentication, and query isolation

Bridged requests never forward client credentials. The router uses Gemini `?key=` for authentication only, strips it, and forwards only `?alt=sse` upstream. Bridged requests forward only destination-dialect opt-ins. The router drops Connection-nominated, session, idempotency, authentication, cookie, and quota or billing headers. Provider static headers override inbound opt-ins, and provider authentication wins last.

## Reasoning and thinking translation

Reasoning effort and thinking controls pass through a shared typed planner that checks the route's capability contract in the pinned snapshot.

### Capability contract gating

Unknown capability facts are neutral. Explicit unsupported facts or known enum mismatches become translation losses, which strict mode rejects before upstream I/O and lossy mode drops and reports. When `reasoning.supported = false`, requesting `none` removes the control cleanly with no loss record. Responses summaries and unknown-runtime generated providers keep their pre-I/O reasoning refusal in both modes. Other reasoning controls, destinations, and private response-reasoning refusals keep their existing policies.

### Chat and Responses effort translation

Chat ingress targeting a Responses destination carries `reasoning_effort` as `reasoning.effort`. Responses ingress targeting an ordinary Chat destination carries `reasoning.effort` as `reasoning_effort` through the same typed request IR and effort planner. Exact mappings preserve the literal value and add no loss header.

### Confirmed llama.cpp, Strata, Basalt, and llama-swap targets

A live probe identifies Strata or Basalt from the first build-info token (`strata`/`polystrata` or `basalt`) and otherwise defaults to llama.cpp. `[providers.llama_swap]` binds the `llama_swap` provider kind with the llama.cpp runtime effort mapper (preserving explicit effort values reported in llama-swap's `/v1/models` metadata when present). On confirmed llama.cpp and `llama_swap` native Chat requests, the router consumes `reasoning_effort`. Recognized levels set a default thinking budget, and `none` sets `enable_thinking = false` inside `chat_template_kwargs`. Explicit native values win, including null budgets. The router treats a null `chat_template_kwargs` value as absent and leaves other non-object `chat_template_kwargs` values untouched. The router consumes unknown, `max`, null, and non-string efforts without adding validation or loss headers.

Generated `llama_swap` providers support OpenAI Chat (`/v1/chat/completions`) and Anthropic Messages (`/v1/messages`) natively — matching llama-swap's native model-dispatched routes — and translate OpenAI Responses and Gemini ingress through OpenAI Chat. With [`native_responses = true`](configuration.md#native-responses-on-local-servers) Responses requests go to the server's own `/v1/responses` instead. Streaming cold starts are bounded by `load_timeout` (default `180s`, mapped onto dispatch-to-first-byte timeout) so model loading does not trip premature stall detection. When llama-swap's `sendLoadingState` emits pre-start `chat.completion.chunk` frames carrying only `delta.reasoning_content` (with no `id` or `model`), native Chat passthrough remains byte-identical, while translated Chat-backed streams ignore those pre-start loading frames before commit (failing pre-commit if loading errors or ends without real output, and enforcing normal strict/lossy reasoning rules once the real model stream begins).

Strata, Basalt, and ordinary native providers retain raw passthrough. Translated Responses named effort targeting known local runtimes uses the same literal mapper and capability policy before I/O. For those routes, llama.cpp emits budgets or off, while Strata and Basalt emit the literal effort. Mapper capability facts report the configured or inferred enum values, native wire shape, and source provenance. They do not assert that the model supports reasoning or invent budget defaults. Cache-only runtimes stay unknown until a live probe completes, so native requests pass through, translated effort stays refused, and mapper facts remain absent.

### Anthropic thinking translation

Anthropic `thinking: {type: "disabled"}` carries the typed disable intent to Chat and Responses. Unknown capabilities emit literal `none`. An explicit unsupported reasoning capability strips the control cleanly. An unsupported toggle or effort enum produces a strict or lossy loss with origin `thinking`. Confirmed llama.cpp Chat routes use their disable toggle. Gemini-bound disable requests produce a translation loss.

Anthropic `thinking: {type: "enabled", budget_tokens: N}` carries an explicit budget to confirmed llama.cpp Chat routes. Gemini accepts it when the pinned capability declares `reasoning.budget.supported = true` with native parameter `{protocol = "gemini", path = "generationConfig.thinkingConfig.thinkingBudget"}`. Both targets enforce known budget bounds. Ordinary Chat routes and Gemini routes without that capability diagnose a dropped budget. An explicit valid `display` field on enabled thinking produces a separate loss. Responses refuses enabled thinking before I/O. Native Anthropic passthrough continues to forward the original body byte-identically.

In the forward direction, Chat `reasoning_effort`, Responses `reasoning.effort`, and Gemini `generationConfig.thinkingConfig` (`thinkingBudget` and `thinkingLevel`) translate to Anthropic Messages through the same shared typed effort planner and pinned capability contract:

- **Disable intent** (Chat/Responses `none`, Gemini `thinkingBudget: 0`): emits `thinking: {type: "disabled"}` with no loss header when `reasoning.toggle.supported` is `true` or unknown. When `reasoning.supported = false`, the control is stripped cleanly with no loss. When `reasoning.toggle.supported = false` (always-on thinking), the planner diagnoses a dropped loss so strict mode rejects before upstream I/O and lossy mode omits `thinking` and emits `x-model-router-loss`.
- **Named efforts** (`minimal`, `low`, `medium`, `high`, `xhigh`, `max`):
  - When the pinned capability declares Anthropic adaptive effort support (`reasoning.effort.native_parameter = {protocol = "anthropic", path = "output_config.effort"}` with `reasoning.effort.supported` not `false`, or `reasoning.effort.supported = true` with no conflicting native parameter), the planner emits `thinking: {type: "adaptive"}` plus `output_config: {effort: <level>}`. Levels listed in `reasoning.effort.values` (or standard `low`/`medium`/`high`/`xhigh`/`max` when `reasoning.effort.values` is unknown) map with no loss. Recognized levels absent from the model's known enum (and `minimal` when the enum is unknown) approximate to the nearest listed level (breaking ties conservatively downward) with an `approximated` loss; unrecognized literals and known-empty enums produce a `dropped` loss.
  - Otherwise (budget-only routes and unknown capabilities), the planner conservatively emits `thinking: {type: "enabled", budget_tokens: N}` from the reviewed table below with no loss header (assuming `reasoning.budget.supported` is not `false`). Derived budgets outside known `reasoning.budget.min_tokens`/`max_tokens` bounds clamp to those bounds with an `approximated` loss.
- **Explicit Gemini positive `thinkingBudget`**: emits `thinking: {type: "enabled", budget_tokens: N}` directly when `N >= 1024` and within any known `reasoning.budget.min_tokens`/`max_tokens` bounds (and `reasoning.budget.supported` is not `false`), with no loss header. Values below `1024` or outside known bounds produce a `dropped` loss.
- **`max_tokens` interplay (`1024 <= budget_tokens < max_tokens`)**:
  - When the client omits `max_tokens` and a planned budget is at least the bridge default (`4096`), the encoder raises the bridge-default `max_tokens` to `budget_tokens + 4096` with no loss header so Anthropic's invariant holds while preserving output headroom.
  - When the client supplies an explicit `max_tokens`: if `budget_tokens < max_tokens`, both pass through unchanged with no loss; if `max_tokens > 1024` (and above any known `budget.min_tokens`) but `budget_tokens >= max_tokens`, the planner clamps `budget_tokens` to `max_tokens - 1` with an `approximated` loss (never inflating the client's cap); if `max_tokens <= 1024` (or `<= budget.min_tokens`), the planner drops `thinking` with a `dropped` loss.
  - Disable (`thinking: {type: "disabled"}`) and adaptive thinking carry no `budget_tokens` and are unaffected by small explicit `max_tokens`.
- **Unknown capability policy**: consistent with the reverse direction's neutral handling of unknown capabilities, unknown Anthropic routes emit `thinking: {type: "disabled"}` for disable intent and conservatively map named efforts via the `enabled` + `budget_tokens` table (never guessing adaptive/`output_config.effort` support).
- **Private thinking block omission (strict and lossy)**: private Anthropic `thinking` and `redacted_thinking` content blocks (and their signatures/streaming deltas) have no wire representation on translated Chat, Responses, or Gemini destinations, so translated Anthropic routes treat them as a declared, non-lossy omission. Both `strict` and `lossy` routes send exact planned thinking controls (with no `x-model-router-loss` header), validate and drop returned `thinking` and `redacted_thinking` blocks (and streaming `thinking_delta` / `signature_delta` events) while keeping subsequent text and tool block indices/ordering intact, and carry any `usage.output_tokens_details.thinking_tokens` into canonical terminal reasoning accounting (`reasoning_tokens` on Chat/Responses, `thoughtsTokenCount` on Gemini). Request-side losses (always-on disable refusal, unsupported or out-of-bounds budgets, `max_tokens` clamping, adaptive nearest-level approximation) are still enforced strictly with HTTP 400 `translation_loss` before upstream I/O. Malformed thinking blocks, cross-kind deltas, unclosed blocks, and invalid usage totals still fail closed with HTTP 502 in both modes.
- **Summary controls**: Responses `reasoning.summary` and `reasoning.generate_summary` have no equivalent on the other dialects. They are diagnosed losses, and any `effort` beside them still translates.
- **`extra_body.thinking`** on Chat has no mapping and is a diagnosed loss. Use `reasoning_effort`, which translates everywhere.

| Effort level | Anthropic `budget_tokens` (non-adaptive / unknown route) | Bridge-default `max_tokens` when omitted |
| --- | --- | --- |
| `minimal` | `1024` | `4096` |
| `low` | `1024` | `4096` |
| `medium` | `2048` | `4096` |
| `high` | `4096` | `8192` |
| `xhigh` | `8192` | `12288` |
| `max` | `16384` | `20480` |

### Gemini reasoning and thinking translation

Chat `reasoning_effort` and Responses `reasoning.effort` translate to Gemini `thinkingLevel` when the pinned capability declares support, the matching Gemini native parameter, and an enum that includes the requested level. Unreviewed or excluded levels produce a translation loss.

Gemini generation ingress carries reviewed thinking levels, disable requests, and explicit budgets through the same typed planner for Chat, Responses, and Anthropic destinations. Budget `-1` and `THINKING_LEVEL_UNSPECIFIED` mean no explicit control, and budget `0` disables thinking. Explicit positive budgets map cleanly to confirmed llama.cpp Chat targets and Anthropic targets (within Anthropic's `>= 1024` and `max_tokens` bounds) and otherwise become diagnosed losses. Named levels retain effort gates and the existing llama literal budget map, and derived llama budgets do not inherit explicit-budget bounds. `includeThoughts` keeps its independent loss policy. `XHIGH` is accepted as a named level. Malformed controls fail before policy in both modes. Native Gemini remains raw passthrough.

## Conversation content

These rules hold for every translated pair. Native routes forward bodies unchanged.

**Turn order.** Every destination takes tool results directly after the calls they answer. Text, images, and documents in the same turn as tool results follow them as user content, which is exact when they already came last. When content preceded a result, or assistant text followed a tool call, the router reorders it and records an approximated loss. Consecutive Responses `function_call` items join one assistant turn, so parallel calls stay parallel on every destination.

**Media.** The router never fetches a URL and never decodes media.

| Content | Chat | Responses | Anthropic | Gemini |
| --- | --- | --- | --- | --- |
| Inline PNG, JPEG, WebP, GIF | yes | yes | yes | yes |
| Image URL | yes | yes | yes | loss |
| Inline WAV, MP3 | yes | loss | loss | yes |
| Inline PDF | yes | yes | yes | yes |
| PDF URL | loss | yes | yes | loss |
| Inline text or JSON document | as text | as text | as text | as text |
| Image or PDF in a tool result | user message after the results | yes | yes | part after the results |

One inline payload may hold up to 48 MB of base64, within `max_body_bytes`. Files the original provider stores, such as an OpenAI or Anthropic `file_id`, return HTTP 400 because no other provider can read them. A Responses `input_image` with only a `file_id` is a loss. Image `detail` survives between Chat and Responses. File names survive everywhere except Gemini.

**History the destination cannot replay.** Anthropic `thinking` and `redacted_thinking`, Responses `reasoning` items, Gemini thoughts, hosted-tool calls and results, citations, annotations, and log probabilities are dropped from history as diagnosed losses. The visible text and client tool calls around them survive. A tool error flag survives from Anthropic to Gemini and is a loss toward Chat and Responses.

## Chat and Anthropic

The Chat and Anthropic bridge covers ordered text messages, ordinary JSON-schema function tools, `temperature`, `top_p`, `max_tokens`, `max_completion_tokens`, `stop`, `stream`, `stream_options.include_usage`, and `extra_body.top_k`. It hoists system messages and merges adjacent same-role messages. Function tool support covers definitions, `none`, `auto`, `any`, and named tool choice, `parallel_tool_calls`, and call and result identity in history and streamed output.

Because Anthropic requires `max_tokens`, the bridge sends an absent cap as `max_tokens: 4096`. This default is documented and does not produce a loss record. The bridge accepts `n: 1` as an identity without a loss record. A source `temperature` above `1` has no Anthropic representation: it is diagnosed as a dropped loss rather than silently clamped, so strict policy refuses it and lossy drops it with a loss header.

On translated Anthropic routes, validated `thinking` and `redacted_thinking` blocks (and their stream deltas) are treated as a declared, non-lossy omission in both strict and lossy modes while preserving text, tool calls, ordering, and scalar thinking-token usage.

## Chat and Responses

The Chat and Responses bridge covers ordered text messages, ordinary function tools, `temperature`, `top_p`, `max_tokens`, `max_completion_tokens`, `stream`, and `stream_options.include_usage`. Function tool support covers definitions, `none`, `auto`, `required`, and named tool choice, `parallel_tool_calls`, and call and result identity in history and streamed output.

Stateless translation forces `store: false` on the Responses wire. A source `store: true` is a diagnosed loss and is never silently changed. The bridge encodes Responses tools with explicit `strict: false` to preserve Chat non-strict semantics.

The bridge refuses `conversation`, `prompt`, and `background` before upstream I/O with HTTP 400. `previous_response_id` needs the [response store](#stored-responses).

Incomplete Responses with `incomplete_details.reason` set to `max_output_tokens` or `content_filter` map to Chat `finish_reason` values `length` and `content_filter`. Cached usage details pass through under the same scalar validation as the Chat and Anthropic path.

During streaming, the Responses terminal event reconstructs the final payload from earlier deltas within the shared output bounds without duplicating emitted chunks, and never buffers an unbounded generation. Post-commit Responses downstream emits a single `response.failed` event, while Chat downstream terminates silently with no `[DONE]` marker and no fabricated finish chunk.

## Anthropic and Responses

The Anthropic and Responses bridge covers ordered text messages, ordinary function tools, `temperature`, `top_p`, `max_tokens`, `max_output_tokens`, and `stream`. Function tool support covers definitions, tool choice, and call identity in history and streamed output.

Destination loss plans differ by direction and apply against provider compatibility only:

- From Responses to Anthropic, the bridge records a loss and drops a source `temperature` above 1 rather than clamping it, so strict policy refuses it. Responses implicit-strict normalization has no Anthropic equivalent. Omitted or null `strict` is a loss and explicit `false` maps cleanly. Explicit `true` carries over as described in [Request settings](#request-settings). Because Anthropic requires `max_tokens`, the bridge sends an absent Responses cap as `max_tokens: 4096` without a loss record. The bridge refuses `conversation`, `prompt`, and `background: true` before upstream I/O with HTTP 400 `unsupported_responses_state`. `previous_response_id` needs the [response store](#stored-responses).
- From Anthropic to Responses, `top_k` and `stop_sequences` have no reviewed Responses mapping, so the bridge records well-formed values as losses and never forwards them. Explicit tool `strict` values of `true` or `false` carry over cleanly. Omitted or null Anthropic tool `strict` maps cleanly to explicit Responses `strict: false`, which preserves the source non-strict default without a loss record.

On translated Anthropic routes, validated `thinking` and `redacted_thinking` blocks (and their stream deltas) are treated as a declared, non-lossy omission in both strict and lossy modes while preserving text, tool calls, ordering, and scalar `output_tokens_details.thinking_tokens` accounting. Conflicting call or response identities fail with HTTP 502 in both modes.

When streaming from Anthropic upstream toward Responses, deltas flush downstream immediately and terminal reconstruction stays within the shared bounds, including 8 MiB combined retained text and arguments and 1024 content blocks or tool calls. Post-commit failure keeps HTTP 200 and emits one `response.failed` event carrying the validated `tools` and `tool_choice` echo, with no fabricated `response.completed` or duplicate error frame.

When streaming from Responses upstream toward Anthropic, prompt accounting arrives only at the terminal event. `message_start` therefore carries zeros as an explicit placeholder, and the terminal `message_delta` carries the authoritative totals. Clients must apply the final totals and never sum the placeholder.

## Chat and Gemini

The Chat and Gemini bridge covers ordered text messages, ordinary JSON-schema function tools, `temperature`, `top_p`, `max_tokens`, `max_completion_tokens`, `stop`, `stream`, and `stream_options.include_usage`. It hoists system messages and merges adjacent same-role messages. Function tool support covers definitions, `none`, `auto`, `any`, and named tool choice, `parallel_tool_calls`, and call and result identity in history and streamed output.

### Tool schemas, request controls, and URL rules

The Gemini wire uses `parametersJsonSchema` with full JSON Schema and no OpenAPI-subset rewriting. Supplying both `parameters` and `parametersJsonSchema` returns HTTP 400.

Gemini takes at most five stop sequences. The bridge sends the first five and records an approximated loss for the rest. Omitted or explicit `false` Chat tool `strict` maps cleanly because the Gemini wire carries no strict member, while explicit `true` is a diagnosed loss. Structured output and `top_k` follow [Request settings](#request-settings). The bridge accepts `n: 1` as an identity without a loss record. Stateless translation carries no `store` on the Gemini wire, so explicit `false` matches cleanly and explicit `true` is a diagnosed loss.

The router sends the model and streaming mode in the upstream URL only, via `generateContent` or `streamGenerateContent?alt=sse`. The wire body never carries `model` or `stream`.

### Call identity

The bridge preserves a supplied Gemini `functionCall` or `functionResponse` ID verbatim when it is a non-empty string within the size bound. Empty or oversize supplied IDs return HTTP 400 in both modes. No character-grammar rewrite applies to opaque IDs. The `[A-Za-z0-9_-]{1,64}` grammar constrains function names only.

The router mints a local compatibility ID only when one is missing. It uses `gdec-N` on ingress decode and `g2c-call-n` on the complete response path. The complete path reserves every supplied ID in the request before minting so a minted name never collides. The stream path skips already-seen IDs and fails closed if a later supplied ID collides. The router never invents provider-private signatures or opaque resource IDs.

### Request decoding, media, and part validation

Gemini ingress decodes closed camelCase and snake_case spellings and refuses collisions. Unknown nested members and router-held state fields `cachedContent` and `continuationToken` are refused before upstream I/O.

Gemini user `inlineData` preserves part order and original bytes in standard padded base64. See [Conversation content](#conversation-content) for what each destination carries. `fileData` naming a public image or PDF URL travels as a URL; Files API, Cloud Storage, and video references are losses. Image and audio display names produce a loss.

Inline PDFs become file inputs on Chat and Responses and document inputs on Anthropic. A safe PDF display name becomes the filename or document title, and an unsafe name produces a loss. Without a safe name, OpenAI file inputs use `document.pdf` and Anthropic omits the title. See [OpenAI file inputs](https://developers.openai.com/api/docs/guides/file-inputs) and [Anthropic PDF documents](https://platform.claude.com/docs/en/build-with-claude/citations#pdf-documents).

`FunctionResponse.response` is a required object. Chat tool results map to it as the exact string form `response.output` and are never parsed into structured fields. An Anthropic tool result marked `is_error` maps to `response.error`. `FunctionResponsePart` accepts only `inlineData` using `FunctionResponseBlob` or `fileData` using `FunctionResponseFileData` with one payload, plus the closed optional enum and string members. Anything else returns HTTP 400 in both modes.

The same malformed-versus-loss rule holds for part metadata. The router returns HTTP 400 in both modes, without loss records, for out-of-contract enum members such as `scheduling` and media enums, malformed MIME types, and raw strings supplied where a Part object is required.

### Response validation, terminal usage, and streaming

Gemini thought parts, opaque signatures outside the `gts1_` tool-call wrapper, executable code, hosted tools, grounding, citations, and log probabilities fail with HTTP 502 on strict routes and are removed and reported on lossy ones. `toolUsePromptTokenCount` counts as prompt tokens on lossy routes. Nonzero upstream `thoughtsTokenCount` fails closed with HTTP 502 on strict routes and folds into completion and `reasoning_tokens` on lossy routes as described in [Gemini 4 response extensions](#gemini-4-response-extensions). In the forward direction, Chat `reasoning_tokens` scalars map into `thoughtsTokenCount` as a scalar mapping only, with no thought controls claimed. Gemini `usageMetadata.promptTokenCount` already includes the cached share and is never double-counted.

Every terminal across JSON, SSE, and JSON-array responses must carry its own usage. A finish without terminal usage returns HTTP 502 and never produces an underreported total. SSE returns immediately at the finish chunk without waiting for EOF. A JSON array requires its closing `]` with no trailing comma and returns without waiting for EOF. Chat downstream emits usage as a separate empty-choices chunk when `include_usage` is true, with `"usage": null` on ordinary chunks, and fails if a terminal lacks usage.

Genuinely model-malformed Chat tool arguments map to a Gemini HTTP 200 with `MALFORMED_FUNCTION_CALL` as the native finish marker, never an ordinary `STOP` and never an invalid function rendering. Parsing, envelope, and bound failures such as oversize frames, oversize arguments, oversize aggregates, or truncated and malformed envelopes remain HTTP 502 or post-commit aborts.

Toward Chat from Gemini upstream, the router selects the framing decoder from the reviewed upstream `Content-Type` and accepts `text/event-stream` or `application/json` array without body sniffing. Any other content type returns a pre-commit HTTP 502. Downstream writes Chat SSE through the shared lazy Chat committer with the exact public model.

Toward Gemini from Chat upstream, downstream framing follows the requested `alt` parameter. `?alt=sse` sends `text/event-stream` data-only frames, and omitted `alt` or `alt=json` sends an incremental `application/json` array. Pre-commit errors return Gemini `google.rpc.Status` HTTP 502 or HTTP 504.

## Responses and Gemini

Response translators run from the upstream dialect back to the client.

| Client ingress | Upstream | JSON response translator |
| --- | --- | --- |
| Responses | Gemini | `TranslateGeminiJSONToResponses` |
| Gemini | Responses | `TranslateResponsesJSONToGemini` |

The Responses and Gemini bridge covers ordered text messages, ordinary function tools, `temperature`, `top_p`, `max_output_tokens`, `maxOutputTokens`, and `stream`. Function tool support covers definitions, `none`, `auto`, `required`, and named tool choice, and parallel-call identity in history and streamed output.

### Request rules

Gemini ingress forces `store: false` on the Responses upstream wire. Responses ingress sends no `store` field to Gemini, and an explicit source `store: true` is a diagnosed loss. The bridge refuses `conversation`, `prompt`, and `background: true` before upstream I/O. `previous_response_id` needs the [response store](#stored-responses).

Gemini source `stopSequences` accepts at most five non-empty strings. Malformed arrays or lists with more than five entries return HTTP 400 in both modes before destination loss planning. Valid lists become a dropped loss for the Responses destination, which has no stop-sequence contract.

The router sends the Gemini model and method in the upstream URL only, via `generateContent` or `streamGenerateContent?alt=sse`. The wire body never carries `model` or `stream`. Upstream Gemini `Content-Type` selects the framed decoder between `text/event-stream` and `application/json` array without body sniffing, and any other content type returns a pre-commit HTTP 502. Downstream Gemini framing follows `alt`, where `?alt=sse` sends SSE data-only frames and omitted `alt` or `alt=json` sends an incremental JSON array.

### History, call IDs, and ordered parts

A Gemini `FunctionResponse.response` object maps to a Responses `function_call_output` whose `output` keeps the entire object serialized as a compact JSON string. The bridge never unwraps an `output` member and never parses a JSON-looking inner string. In the reverse direction, a Responses output string stays verbatim in `response.output`.

Call IDs are opaque bounded strings preserved verbatim. Missing IDs mint router-local compatibility IDs in the `g2r-call-N` scope. The stream path skips already-seen IDs and fails closed on a late supplied-ID collision. The bridge accepts a legacy minimal `response.created` envelope containing only an ID and validates any additional supplied members.

From Gemini to Responses, the bridge emits parts in response-part order, such as text, call, and text, in both JSON and streams. From Responses to Gemini, the bridge holds pending complete calls until all lower output items close and emits them in logical `output_index` order. The bridge refuses higher text that crosses an unfinished lower item before the order changes so it never buffers a whole generation. The terminal event never duplicates streamed text. Stream terminals check consistency across `id`, `status`, `kind`, `args`, and hash.

### Reasoning, cache, and post-commit framing

Nonzero Gemini `toolUsePromptTokenCount` fails with HTTP 502 on strict routes and counts as prompt tokens on lossy ones. Nonzero Gemini `thoughtsTokenCount` fails closed with HTTP 502 on strict routes and folds into `output_tokens` and `reasoning_tokens` on lossy routes as described in [Gemini 4 response extensions](#gemini-4-response-extensions). The Responses `reasoning_tokens` scalar maps to Gemini `thoughtsTokenCount`. Cached `cached_tokens` maps to `cachedContentTokenCount` inside the prompt total and is never double-counted. Totals are exact, with total equal to input plus output.

Responses output `reasoning` items have no mapping: strict routes refuse them and lossy routes remove them. The shared helper validates the top-level Responses `reasoning` request echo for Chat, Anthropic, and Gemini destinations. It checks enum fields `summary`, `generate_summary`, `context`, and `effort`, plus string `mode` per the Responses create reference. This echo never executes reasoning or claims chain-of-thought controls.

Responses downstream reuses the validated typed `tools` and `tool_choice` echo after enrichment within bounds. Post-commit failure follows the shared dialect-native framing rules. Responses downstream emits one framed `response.failed`, Gemini SSE emits one sanitized `data: {error}` frame, and Gemini JSON-array downstream stops without the closing `]`.

## Anthropic and Gemini

Response translators run from the upstream dialect back to the client, so their names follow the upstream source rather than the ingress.

| Client ingress | Upstream | JSON response translator |
| --- | --- | --- |
| Anthropic | Gemini | `TranslateGeminiJSONToAnthropic` |
| Gemini | Anthropic | `TranslateAnthropicJSONToGemini` |

The base scope for Anthropic and Gemini is ordinary text and ordinary JSON-schema function tools, plus the supported Gemini user `inlineData` images and PDFs described under [Chat and Gemini](#request-decoding-media-and-part-validation) and the capability-gated Anthropic `thinking` budget translation described under [Reasoning and thinking translation](#anthropic-thinking-translation). Unknown source blocks return HTTP 400 in both modes.

Covered fields are ordered text messages, ordinary function tools with definitions, `none`, `auto`, `any`, and named tool choice, call and result identity in history and streamed output, `temperature`, `top_p`, `max_tokens`, `maxOutputTokens`, and `stream`. There are no provider version floors.

### Stop sequences, IDs, URLs, and framing

The bridge validates Gemini-source `stopSequences` first as an array of at most five non-empty strings. Malformed arrays or lists with more than five entries return HTTP 400 in both modes before loss planning. Valid lists map cleanly to Anthropic `stop_sequences`. Anthropic-source stop sequences map cleanly to Gemini within its five-entry cap, and the first five of a longer list are sent with an approximated loss.

Call IDs are shared opaque bounded strings preserved verbatim with no character-grammar rewrite. Function names keep the `[A-Za-z0-9_-]{1,64}` grammar.

The router sends the Gemini model and streaming method in the upstream URL only, via `generateContent` or `streamGenerateContent?alt=sse`. The wire body never carries `model` or `stream`. Upstream Gemini streams always request `alt=sse`. The router selects the framed decoder from the actual upstream `Content-Type` and accepts `text/event-stream` or `application/json` array without body sniffing.

Downstream Gemini framing follows the client `alt` parameter through the shared `copyGeminiDownstream` flow. `?alt=sse` sends `text/event-stream` data-only frames, and omitted `alt` or `alt=json` sends an incremental JSON array. The bridge checks translated JSON in both directions against `max_body_bytes` after translation because escaping can expand a fitting upstream body past the limit. The downstream public model comes from the request `call.name` and route alias. The bridge emits it as Gemini `modelVersion` and never exposes the upstream ID.

### Ordering guards and cache accounting

Logical ordering guards refuse a crossed unfinished block before the order changes instead of buffering a generation. The bridge tracks and resets empty-argument counters, ignores keepalive pings, and rejects updates to closed blocks.

Cache accounting counts cached tokens once and invents no Gemini cache-write bucket. For example, a Gemini prompt count of 12 with a cached share of 4 maps to Anthropic `input_tokens: 8` and `cache_read_input_tokens: 4`, because the cached share is subtracted once. In the reverse direction, the bridge sums Anthropic `input_tokens`, `cache_creation_input_tokens`, and `cache_read_input_tokens` into Gemini `promptTokenCount` and reports only the read share separately. `cache_creation` output aggregates into the prompt total and is never placed in an invented Gemini bucket.

Unknown usage members and unrepresentable parts follow the [upstream extras](#typed-ir-and-strict-or-lossy-policy) rule: HTTP 502 on strict routes, removed and reported on lossy ones.

Header, authentication, and query isolation follow the shared rules in [Header, authentication, and query isolation](#header-authentication-and-query-isolation).
