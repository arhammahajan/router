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

### KB-3: Responses ingress with `reasoning.effort` is refused before I/O on Anthropic routes

- Severity: medium. Origin: router (`internal/protocol/responses_decode.go`).
- Found: live pass 1, 2026-12-21.
- Symptom: `POST /v1/responses` with `reasoning: {effort: "none"}` to an Anthropic-dialect route returns 400 `invalid_generation_parameter`, "Responses reasoning requires a same-protocol route", even when the provider is `lossy`.
- Expected to be fixed by shortlist item 7 (effort → Anthropic thinking mapping). Re-test after it lands.

### KB-4: Chat and Gemini effort controls are dropped on Anthropic routes

- Severity: medium. Origin: router (effort planner).
- Found: live pass 1, 2026-12-21.
- Symptom: `reasoning_effort: "none"` (Chat) and `thinkingBudget: 0` (Gemini) toward an Anthropic upstream are dropped with a loss header (`no reviewed bridge mapping`, `reasoning budgets have no Anthropic representation`). The upstream then thinks by default and short `max_tokens` requests end with `max_tokens` and no text.
- Expected to be fixed by shortlist item 7. Re-test after it lands.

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

## Upstream limitations (not router bugs)

Tracked here because they block live verification of router features.

- **UP-1: CLIProxyAPI cannot serve the Gemini dialect for model names containing `/`.** `/v1beta/models/opencode-go/hy4-flash:generateContent` returns 404; the URL-encoded form reaches the plugin but fails translation ("Input required"). Gemini egress through CLIProxyAPI is therefore untestable with OpenCode Go models.
- **UP-2: OpenCode Go sometimes masks upstream error text.** Errors sometimes arrive as "Upstream request failed: [400] Provider returned error", so context-overflow classification cannot fire. Other times the real text arrives (`Input tokens (N) exceed the configured limit M`), which the classifier handles.
- **UP-3: No token counting for OpenCode Go.** CLIProxyAPI returns 404 for `/v1/responses/input_tokens` and 400 ("executor.count_tokens has no OpenCode Go equivalent") for `/v1/messages/count_tokens`. Translated `count_tokens` (shortlist item 2) is untested live.
- **UP-4: OpenCode Go direct calls require `x-opencode-session`.** Requests without it fail with 400 `MissingSessionID`. Relevant to shortlist item 9 and to any custom provider pointed straight at OpenCode Go.
- **UP-5: `hy4-flash` on `/messages` sometimes ignores `thinking: {type: "disabled"}`** and spends a short `max_tokens` budget on reasoning, returning no text. Observed on native passthrough, so the router is not involved.

## Fixed

| ID | Bug | Fixed in |
| --- | --- | --- |
| KB-F1 | Lossy Chat stream decoder refused an identical `finish_reason` repeated on the trailing usage chunk (broke Gemini ingress to the default route). | `034037a` |
| KB-F2 | Complete Chat responses with `tool_calls[].index` were refused as unrepresentable (502). | `034037a` |
| KB-F3 | Overflow message `Input tokens (N) exceed the configured limit M` was not classified as `context_overflow`. | `034037a` |
| KB-F4 | In-band first-event stream errors bypassed the upstream error classifier, and `insufficient_quota` mapped to 502. | `4d87b74` |
| KB-F5 | `stream_idle_timeout` did not cover the stream-start inspection, so keepalive-then-silence hung until the upstream closed. | `15e3390` |
