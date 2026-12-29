# Graft

> **AI Agent Orchestrator for GitHub in Isolated Docker Sandboxes**

**Status:** Phase 2 Complete (`v0.2.0`, Go `1.27`) — End-to-End Autonomous Worker Pipeline Implemented: Control Plane, Isolated Docker Sandbox, Pure-Go Tree-sitter AST, MCP Guardrails, Dual-Transport `LLMClient` & Agent Loop (Ready for Phase 3: SSE Telemetry & Dashboard)

## Overview

**Graft** is a distributed platform written in Go that automates issue-to-Pull-Request code patching from GitHub events (such as applying a `graft-fix` label to an issue or responding to CI failures).

Rather than running LLM-generated code directly on the host or treating agents as opaque black boxes, Graft executes every task inside an ephemeral container provisioned via the Docker Engine API—with strict network, CPU, memory, and PID isolation—validating candidate patches against local unit tests before opening a verified Pull Request.

## Core Capabilities

- **Idempotent Webhook Ingestion *(Phase 1 — Implemented)*:** Verifies GitHub App webhooks via `HMAC-SHA256`, rejects external-fork `workflow_run` triggers, and deduplicates deliveries by `X-GitHub-Delivery` in PostgreSQL.
- **Deterministic Job State Machine & Reaper *(Phase 1 — Implemented)*:** Persists job state transitions and step-by-step audit trails in PostgreSQL (`sqlc` + `pgx`), decoupled from worker execution via Redis Streams (`graft:jobs`) with stale-heartbeat reaping.
- **In-Memory GitHub App Auth & Host Git Isolation *(Phase 1 — Implemented)*:** Mints short-lived installation tokens via an in-memory `singleflight` `TokenManager`, keeps `.git/` physically separated on the worker host with hardened Git flags and ephemeral auth headers, and pre-scans diffs against symlink mode `120000` and path traversal.
- **Isolated Sandbox Execution *(Phase 1 — Implemented)*:** Manages ephemeral containers directly through the Go Moby Docker Engine SDK (`NetworkMode: "none"`, cgroups v2 CPU/RAM/PID limits, zero-secret `Config.Env`, OS-aware Linux bind-mount / Windows `CopyToContainer` transports, and forced teardown on timeout).
- **AST-Guided Agent Runtime & MCP *(Phase 2 — Implemented)*:** Indexes repository structure (`Go`, `TypeScript`/`TSX`, `Python`) with pure-Go Tree-sitter (`gotreesitter`) to build token-budgeted repository maps and exposes `read_file`, `list_symbols`, `search_replace`, and `create_file` over an in-process Model Context Protocol (MCP) JSON-RPC server with deterministic path, symlink, and diff guardrails.
- **Provider-Agnostic LLM Client *(Phase 2 — Implemented)*:** Uses a unified Go `LLMClient` interface supporting cloud OpenAI-compatible `v1/chat/completions` APIs and local Ollama (`/api/chat` with explicit `options.num_ctx`, `/api/ps` preflight and `prompt_eval_count` truncation auditing, and `content` JSON fallback with control-char sanitization).
- **Autonomous Worker Loop & PR Creation *(Phase 2 — Implemented)*:** Executes the full `cmd/graft-worker` lifecycle—heartbeat renewal, AST analysis, bounded `search_replace` and offline sandbox testing, post-test diff re-validation (`<= 1 MiB`, no symlink mode `120000`), redacted failure diagnostics, host-side branch push, and GitHub Pull Request creation.
- **Real-Time Telemetry & Dashboard *(Phase 3 — Next)*:** Streams redacted sandbox and LLM logs via Redis Pub/Sub (`graft:telemetry`) and Server-Sent Events (SSE) to a React dashboard.
- **Evaluation Harness *(Phase 4 — Planned)*:** Benchmarks `Pass@1`, latency, and token usage on a curated mini SWE-bench suite.

## Tech Stack

| Layer | Technology | Role |
| :--- | :--- | :--- |
| Control Plane & Workers | Go (`chi`), Redis Streams | HTTP webhook ingestion, job orchestration, worker execution |
| Persistence | PostgreSQL (`sqlc`) | Job state machine, audit trail (JSONB), repository settings |
| Sandbox Runtime | Docker Engine API (Go SDK) | Ephemeral isolated containers, resource & network limits |
| Code Intelligence | Tree-sitter (Pure Go — `gotreesitter`), MCP | AST repository mapping and structured agent tool calling |
| LLM Integration | Go `LLMClient` (Cloud `v1/chat/completions` & Ollama `/api/chat`) | Autonomous reasoning and patch generation loop |
| Real-Time UI | Go SSE Gateway, React + TypeScript + Tailwind | Live console logs, job status, and `git diff` viewer |

## Repository Layout & Package Conventions

Packages under `internal/` are introduced incrementally as each Phase 1–3 issue is implemented (avoiding empty placeholder packages):

