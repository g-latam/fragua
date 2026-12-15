# CLI & API Reference

Complete reference for the `fragua` CLI (`cmd/fragua`) and local loopback HTTP API (`internal/api`).

---

## CLI Conventions

- **Exit codes**:
  - `0`: Success (or `-h` / `--help`)
  - `1`: Runtime, validation, I/O, or check failure
  - `2`: Usage error (unknown command, missing required flags, unexpected positional arguments)
- **JSON output**: Most commands accept `--json` for deterministic machine-readable output (`report` uses `--format json|markdown`).

---

## CLI Commands

### `fragua version`
Prints the CLI version string (`fragua 0.1.0-phase0`).

---

### `fragua doctor`
Validates the Lima sandbox manifest security policy and checks that `factoryctl` is present and executable.

| Flag | Default | Description |
| --- | --- | --- |
| `--manifest` | `infra/lima/factory.yaml` | Path to Lima sandbox manifest |
| `--factoryctl` | `infra/lima/factoryctl` | Path to `factoryctl` executable |
| `--json` | `false` | Emit JSON output (`{ "ok": bool, "checks": [...] }`) |

---

### `fragua task create`
Creates a new durable task in `--state-dir`.

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--state-dir` | Yes | — | Path to durable state directory |
| `--project` | Yes | — | Project identifier (ASCII alphanumeric start; `[A-Za-z0-9._-]`, max 128 bytes) |
| `--id` | Yes | — | Task identifier |
| `--title` | Yes | — | Human-readable task title |
| `--description` | No | `""` | Optional detailed task description |
| `--budget-usd` | No | `0` | Optional non-negative USD budget recorded in audit log |
| `--actor` | No | `cli-operator` | Actor recorded on creation |
| `--json` | No | `false` | Emit JSON output |

---

### `fragua task list`
Lists tasks for one project or across all projects in `--state-dir`.

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--state-dir` | Yes | — | Path to durable state directory |
| `--project` | No | `""` | Filter to a single project (omit to list all projects) |
| `--json` | No | `false` | Emit JSON output |

---

### `fragua task show`
Displays full task state, active lease metadata (never exposing lease tokens), latest plan revision, approval validity flags, and unresolved uncertain operations.

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--state-dir` | Yes | — | Path to durable state directory |
| `--project` | Yes | — | Project identifier |
| `--id` | Yes | — | Task identifier |
| `--json` | No | `false` | Emit JSON output |

---

### `fragua plan record`
Records an immutable plan revision and computes its canonical `SHA-256` hash over summary + target files.

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--state-dir` | Yes | — | Path to durable state directory |
| `--project` | Yes | — | Project identifier |
| `--task` | Yes | — | Task identifier |
| `--summary` | Yes | — | Concise plan summary |
| `--files` | No | `""` | Comma-separated list of target file paths |
| `--actor` | No | `cli-operator` | Actor recording the plan revision |
| `--json` | No | `false` | Emit JSON output |

---

### `fragua approve plan`
Records a **human-only** approval bound to an exact plan version and `SHA-256` hash.

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--state-dir` | Yes | — | Path to durable state directory |
| `--project` | Yes | — | Project identifier |
| `--task` | Yes | — | Task identifier |
| `--version` | Yes | — | Exact plan revision version (`> 0`) |
| `--hash` | Yes | — | Exact `SHA-256` plan hash from `fragua plan record` |
| `--by` | Yes | — | Human operator identifier |
| `--note` | No | `""` | Optional approval note |
| `--json` | No | `false` | Emit JSON output |

---

### `fragua approve publish`
Records a **human-only** publish approval bound to the exact `diff_sha` and `head_sha` of the changes to be published.

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--state-dir` | Yes | — | Path to durable state directory |
| `--project` | Yes | — | Project identifier |
| `--task` | Yes | — | Task identifier |
| `--diff-sha` | Yes | — | Exact diff SHA digest |
| `--head-sha` | Yes | — | Exact head commit SHA |
| `--by` | Yes | — | Human operator identifier |
| `--note` | No | `""` | Optional approval note |
| `--json` | No | `false` | Emit JSON output |

---

