# Known bugs

A running log of bugs found during implementation and live-testing passes. Bugs are recorded here when found and fixed in a batch later. Each entry keeps a stable ID; move an entry to **Fixed** with the fixing commit instead of deleting it.

Severity: **high** breaks a production route, **medium** wrong behavior or misleading data on a supported path, **low** cosmetic or rare. Origin: **router** (this repo), **upstream** (CLIProxyAPI, OpenCode Go, or a model), or **docs**.

## Open

### KB-1: Translated stream failures after commit are recorded as clean successes in telemetry

- Severity: medium. Origin: router (`internal/server/telemetry.go`).
- Found: live pass 1, 2026-12-21.
- Symptom: when a translated stream fails after HTTP 200 is committed (decoder rejection, upstream truncation), the `requests` row has `status = 200` and an empty `error_class`. Stalls are the exception: `stream_stalled` is recorded.
- Repro: any post-commit decoder failure, for example Responses ingress → Chat upstream while CLIProxyAPI repeated the finish marker before the KB-fix in `034037a`.
- Suggested fix: have every translated stream handler report its terminal `*RouterError` through `observeStreamRouterError` and classify it (for example `upstream_invalid` or `upstream_truncated`).

### KB-2: Invalid upstream responses are labeled `upstream_reset` / "Upstream connection error"

- Severity: low. Origin: router (`internal/telemetry` classification).
- Found: live pass 1, 2026-12-21.
- Symptom: a pre-commit 502 `upstream_response_invalid` (the decoder refused the upstream payload) is stored as `error_class = upstream_reset`, `error_detail = "Upstream connection error"`. The connection was fine; the payload was not.
- Suggested fix: classify by `RouterError.Code` before falling back to the HTTP status.

### KB-5: CLIProxyAPI's OpenCode Go Responses stream is rejected by the strict Responses decoder

- Severity: low for the default setup (passthrough never decodes it), high for any route that translates from a Responses upstream served by CLIProxyAPI. Origin: upstream (CLIProxyAPI OpenCode Go plugin), router policy decision.
- Found: live pass 1, 2026-12-21.
- Symptom: Chat, Anthropic, and Gemini ingress to a custom `openai-responses` provider pointed at CLIProxyAPI fail on every streaming request (502 pre-commit, or a truncated 200 for Chat ingress).
- Root cause: the plugin's Responses SSE deviates from the OpenAI wire contract: added items omit `status`, `response.content_part.added` is never sent (text starts at the first `output_text.delta`), and `function_call` items have no `id` (`item_id` reuses `call_id`).
- Options: fix the plugin upstream, or accept these shapes in the decoder under `compatibility = "lossy"` only. An attempt in pass 1 was reverted to keep the strict decoder's guarantees.

### KB-6: Post-commit idle stalls surface as a generic upstream error in-band

- Severity: low. Origin: router (stream encoders).
- Found: live pass 1, 2026-12-21.
- Symptom: after `stream_idle_timeout` fires mid-stream, the terminal frame says "Upstream stream reported an error" (Gemini: 502 `UPSTREAM_RESPONSE_INVALID`) instead of a stall-specific message such as `UPSTREAM_STREAM_STALLED`. Telemetry is correct (`stream_stalled`).

### KB-7: Holding back the stream start is unbounded when no stall timeouts are configured

- Severity: low. Origin: router (`internal/transport/stream_start.go`), design caveat.
- Symptom: native streams hold headers and keepalive comments until the first `data:` event. With neither `first_byte_timeout` nor `stream_idle_timeout` set, a keepalive-only upstream holds the client until the provider `timeout`.
- Suggested fix: a default inspection cap (around 10 s) that releases the held bytes uninspected rather than failing.

### KB-8: `count_tokens = true` on an Anthropic-default provider also counts on routes overridden to other dialects