```text
cmd/
  graft-api/        # Control Plane HTTP API, webhook ingestion & stale-job reaper (Phase 1 — Implemented)
  graft-worker/     # End-to-end job consumer, sandbox runner & autonomous agent worker (Phase 2 — Implemented)
internal/
  buildinfo/        # Compile-time version metadata (-ldflags) (Phase 1 — Implemented)
  config/           # Environment configuration loader & validation (Phase 1 — Implemented)
  store/            # PostgreSQL schema, embedded migrations & sqlc queries (Phase 1 — Implemented)
  queue/            # Redis Streams (graft:jobs) & Pub/Sub (graft:telemetry) (Phase 1 — Implemented)
  githubauth/       # In-memory GitHub App TokenManager w/ singleflight (Phase 1 — Implemented)
  webhook/          # HMAC-SHA256 verification, deduplication & fork guard (Phase 1 — Implemented)
  hostgit/          # Hardened host-side Git workspace manager & diff pre-scanner (Phase 1 — Implemented)
  sandbox/          # Direct Moby Docker SDK SandboxManager & workspace transports (Phase 1 — Implemented)
  ast/              # Pure-Go gotreesitter ASTIndexer & token-budgeted Repo Map scoper (Phase 2 — Implemented)
  mcp/              # In-process MCP JSON-RPC tools, path/diff guardrails & search_replace (Phase 2 — Implemented)
  llm/              # Dual-transport LLMClient (OpenAI v1 & Ollama /api/chat) & JSON sanitizer (Phase 2 — Implemented)
  agent/            # Worker agent loop, post-test diff validator & GitHub PR opener (Phase 2 — Implemented)
  telemetry/        # Log truncation, secret redaction & SSE gateway (Phase 3 — Planned)
web/                # React + TypeScript + Tailwind CSS dashboard (Phase 3 — Planned)
docs/               # Architecture RFC, Spikes, ADRs, Requirements, Threat Model & Standards
```

### Local Development Quickstart

Requires **Go `1.27+`** and a local **Docker Engine** (for Compose services and sandbox integration tests):

```bash
cp .env.example .env
docker compose up -d
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" ./cmd/...
go test -short ./...
golangci-lint run ./...
```

## Documentation Map

Start with the [Documentation Hub](./docs/README.md) for the full pre-implementation workflow, or jump directly to a specific artifact:

| Document | Purpose | Status |
| :--- | :--- | :--- |
| [Documentation Hub](./docs/README.md) | Engineering workflow, index of all docs, and maintenance rules | Active |
| [Architecture RFC-001](./docs/architecture.md) | Problem statement, scope, high-level topology, state machine, sequence diagram, and spike inputs | `Accepted (Phase 0 Baseline)` |
| [Technical Spikes](./docs/spikes/README.md) | Timeboxed PoCs to de-risk open design questions before coding | `3 Completed, 0 Pending` |
| [Spike Learnings](./docs/spikes/learnings.md) | Consolidated empirical findings and platform notes across spikes | `Completed (3/3 Spikes Completed)` |
| [Architecture Decision Records (ADRs)](./docs/adr/README.md) | Key technical choices and trade-offs | `5 Accepted, 0 Proposed` |
| [Requirements](./docs/requirements.md) | Functional and non-functional requirements (frozen post-spikes) | `Frozen (Phase 0 Baseline)` |
| [Threat Model](./docs/threat-model.md) | Trust boundaries, attack vectors, guardrails, and test verification | `Accepted (Phase 0 Verified)` |
| [Coding Standards](./docs/coding-standards.md) | Go implementation patterns, fail-closed security rules, testing standards, and pre-PR checklist | `Active (Living Document)` |
| [Benchmarks](./docs/benchmarks.md) | Mini SWE-bench metrics, harness setup, and local vs. cloud comparison | `Template (Pending Evidence)` |

## High-Level Roadmap

1. **Phase 0 — Architecture & Technical Spikes (Completed):** [Spikes 001–003](./docs/spikes/README.md), [Spike Learnings](./docs/spikes/learnings.md), [ADRs 001–005](./docs/adr/README.md), [Threat Model](./docs/threat-model.md), and [Requirements](./docs/requirements.md) frozen.
2. **Phase 1 — Control Plane & Sandbox Core (Completed — `v0.1.0`):** GitHub webhook ingestion, PostgreSQL schema (`sqlc`), Redis Streams queue & stale-job reaper, in-memory GitHub App `TokenManager`, hardened host-side Git workspace manager (`internal/hostgit`), and direct Docker Engine SDK `SandboxManager` (`internal/sandbox`).
3. **Phase 2 — Agent Runtime, Tree-sitter & MCP (Completed — `v0.2.0`):** Pure-Go `gotreesitter` AST repository indexer and token-budgeted Repo Map (`internal/ast`), in-process MCP JSON-RPC tool server with path/symlink/diff guardrails and `search_replace` engine (`internal/mcp`), dual-transport `LLMClient` with truncation audit and JSON sanitizer (`internal/llm`), and end-to-end `cmd/graft-worker` autonomous agent loop with post-test diff re-validation and GitHub PR creation (`internal/agent`).
4. **Phase 3 — SSE Telemetry & Dashboard (Next):** Add Redis Pub/Sub log streaming, SSE gateway, and the React/Tailwind live job & diff UI.
5. **Phase 4 — Mini SWE-bench Evaluation:** Run controlled evaluations across local Ollama and cloud models and record findings in [Benchmarks](./docs/benchmarks.md).
