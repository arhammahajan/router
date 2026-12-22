# Transport, security, and scope

## Authentication and headers

Client authentication accepts `Authorization: Bearer`, `x-api-key`, `api-key`, and `x-goog-api-key` headers, or `auth_mode = "none"`. The router compares client credentials in constant time. On Gemini endpoints only, the router also accepts `?key=` query authentication.

The router never forwards client credentials to upstream providers. On Gemini endpoints, the router uses `?key=` parameters for authentication only and strips them before dispatch. The router forwards only `?alt=sse` to upstream Gemini endpoints.

Upstream requests always use the credential configured for the provider, with surrounding whitespace stripped. When a provider key is empty, the router sends the `router-no-auth` placeholder. When `auth_header` is omitted, the default upstream credential header follows the effective egress dialect (the destination dialect when natively supported by the provider, otherwise the provider's default dialect): `x-api-key` for Anthropic, `x-goog-api-key` for Gemini, and `Authorization: Bearer` for OpenAI. Setting `auth_header` on any `[providers.<name>]` table overrides the default header name explicitly. Before applying the selected credential, the router scrubs all other credential header names so static provider headers cannot leave a second credential on the outbound request.

Header forwarding depends on whether the route is native or bridged. Native requests forward all reviewed inbound headers, including on Gemini native routes. Bridged requests forward only destination-dialect opt-in headers. The router forwards `anthropic-version` and `anthropic-beta` toward Anthropic upstreams, `openai-beta` toward Chat or Responses upstreams, and no opt-in headers toward Gemini upstreams.

Inbound `anthropic-beta` values are filtered per provider via `anthropic_beta` (default `"passthrough"`): `"passthrough"` forwards inbound values unchanged, `"drop"` strips inbound `anthropic-beta` completely, and `"allowlist"` (paired with `anthropic_beta_allow`) splits comma-separated tokens across all inbound `anthropic-beta` header fields, trims whitespace, keeps only listed tokens (deduplicated in first-seen order), and omits the header when no tokens remain. The policy applies uniformly across native Anthropic passthrough (including CLIProxyAPI, Bifrost, and local fleet passthrough paths), translated requests whose destination is Anthropic, route-level `dialect = "anthropic"` overrides, and Anthropic `count_tokens`, without modifying native request bodies. Trusted static provider `headers` still take precedence over inbound headers, and dropped beta tokens are never logged.

In all paths, the router drops the following inbound headers:

- Headers nominated by the `Connection` header
- Session identities other than the configured and validated selection
- Idempotency keys
- Authentication headers
- Cookies
- Quota and billing attribution headers
- Representation headers

Static provider headers override inbound opt-in headers, and the selected upstream credential takes final precedence. In the default CLIProxyAPI setup, the only credential in the router TOML is the proxy access key (`[providers.cliproxyapi] api_key`); upstream AI/OAuth credentials live only in the CLIProxyAPI YAML file and environment. The router enforces `Content-Type: application/json` and `Accept-Encoding: identity` on outbound requests. The router also clears `GetBody` on outbound requests so the HTTP transport layer cannot silently replay a generation outside the explicit retry policy.

## Timeouts, retries, and encoding

The router bounds per-attempt upstream generation work by `providers.*.timeout` (default `600s`), clamped to the remaining absolute request deadline. Streaming upstreams can also opt into stall detection via `providers.*.stream_idle_timeout` (per-read silence bound after the first body byte arrives, armed only while blocked on an upstream read so slow downstream consumers and long pre-token reasoning pauses are unaffected) and `providers.*.first_byte_timeout` (dispatch-to-first-byte bound covering response headers and the first body byte, clamped to the remaining absolute deadline); both default to disabled (`0`). Separately, operators fronting clients or proxies with idle read timeouts during long-thinking pauses can opt into downstream SSE keepalive comments via `server.stream_keepalive_interval` (default `0`, disabled). When enabled, the router emits `: keepalive\n\n` (and refreshes the downstream `write_timeout` deadline) only after a `2xx` `text/event-stream` response has committed and only at clean SSE event boundaries (`\n\n` / `\r\n\r\n`), leaving pre-commit HTTP errors, retries, first-event inspection, fallbacks, non-SSE JSON streams, telemetry TTFT/token capture, and upstream `stream_idle_timeout` detection unaffected. Discovery probes for `[providers.llama_cpp]`, `[providers.strata]`, `[providers.basalt]`, and `[providers.cliproxyapi]` use a separate `probe_timeout` (default `2.0s` for `llama_cpp`/`strata`/`basalt`, `30.0s` for `cliproxyapi`). If context cancellation or deadline expiry occurs before response commit, the router returns HTTP 504 and does not retry. If a stream stalls before response commit, the router closes the upstream body promptly, returns an ingress-native HTTP 504 (`upstream_stream_stalled`), and never retries. If a stream stalls after commit, the router closes the upstream body promptly and terminates the stream using the path's existing truncation contract (for example one `response.failed` event on Responses downstream, one `error` event on Anthropic downstream, or silent termination on Chat downstream) without emitting synthetic success markers. Telemetry classifies both pre-commit and post-commit stream stalls as `stream_stalled`. Streaming request contexts remain active until the response body closes. The router isolates stream connection pool cancellation on a dedicated transport that preserves environment proxy selection.

The router refuses HTTP redirects and never follows them. By default, the router sends one upstream attempt. Configured retryable HTTP statuses and pre-send connection failures retry with jittered backoff within the remaining absolute deadline, except when the bounded upstream error body classifies as non-retryable (`context_overflow`, `content_filter`, `quota_exhausted`, or `auth`). For example, a `429` with `insufficient_quota` or a proxy-rewritten `5xx` carrying a context-overflow message is not replayed, while a plain `429` rate limit still retries. When an upstream response includes a `Retry-After` header, the router treats that value as the minimum wait before retrying. When no `Retry-After` header is present, the router falls back to any `retryDelay` reported in a Google API `type.googleapis.com/google.rpc.RetryInfo` error detail under the same minimum-wait and deadline-affordability rules.

The router never replays ambiguous failures. Ambiguous failures include timeouts, stalled streams, truncated responses, truncated error bodies, and any failure after output has started. When retries are exhausted or skipped as non-retryable, the router preserves the upstream status code, the `Retry-After` and `RateLimit-*` hint headers, and on native paths the upstream response body. If a `Retry-After` or `google.rpc.RetryInfo` wait cannot fit within the remaining absolute deadline, the router returns HTTP 504 instead of retrying.

Before committing an HTTP 200 streaming response, the transport inspects the start of the stream so empty streams and in-band first-event errors fail pre-commit and can use the configured retry policy:

- For `Content-Type: text/event-stream`, the router reads whole lines until the first complete event carrying a `data:` field, holding back at most 64 KiB. Leading comment lines (`:`) and blank lines within the 64 KiB budget are held and replayed byte-identically. Keepalive comments beyond 64 KiB carry no data and are dropped while waiting; if a single line or non-comment event preamble exceeds 64 KiB, inspection stops and all bytes stream through unchanged.
- For non-SSE streaming content types (such as Gemini JSON-array streaming without `?alt=sse`), the router only verifies that the response body is non-empty and replays the first byte ahead of the live stream.
- If the stream ends cleanly before any `data:` event (empty body, or only comments and blank lines), the router returns a pre-commit HTTP 502 (`upstream returned an empty stream`) in the ingress error envelope. It is not retried unless `502` is configured in `retry.statuses`.
- If the first `data:` payload is an in-band upstream error (`{"error":{...}}`, Anthropic `{"type":"error","error":{...}}`, OpenAI Responses `{"type":"error",...}`, or Gemini `{"error":{"code":N,"status":...}}`), the router does not commit HTTP 200. It maps the error to an HTTP status — using a valid numeric 4xx/5xx `code`/`status` first, otherwise mapping known types (`rate_limit_error` / `rate_limit_exceeded` / `insufficient_quota` → `429`, `overloaded_error` → `503`, `authentication_error` → `401`, `permission_error` → `403`, `invalid_request_error` / `context_length_exceeded` → `400`, `not_found_error` → `404`, `api_error` / `server_error` → `500`), or `502` otherwise — and treats it identically to an upstream HTTP error of that status (eligible for configured `retry.statuses` and `Retry-After` backoff). Legitimate Responses `response.failed` and `response.incomplete` events are not treated as pre-commit errors. The in-band error payload is also run through the upstream error classifier, so quota exhaustion is not retried and context overflow uses the agent-native overflow form on translated paths.
- `first_byte_timeout` and `stream_idle_timeout` also apply during this inspection: a held-back keepalive counts as the first byte, after which `stream_idle_timeout` bounds each wait for more data. Either expiring returns a pre-commit HTTP 504 `upstream_stream_stalled`, which is never retried.
- Any other read error or timeout during pre-commit stream inspection surfaces as a pre-commit HTTP 502 (truncated) or HTTP 504 (deadline exceeded) and is never retried. Healthy streams replay all held-back bytes verbatim ahead of the live upstream stream.

Before committing a response, the router decodes upstream `Content-Encoding: gzip` within bounded limits and refuses `br` and other encodings. The router never forwards compressed bytes with the `Content-Encoding` header stripped.

## Cross-provider fallbacks

Routes that declare `[[models]].fallbacks`, `[[models]].context_window_fallbacks`, or `[[models]].fallback_strategy = "quota"` run a pre-commit fallback loop across all four generation ingress endpoints (`/v1/chat/completions`, `/v1/responses`, `/v1/messages`, and Gemini `:generateContent` / `:streamGenerateContent`). Token counting (`/v1/messages/count_tokens`) remains single-target because token counts are tokenizer-specific.

Core safety invariants:

- **Pre-commit only:** A fallback is a replay to another target and is **never** attempted once any HTTP response status, header, or body byte has been committed to the client, nor once an upstream has returned HTTP 200 and started generating (including streaming truncations, bad translated 200 bodies, or round-2 search failures).
- **Same-target retries first:** Configured `[retry]` same-target retries run first on each target. The single overall `[retry] deadline` covers all targets, preparation, retries, and streaming. If a target's `Retry-After` wait cannot fit in the remaining deadline while the overall deadline has not yet expired and another fallback target remains, the router advances immediately to the next target instead of returning HTTP 504 early.
- **Exact error preservation:** If all targets fail (or a non-fallback failure occurs), the router returns the last non-skipped attempt's error response in the exact single-target format (preserving upstream status and raw body on native paths, and stable sanitized messages — never raw upstream text — on translated paths).

### Failure-class fallback table

| Failure category | Signal | Falls back? | Target pool / rationale |
| --- | --- | --- | --- |
| Pre-send connection failure | `ECONNREFUSED`, DNS failure (`isPreSend`) | **Yes** | `fallbacks`. Nothing left the router; safe to replay. |
| HTTP 429 `rate_limit` | Status `429` or `ClassRateLimit` (incl. in-band first-event SSE error) | **Yes** | `fallbacks`, after same-target `[retry]` attempts. |
| `quota_exhausted` | `ClassQuotaExhausted` (`402`, `429 insufficient_quota`, Anthropic low credits, Bedrock `ServiceQuotaExceededException`, or in-band SSE error) | **Yes** | `fallbacks` immediately (non-retryable on same target). Primary motivating case for cross-provider fallback. |
| `overloaded` | `503` / `529` / `ClassOverloaded` (incl. in-band first-event SSE error) | **Yes** | `fallbacks`, after same-target retries. |
| Unambiguous HTTP `5xx` | Complete bounded HTTP `500`/`502`/`503`/`529` (any `5xx` except `504`) | **Yes** | `fallbacks`, after same-target retries. |
| Upstream provider `auth` | Upstream `401`/`403` or `ClassAuth` (`invalid_api_key`, `API_KEY_INVALID`, `permission_error`) | **Yes** | `fallbacks`. Client ingress auth already succeeded before routing; upstream `auth` indicates a broken/revoked credential or missing entitlement on that provider, and the upstream did not execute or bill the request. |
| Pre-I/O strict `translation_loss` | Strict target refuses a diagnosed translation loss before upstream I/O | **Yes (skip)** | `fallbacks`. Zero upstream I/O occurred; recorded as `skipped=strict`. |
| `context_overflow` | `ClassContextOverflow` (any HTTP status, incl. proxy-rewritten `5xx` or in-band SSE error) | **`context_window_fallbacks` only** | Never tries regular `fallbacks`; only `context_window_fallbacks` (larger-context models). When empty, returns the ingress-native overflow error immediately so coding agents can compact. |
| `content_filter` | `ClassContentFilter` | **No** | Deterministic policy rejection; never replayed. |
| Client invalid request `4xx` | `400`, `404`, `405`, `413`, `422` (`ClassOther`), or pre-I/O invalid JSON / stateful refusal / session validation error | **No** | Malformed or invalid client request. |
| Client ingress auth `401` | Failed `server.api_keys` check | **No** | Rejected before route resolution. |
| Upstream HTTP `504` | Upstream gateway returned HTTP `504` | **No** | Ambiguous: the upstream gateway timed out after forwarding the request. |
| Post-send timeout / deadline / truncation / empty 200 stream | Provider `timeout`, overall `[retry] deadline`, mid-response reset, truncated body, empty 200 stream, or failed translation of upstream `200` | **No** | Ambiguous: the upstream may have executed and billed the generation. |
| `first_byte_timeout` stall (before any upstream byte) | `firstByteWatch` expired with 0 bytes received | **No by default; Yes when `fallback_on_first_byte_timeout = true`** | Conservative default prevents double-billing slow-thinking models that already received the request body. Operators who configure `first_byte_timeout` specifically for failover may opt in per route. |
| `stream_idle_timeout` stall | Silence after at least one upstream byte (including SSE keepalives) | **No** | Upstream already began responding; never replayed even when `fallback_on_first_byte_timeout = true`. |
| Any post-commit failure | Error or truncation after first downstream byte/header committed | **No** | Preserves existing post-commit stream termination without synthetic success markers. |

### Attempts header and telemetry visibility

Multi-target and quota-ordered responses include `X-Model-Router-Attempts` listing each skipped or attempted target in order using strictly sanitized metadata (route names, integer HTTP status codes, closed error classes, skip reasons, optional numeric quota scores, and `sticky=1`), never upstream error text or credentials. Example:

```text
X-Model-Router-Attempts: route-a;status=429;class=quota_exhausted, route-b;status=200
```

When `[telemetry]` is enabled, each client request writes one final row to `requests` attributed to the target that served (or terminated) the request, recording `attempt_count`, `fallback_from` (empty when the primary target served the request), and the sanitized `fallback_chain`.

## Admission control and server bounds

The router enforces `max_connections` at two distinct layers with separate semaphores:

- Raw-socket `LimitListener` admission runs at accept time at HTTP/1 socket scope. Each accepted TCP socket holds one slot until `Close`, including idle keep-alive sockets and connections with partial headers. Overload never queues. When the limit is full, the accept loop writes a best-effort synchronous HTTP 503 response with `Retry-After: 1` and closes the socket inline without spawning a goroutine. It bounds the rejection write to 500ms so a slow peer cannot stall subsequent accepts. Because no HTTP request has been read yet, raw-socket rejections emit no telemetry row and instead log a rate-limited summary (`listener overloaded limit=max_connections rejected=<n>`, at most about one line per second).
- The handler-level `conns` bound runs after the server reads request headers. When requests exceed this bound, the router returns an ingress-aware HTTP 503 error envelope and logs `route=<route> overloaded limit=max_connections request_id=<id>`. When `[telemetry]` is enabled, generation endpoints (Chat completions, Anthropic Messages, OpenAI Responses, and Gemini `:generateContent` / `:streamGenerateContent`) also record a metadata-only `503` row; non-generation endpoints (model lists, health checks, and `count_tokens`) are logged only.

The router also enforces the `max_generations` concurrency bound, tracked internally as `gens`. When all generation slots are busy and `server.generation_queue_timeout` is greater than `0` (default `30s`), the router reads the bounded request body first (so `net/http` detects client disconnects while queued) and waits for a free slot up to `generation_queue_timeout`, still bounded by the absolute `retry.deadline`. If the request cancels or hits its absolute deadline while waiting, it returns HTTP 504 without contacting upstream. If the queue timeout expires (or `generation_queue_timeout = 0`, which rejects immediately without reading the body), the router returns HTTP 503 with `overloaded` and `Retry-After: 1`. Queued requests add `queued_ms=N` to the route journal log line. Each generation overload also logs `route=<route> overloaded limit=max_generations request_id=<id>` and, when `[telemetry]` is enabled, records a metadata-only `503` row. Router-local overload rows use `error_class = "overloaded"`, a fixed `error_detail` naming the limit (`Router overloaded (max_generations)` or `Router overloaded (max_connections)`), the ingress/endpoint/client metadata the `requested_model` when known (from the URL for Gemini, or from the body of a request that queued; capped at 128 printable ASCII characters), empty `provider`/`model`/`upstream`/`account_id`, and zero tokens and cost. They count toward overall request/error totals, success rate, and failure breakdowns without creating blank provider entries or affecting any provider's health.

The HTTP server sets `ReadHeaderTimeout`, sets `IdleTimeout` to 60s, and sets `MaxHeaderBytes` to 1 MiB. The server sets request body read deadlines and downstream write deadlines per request and resets them for keep-alive connection reuse. When a downstream flush fails, the router cancels upstream work and terminates the stream without emitting a success marker.

## Errors and logging

The router preserves upstream HTTP error status codes downstream. On native paths, the router preserves both the upstream status code and the upstream response body (for in-band first-event SSE errors detected before commit, the router returns the mapped status with `Content-Type: application/json` and the raw embedded error JSON, wrapping flat OpenAI Responses `{"type":"error",...}` events in an OpenAI `{"error":{...}}` envelope). On translated paths, the router normally preserves the upstream status code and returns a stable sanitized message, and never copies raw upstream error bodies into translated errors.

When an upstream error on a translated path classifies as `context_overflow`, the router emits HTTP 400 in the ingress dialect's native overflow form so coding agents recognize context exhaustion and compact rather than aborting on a generic error:

- Anthropic ingress: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: N tokens > M maximum"}}` when positive integer token counts `N` and `M` can be parsed from the upstream message (numbers only, never other upstream text), otherwise `"prompt is too long: your prompt exceeds the model's context window"`.
- OpenAI Chat and Responses ingress: OpenAI error envelope with `code: "context_length_exceeded"`, `type: "invalid_request_error"`, and a fixed message.
- Gemini ingress: `google.rpc.Status` with HTTP 400, `status: "INVALID_ARGUMENT"`, and a fixed message stating the input exceeds the model's context window.

When a `context_overflow` error arrives in-band on a translated stream after headers are committed, the router preserves the existing terminal-failure behavior without synthetic success markers and sets the overflow error code/message in envelopes that carry one (Responses `response.failed`, Anthropic `event: error`, and Gemini SSE error frames). Telemetry records normalized metadata-only error classes (`context_overflow`, `quota_exhausted`, `content_filter`, and existing classes) from the classifier without ever storing raw upstream error text.

Retry and rate-limit hint headers are the only upstream headers forwarded on error responses.

Structured logs record only the route, dialect, status, and duration. Logs never contain message content, session values, or secrets.

Requests to unsupported or unimplemented endpoints (404 subresource/catch-all routes and 404/501 Gemini routes) also emit one sanitized journal line: `unsupported_endpoint method=<method> path=<normalized> status=<code> client=<quoted client>`. The path is normalized from `EscapedPath` using a fixed allowlist of API words and Gemini method names (replacing every other segment with `{id}` and capping segment count and total length), the HTTP method is allowlisted (falling back to `OTHER`), query strings (including `?key=`), headers, and bodies are never logged, and the client name reuses `telemetry.SanitizeClientName` quoted with `%q`. Repeated calls with the same `(method, path, status, client)` are rate-limited to one line per minute inside a bounded key table (coalescing overflow keys into a single bounded bucket) and report suppressed calls via `repeated=N` on the next line. The `/` index, supported endpoints, and `405` wrong-method calls on supported endpoints do not emit this line, and no telemetry rows are written for it.

## Behavior changes compared to Python

The Go router introduces nine intentional behavior changes compared to the Python baseline:

1. Truncated translated streams terminate without `finish_reason` or `[DONE]`. The Python router fabricates `finish_reason: stop` and `[DONE]`. Tests verified this behavior against Python 0.3.0. The Go router design forbids synthetic success markers.
2. Translated responses set the downstream `model` or `modelVersion` field to the public model name. The Python router leaks the upstream model ID.
3. The router forwards native same-protocol request bodies byte-identical when no alias rewrite or confirmed llama.cpp effort mutation is needed. The Python router re-serializes JSON.
4. Native upstream errors preserve their HTTP status and raw response bytes. In some native paths, such as Gemini errors, the Python router returns sanitized error envelopes while the Go router preserves the raw upstream bytes. Both implementations sanitize `count_tokens` errors and forward only retry hint headers.
5. On Gemini endpoints, `?key=` authenticates the request but is never forwarded upstream. Any client query parameter other than `?key=`, `alt=sse`, or `alt=json` returns HTTP 400 before upstream I/O. The Python router ignores unknown Gemini query parameters.
6. The router never retries transport errors after dispatch. It replays only pre-send refused connections, pre-send DNS failures, and configured HTTP statuses.
7. Midstream translated-SSE failures keep HTTP 200 and terminate without a synthetic success marker. The Python router fabricates `response.completed` for Responses downstream or `data: [DONE]` for Chat downstream after truncation. Tests verified this behavior against the Python baseline, and the Go router design forbids synthetic success markers. Instead, the Go router emits one `response.failed` event for Responses downstream and remains silent for Chat downstream.
8. Translated-stream failures return a sanitized HTTP 502, or HTTP 504 on typed deadline expiry. The Python router returns raw LiteLLM exceptions with HTTP 500, including tracebacks that echo upstream secrets. Tests verified this leak with audio payload bytes. The Go router never copies raw upstream bodies into translated errors.
9. Gemini tool results use the exact string `response.output` form, and genuinely model-malformed tool arguments return HTTP 200 with `MALFORMED_FUNCTION_CALL` rather than HTTP 502, which applies to envelope, bound, or truncation failures.

## Known limits

Several limits remain, and full milestone 4 parity is not complete.

Raw-listener admission operates at HTTP/1 socket scope only and does not cap per-stream multiplexing. Its HTTP 503 response is an empty minimal reply sent before the server knows the requested endpoint, so it carries no ingress error envelope. By contrast, the handler-level HTTP 503 selects the Anthropic, Gemini, or OpenAI error envelope by request path. The synchronous 500ms bounded write on raw-listener rejection is a documented limitation that offers best-effort delivery rather than a full non-blocking contract.

The router enforces strict validation on usage accounting. Ordinary tool JSON numbers stay exact without `float64` round-trip conversion. The router validates standard Anthropic `usage` input, output, and cache scalar fields with cumulative accounting, where the terminal `message_delta` output count is authoritative, and refuses non-null unmapped usage members.

Streaming usage has a specific limitation because Chat and Responses report prompt tokens only in their terminal usage event. OpenAI Chat sends `"usage": null` on every earlier chunk, and the terminal event may never arrive if the stream is interrupted. Anthropic-ingress streams backed by Chat or Responses upstreams emit `message_start.usage: {input_tokens: 0, output_tokens: 0}` as an explicit placeholder because input accounting is unknown until the terminal upstream usage event arrives. These paths stream incrementally without buffering the whole generation, and the corrected terminal `message_delta` carries the authoritative cumulative totals. Only accumulators that apply the terminal delta totals are covered.

The forward path, which translates an Anthropic upstream to a Chat downstream, emits a Chat role chunk at the start and carries the provider's actual `message_start` input accounting forward. In both directions, the router fails a stream that ends without terminal usage instead of emitting an underreported total.

On the reverse stream, receiving a valid finish reason, terminal usage, and `[DONE]` ends the stream without waiting for upstream EOF. The router ignores trailing bytes in the same response body and closes the upstream body for resource cleanup.

This release covers only the ordinary text and function-tools scope and does not claim full feature-matrix parity, milestones 4 through 6, or production validation.

## Scope and deferred work

The router implements four native paths and the twelve-bridge matrix between Chat and Anthropic, Chat and Responses, Anthropic and Responses, Chat and Gemini, Responses and Gemini, and Anthropic and Gemini. These routes cover the claimed ordinary text and function-tools scope. The router also implements `count_tokens` passthrough (Anthropic) and cross-dialect translation (OpenAI Responses and Gemini), as well as raw-listener admission.

The Go daemon is the production router service. Remaining deferred work is limited to further discovery enrichment, reasoning variants, media and tool variants, broader search replacement beyond the opt-in Responses-to-Chat SearXNG binding, and the native coding-agent tool matrix.

Bridges cover ordinary JSON-schema function tools. Chat custom tools use native freeform fields on Responses upstreams. On other supported upstreams, Chat and Responses custom tools use a single string-valued function. Strict mode rejects that single-string approximation before dispatch. Lossy mode reports the approximation and carries any grammar as instructions. The router restores Responses namespace names on returned tool calls.

Private reasoning output, unsupported media variants, and provider-opaque signatures outside the lossy Gemini 4 `gts1_` tool-call wrapper remain outside the translated response scope. The router preserves supplied call IDs, and translated responses carry the public model name as the downstream model identifier.

The router integrates several milestone 4 foundations:

- Reviewed request effort controls and keyless bearer session compatibility.
- The M4.1 static snapshot, disabled-reserved routes, model-list authentication, and the usable readiness rule. Snapshots copy their inputs and returned route data, and all ingress paths use the same resolver. Fifteen independent external M4.1 contracts pass.
- Authenticated diagnostics preserving the Python schema for the admitted subset.
- Catalog refresh, immutable publication, and reviewed llama.cpp discovery.
- Provider session affinity, verified by 22 independent affinity contracts.
- CLI validation, readiness, and offline checks using the reviewed exit code contract of 0, 2, 3, and 4. See [Configuration and CLI](configuration.md) for all supported CLI and environment-file flags.

Further discovery enrichment, reasoning variants, media and tool variants, broader search replacement beyond the opt-in Responses-to-Chat SearXNG binding, the native coding-agent tool matrix, and full CLI parity remain deferred.

Token counting follows strict startup and request rules:

- The router accepts `count_tokens = true` on `anthropic`, `openai-responses`, and `gemini` providers and rejects `count_tokens = true` on `openai-chat` providers at startup.
- Explicit `count_tokens = false` disables `count_tokens` on any dialect.
- On `anthropic` providers, explicit `count_tokens = true` enables counting on any Anthropic base URL and omitting `count_tokens` auto-enables only on the exact first-party host `https://api.anthropic.com`; leaving `count_tokens` undeclared on any other Anthropic-compatible base URL returns HTTP 400 with no local estimate.
- On `openai-responses` and `gemini` providers, token counting is opt-in: omitting `count_tokens` returns HTTP 400 with no local estimate (since many compatible proxies lack `/responses/input_tokens` or `:countTokens`), while setting `count_tokens = true` enables translated counting.
- Route dialect overrides in `[[models]]` enforce both gates: both the resolved route destination (`anthropic`, `openai-responses`, or `gemini`) and the provider's `count_tokens` policy must permit counting. First-party `https://api.anthropic.com` auto-detection applies only when both the provider default dialect and the route destination are `anthropic`.
- Translated `count_tokens` routes translate the Anthropic request body (where `max_tokens` is optional and `stream = true` is rejected) through the destination's IR pipeline under the provider's `strict` or `lossy` compatibility policy: `openai-responses` posts to `{base_url}/responses/input_tokens` (mapping `input_tokens` back to `{"input_tokens": N}`), and `gemini` posts `{"generateContentRequest": {...}}` with the upstream model resource name to `{base_url}/models/{model}:countTokens` (mapping `totalTokens` to `{"input_tokens": N}`). Header isolation, credential selection, and upstream error sanitization follow the destination dialect's normal rules; upstream errors preserve the status and forward only retry hint headers.
- `openai-chat` routes have no standard token-counting endpoint and return HTTP 400 `count_tokens_unsupported` with no local estimate (local llama.cpp, Strata, and Basalt counting via `/apply-template` + `/tokenize` remains deferred).

Requests that require unsupported or disabled features receive explicit HTTP 400, 404, or 501 errors, never silent approximation.
