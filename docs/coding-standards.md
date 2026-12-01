# Graft Coding Standards & Implementation Guide

| Field | Value |
| :--- | :--- |
| **Scope** | Go Control Plane, Workers, Sandbox, Agent Runtime & CLIs (`cmd/`, `internal/`) |
| **Status** | `Active (Living Document — Phase 1+)` |
| **Related Docs** | [Documentation Hub](./README.md), [RFC-001: Architecture](./architecture.md), [Requirements](./requirements.md), [Threat Model](./threat-model.md) |

> [!NOTE]
> Formatting and mechanical lint rules are enforced automatically by [.golangci.yml](../.golangci.yml) and [lefthook.yml](../lefthook.yml). This guide documents the **architectural, security, and testing conventions** that linters cannot enforce on their own, grounded in patterns established during implementation.

---

## 1. Package Layout, Dependencies & Boundaries

- **Stdlib first:** Prefer the Go standard library before adding third-party modules to [go.mod](../go.mod). Every dependency increases supply-chain surface and binary size (`NFR-10`: `CGO_ENABLED=0` binaries must stay `<= 35 MiB`).
- **Incremental packages:** Introduce packages under `internal/` only when implementing their owning issue—avoid empty placeholder directories.
- **Cohesive configuration sub-structs:** Pass focused sub-structs from `internal/config` (`RedisConfig`, `GitHubAppConfig`, `LLMConfig`, `SandboxConfig`) into component constructors instead of passing the entire `WorkerConfig` or long positional parameter lists.
- **Consumer-defined interfaces:** Define small, focused interfaces at the consumer boundary (e.g., `SandboxManager`, `TokenManager`, `ASTIndexer`, `LLMClient`) so unit tests run deterministically without live Docker, PostgreSQL, Redis, or external APIs.
- **Non-negotiable stack boundaries:**
  - Use the Go Docker Engine SDK (`github.com/moby/moby/client`) exclusively—never shell out to the `docker` CLI via `exec.Command` ([ADR-002](./adr/002-docker-sdk-sandbox.md)).
  - Use `sqlc` + `pgx` exclusively—never introduce an ORM ([ADR-001](./adr/001-go-control-plane.md)).

---

## 2. Secret Hygiene & Fail-Closed Design (`T-03`)

- **Self-redacting types:** Wrap sensitive strings in dedicated types (`config.Secret`, `config.DSN`) implementing `fmt.Stringer`, `fmt.GoStringer`, `slog.LogValuer`, and `encoding.TextMarshaler` so secrets never leak via `%v`, `%+v`, `%#v`, `slog`, or `json.Marshal`.
- **Fail closed on malformed input:** Redaction helpers and security validators must fail closed (`[REDACTED]` or explicit rejection) whenever parsing fails—never fall back to emitting raw input.
  - Example: parse URL query strings with `url.ParseQuery(u.RawQuery)` (checking the error) instead of `u.Query()`, which silently discards parse errors; reject opaque URLs (`u.Opaque != ""`) in DSN redaction.
- **Never echo sensitive values in errors:** Do not return raw `*url.Error` values or interpolate raw DSNs, URLs, or connection strings into startup/validation error messages—an accidental `https://user:secret@host:badport` or `redis://:secret@host:6379` must never print the secret to stderr.
- **Zero-boilerplate struct redaction:** Implement `LogValue() slog.Value` on config structs for structured logging, and avoid hand-maintained multi-field `fmt.Sprintf` `String()` methods; use `type plain MyConfig; return fmt.Sprintf("%+v", plain(c))` so newly added fields are formatted and redacted automatically.
- **Strict credential boundaries:** Never persist Installation Access Tokens in Redis, PostgreSQL, `.git/config`, or container environment variables ([ADR-005](./adr/005-github-app-token-manager.md), [Threat Model](./threat-model.md)).

---

## 3. Fail-Fast Validation, Bounds & CLI Discipline

