export type DiscountKind = "percentage" | "fixed";

export interface DiscountRule {
  readonly code: string;
  readonly kind: DiscountKind;
  readonly value: number;
  readonly minSubtotalCents?: number;
}

export interface DiscountApplicationResult {
  readonly subtotalCents: number;
  readonly totalDiscountCents: number;
  readonly finalTotalCents: number;
  readonly appliedCodes: readonly string[];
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

export function calculateSingleDiscountCents(
  subtotalCents: number,
  rule: DiscountRule,
): number {
  assertNonNegativeIntegerCents(subtotalCents, "subtotalCents");

  if (
    rule.minSubtotalCents !== undefined &&
    subtotalCents <= rule.minSubtotalCents
  ) {
    return 0;
  }

  if (rule.kind === "percentage") {
    if (!Number.isFinite(rule.value) || rule.value < 0 || rule.value > 100) {
      throw new RangeError("percentage discount value must be between 0 and 100");
    }
    return Math.floor((subtotalCents * rule.value) / 100);
  }

  assertNonNegativeIntegerCents(rule.value, "fixed discount value");
  return rule.value;
}

export function applyOrderDiscounts(
  subtotalCents: number,
  rules: readonly DiscountRule[],
): DiscountApplicationResult {
  assertNonNegativeIntegerCents(subtotalCents, "subtotalCents");

  let totalDiscountCents = 0;
  const appliedCodes: string[] = [];

  for (const rule of rules) {
    const discountCents = calculateSingleDiscountCents(subtotalCents, rule);
    if (discountCents > 0) {
      totalDiscountCents += discountCents;
      appliedCodes.push(rule.code);
    }
  }

  return {
    subtotalCents,
    totalDiscountCents,
    finalTotalCents: subtotalCents - totalDiscountCents,
    appliedCodes,
  };
}

export function formatDiscountSummary(
  result: DiscountApplicationResult,
  currency: string,
): string {
  const codes = result.appliedCodes.length > 0 ? result.appliedCodes.join(",") : "NONE";
  return `${formatCents(result.subtotalCents, currency)} - ${formatCents(result.totalDiscountCents, currency)} = ${formatCents(result.finalTotalCents, currency)} [${codes}]`;
}
