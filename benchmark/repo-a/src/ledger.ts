import { applyOrderDiscounts, type DiscountRule } from "./discounts.ts";

export type LedgerEntryKind = "sale" | "discount" | "refund";

export interface LedgerEntry {
  readonly entryId: string;
  readonly orderId: string;
  readonly kind: LedgerEntryKind;
  readonly currency: string;
  readonly amountCents: number;
  readonly createdAt: string;
  readonly note: string;
}

export interface OrderRecord {
  readonly orderId: string;
  readonly currency: string;
  readonly subtotalCents: number;
  readonly discountCents: number;
  readonly totalCents: number;
  readonly createdAt: string;
  readonly note: string;
}

export interface RecordOrderInput {
  readonly orderId: string;
  readonly currency: string;
  readonly subtotalCents: number;
  readonly discountRules?: readonly DiscountRule[];
  readonly explicitDiscountCents?: number;
  readonly createdAt: string;
  readonly note?: string;
}

export interface RecordRefundInput {
  readonly orderId: string;
  readonly refundId: string;
  readonly amountCents: number;
  readonly createdAt: string;
  readonly reason?: string;
}

export interface LedgerSummary {
  readonly grossSalesCents: number;
  readonly totalDiscountsCents: number;
  readonly totalRefundsCents: number;
  readonly netBalanceCents: number;
  readonly entryCount: number;
}

function assertNonNegativeIntegerCents(value: number, label: string): void {
  if (!Number.isInteger(value) || value < 0) {
    throw new RangeError(`${label} must be a non-negative integer`);
  }
}

function formatCents(cents: number, currency: string): string {
  const sign = cents < 0 ? "-" : "";
  const abs = Math.abs(cents);
  const whole = Math.floor(abs / 100);
  const frac = String(abs % 100).padStart(2, "0");
  return `${sign}${currency} ${whole}.${frac}`;
}

export class LedgerService {
  readonly #orders = new Map<string, OrderRecord>();
  readonly #entries: LedgerEntry[] = [];
  #sequence = 0;

  #nextEntryId(): string {
    this.#sequence += 1;
    return `ENT-${String(this.#sequence).padStart(4, "0")}`;
  }

  recordOrder(input: RecordOrderInput): OrderRecord {
    const orderId = input.orderId.trim();
    if (orderId.length === 0) {
      throw new Error("orderId must not be empty");
    }
    if (this.#orders.has(orderId)) {
      throw new Error(`Order ${orderId} already exists`);
    }

    const currency = input.currency.trim().toUpperCase();
    if (!/^[A-Z]{3}$/.test(currency)) {
      throw new Error(`Invalid ISO currency code: ${input.currency}`);
    }

    assertNonNegativeIntegerCents(input.subtotalCents, "subtotalCents");

    let discountCents = 0;
    let discountNote = "explicit_discount";

    if (input.explicitDiscountCents !== undefined) {
      assertNonNegativeIntegerCents(
        input.explicitDiscountCents,
        "explicitDiscountCents",
      );
      if (input.explicitDiscountCents > input.subtotalCents) {
        throw new RangeError("explicitDiscountCents cannot exceed subtotalCents");
      }
      discountCents = input.explicitDiscountCents;
    } else if (input.discountRules && input.discountRules.length > 0) {
      const applied = applyOrderDiscounts(input.subtotalCents, input.discountRules);
      discountCents = applied.totalDiscountCents;
      discountNote = applied.appliedCodes.join(",") || "none";
    }

    const totalCents = input.subtotalCents - discountCents;
    const note = input.note ?? "";

    const record: OrderRecord = {
      orderId,
      currency,
      subtotalCents: input.subtotalCents,
      discountCents,
      totalCents,
      createdAt: input.createdAt,
      note,
    };

    this.#orders.set(orderId, record);

    this.#entries.push({
      entryId: this.#nextEntryId(),
      orderId,
      kind: "sale",
      currency,
      amountCents: input.subtotalCents,
      createdAt: input.createdAt,
      note,
    });

    if (discountCents > 0) {
      this.#entries.push({
        entryId: this.#nextEntryId(),
        orderId,
        kind: "discount",
        currency,
        amountCents: -discountCents,
        createdAt: input.createdAt,
        note: discountNote,
      });
    }

    return record;
  }

  recordRefund(input: RecordRefundInput): LedgerEntry {
    const order = this.#orders.get(input.orderId);
    if (!order) {
      throw new Error(`Order ${input.orderId} not found`);
    }

    const refundId = input.refundId.trim();
    if (refundId.length === 0) {
      throw new Error("refundId must not be empty");
    }

    assertNonNegativeIntegerCents(input.amountCents, "amountCents");
    if (input.amountCents === 0) {
      throw new RangeError("refund amountCents must be positive");
    }

    if (input.amountCents > order.totalCents) {
      throw new RangeError(
        `Refund ${formatCents(input.amountCents, order.currency)} exceeds order total ${formatCents(order.totalCents, order.currency)}`,
      );
    }

    const entry: LedgerEntry = {
      entryId: refundId,
      orderId: order.orderId,
      kind: "refund",
      currency: order.currency,
      amountCents: -input.amountCents,
      createdAt: input.createdAt,
      note: input.reason ?? "",
    };

    this.#entries.push(entry);
    return entry;
  }

  getOrder(orderId: string): OrderRecord | undefined {
    return this.#orders.get(orderId);
  }

  listEntries(): readonly LedgerEntry[] {
    return [...this.#entries];
  }

  getSummary(): LedgerSummary {
    let grossSalesCents = 0;
    let totalDiscountsCents = 0;
    let totalRefundsCents = 0;

    for (const entry of this.#entries) {
      if (entry.kind === "sale") {
        grossSalesCents += entry.amountCents;
      } else if (entry.kind === "discount") {
        totalDiscountsCents += Math.abs(entry.amountCents);
      } else if (entry.kind === "refund") {
        totalRefundsCents += Math.abs(entry.amountCents);
      }
    }

    return {
      grossSalesCents,
      totalDiscountsCents,
      totalRefundsCents,
      netBalanceCents: grossSalesCents - totalDiscountsCents - totalRefundsCents,
      entryCount: this.#entries.length,
    };
  }
}