- Severity: low. Origin: router (`transport.CountTokensAllowed`). Unverified live.
- Symptom: a provider with `dialect = "anthropic"` and `count_tokens = true` allows counting on `[[models]]` routes with `dialect = "gemini"` or `"openai-responses"`, which may not support counting at that endpoint.

### KB-9: Flaky `cmd/routerd` `TestTelemetrySeparateListenerAndEmbeddedUI`

- Severity: medium (can fail the full suite locally). Origin: router (test or telemetry flush ordering).
- Reported by the item 4 agent. Reproduced in pass 2 on `main` (`034037a`): 3 of 4 runs with `-count=4 -run TestTelemetrySeparateListenerAndEmbeddedUI ./cmd/routerd` on this aarch64 machine. CI passed the same commit.
- Symptom: `telemetry_test.go:118: overview wrong: {Requests:0 ... Tokens:0 ... LiveRPM:1 LiveTPM:480}`. The live counters saw the request but `/api/overview?range=24h` read the store before the row was flushed or aggregated.
- Suggested fix: flush the telemetry writer (or poll with a deadline) before asserting on the overview.
- Likely cause (item 15 agent, 2026-12-21): see KB-28. With no `end`, `ParseRange` resolves the window end to `now` and `buildWhere` filters `ts < end`, so a row written in the same millisecond as the query is excluded. Pass 4 integration (`t3/integration-15-16`) passed the full suite locally for the first time.

### KB-11: Native `count_tokens` builds its URL with `CountTokensURL(BaseURL)` instead of the provider plugin

- Severity: low (latent). Origin: router (`internal/server/native_count.go:95`).
- Found: item 8 agent, pass 2, 2026-12-21.
- Symptom: the native Anthropic `count_tokens` path calls `transport.CountTokensURL(prov.BaseURL)` instead of `transport.CountTokensEndpoint(prov, dest, model.Upstream)`. Benign today because only generic providers reach that line, but a future provider plugin with custom Anthropic paths and `count_tokens` enabled would get the wrong URL.

### KB-12: `serveChatToResponses` plans effort with the Chat route scope

- Severity: low (no behavior difference today). Origin: router (`internal/server/chat_to_responses.go:48`).
- Found: item 7 agent, pass 2, 2026-12-21.
- Symptom: calls `protocol.PlanEffort(gen.Reasoning, caps, protocol.OrdinaryRoute())` (`TargetChat`) instead of `protocol.OrdinaryResponsesRoute()`. Equivalent today because Chat only produces named/off intents, but it is the wrong scope if Responses-specific planning is added.

### KB-13: The bearer-compat effort header is still dropped on Gemini ingress to Anthropic routes

- Severity: low (design gap). Origin: router (`internal/server/gemini_to_anthropic.go`).
- Found: pass 2 integration, 2026-12-21.
- Symptom: since item 7, body-level effort on Chat, Responses, and Gemini ingress maps to Anthropic thinking, but `x-model-router-reasoning-effort` on Gemini ingress still goes through the terminal compat policy (`CompatAnthropicRoute`): strict refuses, lossy drops with a loss header. A route `force` of `reasoning_effort` bypasses this and is planned normally.
- Suggested fix: plan the compat carrier with `OrdinaryAnthropicRoute` like other intents, then retire `TargetCompatAnthropic` if nothing else needs it.

### KB-14: Strict translated Anthropic routes cannot enable thinking at all

- Severity: low (documented policy). Origin: router (`planAnthropicEffort`).
- Found: item 7 review, pass 2, 2026-12-21.
- Symptom: on a strict route, any named effort or positive budget toward an Anthropic upstream is refused before I/O with 400 `translation_loss`. The reason is that the strict decoders fail closed on returned `thinking` blocks. Only `none`/`thinkingBudget: 0` succeeds. Clients must use `compatibility = "lossy"` or a same-protocol route to get thinking.
- Possible fix: treat private reasoning blocks as a declared, non-lossy omission (they have no representation in Chat/Gemini output) so strict routes can enable thinking.

