# Agentgateway Translation Test Corpus

This directory contains a selected, unmodified subset of LLM request, response,
and streaming test fixtures and translation snapshots vendored from
[agentgateway](https://github.com/agentgateway/agentgateway).

## Provenance

- **Upstream repository:** `https://github.com/agentgateway/agentgateway`
- **Upstream commit:** `a0979709c08b4ff96189133945c02fb0b03e8c35`
- **Original path:** `crates/llm/src/tests/`
- **Upstream license:** Apache License 2.0 (verbatim copy in [LICENSE](LICENSE))
- **Upstream `NOTICE` file:** None present in the upstream repository at this commit.
- **Modifications (Apache-2.0 §4(b)):** All vendored fixture files (`requests/**`
  and `response/**`) and `LICENSE` are exact, unmodified copies of the upstream
  files. This `README.md` and `expectations.json` are authored by `router`.

## Selection

Only fixtures and cross-dialect snapshots corresponding to the four dialects
spoken by `router` (OpenAI Chat Completions, OpenAI Responses, Anthropic
Messages, and Gemini `generateContent`) plus Anthropic `count_tokens` are
vendored:

| Directory | Fixtures | Snapshots | Notes |
| --- | ---: | ---: | --- |
| `requests/completions` | 21 | 61 | OpenAI Chat requests + `anthropic`, `responses`, `vertex-gemini` snaps |
| `requests/messages` | 36 | 104 | Anthropic Messages requests + `completions`, `responses`, `vertex-gemini` snaps |
| `requests/responses` | 27 | 57 | OpenAI Responses requests + `anthropic`, `completions` (or `gemini` openai-compat when `completions` is absent), `vertex-gemini` snaps |
| `requests/gemini` | 6 | 0 | Native Gemini `generateContent` requests |
| `requests/count-tokens` | 2 | 0 | Anthropic `count_tokens` requests |
| `response/anthropic` | 20 | 35 | Anthropic buffered, streaming (`stream_*.json`), `guardrails.json`, and `count_tokens.json` + cross-dialect snaps |
| `response/completions` | 34 | 64 | OpenAI Chat buffered, streaming (`stream*.json`, `namespace-tools-stream.json`), and `guardrails.json` + cross-dialect snaps |
| `response/responses` | 25 | 46 | OpenAI Responses buffered, streaming (`stream*.json`), and `guardrails.json` + cross-dialect snaps |
| `response/vertex-gemini` | 11 | 22 | Gemini `generateContent` buffered, streaming (`stream_*.json`), and `guardrails.json` + cross-dialect snaps |

Skipped upstream directories and snapshots:

- Dialects and APIs outside `router`'s scope: Bedrock (`bedrock*`), Cohere,
  Copilot, SystemOne, Vertex Anthropic/Embeddings/Rerank, embeddings, rerank,
  policies, decisions, and `detect` format-detection fixtures.
- Same-dialect passthrough, `get-messages*`, `guardrails`, and
  `stopped-streaming` snapshots.

## Running and Updating Expectations

`internal/protocol/agentgateway_corpus_test.go` exercises every vendored
fixture against `router`'s request decoders/encoders, buffered response
translators, and streaming translators under both strict and lossy policies,
comparing outcomes against [expectations.json](expectations.json).

To regenerate `expectations.json` after intentional behavior changes:

```bash
go test ./internal/protocol -run TestAgentgatewayCorpus -update
```
