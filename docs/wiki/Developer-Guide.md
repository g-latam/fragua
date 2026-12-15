# Developer Guide

Everything a new contributor needs to navigate the Fragua codebase, run tests locally, follow project conventions, and add new capabilities safely.

---

## Quick Dev Setup

1. **Install Go 1.24+** (and optionally Node.js 24+ for synthetic benchmarks).
2. **Clone and run the full verification suite**:
   ```bash
   git clone https://github.com/g-latam/fragua.git
   cd fragua

   # Static analysis + race-enabled tests across all 13 Go packages
   go vet ./...
   go test -race -cover ./...

   # Shell syntax check for Lima sandbox controller
   bash -n infra/lima/factoryctl

   # Synthetic benchmark catalog & TypeScript repos (requires Node.js 24+)
   node --test benchmark/tasks/catalog.test.ts
   npm --prefix benchmark/repo-a test
   npm --prefix benchmark/repo-b test
   ```
3. All Go tests run **100% offline**—no OpenAI API key, no GitHub token, and no live Lima VM are required for unit, security, or resilience tests.

---

## Codebase Map

Fragua is structured as a small CLI entrypoint (`cmd/fragua`) backed by cohesive, zero-dependency packages under `internal/`:

| Package | Responsibility | Key Files |
| --- | --- | --- |
| `cmd/fragua` | CLI entrypoint, flag parsing, subcommands, JSON/human output | `main.go`, `commands.go` |
| `internal/state` | Atomic JSON `FileStore`, domain IDs, status tracks, exclusive leases, immutable plans, human approvals, audit log | `types.go`, `store.go`, `lease.go` |
| `internal/model` | Provider-agnostic `Provider` interface, `GuardedClient`, secret egress scanner, USD cost accounting, deterministic `MockProvider` | `contract.go`, `guard.go`, `accounting.go`, `mock.go` |
| `internal/model/openai` | Zero-dependency OpenAI Chat Completions HTTP adapter (`net/http`) | `adapter.go` |
| `internal/sandbox` | Static Lima manifest policy validator, credential allowlist, safe archive snapshot/diff transfer, `Runner` interface & `LimaRunner` | `policy.go`, `credentials.go`, `transfer.go`, `runner.go` |
| `internal/worker` | Bounded `concurrency=1` agent loop, step/token/wall-time budgets, allowlisted local tools (`list_files`, `read_file`, `write_file`, `run_command`), output secret redaction | `worker.go`, `budgets.go`, `tools.go` |
| `internal/publisher` | Diff generation, secret scanning on diffs/metadata, publish approval verification, GitHub PR publication | `diff.go`, `publisher.go`, `github.go` |
| `internal/recovery` | Durable execution checkpoints & fail-closed crash/suspension reconciler | `checkpoint.go`, `reconciler.go` |
| `internal/control` | Human review feedback controller & local kill-switch (`StopController`, process-tree termination) | `feedback.go`, `stop.go` |
| `internal/api` | Loopback-only HTTP server, Bearer auth middleware, DNS-rebinding & CSRF defenses | `server.go`, `security.go` |
| `internal/telemetry` | Execution/cost ledger collector and Markdown/JSON evaluation report renderer | `types.go`, `collector.go`, `report.go` |
| `internal/securitytest` | Offline adversarial & prompt-injection test suite using synthetic decoy secrets | `fixtures.go`, `prompt_injection_test.go` |
| `internal/resiliencetest` | Offline fault-injection tests for provider outages, budget limits, and duplicate-publish guards | `fixtures.go`, `resilience_test.go` |

---

## Core Engineering Conventions

### 1. Zero Third-Party Runtime Dependencies
`go.mod` intentionally contains **no external dependencies**. Before proposing any library, consider whether Go 1.24's standard library (`net/http`, `encoding/json`, `crypto/sha256`, `crypto/subtle`, `flag`, `testing`) already solves the problem cleanly.

### 2. Strict Test-Driven Development (TDD)
- Write a failing test before implementing production code.
- Always run tests with the race detector (`go test -race ./...`).
- Prefer **dependency injection over globals**:
  - Inject clocks (`func() time.Time` / `state.WithClock`) instead of calling `time.Now()` directly in logic under test.
  - Use `model.MockProvider` for deterministic multi-step agent loop tests.
  - Use `sandbox.CommandExecutor` fakes instead of invoking real `limactl` in unit tests.
  - Use `net/http/httptest` for HTTP adapters (`internal/model/openai`, `internal/publisher`, `internal/api`).

### 3. Fail-Closed Design & Typed Sentinel Errors
- Validate every untrusted input at package boundaries (`state.ValidateID`, `api.ValidateLoopbackAddr`, `sandbox.ValidateLimaManifestFile`, `model.Request.Validate`).
- Export typed sentinel errors (`var Err... = errors.New("<pkg>: ...")`) and assert them with `errors.Is(...)` in tests.
- **Never** log or embed raw secret values in error messages (see `internal/model/guard.go` and `internal/publisher/diff.go`).

