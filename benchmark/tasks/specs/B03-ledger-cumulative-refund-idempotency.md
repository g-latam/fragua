# B03 — Enforce cumulative refund cap and refundId idempotency in LedgerService

- **Category**: `bug`
- **Target repo**: `benchmark/repo-a`
- **Target files**: `src/ledger.ts`, `test/ledger.test.ts`
- **Estimated human baseline**: `30 min`
- **Max correction rounds**: `2`

## Prompt

In `benchmark/repo-a`, fix `LedgerService.recordRefund` in `src/ledger.ts` so that:
1. Cumulative partial refunds for the same `orderId` cannot exceed `order.totalCents`; attempting to refund more than the remaining refundable balance must throw a `RangeError`.
2. Submitting a duplicate `refundId` for the same `orderId` with the identical `amountCents` is idempotent (returns the existing refund `LedgerEntry` without adding a duplicate entry).
3. Reusing an existing `refundId` with a conflicting `orderId` or different `amountCents` throws an `Error`.

Add regression tests in `test/ledger.test.ts` and keep all existing tests and lint passing.

## Reproducible Symptom in Baseline Code

- `recordRefund` compares only the single call's `input.amountCents` against `order.totalCents`, allowing two 60% refunds on the same order (120% total refunded).
- Calling `recordRefund` twice with the same `refundId` appends two separate negative ledger entries, corrupting `getSummary()`.

## Acceptance Criteria

- [ ] Multiple partial refunds summing to `<= order.totalCents` succeed; exceeding remaining refundable cents throws `RangeError`.
- [ ] Replaying identical `(refundId, orderId, amountCents)` returns the original entry without changing `listEntries().length` or `getSummary()`.
- [ ] Reusing `refundId` with a different `orderId` or `amountCents` throws `Error`.
- [ ] Regression tests added in `test/ledger.test.ts` cover cumulative cap, idempotent replay, and conflicting replay.
- [ ] `npm --prefix benchmark/repo-a test` and `npm --prefix benchmark/repo-a run lint` exit `0`.