### KB-15: `explain` does not show the resolved route's fallback configuration

- Severity: low. Origin: router (`internal/router/explain.go`). Items 10 and 11 were built in parallel.
- Found: live pass 3, 2026-12-21.
- Symptom: `/diagnostics/explain` and `router models explain` report the matched rule and the resolved route, but not its `fallbacks`, `context_window_fallbacks`, `fallback_strategy`, or sticky-session settings, so the explanation stops one step short of what a request may actually do.
- Suggested fix: add a `fallbacks` section listing each target's resolution (provider, dialect, native or translated) and, for `quota`, the current scores from the same selector the request path uses.

### KB-16: Telemetry records zero tokens for streaming Chat requests without `stream_options.include_usage`

- Severity: medium (cost and token totals undercount). Origin: router (`internal/server/telemetry.go` usage accounting). Existed before pass 3.
- Found: live pass 3, 2026-12-21.
- Symptom: a streaming Chat request translated to an Anthropic upstream (which always reports usage) records `input_tokens = 0`, `output_tokens = 0` unless the client set `stream_options.include_usage`. Usage is read from the downstream bytes, which omit it in that case. Affects fallback and single-target routes alike.
- Suggested fix: take usage from the decoded upstream stream on translated routes instead of from the client-facing bytes.

### KB-17: The Chat stream decoder rejects `delta.reasoning_details`

- Severity: medium (502 on any translated stream from a Chat upstream that emits it). Origin: router (`internal/protocol/response_chat_stream_decode.go`). Existed before pass 3.
- Found: live pass 3, 2026-12-21.
- Symptom: `Upstream response feature "chunk.choices[0].delta.reasoning_details" has no representation` (502 before commit) on Responses, Anthropic or Gemini ingress translated to a Chat upstream whose model reasons. The complete (non-stream) decoder already accepts `message.reasoning_details`. Seen consistently through `llama_swap` → CLIProxyAPI → OpenCode Go `hy4-flash`, and intermittently on `t-chat` whenever hy4 ignores `reasoning_effort: none` (UP-5).
- Suggested fix: accept `delta.reasoning_details` in the stream decoder with the same bounded validation and private-reasoning policy as `reasoning_content` (strict refuses substantive content, lossy drops it).

### KB-20: Responses request decoder rejects assistant history content parts with `type: "output_text"`

- Severity: high (breaks multi-turn translated OpenAI Responses requests that replay prior assistant messages, including Codex CLI history). Origin: router (`internal/protocol/responses_decode.go:1060`).
- Found: item 16 agentgateway corpus, 2026-12-21.
- Symptom: `DecodeResponsesRequest`, `DecodeResponsesForAnthropic`, and `DecodeResponsesForGemini` only accept `type: "input_text"` in message content arrays, even for `role: "assistant"`. Standard OpenAI Responses assistant history items carry `{"type": "output_text", "text": "..."}` (optionally with `annotations: []`), which router refuses with HTTP 400 `invalid_generation_parameter` (`Unsupported or invalid request field for translation: "'input[N]'.content[0].type"`).
- Repro: `internal/protocol/testdata/agentgateway/requests/responses/{codex-assistant-history,assistant-history,assistant-text-then-call,history-edge-cases-stateless}.json` across all 3 destinations.
- Suggested fix: Accept `output_text` parts (with optional empty `annotations`) on `role: "assistant"` message items in `internal/protocol/responses_decode.go`.

### KB-21: Chat stream decoder rejects `chunk.obfuscation` emitted by live OpenAI Chat SSE streams

