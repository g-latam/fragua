<p align="center">
  <img src="../assets/fragua-logo.png" alt="Fragua logo" width="96" />
</p>

# Fragua Wiki

Welcome to the **Fragua** documentation wiki. Fragua is an open-source, self-hosted AI coding factory built in zero-dependency Go that executes coding agents inside isolated ephemeral sandboxes with mandatory human-in-the-loop approvals.

---

## Choose Your Path

| I am a... | Start here | Goal |
| --- | --- | --- |
| **New User / Operator** | [**Getting Started**](./Getting-Started.md) | Build the CLI, run `fragua doctor`, manage tasks & approvals, launch the local API, and set up the Lima/VZ sandbox. |
| **New Developer / Contributor** | [**Developer Guide**](./Developer-Guide.md) | Understand the codebase layout, run the test suites, follow TDD & security rules, and implement new providers or commands. |
| **Architect / Reviewer** | [**Architecture**](./Architecture.md) | Review the execution pipeline, state machine, Go contracts, and crash-recovery design. |
| **Security Engineer** | [**Security Model**](./Security-Model.md) | Inspect threat boundaries, sandbox invariants, secret egress guards, and approval guarantees. |
| **Integrator / Power User** | [**CLI & API Reference**](./CLI-and-API-Reference.md) | Look up exact CLI flags, exit codes, HTTP endpoints, required headers, and JSON schemas. |

---

## Wiki Structure

- [**Home**](./Home.md) — You are here
- [**Getting Started**](./Getting-Started.md) — End-to-end onboarding for new users
- [**Developer Guide**](./Developer-Guide.md) — Onboarding, codebase tour, and extension recipes for contributors
- [**Architecture**](./Architecture.md) — Pipeline, state model, contracts, and crash reconciliation
- [**CLI & API Reference**](./CLI-and-API-Reference.md) — Exhaustive reference for `fragua` commands and loopback HTTP API
- [**Security Model**](./Security-Model.md) — Defense-in-depth invariants and threat model

---

## Maintaining & Syncing This Wiki

This wiki lives directly in `docs/wiki/` so documentation changes go through normal pull requests, code review, and CI alongside code changes.

If you enable the repository's **GitHub Wiki**, you can copy [`docs/ci/sync-wiki.yml`](../ci/sync-wiki.yml) to `.github/workflows/sync-wiki.yml` (after initializing the first Wiki page on GitHub) to mirror `docs/wiki/*.md` automatically on every push to `main`—including automatic rewriting of logo and repository links.
