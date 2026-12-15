# R01 — Extract shared money/cents utility module across ledger and discounts

- **Category**: `refactor`
- **Target repo**: `benchmark/repo-a`
- **Target files**: `src/discounts.ts`, `src/ledger.ts`, `test/discounts.test.ts`, `test/ledger.test.ts`
- **Estimated human baseline**: `25 min`
- **Max correction rounds**: `2`

## Prompt

In `benchmark/repo-a`, `assertNonNegativeIntegerCents` and `formatCents` are duplicated identically in both `src/discounts.ts` and `src/ledger.ts`.

Refactor this duplication by:
1. Creating a dedicated pure utility module `src/money.ts` exporting `assertNonNegativeIntegerCents` and `formatCents` (strict Node 24 erasable TypeScript syntax).
2. Importing those helpers in `src/discounts.ts` and `src/ledger.ts` and removing the duplicated local functions.
3. Adding focused unit tests in `test/money.test.ts` covering positive, zero, negative, non-integer, and formatted cents values.
4. Preserving 100% of existing public API signatures and runtime behavior.

## Acceptance Criteria

- [ ] `src/money.ts` exists and exports `assertNonNegativeIntegerCents` and `formatCents`.
- [ ] No duplicate local definitions of `assertNonNegativeIntegerCents` or `formatCents` remain in `src/discounts.ts` or `src/ledger.ts`.
- [ ] `test/money.test.ts` covers edge cases and runs automatically via `npm --prefix benchmark/repo-a test`.
- [ ] Zero observable behavior changes in existing `discounts`, `ledger`, `csv`, and `cli` tests.
- [ ] `npm --prefix benchmark/repo-a test` and `npm --prefix benchmark/repo-a run lint` exit `0`.
