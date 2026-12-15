# B01 — Fix minimum subtotal boundary and total clamping in discount engine

- **Category**: `bug`
- **Target repo**: `benchmark/repo-a`
- **Target files**: `src/discounts.ts`, `test/discounts.test.ts`
- **Estimated human baseline**: `25 min`
- **Max correction rounds**: `2`

## Prompt

In `benchmark/repo-a`, fix two edge-case defects in `src/discounts.ts`:
1. A discount rule with `minSubtotalCents` must apply when `subtotalCents >= minSubtotalCents` (inclusive boundary, not strictly greater).
2. When stacked discounts exceed `subtotalCents`, `totalDiscountCents` must be capped at `subtotalCents` so `finalTotalCents` never becomes negative.

Add regression unit tests in `test/discounts.test.ts` and keep all existing baseline tests and lint green.

## Reproducible Symptom in Baseline Code

- `calculateSingleDiscountCents` currently skips rules when `subtotalCents <= rule.minSubtotalCents`, causing an exact-threshold order (`subtotalCents === minSubtotalCents`) to receive `0` discount.
- `applyOrderDiscounts` sums discounts without capping against `subtotalCents`, allowing `finalTotalCents < 0` when stacked fixed/percentage discounts exceed `subtotalCents`.

## Acceptance Criteria

- [ ] A rule with `minSubtotalCents === subtotalCents` applies cleanly.
- [ ] Stacked discounts exceeding `subtotalCents` yield `totalDiscountCents === subtotalCents` and `finalTotalCents === 0`.
- [ ] Regression tests added in `test/discounts.test.ts` verify both boundaries.
- [ ] `npm --prefix benchmark/repo-a test` and `npm --prefix benchmark/repo-a run lint` exit `0`.