### 4. Redaction & Synthetic Decoys
- Security tests must use clearly synthetic decoy tokens (see `internal/securitytest/fixtures.go`), never real credentials.
- Never commit `.env` files, personal host paths, or real API keys.

---

## Extension Recipes

### Recipe A: Adding a New Model Provider Adapter

Fragua decouples orchestration from LLM vendors through `internal/model.Provider`:

```go
type Provider interface {
    Name() string
    Complete(ctx context.Context, req Request) (Response, error)
}
```

To add a new provider (for example, Anthropic or Gemini):

1. Create `internal/model/<provider>/adapter.go` and `adapter_test.go`.
2. Implement `Name() string` and `Complete(ctx context.Context, req model.Request) (model.Response, error)` using Go's standard `net/http` client.
3. Call `req.Validate()` at the start of `Complete`.
4. Map provider HTTP/transport errors cleanly into Fragua's sentinel errors (`model.ErrRateLimited`, `model.ErrTimeout`, `model.ErrProviderUnavailable`, `model.ErrInvalidRequest`).
5. Wrap your adapter with `model.GuardedClient` so egress secret scanning and USD token accounting apply automatically—never bypass `GuardedClient`.
6. Write offline `httptest.NewServer` tests covering success, tool calls, rate limiting (`429`), server errors (`5xx`), malformed JSON, and context cancellation.

Reference implementation: [`internal/model/openai/adapter.go`](../../internal/model/openai/adapter.go).

---

### Recipe B: Adding a New CLI Subcommand

`cmd/fragua` structures the CLI around an injectable `cliApp` struct (`getenv`, `now`, `serveFn`, `sandboxRunner`, `processInspector`, `processTree`) so every subcommand is unit-testable without spawning subprocesses.

1. Register the subcommand in `cliApp.run` and `printUsage` in `cmd/fragua/main.go`.
2. Implement `run<Subcommand>(args []string, stdout, stderr io.Writer) int` in `cmd/fragua/commands.go`.
3. Use `newFlagSet(...)` and `parseFlags(...)` (which return exit code `2` on invalid flags or unexpected positional args, and `0` on `-h`/`--help`).
4. Support `--json` output via `writeJSONOutput` alongside concise human-readable output.
5. Add unit tests in `cmd/fragua/commands_test.go` covering happy path, `--json`, missing required flags (exit `2`), and error paths (exit `1`).

---

### Recipe C: Extending Worker Tools or Command Allowlists

Local tools exposed to the model are defined in `internal/worker/tools.go`:
- `list_files`
- `read_file`
- `write_file`
- `run_command`

The default command allowlist (`DefaultAllowedCommands()`) permits `go`, `node`, `npm`, and read-only `git` subcommands (`status`, `diff`, `log`, `show`, `rev-parse`, `ls-files`, `grep`) while explicitly blocking dangerous flags (`-c`, `-C`, `--git-dir`, `--ext-diff`, etc.).

If you modify tool execution:
1. Enforce workspace boundary containment (reject path traversal and symlinks escaping workspace root).
2. Respect `MaxReadBytes`, `MaxWriteBytes`, `MaxToolOutputBytes`, and `CommandTimeout`.
3. Keep `RedactSecrets` enabled so credentials and multi-line PEM blocks are scrubbed before returning tool output to the model.
4. Run both `go test -race ./internal/worker/...` and `go test -race ./internal/securitytest/...`.

---

### Recipe D: Running Security & Resilience Test Batteries

Run the dedicated adversarial and fault-injection suites whenever you touch sandbox, model, worker, recovery, or publisher code:

```bash
go test -v -race ./internal/securitytest/...
go test -v -race ./internal/resiliencetest/...
```

These verify prompt-injection resistance, secret exfiltration blocking, PEM redaction, provider failures, budget exhaustion, and duplicate PR publication guards.

---

## Pull Request Checklist

Before opening a pull request against `main`:

- [ ] Branch is focused on a single deliverable unit of work.
- [ ] New behavior is covered by deterministic offline tests (`go test -race -cover ./...`).
- [ ] `go vet ./...` reports zero issues.
- [ ] `bash -n infra/lima/factoryctl` passes (if touching `infra/lima/`).
- [ ] `node --test benchmark/tasks/catalog.test.ts` passes (if touching `benchmark/`).
- [ ] No secrets, tokens, or personal host paths were introduced.
- [ ] Relevant docs (`README.md`, `docs/wiki/*.md`) are updated to match any CLI, API, or contract changes.

## Next Steps

- Dive deeper into system contracts and state transitions in [**Architecture**](./Architecture.md).
- Review every security invariant you must preserve in [**Security Model**](./Security-Model.md).
- Read [CONTRIBUTING.md](../../CONTRIBUTING.md) for issue/PR guidelines.