- Severity: high (pre-commit 502 on translated streaming requests against live OpenAI Chat Completions upstreams). Origin: router (`internal/protocol/response_chat_stream_decode.go`).
- Found: item 16 agentgateway corpus, 2026-12-21.
- Symptom: Live OpenAI Chat SSE chunks carry a top-level `"obfuscation"` padding string (already accepted by `ResponsesStreamDecoder`), but `ChatStreamDecoder` omits `"obfuscation"` from its allowed chunk keys and fails closed with HTTP 502 `Upstream response feature "chunk.obfuscation" has no representation` in both strict and lossy modes.
- Repro: `internal/protocol/testdata/agentgateway/response/completions/{stream,stream-length,stream-parallel_tool_calls,stream-truncated_tool_call}.json` across all 3 destinations.
- Suggested fix: Accept string/null `obfuscation` as non-semantic wire padding on Chat SSE chunks, matching `ResponsesStreamDecoder`.

### KB-22: Anthropic response and stream decoders reject routine live Anthropic API metadata fields

- Severity: high (502 on live Anthropic Messages responses and SSE streams translated to Chat, Responses, or Gemini). Origin: router (`internal/protocol/response_anthropic_decode.go`, `internal/protocol/response_anthropic_stream_decode.go`).
- Found: item 16 agentgateway corpus, 2026-12-21.
- Symptom: Live Anthropic API responses and `message_start` stream events routinely include `usage.service_tier` (e.g. `"standard"`), `usage.cache_creation` (`{"ephemeral_5m_input_tokens": N, "ephemeral_1h_input_tokens": M}` when `cache_creation_input_tokens > 0`), `usage.speed` (`"standard"`), `usage.inference_geo` (`"not_available"`), and nullable top-level `message.container: null` / `message.stop_details: null`. Router currently only allows `service_tier`/`speed`/`inference_geo` when `null`, only allows `cache_creation` when zero, and rejects `container`/`stop_details` even when `null`, returning HTTP 502 `upstream_response_invalid` in both strict and lossy modes.
- Repro: `internal/protocol/testdata/agentgateway/response/anthropic/{basic,max_tokens,thinking,multiple_text_blocks,tool,stream_basic,stream_thinking,stream_thinking_parallel_tools,stream_truncated_tool}.json`.
- Suggested fix: Validate and accept routine non-semantic Anthropic metadata (`service_tier`, `speed`, `inference_geo`, nullable `container`/`stop_details`, and `cache_creation` TTL breakdowns consistent with `cache_creation_input_tokens`).

### KB-23: Responses response and stream decoders reject routine live OpenAI envelope fields

- Severity: high (502 on live OpenAI Responses API responses and SSE streams translated to Chat, Anthropic, or Gemini). Origin: router (`internal/protocol/response_responses_decode.go:245`, `internal/protocol/response_responses_stream_decode.go`).
- Found: item 16 agentgateway corpus, 2026-12-21.
- Symptom: Live OpenAI Responses objects include standard top-level echo/metadata fields (`frequency_penalty: 0.0`, `presence_penalty: 0.0`, `billing: {"payer": "developer"}`, `image: {"context_compression": "disabled"}`, `input_transformations: []`) absent from `responsesSourceEnvelope`'s closed allowlist. Router rejects them with HTTP 502 `upstream_response_invalid` in both strict and lossy modes.
- Repro: `internal/protocol/testdata/agentgateway/response/responses/{basic,reasoning,stream-image,stream-reasoning-tools,stream-truncated_tool_call}.json`.
- Suggested fix: Add validated handling for standard OpenAI Responses echo/metadata envelope fields in `responsesSourceEnvelope`.

### KB-24: Gemini stream decoder rejects non-terminal SSE chunks whose `usageMetadata` omits `candidatesTokenCount`

