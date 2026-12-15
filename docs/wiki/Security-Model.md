# Security Model

Fragua treats LLM outputs, repository contents, and tool outputs as **untrusted inputs** and enforces defense-in-depth across six isolated layers.

---

## Trust Boundaries & Threat Model

| Asset / Boundary | Threat | Mitigation in Fragua |
| --- | --- | --- |
| **Host machine (`$HOME`, SSH keys, Docker, UTM)** | Prompt injection or malicious repo code tries to read host files, pivot via SSH agent, or escape to Docker | Ephemeral Lima/VZ VM with `mounts: []`, `ssh.forwardAgent: false`, `containerd: false`, isolated `LIMA_HOME` |
| **Outbound network from task code** | Exfiltration of repo data or unauthorized downloads during `npm test` / `go test` | `systemd-run` `PrivateNetwork=yes` + `RestrictAddressFamilies=AF_UNIX` + defense-in-depth `nftables` egress drop for `UID 2000` |
| **Model API egress** | Accidental leakage of API keys, private keys, tokens, or `.env` files to external model providers | `internal/model/guard.go` blocks outbound calls (`ErrSecretDetected`) without ever echoing raw secret values |
| **Tool output → model context** | Secrets or multi-line PEM private keys printed by commands enter conversation history | `internal/worker/tools.go` scrubs secrets and full multi-line PEM blocks before returning `ToolResult` |
| **Critical actions (plan execution, PR publish)** | Agent tries to self-approve or publish a different diff than what the human reviewed | Human-only approvals (`ActorHuman`), SHA-256 plan binding, `diff_sha` + `head_sha` publish binding, zero auto-merge |
| **Local HTTP API** | Browser DNS rebinding, CSRF, anonymous local callers, or accidental LAN exposure | Strictly loopback bind, constant-time Bearer auth (`>= 24` chars), loopback `Host` & `Origin` checks, `X-Fragua-Actor` required |

---

## Layer-by-Layer Security Invariants

### 1. Ephemeral Sandbox (`infra/lima/factory.yaml`, `internal/sandbox/`)
`sandbox.ValidateLimaManifestFile` statically verifies these invariants before VM usage (and via `fragua doctor`):

- **VM boundary**: `vmType: "vz"`, `arch: "aarch64"`, `cpus <= 4`, `memory <= 6GiB`, `disk <= 40GiB`, pinned Ubuntu 24.04 ARM64 cloud image + SHA-256 digest.
- **Zero host exposure**: `mounts: []`, `ssh.loadDotSSHPubKeys: false`, `ssh.forwardAgent: false`, `ssh.forwardX11: false`, `containerd.system: false`, `containerd.user: false`, `propagateProxyEnv: false`, `nestedVirtualization: false`, `rosetta.enabled: false`, port forwarding ignored.
- **Unprivileged guest execution**: Dedicated user `factory-task` (`UID/GID 2000`, locked password, zero sudoers rules), writable `/work` only.
- **Hardened command launcher (`/usr/local/sbin/factory-run`)**: Runs via `systemd-run` with `NoNewPrivileges=yes`, `PrivateNetwork=yes`, `RestrictAddressFamilies=AF_UNIX`, `MemoryMax=4G`, `TasksMax=128`, `CPUQuota=300%`, `RuntimeMaxSec<=300s`, `ProtectSystem=strict`, `ReadWritePaths=/work`, `ProtectHome=yes`, `PrivateTmp=yes`, empty `CapabilityBoundingSet`/`AmbientCapabilities`, and a sanitized environment (`env -i`).
- **Isolated host controller (`factoryctl`)**: Refuses `~/.lima`, `$HOME`, Docker, or UTM directories as `LIMA_HOME`.
- **Safe workspace transfer (`internal/sandbox/transfer.go`)**: Rejects path traversal (`..`), escaping symlinks, secret filenames, and oversized payloads; `credentials.go` strictly allowlists non-secret runtime environment variables.

### 2. Guarded Model Egress (`internal/model/`)
- Every outbound `model.Request` passes through `GuardedClient` (`guard.go`), which scans messages and tool results for secret patterns and aborts with `ErrSecretDetected` before hitting the transport.
- `SecretFinding` records only the matched rule and field location—**never** the secret material itself.
- Budget accounting (`accounting.go`) tracks per-model token costs in USD and halts when limits are reached (`ErrBudgetExceeded`).

### 3. Bounded Worker & Tool Allowlist (`internal/worker/`)
- In-process `concurrency=1` mutex plus durable state leases.
- Hard caps on steps (`20`), wall time (`10m`), total tokens (`200,000`), and per-tool output size (`64 KiB`).
- Only four local tools are exposed (`list_files`, `read_file`, `write_file`, `run_command`).
- `run_command` defaults to `go`, `node`, `npm`, and read-only `git` subcommands (`status`, `diff`, `log`, `show`, `rev-parse`, `ls-files`, `grep`) with dangerous config/exec flags explicitly blocked (`-c`, `-C`, `--config-env`, `--exec-path`, `--git-dir`, `--work-tree`, `--upload-pack`, `--receive-pack`, `--ext-diff`, `--textconv`, `--output`).

### 4. Human-Only Approvals & Publishing (`internal/state/`, `internal/publisher/`)
- **Anti-self-approval**: Only `state.ActorHuman` can record approvals; agent/worker/system actors return `ErrSelfApprovalForbidden`.
- **Plan binding**: Plan approval binds to `(plan_version, plan_hash)`. Any plan edit changes the version/hash and invalidates prior approval.
- **Publish binding**: Publish approval binds to `(diff_sha, head_sha)`. Any diff mutation after review invalidates publish permission (`ErrPublishNotApproved`).
- **Diff secret scan**: `internal/publisher/diff.go` scans generated diffs, changed files, and PR metadata (`ErrSecretInDiff`).
- **Uncertain operation gate**: If a prior publish or external call ended ambiguously, `ErrPublishReconciliationRequired` blocks duplicate/blind retries until resolved.
- **No auto-merge**: Fragua only opens pull requests for independent CI and human review.

### 5. Local Kill-Switch Semantics (`internal/control/`)
- `fragua stop` persists a local stop latch immediately and terminates local process trees and sandbox execution.
- It explicitly reports `external_reverted=false`: Fragua never rewrites remote Git history or deletes remote PRs behind an operator's back.

### 6. Adversarial Verification (`internal/securitytest/`)
Security invariants are continuously verified offline by `go test -race ./internal/securitytest/...`, which exercises prompt injection, secret egress attempts, multi-line PEM redaction, and boundary escape scenarios using controlled synthetic decoys (`internal/securitytest/fixtures.go`).

---

## Privacy & Operational Guidance

- **Data egress awareness**: Even though code execution is local, any prompt and file snippet sent to an external LLM API leaves your host. Review your model provider's data retention terms before running Fragua on proprietary repositories.
- **Never use production credentials**: Keep production `.env` files, cloud keys, and customer PII completely outside repositories processed by Fragua.
- **Reporting vulnerabilities**: If you discover a security bug, please avoid posting exploit details publicly—open a private security advisory on GitHub or contact the maintainers directly so it can be patched responsibly.
