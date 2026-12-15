# Getting Started

Get Fragua built, verified, and running a full local task-and-approval workflow in under 5 minutes.

---

## Prerequisites

| Requirement | Version | Needed for |
| --- | --- | --- |
| **Go** | `1.24+` | Building `fragua`, running the CLI/API, and running all Go tests |
| **Git** | Any modern version | Cloning the repository and inspecting diffs |
| **Node.js** | `24+` *(optional)* | Running the synthetic TypeScript benchmark repos under `benchmark/` |
| **Lima (`limactl`)** | `2.0+` *(optional, macOS Apple Silicon)* | Creating and running the isolated Lima/VZ Linux ARM64 sandbox VM |

> **Zero Go dependencies:** Fragua uses only the Go standard library (`go.mod` has zero third-party `require` entries), so `go build` and `go test` work completely offline.

---

## 1. Install & Build

Clone the repository and compile the `fragua` CLI binary:

```bash
git clone https://github.com/g-latam/fragua.git
cd fragua
go build -o bin/fragua ./cmd/fragua
./bin/fragua version
```

Expected output:

```text
fragua 0.1.0-phase0
```

You can also install `fragua` directly into your `$GOBIN` / `$(go env GOPATH)/bin`:

```bash
go install ./cmd/fragua
```

---

## 2. Verify Local Prerequisites (`fragua doctor`)

Run `fragua doctor` from the repository root to validate the Lima sandbox security manifest (`infra/lima/factory.yaml`) and confirm `infra/lima/factoryctl` is present and executable:

```bash
./bin/fragua doctor
```

Expected output:

```text
[PASS] lima-manifest: validated infra/lima/factory.yaml
[PASS] factoryctl: executable present at infra/lima/factoryctl (mode 0755)
doctor: all checks passed
```

Add `--json` for machine-readable diagnostics (`./bin/fragua doctor --json`).

---

## 3. Walkthrough: Your First Task Lifecycle

Fragua stores all local state durably in a `--state-dir` directory using atomic file writes and an append-only audit trail. Let's walk through a complete task lifecycle without needing any external API keys.

### Step 3.1 — Create a task

```bash
export STATE_DIR="$(mktemp -d)"

./bin/fragua task create \
  --state-dir "$STATE_DIR" \
  --project billing-demo \
  --id task-101 \
  --title "Fix minimum subtotal boundary in discount engine" \
  --description "Ensure totals clamp at 0 and threshold check is inclusive." \
  --budget-usd 2.00 \
  --actor "alice"
```

### Step 3.2 — Record an immutable plan revision

Before any worker executes edits, Fragua requires an explicit plan revision hashed with `SHA-256`:

```bash
./bin/fragua plan record \
  --state-dir "$STATE_DIR" \
  --project billing-demo \
  --task task-101 \
  --summary "Clamp discount output at 0 and add inclusive threshold unit tests" \
  --files "src/discounts.ts,test/discounts.test.ts" \
  --actor "planner"
```

This prints:

```text
plan_version=1 plan_hash=<64-hex-sha256>
```

### Step 3.3 — Record human plan approval

Approve the exact `version` and `hash` printed above. Fragua binds the approval cryptographically so a modified plan automatically invalidates prior approvals:

```bash
PLAN_HASH="<paste-plan-hash-here>"

./bin/fragua approve plan \
  --state-dir "$STATE_DIR" \
  --project billing-demo \
  --task task-101 \
  --version 1 \
  --hash "$PLAN_HASH" \
  --by "alice" \
  --note "Scope looks minimal and safe"
```

### Step 3.4 — Inspect durable task state

```bash
./bin/fragua task show \
  --state-dir "$STATE_DIR" \
  --project billing-demo \
  --id task-101
```

You will see three independent status tracks (`execution`, `ci`, `acceptance`), lease state, latest plan revision, valid approval flags (`valid_plan=true`), and any unresolved uncertain operations.

### Step 3.5 — Reconcile or trigger local stop

If a machine sleeps or a worker process exits unexpectedly, run fail-closed reconciliation:

```bash
./bin/fragua reconcile \
  --state-dir "$STATE_DIR" \
  --project billing-demo \
  --stale-threshold 5m
```

To halt a task locally at any time (persists a local stop latch, stops local execution, and **never** reverts remote GitHub commits or PRs):

```bash
./bin/fragua stop \
  --state-dir "$STATE_DIR" \
  --project billing-demo \
  --task task-101 \
  --by "alice" \
  --reason "Pausing while requirements are clarified"
```

---

## 4. Running the Local Loopback HTTP API

Fragua includes an authenticated, loopback-only HTTP server for inspecting tasks, audit events, and submitting human approvals from local tools or UIs.

1. Generate a strong Bearer token (**minimum 24 characters**, no whitespace):
   ```bash
   export FRAGUA_API_TOKEN="$(openssl rand -hex 24)"
   ```
2. Start the server (only `127.0.0.1:<port>`, `[::1]:<port>`, or `localhost:<port>` are permitted):
   ```bash
   ./bin/fragua serve \
     --state-dir "$STATE_DIR" \
     --addr 127.0.0.1:8787
   ```