- Severity: medium (pre-commit 502 on Gemini SSE streams that emit prompt-only `usageMetadata` before the terminal chunk). Origin: router (`internal/protocol/response_gemini_stream_decode.go:270`, `internal/protocol/response_gemini_decode_usage.go:77`).
- Found: item 16 agentgateway corpus, 2026-12-21.
- Symptom: `GeminiStreamDecoder.handleObject` validates every chunk's `usageMetadata` with `geminiParseUsageWithPolicy`, requiring `candidatesTokenCount` even on non-terminal chunks. Real Gemini SSE streams emit `{"promptTokenCount": N, "totalTokenCount": N}` on early chunks and report `candidatesTokenCount` on the terminal chunk; router rejects the first chunk with HTTP 502 `upstream_response_invalid`.
- Repro: `internal/protocol/testdata/agentgateway/response/vertex-gemini/{stream_max_tokens,stream_safety}.json` across all 3 destinations.
- Suggested fix: Allow omitted `candidatesTokenCount` (defaulting to 0 when `promptTokenCount == totalTokenCount`) on non-terminal Gemini SSE chunks while keeping strict terminal usage validation.

### KB-25: Gemini request decoder rejects lowercase `thinkingLevel` values

- Severity: low (400 `invalid_request` for clients sending lowercase Gemini `thinkingLevel`, which Vertex/proto3 JSON accepts). Origin: router (`internal/protocol/gemini_decode_generation.go:324`).
- Found: item 16 agentgateway corpus, 2026-12-21.
- Symptom: `gemini_decode_generation.go` matches `thinkingLevel` case-sensitively against uppercase `"MINIMAL"`, `"LOW"`, `"MEDIUM"`, `"HIGH"` only, rejecting lowercase `"high"` with HTTP 400 `'generationConfig.thinkingConfig.thinkingLevel' is not a thinking level`.
- Repro: `internal/protocol/testdata/agentgateway/requests/gemini/thinking.json`.
- Suggested fix: Case-fold `thinkingLevel` before matching known levels while keeping `XHIGH` rejected.

### KB-26: Chat-to-Anthropic refusal translation emits `stop_reason: "end_turn"` instead of `"refusal"`

- Severity: low (misleading Anthropic `stop_reason` when translating an OpenAI Chat refusal response). Origin: router (`internal/protocol/response_chat_decode.go`, `internal/protocol/response_encode_anthropic.go:168`).
- Found: item 16 agentgateway corpus, 2026-12-21.
- Symptom: When an OpenAI Chat response returns `choices[0].message.refusal` with `finish_reason: "stop"`, `DecodeChatResponse` preserves `RefusalItem` with `FinishStop` and `EncodeAnthropicResponse` emits `stop_reason: "end_turn"` instead of Anthropic's native `"refusal"` stop reason.
- Repro: `internal/protocol/testdata/agentgateway/response/completions/refusal.json` translated to Anthropic.
- Suggested fix: Map refusal-only Chat messages to `FinishRefusal` (or `stop_reason: "refusal"` on Anthropic targets).

### KB-27: Chat stream decoder rejects `delta.reasoning`

- Severity: medium (post-commit 502 on translated streams from vLLM and other OpenAI-compatible Chat upstreams that emit `delta.reasoning`). Origin: router (`internal/protocol/response_chat_stream_decode.go`). Companion to KB-17.
- Found: item 16 agentgateway corpus, 2026-12-21.
- Symptom: `DecodeChatResponse` (`response_chat_decode.go:266`) already handles `message.reasoning` under the private-reasoning policy, but `ChatStreamDecoder` rejects `chunk.choices[0].delta.reasoning` with HTTP 502 `Upstream response feature "chunk.choices[0].delta.reasoning" has no representation` in both strict and lossy modes.
- Repro: `internal/protocol/testdata/agentgateway/response/completions/stream-vllm_reasoning.json` across all 3 destinations.
- Suggested fix: Accept `delta.reasoning` in `ChatStreamDecoder` under the same bounded validation and strict/lossy private-reasoning policy as `delta.reasoning_content` and `message.reasoning`.

### KB-28: Live telemetry windows exclude rows written in the same millisecond as the query

