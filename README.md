<p align="center">
  <img src="./docs/assets/fragua-logo.png" alt="Fragua logo" width="140" />
</p>

<h1 align="center">Fragua</h1>

<p align="center">
  <strong>Self-hosted, security-hardened AI coding factory written in zero-dependency Go.</strong><br />
  Run coding agents locally in ephemeral sandboxes with human-in-the-loop approvals, secret egress guards, and crash-safe state.
</p>

<p align="center">
  <a href="./go.mod"><img src="https://img.shields.io/badge/Go-1.24-00ADD8?logo=go&logoColor=white" alt="Go 1.24" /></a>
  <img src="https://img.shields.io/badge/Dependencies-0%20external-22C55E" alt="Zero external dependencies" />
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-F59E0B.svg" alt="License: Apache 2.0" /></a>
  <a href="./docs/wiki/Home.md"><img src="https://img.shields.io/badge/Docs-Wiki-1E293B" alt="Wiki Documentation" /></a>
</p>

<p align="center">
  <a href="./docs/wiki/Getting-Started.md">Getting Started</a> ·
  <a href="./docs/wiki/Developer-Guide.md">Developer Guide</a> ·
  <a href="./docs/wiki/Architecture.md">Architecture</a> ·
  <a href="./docs/wiki/CLI-and-API-Reference.md">CLI &amp; API Reference</a> ·
  <a href="./docs/wiki/Security-Model.md">Security Model</a> ·
  <a href="./CONTRIBUTING.md">Contributing</a>
</p>

---

## Why Fragua?

Most AI coding platforms execute your repository inside opaque third-party clouds or run agents directly on your host machine with full access to `$HOME`, SSH keys, and credentials.

**Fragua** (*"forge"* in Spanish) takes a **local-first, fail-closed** approach:

- **Local execution, zero remote runner lock-in**: Agents, file edits, build commands, and tests run on your machine—never delegated to remote agent SaaS runners.
- **Hardened ephemeral sandboxes**: Designed around **Lima/VZ** (`Virtualization.framework`, Linux ARM64) with zero host mounts (`mounts: []`), unprivileged execution (`UID 2000`), `systemd-run` isolation, and `nftables` egress deny by default.
- **Human-in-the-loop approvals**: Every execution plan is cryptographically hashed (`SHA-256`) and every PR publication is bound to exact `diff_sha` and `head_sha` digests. Non-human actors are rejected fail-closed (`ErrSelfApprovalForbidden`), and Fragua **never auto-merges**.
- **Provider-agnostic model contract**: Plug in any LLM via `internal/model.Provider` (ships with a zero-dependency OpenAI Chat Completions HTTP adapter and a deterministic `MockProvider` for offline TDD).
- **Secret egress & boundary guards**: Scans outbound model requests, workspace transfers, tool outputs, and diffs before anything leaves the sandbox or reaches an API.
- **Durable crash-safe orchestration**: File-backed atomic state, exclusive leases, local kill-switch (`fragua stop`), and fail-closed crash reconciliation (`fragua reconcile`) with zero false successes.
- **Zero third-party Go dependencies**: Built strictly on the Go 1.24 standard library for easy auditing and minimal supply-chain surface.

> **Privacy note:** Fragua executes code locally, but prompts and repository context sent to external model APIs still leave your machine. Outbound payloads pass through Fragua's egress secret guard (`internal/model/guard.go`), and you should never use production secrets or sensitive customer data in tasks.

---

## Architecture at a Glance

```text
CLI / Loopback HTTP API (Go, Bearer auth + DNS-rebinding defense)
  │
  ▼
Local Orchestrator & Durable State (atomic JSON store, leases, audit log)
  │
  ▼
Bounded Local Worker (Go, concurrency = 1, step/token/wall-time budgets)
  ├──► Model API via GuardedClient (egress secret scanner + USD accounting)
  └──► Ephemeral Lima/VZ Sandbox (UID 2000, zero host mounts, no network)
         │
         ▼
  Validated Diff & Local Tests
         │
         ▼  (explicit human publish approval bound to diff_sha + head_sha)
  Pull Request Publication ──► Independent CI (GitHub Actions) ──► Human Review
```

