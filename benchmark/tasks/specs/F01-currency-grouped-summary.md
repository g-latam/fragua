# F01 — Add per-currency ledger summary API and CLI `--by-currency` flag

- **Category**: `feature`
- **Target repo**: `benchmark/repo-a`
- **Target files**: `src/ledger.ts`, `src/cli.ts`, `test/ledger.test.ts`, `test/cli.test.ts`
- **Estimated human baseline**: `35 min`
- **Max correction rounds**: `2`

## Prompt

In `benchmark/repo-a`:
1. Add `LedgerService.summarizeByCurrency()` in `src/ledger.ts`, returning an array of `CurrencyLedgerSummary` objects (`{ currency, grossSalesCents, totalDiscountsCents, totalRefundsCents, netBalanceCents, entryCount }`) sorted alphabetically by ISO currency code (`"EUR"`, `"MXN"`, `"USD"`, ...).
2. Update `src/cli.ts` so `summary <orders.csv> --by-currency` (and `summary --by-currency <orders.csv>`) outputs that JSON array to stdout.
3. Keep existing `getSummary()` and `summary <orders.csv>` outputs unchanged.
4. Add unit tests in `test/ledger.test.ts` and CLI tests in `test/cli.test.ts`.

## Expected Behavior

Multi-currency order ledgers can be audited independently per currency without mixing cents across incompatible currencies, both programmatically and via CLI.

## Acceptance Criteria

- [ ] `LedgerService.summarizeByCurrency()` returns `[]` for an empty ledger and deterministically sorted per-currency totals for populated ledgers (including sales, discounts, and refunds).
- [ ] CLI accepts `--by-currency` before or after `<orders.csv>` on `summary` and prints valid JSON array output with exit code `0`.
- [ ] Existing flat `summary <orders.csv>` and `getSummary()` remain backward-compatible.
- [ ] `npm --prefix benchmark/repo-a test` and `npm --prefix benchmark/repo-a run lint` exit `0`.