- Severity: low (a just-finished request can be missing from overview/request/analytics totals for one query). Origin: router (`internal/telemetry/query.go`).
- Found: item 15 agent, 2026-12-21.
- Symptom: When `end` is omitted, `ParseRange` sets the window end to `now.UnixMilli()` and `buildWhere` filters `ts < end`. `QueryOverview`, `QueryRequests` and `QueryAnalytics` therefore drop rows with `ts == now`. The new `QueryCacheMetrics` already uses `end + 1` for live windows.
- Suggested fix: Use the same `end + 1` (inclusive) bound for live windows in the other queries. Probably fixes KB-9.

### KB-29: Flaky `internal/bifrost` `TestEmbeddedEndToEnd` shutdown timeout under load

- Severity: low (test only). Origin: router test (`internal/bifrost/bifrost_test.go:972`).
- Found: item 15 agent, 2026-12-21, during `go test -race ./internal/...` (also seen once by item 19 agent under parallel package load; passed in 0.04s on rerun).
- Symptom: `Shutdown() = context deadline exceeded` under heavy parallel CPU load; passes in under 2s on rerun.
- Suggested fix: Lengthen the shutdown deadline in the test, or run it without `t.Parallel` siblings.

### KB-30: Per-session `fallback_requests` counts sticky-pinned turns as fallbacks

- Severity: low (telemetry labeling). Origin: router (`internal/telemetry/cache_query.go`, per-session aggregation).
- Found: pass 4 live testing, 2026-12-21.
- Symptom: A 3-turn sticky session whose first turn fell back and whose next two turns were sticky pins reports `fallback_requests: 3`, while `by_routing_mode` for the same rows correctly reports `fallback: 1, sticky_pin: 2`. Rows count as fallbacks when `fallback_from != ""`, which is also true for sticky pins served by a non-primary target.
- Suggested fix: Exclude rows whose `fallback_chain` contains `;sticky=1` from `fallback_requests` (or rename the field to `non_primary_requests`).

### KB-31: `decodeAnthropicTextBlock` accepts `system[]` blocks with missing or non-`"text"` `type`

- Severity: low (validation leniency). Origin: router (`internal/protocol/anthropic_decode.go`).
- Found: item 17 agent, 2026-12-21.
- Symptom: When decoding array-form Anthropic `system` blocks, `decodeAnthropicTextBlock` does not enforce `"type": "text"` (unlike `decodeAnthropicAssistantBlocks`/`decodeAnthropicUserBlocks`, which dispatch on `anthropicBlockType`). Item 17's `isClaudeBillingSystemBlock` explicitly requires `"type": "text"`.
- Suggested fix: Enforce `"type": "text"` on `system[]` block objects (returning 400 for non-text/missing-type system blocks) after checking agentgateway fixtures for compatibility.

## Upstream limitations (not router bugs)

Tracked here because they block live verification of router features.

