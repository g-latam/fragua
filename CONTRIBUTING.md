# Contributing to Fragua

Thank you for your interest in contributing to **Fragua**! Fragua is an open-source, self-hosted AI coding factory built in Go with a zero-dependency standard-library core, strict sandbox boundaries, and human-in-the-loop approvals.

> Looking for full architectural context and local setup instructions? Start with the [Developer Guide](./docs/wiki/Developer-Guide.md) in the Wiki.

---

## Quick Path

1. **Fork and clone** the repository:
   ```bash
   git clone https://github.com/<your-username>/fragua.git
   cd fragua
   ```
2. **Verify your toolchain** (Go 1.24+, Node.js 24+ for synthetic benchmarks, optional Lima 2.0+ on macOS ARM64):
   ```bash
   go vet ./...
   go test -race ./...
   ```
3. **Create a focused branch** from `main`:
   ```bash
   git checkout -b feat/short-description
   ```
4. **Write tests first (TDD)** and implement your change cleanly with standard-library Go.
5. **Run all verification checks** before opening a PR:
   ```bash
   go vet ./...
   go test -race -cover ./...
   bash -n infra/lima/factoryctl
   node --test benchmark/tasks/catalog.test.ts
   ```
6. **Open a Pull Request** targeting `main` with clear motivation, scope, and test evidence.

---

## Engineering Principles

| Principle | Expectation |
| --- | --- |
| **Zero-dependency Go core** | Keep `go.mod` free of third-party runtime dependencies unless explicitly discussed and approved in an issue. |
| **Fail-closed security** | Never weaken sandbox isolation, secret egress guards, loopback API binding, bearer authentication, or human-only approval invariants. |
| **Test-Driven Development** | Write failing tests first. Every bug fix or feature must ship with deterministic, offline unit tests (`go test -race ./...`). |
| **Human review always** | Fragua does not support auto-merge. Keep PRs focused, reviewable, and well-scoped. |
| **No secrets in repo or logs** | Never commit real API keys, tokens, credentials, or production data. Use synthetic decoys (see `internal/securitytest/fixtures.go`) for security tests. |

---

## Ways to Contribute

- **Bug reports & security hardening**: Open an issue with reproduction steps and expected vs. actual behavior.
- **Model provider adapters**: Implement the `model.Provider` interface in `internal/model/<provider>/` using Go's `net/http` standard library.
- **Sandbox runtimes**: Extend `internal/sandbox` while preserving zero host mounts, unprivileged execution, and egress isolation.
- **Documentation & benchmarks**: Improve guides in [`docs/wiki/`](./docs/wiki/Home.md) or expand synthetic benchmark coverage in `benchmark/`.

---

## Pull Request Checklist

Before submitting a PR, confirm:

- [ ] Linked to an open GitHub issue (or clearly explains the motivation if a docs/typo fix).
- [ ] `go vet ./...` and `go test -race ./...` pass locally.
- [ ] If touching `infra/lima/`, `bash -n infra/lima/factoryctl` and `go test ./internal/sandbox/...` pass.
- [ ] If touching `benchmark/`, `node --test benchmark/tasks/catalog.test.ts` and `npm test` in modified benchmark repos pass.
- [ ] No secrets, tokens, or personal host paths appear in code, tests, or documentation.
- [ ] Documentation (`README.md` or `docs/wiki/`) updated if CLI flags, API routes, or contracts changed.

---

## License

By contributing to Fragua, you agree that your contributions will be licensed under the [Apache License 2.0](./LICENSE).
