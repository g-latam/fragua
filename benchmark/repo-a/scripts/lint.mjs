import { spawnSync } from "node:child_process";
import { readdirSync, readFileSync, statSync } from "node:fs";
import { extname, join, relative, resolve } from "node:path";

const ROOT = resolve(import.meta.dirname, "..");
const TARGET_DIRS = ["src", "test"];

const FORBIDDEN_SECRET_PATTERNS = [
  /sk-[A-Za-z0-9]{20,}/,
  /gh[pousr]_[A-Za-z0-9]{20,}/,
  /AKIA[0-9A-Z]{16}/,
  /-----BEGIN [A-Z ]*PRIVATE KEY-----/,
  /lin_api_[A-Za-z0-9]{16,}/,
];

function collectTsFiles(dir) {
  const results = [];
  for (const entry of readdirSync(dir)) {
    const fullPath = join(dir, entry);
    const info = statSync(fullPath);
    if (info.isDirectory()) {
      results.push(...collectTsFiles(fullPath));
    } else if (extname(fullPath) === ".ts") {
      results.push(fullPath);
    }
  }
  return results.sort();
}

const errors = [];
let checkedCount = 0;

for (const dirName of TARGET_DIRS) {
  const absDir = join(ROOT, dirName);
  for (const filePath of collectTsFiles(absDir)) {
    checkedCount += 1;
    const rel = relative(ROOT, filePath);
    const content = readFileSync(filePath, "utf8");

    if (!content.endsWith("\n")) {
      errors.push(`${rel}: missing trailing newline`);
    }

    const lines = content.split("\n");
    for (let idx = 0; idx < lines.length; idx += 1) {
      const line = lines[idx];
      if (/[ \t]+$/.test(line)) {
        errors.push(`${rel}:${idx + 1}: trailing whitespace`);
      }
      if (dirName === "src" && /\bconsole\.(log|warn|error)\b/.test(line)) {
        errors.push(`${rel}:${idx + 1}: avoid console.* in library/CLI src modules`);
      }
      if (dirName === "src" && /:\s*any\b/.test(line)) {
        errors.push(`${rel}:${idx + 1}: explicit 'any' type is forbidden`);
      }
      if (/^\s*(export\s+)?(enum|namespace)\s+/.test(line)) {
        errors.push(`${rel}:${idx + 1}: non-erasable TypeScript syntax (enum/namespace) is forbidden`);
      }
      for (const pattern of FORBIDDEN_SECRET_PATTERNS) {
        if (pattern.test(line)) {
          errors.push(`${rel}:${idx + 1}: secret-like token pattern detected`);
        }
      }
    }

    const check = spawnSync(process.execPath, ["--check", filePath], {
      encoding: "utf8",
    });
    if (check.status !== 0) {
      const detail = (check.stderr || check.stdout || "syntax check failed").trim();
      errors.push(`${rel}: TypeScript syntax check failed: ${detail}`);
    }
  }
}

if (errors.length > 0) {
  for (const err of errors) {
    process.stderr.write(`LINT ERROR: ${err}\n`);
  }
  process.exit(1);
}

process.stdout.write(`lint ok: checked ${checkedCount} TypeScript files in repo-a\n`);
