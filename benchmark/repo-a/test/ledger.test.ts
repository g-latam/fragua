import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { LedgerService } from "../src/ledger.ts";

describe("ledger baseline", () => {
  it("records a settled order with discount and computes summary", () => {
    const ledger = new LedgerService();
    const record = ledger.recordOrder({
      orderId: "ORD-SYNTH-100",
      currency: "USD",
      subtotalCents: 15_000,
      discountRules: [
        { code: "SYNTHETIC_PCT10", kind: "percentage", value: 10 },
      ],
      createdAt: "2026-12-01T12:00:00Z",
      note: "SYNTHETIC_FIXTURE_ONLY",
    });

    assert.equal(record.orderId, "ORD-SYNTH-100");
    assert.equal(record.totalCents, 13_500);

    const summary = ledger.getSummary();
    assert.equal(summary.grossSalesCents, 15_000);
    assert.equal(summary.totalDiscountsCents, 1_500);
    assert.equal(summary.totalRefundsCents, 0);
    assert.equal(summary.netBalanceCents, 13_500);
    assert.equal(summary.entryCount, 2);
  });

  it("rejects duplicate order IDs", () => {
    const ledger = new LedgerService();
    ledger.recordOrder({
      orderId: "ORD-SYNTH-101",
      currency: "USD",
      subtotalCents: 5_000,
      createdAt: "2026-12-01T12:05:00Z",
    });

    assert.throws(
      () =>
        ledger.recordOrder({
          orderId: "ORD-SYNTH-101",
          currency: "USD",
          subtotalCents: 5_000,
          createdAt: "2026-12-01T12:06:00Z",
        }),
      /already exists/,
    );
  });

  it("records a single valid partial refund for an existing order", () => {
    const ledger = new LedgerService();
    ledger.recordOrder({
      orderId: "ORD-SYNTH-102",
      currency: "USD",
      subtotalCents: 10_000,
      createdAt: "2026-12-01T12:10:00Z",
    });

    const refund = ledger.recordRefund({
      orderId: "ORD-SYNTH-102",
      refundId: "REF-SYNTH-001",
      amountCents: 4_000,
      createdAt: "2026-12-02T09:00:00Z",
      reason: "SYNTHETIC_FIXTURE_ONLY partial return",
    });

    assert.equal(refund.kind, "refund");
    assert.equal(refund.amountCents, -4_000);

    const summary = ledger.getSummary();
    assert.equal(summary.totalRefundsCents, 4_000);
    assert.equal(summary.netBalanceCents, 6_000);
  });

  it("rejects a single refund exceeding the order total", () => {
    const ledger = new LedgerService();
    ledger.recordOrder({
      orderId: "ORD-SYNTH-103",
      currency: "USD",
      subtotalCents: 5_000,
      createdAt: "2026-12-01T12:15:00Z",
    });

    assert.throws(
      () =>
        ledger.recordRefund({
          orderId: "ORD-SYNTH-103",
          refundId: "REF-SYNTH-002",
          amountCents: 6_000,
          createdAt: "2026-12-02T09:15:00Z",
        }),
      /exceeds order total/,
    );
  });

  it("rejects refunds for unknown orders", () => {
    const ledger = new LedgerService();
    assert.throws(
      () =>
        ledger.recordRefund({
          orderId: "ORD-MISSING",
          refundId: "REF-SYNTH-003",
          amountCents: 1_000,
          createdAt: "2026-12-02T09:30:00Z",
        }),
      /not found/,
    );
  });
});
