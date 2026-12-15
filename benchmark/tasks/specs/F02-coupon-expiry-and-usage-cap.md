# F02 — Add coupon expiration window and redemption limit evaluation

- **Category**: `feature`
- **Target repo**: `benchmark/repo-a`
- **Target files**: `src/discounts.ts`, `test/discounts.test.ts`
- **Estimated human baseline**: `35 min`
- **Max correction rounds**: `2`

## Prompt

In `benchmark/repo-a`, extend `src/discounts.ts`:
1. Add optional fields `expiresAt?: string` (ISO-8601 UTC timestamp) and `maxRedemptions?: number` (positive integer) to `DiscountRule`.
2. Export `evaluateCoupon(rule, context)` where `context` is `{ subtotalCents: number; nowIso: string; currentRedemptions: number }`.
3. Return `{ eligible: boolean; reason?: "EXPIRED" | "USAGE_LIMIT_REACHED" | "MIN_SUBTOTAL_NOT_MET"; discountCents: number }`.
   - Validation precedence: check expiration (`Date.parse(nowIso) > Date.parse(rule.expiresAt)`), then usage limit (`currentRedemptions >= rule.maxRedemptions`), then minimum subtotal threshold.
   - Throw explicit `RangeError` or `Error` if `nowIso`/`expiresAt` is an invalid timestamp, `currentRedemptions` is not a non-negative integer, or `maxRedemptions` is not a positive integer.
4. Keep existing `calculateSingleDiscountCents`, `applyOrderDiscounts`, and `formatDiscountSummary` backward-compatible.
5. Add unit tests in `test/discounts.test.ts`.

## Acceptance Criteria

- [ ] Expired coupons return `{ eligible: false, reason: "EXPIRED", discountCents: 0 }`.
- [ ] Coupons at or above `maxRedemptions` return `{ eligible: false, reason: "USAGE_LIMIT_REACHED", discountCents: 0 }`.
- [ ] Eligible coupons return `{ eligible: true, discountCents }` matching rule calculation.
- [ ] Invalid timestamps or invalid redemption counts throw explicit errors.
- [ ] `npm --prefix benchmark/repo-a test` and `npm --prefix benchmark/repo-a run lint` exit `0`.
