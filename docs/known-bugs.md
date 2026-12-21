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

### KB-10: `docs/features.md` references a `conformance/` directory that does not exist

- Severity: low. Origin: docs. The repository also has no `LICENSE` file (see shortlist item 16).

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

### KB-18: `llama_swap` probes keep loaded models resident, defeating llama-swap's TTL

- Severity: high for `llama_swap` users. Origin: router (item 13).
- Found: live pass 3 against llama-swap v285, 2026-12-21.
- Symptom: llama-swap stamps `lastUse` on every proxied request, including `/upstream/<model>/props` and `/slots` (`internal/process/process_command.go`, `ServeHTTP`). The router re-probed loaded models on every refresh and polled `/slots` for telemetry, so a model with `ttl: 20` stayed loaded indefinitely; it unloaded 21 s after the router stopped.
- Status: sent back to the item 13 agent (probe once per observed load; telemetry from `/running` only by default).

### KB-19: Claude Code subagent detection relies partly on an unverified signal

- Severity: low. Origin: router (`internal/router/routing_extract.go`).
- Found: item 10 review, 2026-12-21.
- Symptom: `claude_code_subagent` matches a `<CCR-SUBAGENT-MODEL>` marker, an `X-Claude-Code-Subagent` header, or `cc_is_subagent=true` in Claude Code's billing header block. The last field has not been confirmed against real Claude Code traffic. Verify with a captured subagent request before relying on it.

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
