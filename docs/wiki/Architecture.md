# Architecture

Fragua is a **local-first, fail-closed AI coding factory**. All orchestration, state storage, file editing, command execution, and test runs happen on the operator's host machine, using external model APIs only through a guarded, replaceable provider contract.

---

## End-to-End Execution Pipeline

```mermaid
flowchart TD
    A["CLI / Loopback HTTP API (cmd/fragua, internal/api)"] --> B["Durable State & Leases (internal/state)"]
    B --> C["Human Plan Approval Gate (SHA-256 bound)"]
    C --> D["Bounded Local Worker (internal/worker, concurrency=1)"]
    D --> E["Guarded Model Client (internal/model)"]
    E --> F["External Model API (e.g. internal/model/openai)"]
    D --> G["Ephemeral Lima/VZ Sandbox (internal/sandbox, infra/lima)"]
    G --> H["Controlled Local Tools (UID 2000, no network, /work only)"]
    H --> I["Validated Local Diff & Secret Scan (internal/publisher)"]
    I --> J["Human Publish Approval Gate (diff_sha + head_sha bound)"]
    J --> K["PR Publication -> Independent CI (GitHub Actions) -> Human Review"]
```

---

## Core Design Principles

| Principle | Implementation |
| --- | --- |
| **Local execution, explicit egress** | Code, commands, and tests run locally in Lima/VZ. Outbound model prompts pass through `internal/model`'s secret guard and cost ledger. |
| **Concurrency = 1** | Both `worker.Worker` (`ErrWorkerBusy`) and `sandbox.LimaRunner` (`ErrSandboxBusy`) plus durable file leases prevent overlapping runs on the same slot. |
| **Three independent status tracks** | Every task separates `ExecutionStatus`, `CIStatus`, and `AcceptanceStatus` so local completion is never conflated with CI pass or human acceptance. |
| **Fail-closed crash recovery** | Crashes or host suspension transition tasks to `interrupted` or `unknown`—never false `completed`—and block blind retries when uncertain operations exist. |
| **Human-only approvals** | `Plan` and `Publish` approvals require `actor_type=human`, bind to cryptographic digests, and cannot be minted by agents or workers. |
| **Independent external CI** | GitHub Actions validates pull requests independently of local worker runs; Fragua never auto-merges. |

---

## Task State Model (`internal/state`)

Every task maintains three orthogonal lifecycles:

### 1. `ExecutionStatus`
Tracks local orchestrator/worker lifecycle:
- `queued` → `planning` → `awaiting_plan_approval` → `running` → `completed` | `failed` | `interrupted` | `unknown` | `stopped`

### 2. `CIStatus`
Tracks external CI verification:
- `not_run` | `pending` | `passed` | `failed` | `error`

### 3. `AcceptanceStatus`
Tracks human review outcome:
- `pending` | `changes_requested` | `accepted` | `rejected`

### Durable Persistence Layout
`state.FileStore` writes atomically under `--state-dir` with strict identifier validation (`state.ValidateID` rejects path traversal, slashes, whitespace, control bytes, non-ASCII, and > 128 bytes):

- **Tasks**: per-project durable task JSON records with plan revisions, attempts, approvals, and SHAs (`base_sha`, `diff_sha`, `head_sha`)
- **Leases**: exclusive owner leases with heartbeat & TTL (`lease_token` is stripped from CLI inspection views)
- **Audit Events**: append-only audit log of task creation, budget configuration, plan recording, approvals, stops, and recovery actions

---

## Key Internal Contracts

### Model Provider (`internal/model`)
```go
type Provider interface {
    Name() string
    Complete(ctx context.Context, req Request) (Response, error)
}
```
- `GuardedClient` wraps any `Provider` to enforce:
  1. Request & tool-schema validation
  2. Outbound secret scanning (`ErrSecretDetected`) before any network call
  3. Token and USD budget accounting (`PricingTable`, `ErrBudgetExceeded`)
- Included implementations: `model.MockProvider` (offline TDD) and `internal/model/openai.Adapter` (zero-dependency HTTP Chat Completions).

### Sandbox Runner (`internal/sandbox`)
```go
type Runner interface {
    PrepareTask(ctx context.Context, req TaskPrepareRequest) (PreparedTask, error)
    Exec(ctx context.Context, req ExecRequest) (ExecResult, error)
    Stop(ctx context.Context) error
    Cleanup(ctx context.Context, taskID string) error
}
```
- `LimaRunner` drives `infra/lima/factoryctl` through an injectable `CommandExecutor`.
- Workspace transfer uses validated archive snapshots/diffs (`transfer.go`) with path-traversal, symlink, secret-filename, and size limits—**zero host directory mounts**.

### Bounded Worker (`internal/worker`)
`worker.Worker` runs the bounded model ↔ tool loop with fail-closed defaults (`DefaultRunBudget()`):

| Limit | Default |
| --- | --- |
| `MaxSteps` | `20` |
| `MaxWallTime` | `10m` |
| `MaxTotalTokens` | `200,000` |
| `MaxToolOutputBytes` | `64 KiB` |
| `LeaseTTL` | `60s` |

Allowed tools (`internal/worker/tools.go`): `list_files`, `read_file` (default max 512 KiB), `write_file` (default max 512 KiB), and `run_command` (default allowlist: `go`, `node`, `npm`, and read-only `git` subcommands).

### Recovery & Uncertain Operations (`internal/recovery`, `internal/publisher`)
Before side-effecting operations (such as publishing a PR), Fragua records durable intent. If a crash or timeout occurs mid-flight:
1. `recovery.Reconciler` inspects checkpoints, leases, and process liveness.
2. Tasks with stale heartbeats or missing processes transition fail-closed to `interrupted` or `unknown` rather than silently succeeding.
3. Unresolved `UncertainOperation` records block blind publish retries (`publisher.ErrPublishReconciliationRequired`) until a human reconciles remote state.

### Local Kill-Switch (`internal/control`)
`StopController.StopTask` persists a durable local stop latch, terminates local worker process trees and sandbox execution, and always reports `external_reverted=false`—local stop never mutates or reverts remote GitHub commits or PRs.

---

## Related Documentation

- [**Security Model**](./Security-Model.md) — Deep dive into threat boundaries and defenses
- [**Developer Guide**](./Developer-Guide.md) — How to navigate packages and extend contracts
- [**CLI & API Reference**](./CLI-and-API-Reference.md) — Exact flags and HTTP routes
- [Original Pilot Architecture Notes (ES)](../architecture.md) — Historical Phase 0 context
