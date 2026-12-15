import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  formatLedgerCsv,
  parseOrderCsv,
  type OrderCsvRow,
} from "../src/csv.ts";
import type { LedgerEntry } from "../src/ledger.ts";

describe("csv baseline", () => {
  it("parses simple synthetic order rows without special characters", () => {
    const csv = [
      "order_id,currency,subtotal_cents,discount_cents,note",
      "ORD-SYNTH-001,USD,12000,1000,SYNTHETIC_FIXTURE_ONLY starter kit",
      "ORD-SYNTH-002,EUR,8500,0,SYNTHETIC_FIXTURE_ONLY standard order",
    ].join("\n");

    const rows: OrderCsvRow[] = parseOrderCsv(csv);
    assert.equal(rows.length, 2);
    assert.deepEqual(rows[0], {
      orderId: "ORD-SYNTH-001",
      currency: "USD",
      subtotalCents: 12_000,
      discountCents: 1_000,
      note: "SYNTHETIC_FIXTURE_ONLY starter kit",
    });
    assert.deepEqual(rows[1], {
      orderId: "ORD-SYNTH-002",
      currency: "EUR",
      subtotalCents: 8_500,
      discountCents: 0,
      note: "SYNTHETIC_FIXTURE_ONLY standard order",
    });
  });

  it("throws when required CSV header is invalid", () => {
    assert.throws(
      () => parseOrderCsv("id,amount\nORD-1,100"),
      /Invalid CSV header/,
    );
  });

  it("formats ledger entries into CSV rows", () => {
    const entries: LedgerEntry[] = [
      {
        entryId: "ENT-001",
        orderId: "ORD-SYNTH-001",
        kind: "sale",
        currency: "USD",
        amountCents: 10_000,
        createdAt: "2026-12-01T10:00:00Z",
        note: "SYNTHETIC_FIXTURE_ONLY initial sale",
      },
      {
        entryId: "ENT-002",
        orderId: "ORD-SYNTH-001",
        kind: "discount",
        currency: "USD",
        amountCents: -1_000,
        createdAt: "2026-12-01T10:00:00Z",
        note: "SYNTHETIC_PCT10",
      },
    ];

    const out = formatLedgerCsv(entries);
    const lines = out.split("\n");
    assert.equal(
      lines[0],
      "entry_id,order_id,kind,currency,amount_cents,created_at,note",
    );
    assert.equal(
      lines[1],
      "ENT-001,ORD-SYNTH-001,sale,USD,10000,2026-12-01T10:00:00Z,SYNTHETIC_FIXTURE_ONLY initial sale",
    );
    assert.equal(
      lines[2],
      "ENT-002,ORD-SYNTH-001,discount,USD,-1000,2026-12-01T10:00:00Z,SYNTHETIC_PCT10",
    );
  });
});