Read the full walkthrough in [Architecture](./docs/wiki/Architecture.md) and [Security Model](./docs/wiki/Security-Model.md).

---

## Quick Start

### Prerequisites

- **Go 1.24+** (required to build, test, and run the CLI and local API)
- **Node.js 24+** (optional — only needed for the synthetic TypeScript benchmark suite in `benchmark/`)
- **Lima 2.0+** on macOS Apple Silicon (optional — required for live Lima/VZ VM execution via `infra/lima/factoryctl`)

### 1. Clone and build

```bash
git clone https://github.com/g-latam/fragua.git
cd fragua
go build -o bin/fragua ./cmd/fragua
./bin/fragua version
```

### 2. Run local diagnostics

Validate the Lima sandbox security manifest (`infra/lima/factory.yaml`) and `factoryctl` executable:

```bash
./bin/fragua doctor
```

### 3. Run your first task lifecycle locally

Create a task, record a plan revision, approve it as a human operator, and inspect its durable state:

```bash
STATE_DIR="$(mktemp -d)"

# 1. Create a task in the durable local store
./bin/fragua task create \
  --state-dir "$STATE_DIR" \
  --project demo-app \
  --id task-001 \
  --title "Fix discount rounding edge case" \
  --budget-usd 2.50

# 2. Record an immutable plan revision (outputs plan_version and SHA-256 plan_hash)
./bin/fragua plan record \
  --state-dir "$STATE_DIR" \
  --project demo-app \
  --task task-001 \
  --summary "Clamp discount total at zero and add boundary tests" \
  --files "src/discounts.ts,test/discounts.test.ts"

# 3. Record human approval bound to the exact plan version and SHA-256 hash
./bin/fragua approve plan \
  --state-dir "$STATE_DIR" \
  --project demo-app \
  --task task-001 \
  --version 1 \
  --hash "<PLAN_HASH_FROM_STEP_2>" \
  --by "alice"

# 4. Inspect full task state, approvals, lease, and uncertain operations
./bin/fragua task show --state-dir "$STATE_DIR" --project demo-app --id task-001
```

### 4. Start the local loopback HTTP API (optional)

```bash
export FRAGUA_API_TOKEN="$(openssl rand -hex 24)"
./bin/fragua serve --state-dir "$STATE_DIR" --addr 127.0.0.1:8787
```

Verify with `curl`:

```bash
curl -H "Authorization: Bearer $FRAGUA_API_TOKEN" http://127.0.0.1:8787/healthz
```

For step-by-step setup—including spinning up the isolated Lima/VZ sandbox—see the [Getting Started Guide](./docs/wiki/Getting-Started.md).

---

## CLI Commands

| Command | Purpose |
| --- | --- |
| `fragua version` | Print the CLI version |
| `fragua doctor` | Validate `infra/lima/factory.yaml` security invariants and `factoryctl` |
| `fragua task <create\|list\|show>` | Create, list, and inspect durable local tasks |
| `fragua plan record` | Record an immutable plan revision and compute its SHA-256 hash |
| `fragua approve <plan\|publish>` | Record human-only approvals bound to plan hashes or `diff_sha` + `head_sha` |
| `fragua reconcile` | Run fail-closed crash/suspension recovery for a project |
| `fragua stop` | Trigger the local kill-switch for a task (never reverts remote PRs/commits) |
| `fragua report` | Render Markdown or JSON telemetry evaluation reports from a ledger |
| `fragua serve` | Run the loopback-only authenticated HTTP API server |

All operational commands support `--json` (or `--format json` for `report`) for scripting. See the full [CLI & API Reference](./docs/wiki/CLI-and-API-Reference.md).

---

## Documentation (Wiki)