3. Query the API from another terminal:
   ```bash
   # Health check (still requires Bearer token — no anonymous access)
   curl -sS -H "Authorization: Bearer $FRAGUA_API_TOKEN" \
     http://127.0.0.1:8787/healthz

   # List tasks in a project
   curl -sS -H "Authorization: Bearer $FRAGUA_API_TOKEN" \
     http://127.0.0.1:8787/api/v1/projects/billing-demo/tasks

   # Inspect approval status
   curl -sS -H "Authorization: Bearer $FRAGUA_API_TOKEN" \
     http://127.0.0.1:8787/api/v1/projects/billing-demo/tasks/task-101/approval-status
   ```

See [CLI & API Reference](./CLI-and-API-Reference.md) for all endpoints and `POST` approval payloads.

---

## 5. Setting Up the Ephemeral Lima/VZ Sandbox (macOS Apple Silicon)

Fragua uses `infra/lima/factoryctl` to manage a dedicated Linux ARM64 VM under an **isolated `LIMA_HOME`** (`~/.local/state/fragua/lima` by default) so it never interferes with your personal `~/.lima`, Docker Desktop, or UTM VMs.

| Step | Command | What it does |
| --- | --- | --- |
| Validate manifest | `./infra/lima/factoryctl validate` | Runs `limactl validate` against `infra/lima/factory.yaml` |
| Create VM | `./infra/lima/factoryctl create` | Provisions Ubuntu 24.04 ARM64 with `factory-task` (`UID 2000`), `factory-run`, and `nftables` egress deny |
| Check VM status | `./infra/lima/factoryctl status` | Prints JSON instance status from isolated `LIMA_HOME` |
| Reset workspace | `./infra/lima/factoryctl reset-ephemeral` | Wipes `/work` clean and restores `factory-task` ownership |
| Run a sandboxed command | `./infra/lima/factoryctl exec-task -- id` | Executes inside `/work` via `systemd-run` (`PrivateNetwork=yes`, `NoNewPrivileges=yes`) |
| Stop VM | `./infra/lima/factoryctl stop` | Cleanly stops the VM |
| Destroy VM | `./infra/lima/factoryctl destroy` | Force-deletes the VM instance |

### Optional Environment Overrides for `factoryctl`

- `FRAGUA_LIMA_HOME`: Custom isolated `LIMA_HOME` (refuses `~/.lima`, `$HOME`, Docker, or UTM paths)
- `FRAGUA_LIMA_INSTANCE`: Instance name (default: `fragua-sandbox`)
- `FRAGUA_LIMA_TEMPLATE`: Manifest path (default: `infra/lima/factory.yaml`)
- `FRAGUA_WORKDIR`: Guest directory under `/work` (default: `/work`)
- `FRAGUA_TIMEOUT_SEC`: Command timeout between `1` and `300` seconds (default: `300`)

---

## 6. Try the Synthetic Benchmark Suite (Optional)

Fragua ships two isolated synthetic TypeScript repositories (`benchmark/repo-a` and `benchmark/repo-b`) and a 10-task benchmark catalog (`benchmark/tasks/catalog.json`) for reproducible offline evaluation:

```bash
node --test benchmark/tasks/catalog.test.ts
npm --prefix benchmark/repo-a test
npm --prefix benchmark/repo-b test
```

---

## Troubleshooting

| Symptom | Likely Cause | Fix |
| --- | --- | --- |
| `fragua serve: environment variable FRAGUA_API_TOKEN is empty` | Missing or short (`< 24` chars) bearer token | Export `FRAGUA_API_TOKEN="$(openssl rand -hex 24)"` |
| `api: non-loopback bind address forbidden` | `--addr` used `0.0.0.0`, `:8787`, or a LAN IP | Bind strictly to `127.0.0.1:8787`, `[::1]:8787`, or `localhost:8787` |
| `factoryctl: error: limactl not found in PATH` | Lima not installed or not on `PATH` | Install Lima 2.0+ (`brew install lima`) on macOS ARM64 |
| `factoryctl: error: refusing to use shared host directory as LIMA_HOME` | `FRAGUA_LIMA_HOME` points to `~/.lima`, Docker, or UTM | Use a dedicated path such as `$HOME/.local/state/fragua/lima` |
| `fragua approve plan` rejected | Version or SHA-256 hash does not match current plan revision | Run `fragua task show` to copy the exact current `version` and `hash` |

---

## Checklist

- [ ] `fragua version` and `fragua doctor` pass cleanly.
- [ ] Created a task, recorded a plan, and recorded a human plan approval.
- [ ] (Optional) Started `fragua serve` and verified `/healthz` with a Bearer token.
- [ ] (Optional) Validated and tested `infra/lima/factoryctl` on macOS Apple Silicon.

## Next Steps

- Understand how everything fits together in [**Architecture**](./Architecture.md).
- Explore every flag and endpoint in [**CLI & API Reference**](./CLI-and-API-Reference.md).
- Ready to hack on Fragua? Jump into the [**Developer Guide**](./Developer-Guide.md).
