# Verification and release archives

This document covers local verification commands, publishing a release, and development release archive builds.

## Local checks

Run these commands from the repository root to build the Go binary, run static checks, and execute Go tests:

```bash
go build -o /tmp/routerd ./cmd/routerd
go vet ./... && gofmt -l internal cmd
go test -count=1 ./...
go test -race -count=1 ./...
```

Each command verifies a specific stage:

| Command | Verification target |
| --- | --- |
| `go build -o /tmp/routerd ./cmd/routerd` | Builds the Go binary at `/tmp/routerd`. |
| `go vet ./... && gofmt -l internal cmd` | Runs static analysis and checks formatting. The `gofmt -l` output must be empty. |
| `go test -count=1 ./...` | Runs unit tests and fake-upstream tests without test caching. |
| `go test -race -count=1 ./...` | Runs concurrency checks under the Go race detector. |
## Go verification

Regression tests in the root package cover marked Chat request shapes and null boundaries, surrogate-preserving system-message merges, and streamed canonical session hashing. An independent compatibility runtime review found no reachable issues, and its regression tests pass under race detection.

The suite covers native and translated protocol contracts, the static registry, session affinity, response and event IR, and legacy provider headers and aliases. It also verifies catalog routing, llama.cpp discovery, diagnostics, explicit route dialect overrides, and canonical capability listings and overrides. An independent route override review found no implementation issues, and its adversarial regression tests pass with race detection. Fixes and regression tests address all operational read-path review findings.

Commits `223d3a9` and `ff183b2` integrate and route the final 30 Anthropic and Gemini contracts. Commit `5a5c975` corrects the codecs, and commits `2e8f5e3`, `968143b`, and `cdbfdd3` add the contracts. Reviewed coverage includes pre-commit HTTP 502 and 504 errors, flush-failure cancellation, immediate stream termination with slot recovery, post-commit failure framing, model-text framing guards, and validated Responses `tools` and `tool_choice` echoes.

The suite also verifies these translation and state rules:

- The router supports empty annotation arrays.
- Scalar reasoning-token accounting maps Responses `reasoning_tokens` to Gemini `thoughtsTokenCount`. The reverse direction from Gemini to Responses rejects nonzero thought counts and tool use on strict routes.
- Translation from Responses to Chat carries the reasoning-token scalar. Translation from Responses to Anthropic rejects nonzero reasoning usage.
- Cache accounting for the Anthropic and Gemini pair runs once without inventing a Gemini write bucket, matching the reviewed bridge scope.
- Fixture corrections preserve text-before-tool order and ingress-dialect response shapes. Omitting a new optional zero-usage field is not a bug.
- Translated stateful requests retain `unsupported_responses_state`.
- The suite checks exact tool-result content preservation across the reviewed bridges.

Tool-result regression tests pin exact content preservation, which covers empty strings and Unicode strings. The tests reject duplicated tool-result content.

### External translation corpus (`agentgateway`)

`internal/protocol/agentgateway_corpus_test.go` runs a selected, unmodified subset of Apache-2.0 fixtures and cross-dialect snapshots vendored from `agentgateway` (`internal/protocol/testdata/agentgateway/`) across all four router dialects (OpenAI Chat, OpenAI Responses, Anthropic Messages, Gemini) plus Anthropic `count_tokens`. Every request, buffered response, and SSE stream fixture is exercised under both strict and lossy policies (541 translation pairs total) and semantically compared against upstream snapshots where applicable, checked against `internal/protocol/testdata/agentgateway/expectations.json`. Regenerate expectations after intentional behavior changes with:

```bash
go test ./internal/protocol -run TestAgentgatewayCorpus -update
```

## Toolchain notes

The router root module and CLIProxyAPI v8 SDK dependency require Go 1.27.4 or later. Building the `opencode-go-cliproxyapi` shared library and loading dynamic plugins in embedded mode require CGO (`CGO_ENABLED=1`). Native release archives built with `go run ./cmd/release build` default to `CGO_ENABLED=1` for the host target so embedded CLIProxyAPI plugins work out of the box; pass `--no-cgo` if you need static cross-compilation without a C cross-compiler.

## Publish a release

Push a version tag on a commit that is already on `main`:

```bash
git tag v0.2.0
git push origin v0.2.0
```

The [release workflow](../.github/workflows/release.yml) then runs the full test workflow on that commit, which also builds, starts, and installs an archive on a native runner for each target. If everything passes, it publishes a GitHub release with the four archives, `SHA256SUMS`, and the commit subjects since the previous release. [install.sh](../install.sh) picks it up at once.

A tag with a suffix, such as `v0.2.0-rc.1`, becomes a prerelease. The install script skips it unless `ROUTER_VERSION` names it.

The archive check fails when a binary needs a newer glibc or macOS than promised. The limits are in [platform.go](../cmd/release/platform.go).

## Development release archives

Build development archives separately from deployment:

```bash
go run ./cmd/release build --version 0.1.0-dev --out dist/0.1.0-dev
go run ./cmd/release check --version 0.1.0-dev dist/0.1.0-dev/routerd-0.1.0-dev-linux-amd64.tar.gz
```

The release tool uses cached dependencies only. By default it builds a CGO-enabled archive for the host OS/architecture, along with `SHA256SUMS` and a source and toolchain manifest. Pass `--no-cgo` to cross-compile all Linux and macOS targets (`amd64` and `arm64`) without CGO, or pass `--target OS/ARCH` to select specific targets. Use a separate output directory for each version and target set. The tool rejects mixed outputs instead of leaving stale archives behind.

Run `go run ./cmd/release check` with the archive that matches your host platform. The smoke checker extracts and executes the packaged binary with an isolated `HOME` and `XDG` environment and a dummy configuration. Repeated builds produce identical archive bytes. CI runs this check natively on every target. Windows is outside the current Unix-cache platform contract.

See [installation and rollback](../RELEASE.md) for deployment and rollback instructions.