- **UP-1: CLIProxyAPI cannot serve the Gemini dialect for model names containing `/`.** `/v1beta/models/opencode-go/hy4-flash:generateContent` returns 404; the URL-encoded form reaches the plugin but fails translation ("Input required"). Gemini egress through CLIProxyAPI is therefore untestable with OpenCode Go models.
- **UP-2: OpenCode Go sometimes masks upstream error text.** Errors sometimes arrive as "Upstream request failed: [400] Provider returned error", so context-overflow classification cannot fire. Other times the real text arrives (`Input tokens (N) exceed the configured limit M`), which the classifier handles.
- **UP-3: No token counting for OpenCode Go.** CLIProxyAPI returns 404 for `/v1/responses/input_tokens` and 400 ("executor.count_tokens has no OpenCode Go equivalent") for `/v1/messages/count_tokens`. Translated `count_tokens` (shortlist item 2) is untested live.
- **UP-4: OpenCode Go direct calls require `x-opencode-session`.** Requests without it fail with 400 `MissingSessionID`. Relevant to shortlist item 9 and to any custom provider pointed straight at OpenCode Go.
- **UP-5: `hy4-flash` on `/messages` sometimes ignores `thinking: {type: "disabled"}`** and spends a short `max_tokens` budget on reasoning, returning no text. Observed on native passthrough and, in pass 2, on Gemini ingress to `t-anth` where the router's upstream body carried `thinking: {type: "disabled"}`, so the router is not involved.
- **UP-6: OpenCode Go via CLIProxyAPI returns no `thinking` blocks on `/messages`, even with thinking enabled.** Pass 2 sent `thinking: {type: "enabled", budget_tokens: 1024}` on every ingress and got text-only responses (2 output tokens). The lossy thinking-block drop added in item 7 is therefore covered only by unit tests; it needs a live check against an upstream that actually emits thinking blocks (for example a real Anthropic route).
- **UP-7: `hy4-flash` sometimes answers without calling the offered tool.** Pass 3 saw one Gemini-ingress tool case finish with `STOP` and no tool call; reruns passed. Matrix tool cases are therefore occasionally flaky for reasons outside the router.
- **UP-8: OpenCode Go caches prompt prefixes on its own.** A repeated ~2,100-token prefix returned `cache_read_input_tokens: 2048` with and without router prompt-cache hints (item 14), so the hints have no measurable effect on this upstream. They matter for upstreams that need explicit `cache_control` or `prompt_cache_key`.

## Fixed

| ID | Bug | Fixed in |
| --- | --- | --- |
| KB-F1 | Lossy Chat stream decoder refused an identical `finish_reason` repeated on the trailing usage chunk (broke Gemini ingress to the default route). | `034037a` |
| KB-F2 | Complete Chat responses with `tool_calls[].index` were refused as unrepresentable (502). | `034037a` |
| KB-F3 | Overflow message `Input tokens (N) exceed the configured limit M` was not classified as `context_overflow`. | `034037a` |
| KB-F4 | In-band first-event stream errors bypassed the upstream error classifier, and `insufficient_quota` mapped to 502. | `4d87b74` |
| KB-F5 | `stream_idle_timeout` did not cover the stream-start inspection, so keepalive-then-silence hung until the upstream closed. | `15e3390` |
| KB-F6 | (was KB-3) Responses ingress with `reasoning.effort` was refused before I/O on Anthropic routes. Live pass 2: all 6 Responses → Anthropic cases pass. | `1cf50c5` (item 7) |
| KB-F7 | (was KB-4) Chat and Gemini effort controls were dropped on Anthropic routes. Live pass 2: the upstream body carries `thinking: {type: "disabled"}` for `none`/`thinkingBudget: 0`, and `low` becomes `{type: "enabled", budget_tokens: 1024}`. | `1cf50c5` (item 7) |
| KB-F8 | (was KB-18) `llama_swap` probes of `/upstream/<model>/props` and `/slots` reset llama-swap's `lastUse`, so loaded models never unloaded while the router ran. Now probed once per observed load, and telemetry reads `/running` only unless `telemetry_slots = true`. Live: a `ttl: 20` model unloaded after 21 s with the router running. | `ed216dc` (item 13 follow-up) |
| KB-F9 | (was KB-10) `docs/features.md` referenced a nonexistent `conformance/` directory and the repository lacked a `LICENSE` file. Updated `docs/features.md` to point to `internal/protocol/*_test.go` (including the vendored agentgateway corpus) and `internal/server/*_test.go`, and added top-level GPL-3.0-or-later `LICENSE`. | `a161dc8` |
| KB-F10 | (was KB-19) Verified live against Claude Code v2.1.353 via an offline local mock Anthropic server: spawning an `Agent` subagent literally sends `system[0]` `"x-anthropic-billing-header: cc_version=2.1.353.d7b; cc_entrypoint=sdk-cli; cc_is_subagent=true;"` (plus header `x-claude-code-agent-id`, not `X-Claude-Code-Subagent`). Confirmed `claude_code_subagent` routing matches live and composes with item 17 billing-header stripping. | `c8141c4` (item 17) |
