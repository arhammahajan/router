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
| Proposed router diagnostics | §1 |
| Proposed harness plugins | §2 |

## Tracker

| ID | Area | Item | Status | Section |
| --- | --- | --- | --- | --- |
| RTR-1 | router | Explain model routing and effective capabilities | Shipped | §1 |
| RTR-2 | integrations | Rich coding agent harness plugins | Proposed | §2 |

## 0. Shipped baseline

- The router accepts and emits multiple API dialects. It supports versioned tool
  boundaries, optional Responses-to-Chat search replacement for streaming and
  non-streaming requests, keyless bearer compatibility, and metadata-only usage
  accounting. The `internal/server` regression tests cover this
  behavior.
- The standalone `router` CLI (`cmd/router`) provides systemd-first daemon lifecycle
  control (`start`, `stop`, `restart`, `status`, `logs`), model listing/picking, offline
  config validation, and accounting usage rollups.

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

**Proposed.**

Provide rich plugins for supported coding agent harnesses that consume the live
model catalog directly from `router` (`/v1/models`) instead of relying on static
per-harness model lists.

- Expose model-specific thinking/reasoning toggles, supported effort levels, and
  context window limits derived from router capability metadata.
- Track live `llama.cpp`, Strata, and Basalt servers in real time so loaded local models
  appear with their actual model display name and dynamically updated context
  size as slots or models change.
