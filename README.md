# RUET Night Watch Hackathon

Backend service for the RUET CSE Fest 2K27 Byte City AI Hackathon (Mission 01: Night Watch).

This is a single-binary Go HTTP API that handles simulated banking nights under `session_id` isolation. Each night has out-of-order and duplicate event deliveries, concurrent requests on shared accounts, and fraud rules written in plain English that can change mid-night on `RULES_UPDATE`.

## How it works

1. Requests hit `POST /decide` and go through strict schema validation first (`internal/validate`). Any `400` error (`MALFORMED_JSON`, `UNKNOWN_TYPE`, `MISSING_FIELD`, `INVALID_FIELD`, `UNKNOWN_SESSION`, `UNKNOWN_ACCOUNT`) returns immediately without mutating state or taking up the event's `seq` slot.
2. Each `session_id` has its own ordered turn tracker (`internal/session`). Out-of-order events wait up to `config.gap_timeout_ms` (1500 ms) for missing earlier sequence numbers before skipping the gap. Late events for skipped slots get `409 STALE_SEQ`, conflicting payloads on an existing `seq` get `409 PAYLOAD_MISMATCH`, and duplicates (including differing `received_at`) replay the original stored response.
3. On `SESSION_START` and `RULES_UPDATE`, the rule compiler (`internal/compiler`) checks an exact-text in-memory cache first, then a deterministic parser for standard wording, and falls back to the Gemini Interactions API (`internal/llm`) with in-flight deduplication, parallel chunking, and round-robin / failover across configured keys (`GEMINI_API_KEYS` or `GEMINI_API_KEY`). Uncompilable rulesets return `422 COMPILATION_FAILED` and consume their `seq` turn.
4. Valid money events run through the 7-step pipeline (`internal/engine`, `internal/rules`, `internal/features`): credit money-in immediately (even on frozen accounts), reject frozen or underfunded accounts, evaluate enabled rules sorted by `(priority ASC, id ASC)`, pick the strictest matched decision (`DECLINE > HOLD > APPROVE`) with `reason_codes` from winning-decision rules, enforce Dhaka-hour `hold_capacity_per_hour`, freeze accounts when triggered, and update balances/holds/internal transfers. `ANALYST_VERDICT` resolves open holds and tracks `confirmed_fraud` payees.

## Endpoints

- `GET /health`: returns `200 {"status":"ok"}`.
- `GET /health/llm`: probes each configured API key against each configured Gemini model and returns masked per-pair results.
- `POST /decide`: main event decision endpoint.

## Project layout

- `cmd/server`: HTTP server entrypoint reading `PORT` (defaults to `8080`) with graceful shutdown.
- `cmd/verify`: black-box verification CLI covering `/health`, `/health/llm`, Night 0 replay (with the `[4, 3]` out-of-order wave), 30-goroutine concurrency bursts, `gap_timeout_ms` + `STALE_SEQ`, duplicate replay after `RULES_UPDATE`, `400` vs `422` sequence handling, and live LLM compilation tests.
- `internal/model`: event, config, response, and error types.
- `internal/validate`: `json.Decoder` (`UseNumber()`) request parsing and `400` validation.
- `internal/session`: per-session locking, out-of-order holdback, and idempotency store.
- `internal/compiler`: rule text cache, deterministic parser, singleflight, and Gemini fallback.
- `internal/llm`: Gemini Interactions REST client (`v1beta/interactions`) with multi-key round-robin and `429`/`5xx` failover.
- `internal/rules`: AST condition evaluator with strict JSON typing and Unicode NFC `contains_any`.
- `internal/features`: built-in facts, `event.*` lookups, and all `f.*` history window features.
- `internal/engine`: 7-step bank ledger and decision pipeline.
- `rulebook/`: problem statement, rule language spec, Night 0 trace, and official rulebook.

## Tech stack

- Go `1.26.0` (standard library `net/http`, `encoding/json`, `sync`, `time`, `math/big`, `testing`)
- `golang.org/x/text` (`v0.45.0`, `unicode/norm` for NFC normalization)
- Gemini Interactions API (`v1beta/interactions`) using `gemini-3.5-flash-lite` (primary) and `gemini-3.1-flash-lite` (fallback)
- Docker (`golang:1.26-alpine` multi-stage build onto `alpine:3.21`), deployed on Render
- `cron-job.org` for external `/health` keepalive pings

## Setup and running locally

Requires Go `1.26+` and a Google AI Studio Gemini API key.

Environment variables:

- `PORT`: listen port (default `8080`, set automatically by Render)
- `GEMINI_API_KEY`: single Gemini API key (used if `GEMINI_API_KEYS` is not set)
- `GEMINI_API_KEYS`: comma-separated list of Gemini API keys for round-robin and `429`/`5xx` failover
- `GEMINI_MODEL`: primary model override (default `gemini-3.5-flash-lite`)
- `GEMINI_FALLBACK_MODEL`: fallback model override (default `gemini-3.1-flash-lite`)
- `GEMINI_MODELS`: optional comma-separated list of models for `/health/llm`
- `GEMINI_INTERACTIONS_URL`: optional endpoint override (default `https://generativelanguage.googleapis.com/v1beta/interactions`)

Run the server:

```bash
export GEMINI_API_KEY="your-api-key"
go run ./cmd/server
```

If no API key is set, standard §1.7 rule templates still compile deterministically, and rules that need the LLM fallback return `422 COMPILATION_FAILED`.

## Tests and verification

Run unit and integration tests with the race detector:

```bash
go vet ./...
go test -race ./...
```

Run the black-box verifier against a running local or deployed server:

```bash
go run ./cmd/verify -base-url http://localhost:8080
go run ./cmd/verify -base-url https://ruet-nightwatch.onrender.com
```

Build and run with Docker:

```bash
docker build -t nightwatch .
docker run --rm -p 8080:8080 -e GEMINI_API_KEY="your-api-key" nightwatch
```

## AI tools and credits

- **AI coding assistant:** Google Antigravity was used during development for implementation, debugging, code review, and writing tests.
- **AI models / API:** Google Gemini Interactions API (`gemini-3.5-flash-lite` and `gemini-3.1-flash-lite`).
- **Open-source & infrastructure:** Go standard library, `golang.org/x/text`, Docker, Alpine Linux, GitHub Actions, Render, and `cron-job.org`.
- **Hackathon problem:** RUET CSE Fest 2K27 Byte City AI Hackathon (Department of CSE, RUET, presented by Pubali Bank PLC).
