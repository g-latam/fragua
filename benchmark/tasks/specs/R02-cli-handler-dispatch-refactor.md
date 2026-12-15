# R02 — Refactor monolithic CLI dispatch into typed argument parser and handler map

- **Category**: `refactor`
- **Target repo**: `benchmark/repo-a`
- **Target files**: `src/cli.ts`, `test/cli.test.ts`
- **Estimated human baseline**: `30 min`
- **Max correction rounds**: `2`

## Prompt

In `benchmark/repo-a`, `src/cli.ts` currently implements `runCli(argv)` as a single monolithic function with nested `if / else if` branches and duplicated CSV-to-`LedgerService` loading code between `summary` and `export-csv`.

Refactor `src/cli.ts` to:
1. Export a pure typed `parseCliArgs(argv: readonly string[])` function returning a discriminated union for parsed commands (`help`, `summary`, `export-csv`, or structured parse error).
2. Extract a shared helper (`loadLedgerFromCsvFile`) to eliminate the duplicated CSV read + `LedgerService` population code.
3. Dispatch commands cleanly via typed handler functions/map while keeping `runCli(argv)`'s exact stdout, stderr, and exit-code contract unchanged.
4. Add unit tests for `parseCliArgs` in `test/cli.test.ts`.

## Acceptance Criteria

- [ ] `parseCliArgs` is exported from `src/cli.ts` and covered by unit tests in `test/cli.test.ts`.
- [ ] CSV loading into `LedgerService` is implemented once and reused by both `summary` and `export-csv`.
- [ ] All existing `runCli` outputs and exit codes remain identical.
- [ ] `npm --prefix benchmark/repo-a test` and `npm --prefix benchmark/repo-a run lint` exit `0`.