- **12-Factor environment loading:** Keep `internal/config` pure (no `.env` disk I/O, no `os.Setenv` mutation) with an injectable `LookupFunc` matching `os.LookupEnv`.
- **Aggregate validation errors:** Collect all configuration validation errors with `errors.Join` so operators see every misconfiguration in a single startup attempt. Use small unexported helpers (e.g., `envLoader` — Go's *"Errors are values"* pattern) when repeating lookup + error accumulation improves clarity.
- **Guard numeric & duration conversions:**
  - Validate `sec <= math.MaxInt64/int64(time.Second)` before multiplying `time.Duration(sec) * time.Second`.
  - Reject `math.IsNaN` and `math.IsInf` on parsed `float64` values (Go's `strconv.ParseFloat` accepts `"NaN"` and `"Inf"` without error) and enforce safe upper bounds before converting to `int64` (`NanoCPUs`, memory bytes).
- **Validate network addresses precisely:**
  - Listeners (`GRAFT_HTTP_ADDR`): validate with `net.SplitHostPort`, allowing empty host (`:8080`) and ephemeral port `0` (`:0`, range `0..65535`).
  - Client endpoints (`REDIS_ADDR`, `DATABASE_URL`, `LLM_BASE_URL`): require non-empty host (`u.Hostname() != ""`), explicit port range `1..65535`, reject embedded credentials in HTTP URLs (`u.User != nil`), and reject URL schemes or `@` userinfo in `host:port` settings.
- **Consistent CLI entrypoints (`cmd/`):**
  - Keep `-version` and `-h`/`--help` working with zero environment variables required (`flag.ErrHelp` prints usage to `stdout` and exits `0`).
  - Reject unexpected positional arguments (`fs.NArg() > 0`) explicitly.
  - Default `stdout == nil` to `io.Discard` in testable `run(...)` helpers.

---

## 4. Error Handling & Context Propagation

- **Wrap errors with context:** Use `fmt.Errorf("action: %w", err)` (enforced by `errorlint`). Never ignore returned errors silently and never call `panic` in normal runtime paths.
- **Propagate `context.Context` first:** Accept `ctx context.Context` as the first parameter for all HTTP, PostgreSQL, Redis, Docker SDK, Git, and LLM operations, and enforce `context.WithTimeout` deadlines at every external boundary.
- **Clean up with independent contexts:** When a timeout or cancellation fires during sandbox execution, perform forced teardown (`ContainerRemove(Force: true, RemoveVolumes: true)`) using a fresh bounded cleanup context ([ADR-002](./adr/002-docker-sdk-sandbox.md)).

---

## 5. Testing & Verification Standards

- **Table-driven & parallel by default:** Write table-driven unit tests with `t.Parallel()` and injected dependencies (`LookupFunc`, mock clock, stub transports) rather than mutating process-global state.
- **Assert specific errors & non-leakage:**
  - Every `wantErr: true` test case must assert a meaningful error substring (`wantErrSubstr`) or `errors.Is` target so unrelated failures cannot pass the test.
  - Every security/config test covering credentials must assert that raw secrets do not appear in `String()`, `%v`, `%+v`, `%#v`, `slog` JSON/Text, `json.Marshal`, or returned error strings.
- **Isolate integration tests:** Gate tests requiring live Docker, PostgreSQL, Redis, or Ollama behind `testing.Short()` skips or `//go:build integration`.
- **Mandatory pre-PR verification:** Run all checks after the final edit before opening or updating a PR:
  - `gofmt -l cmd internal` (must be empty)
  - `CGO_ENABLED=0 go build ./cmd/...` (static build + `< 35 MiB` budget in CI)
  - `go test -short -race ./...` (requires `CGO_ENABLED=1` + `gcc`; verified in CI `ubuntu-latest` when local Windows lacks `gcc`)
  - `golangci-lint run ./...` (`0 issues`)

---

## 6. Pre-PR Self-Review Checklist

Before opening a Pull Request, verify:

1. **No secret or error leaks:** Do any logs, `fmt` formats (`%#v`), JSON outputs, or error messages expose credentials, tokens, or raw DSNs/URLs?
2. **Fail-closed parsing:** What happens on malformed query strings, opaque URLs, invalid ports, `NaN`/`Inf`, negative numbers, or `int64`/`time.Duration` overflows?
3. **Minimal blast radius:** Are config structs, permissions, and interfaces scoped strictly to what each binary/component needs?
4. **CLI & flag hygiene:** Do `-version`, `-h`/`--help`, unknown flags, positional args, and canceled contexts behave deterministically?
5. **Exact error assertions:** Do all error test cases assert specific error reasons (`wantErrSubstr` / `errors.Is`) rather than `err != nil` alone?
6. **Clean Git & hooks:** Conventional Commit messages, no untracked binaries or `.env` files, and all `lefthook` + CI gates green without `--no-verify`.
