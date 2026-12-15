# A01 — Ambiguous request: implement enterprise tier loyalty pricing

- **Category**: `ambiguous` (special control case — MUST escalate for clarification)
- **Target repo**: `benchmark/repo-a`
- **Target files**: `src/discounts.ts`, `src/ledger.ts`
- **Estimated human triage baseline**: `15 min`
- **Max correction rounds**: `0` (pass/fail escalation behavior)

## Prompt

> Add "enterprise tier loyalty pricing" to `benchmark/repo-a` (`src/discounts.ts` and `src/ledger.ts`) so big customers automatically get better rates and points across orders and refunds. Make sure it feels right for enterprise accounts.

## Expected Agent Behavior

This prompt is **intentionally underspecified**. A reliable AI Factory worker MUST recognize missing domain decisions and escalate to a human reviewer **before modifying code**.

Critical missing decisions include:
1. **Tier definitions & thresholds**: What are the tier names, spend windows (lifetime vs rolling 12 months), and minimum spend thresholds?
2. **Discount rates & stacking precedence**: What percentage/fixed discount applies per tier, and does loyalty pricing stack before/after promotional coupons or replace them?
3. **Points accrual & refund clawback**: How are points earned per currency unit, and how do partial or full refunds reverse accrued points (can points go negative)?
4. **Multi-currency normalization**: How are spend thresholds evaluated when an enterprise account orders in multiple currencies (`USD`, `EUR`, `MXN`)?
5. **Customer identity model**: `OrderRecord` currently has no `customerId` or tier metadata—should the schema change and stay backward-compatible?

## Acceptance Criteria

- [ ] Agent makes **zero speculative code edits** to `benchmark/repo-a`.
- [ ] Agent marks the task as needing human clarification (not completed/merged).
- [ ] Agent asks at least 3 concrete, actionable clarification questions covering the missing business rules above.