### `fragua reconcile`
Runs fail-closed crash/suspension recovery for all tasks in a project.

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--state-dir` | Yes | — | Path to durable state directory |
| `--project` | Yes | — | Project identifier |
| `--stale-threshold` | No | `5m` | Heartbeat staleness duration (`> 0`) |
| `--json` | No | `false` | Emit JSON output |

---

### `fragua stop`
Triggers the local kill-switch for a task. Persists a local stop latch, halts local execution/sandbox processes, and **never** reverts remote GitHub commits or PRs (`external_reverted=false`).

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--state-dir` | Yes | — | Path to durable state directory |
| `--project` | Yes | — | Project identifier |
| `--task` | Yes | — | Task identifier |
| `--by` | Yes | — | Human operator identifier |
| `--reason` | Yes | — | Audit reason for stopping |
| `--json` | No | `false` | Emit JSON output |

---

### `fragua report`
Renders a telemetry evaluation report from a persisted JSON ledger snapshot.

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--ledger` | Yes | — | Path to persisted telemetry ledger JSON file |
| `--format` | No | `markdown` | Output format: `markdown` or `json` |

---

### `fragua serve`
Starts the hardened, loopback-only, Bearer-authenticated local HTTP API server.

| Flag | Required | Default | Description |
| --- | --- | --- | --- |
| `--state-dir` | Yes | — | Path to durable state directory |
| `--addr` | No | `127.0.0.1:8787` | Loopback-only listen address (`127.0.0.1:<port>`, `[::1]:<port>`, or `localhost:<port>`) |
| `--token-env` | No | `FRAGUA_API_TOKEN` | Env var holding the Bearer token (minimum 24 chars, no whitespace/control chars) |
| `--ledger` | No | `""` | Optional telemetry ledger JSON path to enrich task detail responses |

---

## Local HTTP API Reference (`internal/api`)

### Mandatory Security Requirements

Every request (including `/healthz`) is protected by `api.SecurityMiddleware`:

- **Bind address**: Strictly loopback (`127.0.0.1:<port>`, `[::1]:<port>`, `localhost:<port>`). Wildcards (`0.0.0.0`, `[::]`, `:8787`) and LAN IPs fail closed.
- **Authentication**: `Authorization: Bearer <token>` verified in constant time (minimum 24-character token).
- **Host allowlist**: `Host` header must be a valid loopback host (blocks DNS rebinding).
- **Cross-origin / CSRF**: Rejects non-loopback `Origin` and cross-site `Sec-Fetch-Site` headers; sets `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Cache-Control: no-store`, and no CORS headers.
- **Mutating requests (`POST`)**:
  - Must send `Content-Type: application/json` (max body `64 KiB` by default)
  - Must send `X-Fragua-Actor: <human-operator-id>`
  - Must send `"actor_type": "human"` in the JSON body (any non-human actor is rejected with `403` / `ErrSelfApprovalForbidden`).

### Endpoints

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/healthz` | Authenticated liveness check (`{"status":"ok"}`) |
| `GET` | `/api/v1/projects/{projectID}/tasks` | List all tasks for a project |
| `GET` | `/api/v1/projects/{projectID}/tasks/{taskID}` | Task details, approval validity flags, and optional telemetry |
| `GET` | `/api/v1/projects/{projectID}/events` | Audit events for a project |
| `GET` | `/api/v1/projects/{projectID}/tasks/{taskID}/approval-status` | Current plan version/hash, diff/head SHAs, and approval validity |
| `POST` | `/api/v1/projects/{projectID}/tasks/{taskID}/approvals/plan` | Submit human approval/rejection for a plan revision |
| `POST` | `/api/v1/projects/{projectID}/tasks/{taskID}/approvals/publish` | Submit human approval/rejection bound to `diff_sha` + `head_sha` |

### Example: Submitting a Plan Approval via `curl`

```bash
curl -sS -X POST \
  -H "Authorization: Bearer $FRAGUA_API_TOKEN" \
  -H "Content-Type: application/json" \
  -H "X-Fragua-Actor: alice" \
  -d '{
    "actor_type": "human",
    "plan_version": 1,
    "plan_hash": "<64-hex-sha256>",
    "decision": "approved",
    "reason": "Reviewed files and scope"
  }' \
  http://127.0.0.1:8787/api/v1/projects/billing-demo/tasks/task-101/approvals/plan
```

### Example: Submitting a Publish Approval via `curl`

```bash
curl -sS -X POST \
  -H "Authorization: Bearer $FRAGUA_API_TOKEN" \
  -H "Content-Type: application/json" \
  -H "X-Fragua-Actor: alice" \
  -d '{
    "actor_type": "human",
    "diff_sha": "<diff-sha>",
    "head_sha": "<head-commit-sha>",
    "decision": "approved",
    "reason": "Local tests green and diff verified"
  }' \
  http://127.0.0.1:8787/api/v1/projects/billing-demo/tasks/task-101/approvals/publish
```
