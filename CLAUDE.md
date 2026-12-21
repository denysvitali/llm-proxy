# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Overview

`llm-proxy` is a self-hosted LLM gateway (Go 1.25, stdlib `net/http`, cobra/viper). Clients speak any of three APIs — Anthropic Messages (`/v1/messages`), OpenAI Chat Completions, OpenAI Responses — and every endpoint can reach every backend: the proxy carries a full 3×3 translation matrix (request, response, and SSE streaming, in both directions). README.md documents user-facing behavior (config fields, routing rules, backends) in depth; read it before changing anything user-visible.

## Commands

```bash
go build -o llm-proxy .              # package main is at repo root, NOT ./cmd
go test ./...                        # all tests
go test -race ./internal/server -run 'TestHandleMessages' -v   # single test
go vet ./...
test -z "$(gofmt -l .)"              # CI enforces gofmt
golangci-lint run                    # .golangci.yml: standard set + strict dupl, gocognit, nestif; CI builds it from source (Go-version lag)
```

Dashboard SPA (`web/`, React 19 + Mantine + Vite):

```bash
cd web && npm ci && npm run lint     # oxlint
../scripts/build-web.sh              # build SPA into internal/server/web/webdist
```

`webdist/` is committed and `go:embed`-ed into the binary (`internal/server/web.go`). **After any `web/` change, run `scripts/build-web.sh` and commit the rebuilt `webdist/`** — otherwise the binary serves stale UI. For quick iteration `npm run dev` (Vite proxy) needs no rebuild.

Running locally:

```bash
./llm-proxy serve --config <yaml>    # config defaults to ~/.config/llm-proxy/config.yaml
./llm-proxy keys create-user alice && ./llm-proxy keys create alice --name laptop
```

## Architecture

After authentication, `request_pipeline.go` validates each request and prepares a separate upstream request and reverse translation for each route. `internal/jsonscan` borrows immutable input bytes during validation, model rewriting and shape inspection. Messages counts tool errors only in the last turn.

- **`internal/backend/`** — the `Backend` interface (`backend.go`): `Name/Models/Supports/Send`. Providers register via `init()` into a registry; **`all/all.go` blank-imports every backend package** — adding a backend means writing the package plus one line there, plus `backends[].type` docs in README. Optional `ModelWireOverrider` lets a backend decide wire support per model (used by `opencode-go`). Subscription-backed providers use shared account managers and `TokenSource` for session credentials; device/OAuth sign-in polling (interval, `slow_down`, deadline, cancel) runs through `devicelogin.Loop`, while endpoints, login and usage APIs remain provider-specific.
- **`internal/translate/`** — pure, testable conversion functions between the three wire formats. No HTTP, no state; everything else calls these.
- **`internal/server/wire.go`** — translation definitions and wire selection: `translations` map keyed by `[inbound Kind, backend wire Kind]`, with diagonal = passthrough (model rewrite only). Wire preference order: native first, then OpenAI shapes before Anthropic. `exchange.go` runs the fallback chain. `exchange_result.go` records delivery and replay eligibility. `relay.go` and `relay_stream.go` deliver responses, using `internal/sse` for native framing and `client_dialect.go` for protocol-specific errors.
- **`internal/server/server.go`** — server assembly and HTTP route registration. `routing.go` owns model routing precedence: qualified `<backend>/<model>` IDs (split at first `/`, so nested upstream slugs work) > explicit `routes` > live backend catalogs > `default_route`. Unroutable → 404. `catalog.go` owns catalog caching and shares one refresh per backend, with stale-while-revalidate (bounded by `catalogMaxStaleness`) and independent waiter cancellation; multi-backend views use `catalogsFor` to look up in parallel; `retry_policy.go` resolves configured retry limits; `request_body.go` preserves native JSON bytes while rewriting the model.
- **Provider usage** (`grok_usage_cache.go`, `zcode_usage_cache.go`, `minimax_code_usage_cache.go`, `opendesign_usage.go`) — provider-specific fetching, freshness, and detached snapshots; API-key plans (Z.ai, MiniMax Token Plan, DeepSeek) share the generic `apiKeyUsageCache` and one route table in `api_key_usage.go`. The dashboard mirrors this: `web/src/components/catalog/providerUsage.tsx` is the single registry of usage cards. ZCode and MiniMax claims invalidate their caches after any in-flight reads finish. HTTP handlers and overview metadata use these same caches.
- **Fallbacks** — `retry.go` shares one body retry loop across all four delivery paths. `retry_tracker.go` owns phase metrics. Retry or fail over only before output. Report mid-stream breaks in-band. Transient connect-phase failures (500/502/503/504) are retried in place first; 4xx and 501 are relayed, not retried or failed over. Max 4 backends per request.
- **`internal/stats/`** — per backend+model metrics feeding `/stats`, `/api/overview`, Prometheus `/metrics`, and the recent request/failure feeds. `stats.Store` owns every storage mode (Prometheus-only, bucketed memory + JSON persistence, Redis/Valkey for HA with process-local fallback); `redis_codec.go` decodes stored fields into the same snapshots used in memory. No HTTP: `internal/server` keeps the per-attempt `tracker`/body `sniffer` (`attempt.go`, `sniff.go`) that hand finished `stats.Attempt`s to the store, the handlers (`stats_api.go`), and the live-update hub (`update.go`: WebSocket + SSE) fed via `stats.Options.Notify`.
- **`internal/config`** — viper loader; env vars use `LLM_PROXY_` prefix with dots→underscores.
- **`internal/tracing`** — OTel spans per request and per backend attempt; no-op without `OTEL_*` env.

Tests are table-driven with `httptest` fake upstreams — the translation matrix test (`server/translation_matrix_test.go`) exercises every client-API × wire-format pair and is the gate for any translation change.

## CI (`.github/workflows/`)

- `test.yml`: gofmt + `go vet` + `go test -race`; dashboard build, lint, data-flow tests, and committed-asset consistency.
- `lint.yml`: golangci-lint per `.golangci.yml` (standard linters + strict `dupl` at 48 tokens incl. tests, `gocognit` ≤ 40 and `nestif` < 8 for non-test code; extract helpers, table-drive, or dispatch per event instead of copy-paste or giant switches), installed from source — release binaries lag the module's Go version.
- `clients.yml` runs `scripts/e2e/agent_clients_e2e.sh --mock` with pinned CLIs on PRs and pushes, latest weekly and on demand.
- `e2e.yml`: builds the proxy, points real Claude Code and Codex at it, runs against live Venice/OpenRouter/OpenCode when secrets exist; skips gracefully otherwise. The running server reloads the key store every two seconds.
- `container.yml`: distroless image → `ghcr.io/denysvitali/llm-proxy`.

Commits follow conventional style (`feat(stats):`, `fix(translate):`, …) — match it.