Documentation is maintained in-repo under [`docs/wiki/`](./docs/wiki/Home.md) so every change is versioned and reviewed in pull requests:

| Guide | Audience | What you will learn |
| --- | --- | --- |
| [**Wiki Home**](./docs/wiki/Home.md) | Everyone | Documentation map and reading paths |
| [**Getting Started**](./docs/wiki/Getting-Started.md) | New Users | Installation, first task walkthrough, Lima/VZ sandbox setup, local API |
| [**Developer Guide**](./docs/wiki/Developer-Guide.md) | Contributors | Codebase tour, package boundaries, TDD workflow, adding providers/commands |
| [**Architecture**](./docs/wiki/Architecture.md) | Users & Devs | End-to-end pipeline, state machine, contracts, and trust boundaries |
| [**CLI & API Reference**](./docs/wiki/CLI-and-API-Reference.md) | Users & Devs | Complete CLI flags, HTTP endpoints, security headers, and JSON schemas |
| [**Security Model**](./docs/wiki/Security-Model.md) | Security & Devs | Threat model, sandbox invariants, egress guards, and approval guarantees |

---

## Repository Layout

```text
.
├── cmd/fragua/          # CLI entrypoint & subcommands (doctor, task, plan, approve, serve, ...)
├── internal/
│   ├── api/             # Loopback-only HTTP API, Bearer auth, Host/Origin/CSRF middleware
│   ├── control/         # Review feedback routing & local kill-switch / process-tree stop
│   ├── model/           # Provider interface, egress secret guard, USD accounting, Mock + OpenAI adapter
│   ├── publisher/       # Safe diff generation, secret scanning, human-approved PR publishing
│   ├── recovery/        # Durable checkpoints and fail-closed crash/suspension reconciler
│   ├── sandbox/         # Lima manifest validator, credential boundary, safe archive transfer, runner
│   ├── state/           # Atomic file store, exclusive leases, plans, approvals, audit log
│   ├── telemetry/       # Ledger collector and Markdown/JSON evaluation reports
│   ├── worker/          # Concurrency=1 agent loop, step/token/time budgets, allowlisted tools
│   ├── securitytest/    # Offline adversarial & prompt-injection test suite
│   └── resiliencetest/  # Model outage, budget exhaustion, and duplicate-publish guard suite
├── infra/lima/          # Hardened Lima/VZ manifest (factory.yaml) & isolated CLI (factoryctl)
├── benchmark/           # Synthetic TypeScript benchmark repos (repo-a, repo-b) & 10 task specs
├── docs/
│   ├── assets/          # Brand assets (fragua-logo.png)
│   ├── wiki/            # Open-source user & developer Wiki documentation
│   ├── ci/              # Reference GitHub Actions CI workflow
│   ├── providers/       # Model provider evaluation notes
│   └── evidence/        # Redacted verification evidence artifacts
├── CONTRIBUTING.md
├── LICENSE              # Apache License 2.0
└── go.mod               # Go 1.24, zero external dependencies
```

---

## Scope & Project Status

Fragua is currently in **early open-source development (`0.1.0-phase0`)**. The core orchestration, sandbox policy, security test suites, CLI, and loopback API are implemented and verified with race-enabled Go tests (`go test -race ./...`).

**Intentionally out of scope:**
- Automatic PR merging (human review is always required)
- Multi-tenant hosted SaaS control plane
- Handling production credentials or live production databases
- Remote third-party code execution runners

---

## Contributing

Contributions are welcome! Whether you are fixing a bug, adding a new `model.Provider` adapter, improving sandbox support for other platforms, or refining documentation:

1. Read [CONTRIBUTING.md](./CONTRIBUTING.md) and the [Developer Guide](./docs/wiki/Developer-Guide.md).
2. Verify everything passes locally:
   ```bash
   go vet ./...
   go test -race ./...
   ```
3. Open an issue or pull request—human review is part of the craft.

---

## License

Fragua is open-source software licensed under the [Apache License 2.0](./LICENSE).
