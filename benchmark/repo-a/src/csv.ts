import type { LedgerEntry } from "./ledger.ts";

export interface OrderCsvRow {
  readonly orderId: string;
  readonly currency: string;
  readonly subtotalCents: number;
  readonly discountCents: number;
  readonly note: string;
}

const EXPECTED_ORDER_HEADER =
  "order_id,currency,subtotal_cents,discount_cents,note";

const LEDGER_CSV_HEADER =
  "entry_id,order_id,kind,currency,amount_cents,created_at,note";

function parseNonNegativeIntField(raw: string, fieldName: string, lineNumber: number): number {
  if (!/^\d+$/.test(raw)) {
    throw new Error(`Invalid integer for ${fieldName} on line ${lineNumber}: ${raw}`);
  }
  return Number.parseInt(raw, 10);
}

export function parseOrderCsv(csvText: string): OrderCsvRow[] {
  const normalized = csvText.replace(/\r\n/g, "\n").trim();
  if (normalized.length === 0) {
    return [];
  }

  const lines = normalized.split("\n");
  const header = lines[0]?.trim();
  if (header !== EXPECTED_ORDER_HEADER) {
    throw new Error(`Invalid CSV header: expected "${EXPECTED_ORDER_HEADER}"`);
  }

  const rows: OrderCsvRow[] = [];
  for (let i = 1; i < lines.length; i += 1) {
    const rawLine = lines[i] ?? "";
    if (rawLine.trim().length === 0) {
      continue;
    }

    const columns = rawLine.split(",");
    if (columns.length !== 5) {
      throw new Error(`Expected 5 columns on line ${i + 1}, got ${columns.length}`);
    }

    const orderId = (columns[0] ?? "").trim();
    const currency = (columns[1] ?? "").trim().toUpperCase();
    const subtotalCents = parseNonNegativeIntField(
      (columns[2] ?? "").trim(),
      "subtotal_cents",
      i + 1,
    );
    const discountCents = parseNonNegativeIntField(
      (columns[3] ?? "").trim(),
      "discount_cents",
      i + 1,
    );
    const note = (columns[4] ?? "").trim();

    if (orderId.length === 0) {
      throw new Error(`Missing order_id on line ${i + 1}`);
    }
    if (!/^[A-Z]{3}$/.test(currency)) {
      throw new Error(`Invalid currency on line ${i + 1}: ${currency}`);
    }
    if (discountCents > subtotalCents) {
      throw new Error(`discount_cents exceeds subtotal_cents on line ${i + 1}`);
    }

    rows.push({
      orderId,
      currency,
      subtotalCents,
      discountCents,
      note,
    });
  }

  return rows;
}

export function formatLedgerCsv(entries: readonly LedgerEntry[]): string {
  const lines: string[] = [LEDGER_CSV_HEADER];

  for (const entry of entries) {
    lines.push(
      [
        entry.entryId,
        entry.orderId,
        entry.kind,
        entry.currency,
        String(entry.amountCents),
        entry.createdAt,
        entry.note,
      ].join(","),
    );
  }

  return lines.join("\n");
}
