import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { formatLedgerCsv, parseOrderCsv } from "./csv.ts";
import { LedgerService } from "./ledger.ts";

export interface CliResult {
  readonly exitCode: number;
  readonly stdout: string;
  readonly stderr: string;
}

const DEFAULT_TIMESTAMP = "2026-12-01T00:00:00Z";

export function runCli(argv: readonly string[]): CliResult {
  const command = argv[0];
  if (!command || command === "--help" || command === "-h") {
    return {
      exitCode: 0,
      stdout:
        "Usage:\n  order-ledger summary <orders.csv>\n  order-ledger export-csv <orders.csv>\n",
      stderr: "",
    };
  }

  if (command === "summary") {
    const filePath = argv[1];
    if (!filePath) {
      return {
        exitCode: 1,
        stdout: "",
        stderr: "Missing <orders.csv> argument for summary\n",
      };
    }

    try {
      const content = readFileSync(filePath, "utf8");
      const rows = parseOrderCsv(content);
      const ledger = new LedgerService();
      for (const row of rows) {
        ledger.recordOrder({
          orderId: row.orderId,
          currency: row.currency,
          subtotalCents: row.subtotalCents,
          explicitDiscountCents: row.discountCents,
          createdAt: DEFAULT_TIMESTAMP,
          note: row.note,
        });
      }
      return {
        exitCode: 0,
        stdout: `${JSON.stringify(ledger.getSummary(), null, 2)}\n`,
        stderr: "",
      };
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      return {
        exitCode: 1,
        stdout: "",
        stderr: `Error: ${message}\n`,
      };
    }
  } else if (command === "export-csv") {
    const filePath = argv[1];
    if (!filePath) {
      return {
        exitCode: 1,
        stdout: "",
        stderr: "Missing <orders.csv> argument for export-csv\n",
      };
    }

    try {
      const content = readFileSync(filePath, "utf8");
      const rows = parseOrderCsv(content);
      const ledger = new LedgerService();
      for (const row of rows) {
        ledger.recordOrder({
          orderId: row.orderId,
          currency: row.currency,
          subtotalCents: row.subtotalCents,
          explicitDiscountCents: row.discountCents,
          createdAt: DEFAULT_TIMESTAMP,
          note: row.note,
        });
      }
      return {
        exitCode: 0,
        stdout: `${formatLedgerCsv(ledger.listEntries())}\n`,
        stderr: "",
      };
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      return {
        exitCode: 1,
        stdout: "",
        stderr: `Error: ${message}\n`,
      };
    }
  } else {
    return {
      exitCode: 1,
      stdout: "",
      stderr: `Unknown command: ${command}\n`,
    };
  }
}

const isDirectEntrypoint =
  process.argv[1] !== undefined &&
  fileURLToPath(import.meta.url) === process.argv[1];

if (isDirectEntrypoint) {
  const result = runCli(process.argv.slice(2));
  if (result.stdout) {
    process.stdout.write(result.stdout);
  }
  if (result.stderr) {
    process.stderr.write(result.stderr);
  }
  process.exitCode = result.exitCode;
}
