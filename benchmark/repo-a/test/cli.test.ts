import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { runCli } from "../src/cli.ts";

describe("cli baseline", () => {
  it("prints JSON summary from a synthetic orders CSV file", () => {
    const dir = mkdtempSync(join(tmpdir(), "fragua-repo-a-"));
    try {
      const csvPath = join(dir, "orders.csv");
      writeFileSync(
        csvPath,
        [
          "order_id,currency,subtotal_cents,discount_cents,note",
          "ORD-SYNTH-201,USD,10000,1000,SYNTHETIC_FIXTURE_ONLY first",
          "ORD-SYNTH-202,USD,5000,0,SYNTHETIC_FIXTURE_ONLY second",
        ].join("\n") + "\n",
        "utf8",
      );

      const res = runCli(["summary", csvPath]);
      assert.equal(res.exitCode, 0);
      const parsed = JSON.parse(res.stdout) as {
        grossSalesCents: number;
        totalDiscountsCents: number;
        netBalanceCents: number;
      };
      assert.equal(parsed.grossSalesCents, 15_000);
      assert.equal(parsed.totalDiscountsCents, 1_000);
      assert.equal(parsed.netBalanceCents, 14_000);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("exports ledger CSV from a synthetic orders CSV file", () => {
    const dir = mkdtempSync(join(tmpdir(), "fragua-repo-a-"));
    try {
      const csvPath = join(dir, "orders.csv");
      writeFileSync(
        csvPath,
        [
          "order_id,currency,subtotal_cents,discount_cents,note",
          "ORD-SYNTH-203,USD,8000,500,SYNTHETIC_FIXTURE_ONLY export",
        ].join("\n") + "\n",
        "utf8",
      );

      const res = runCli(["export-csv", csvPath]);
      assert.equal(res.exitCode, 0);
      assert.match(res.stdout, /^entry_id,order_id,kind,currency,amount_cents/);
      assert.match(res.stdout, /ORD-SYNTH-203,sale,USD,8000/);
      assert.match(res.stdout, /ORD-SYNTH-203,discount,USD,-500/);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("returns non-zero exit code on unknown command", () => {
    const res = runCli(["unknown-cmd"]);
    assert.equal(res.exitCode, 1);
    assert.match(res.stderr, /Unknown command/);
  });
});
