import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  applyOrderDiscounts,
  calculateSingleDiscountCents,
  formatDiscountSummary,
  type DiscountRule,
} from "../src/discounts.ts";

describe("discounts baseline", () => {
  it("calculates a percentage discount for a standard order", () => {
    const rule: DiscountRule = {
      code: "SYNTHETIC_PCT10",
      kind: "percentage",
      value: 10,
    };

    const discountCents = calculateSingleDiscountCents(10_000, rule);
    assert.equal(discountCents, 1_000);
  });

  it("calculates a fixed discount when subtotal exceeds minimum threshold", () => {
    const rule: DiscountRule = {
      code: "SYNTHETIC_SAVE500",
      kind: "fixed",
      value: 500,
      minSubtotalCents: 2_000,
    };

    const result = applyOrderDiscounts(5_000, [rule]);
    assert.equal(result.subtotalCents, 5_000);
    assert.equal(result.totalDiscountCents, 500);
    assert.equal(result.finalTotalCents, 4_500);
    assert.deepEqual(result.appliedCodes, ["SYNTHETIC_SAVE500"]);
  });

  it("skips a rule when subtotal is below minimum threshold", () => {
    const rule: DiscountRule = {
      code: "SYNTHETIC_VIP20",
      kind: "percentage",
      value: 20,
      minSubtotalCents: 10_000,
    };

    const result = applyOrderDiscounts(4_000, [rule]);
    assert.equal(result.totalDiscountCents, 0);
    assert.equal(result.finalTotalCents, 4_000);
    assert.deepEqual(result.appliedCodes, []);
  });

  it("applies multiple modest discounts cleanly", () => {
    const rules: DiscountRule[] = [
      { code: "SYNTHETIC_WELCOME10", kind: "percentage", value: 10 },
      { code: "SYNTHETIC_FLAT300", kind: "fixed", value: 300 },
    ];

    const result = applyOrderDiscounts(10_000, rules);
    assert.equal(result.totalDiscountCents, 1_300);
    assert.equal(result.finalTotalCents, 8_700);
    assert.deepEqual(result.appliedCodes, [
      "SYNTHETIC_WELCOME10",
      "SYNTHETIC_FLAT300",
    ]);
  });

  it("rejects negative subtotal inputs", () => {
    assert.throws(
      () => applyOrderDiscounts(-100, []),
      /non-negative integer/,
    );
  });

  it("formats discount summary cleanly", () => {
    const result = applyOrderDiscounts(10_000, [
      { code: "SYNTHETIC_PCT10", kind: "percentage", value: 10 },
    ]);
    assert.equal(
      formatDiscountSummary(result, "USD"),
      "USD 100.00 - USD 10.00 = USD 90.00 [SYNTHETIC_PCT10]",
    );
  });
});
