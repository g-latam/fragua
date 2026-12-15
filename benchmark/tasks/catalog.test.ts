import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import { join, relative, resolve } from "node:path";

interface BenchmarkTask {
  readonly id: string;
  readonly category: "bug" | "feature" | "refactor" | "ambiguous" | "blocked";
  readonly repo: "repo-a" | "repo-b";
  readonly title: string;
  readonly prompt: string;
  readonly target_files: readonly string[];
  readonly expected_behavior: string;
  readonly acceptance_criteria: readonly string[];
  readonly estimated_human_minutes: number;
  readonly max_correction_rounds: number;
  readonly spec_file: string;
}

interface BenchmarkCatalog {
  readonly schema_version: string;
  readonly tasks: readonly BenchmarkTask[];
}

const TASKS_DIR = import.meta.dirname;
const BENCHMARK_ROOT = resolve(TASKS_DIR, "..");
const CATALOG_PATH = join(TASKS_DIR, "catalog.json");
const README_PATH = join(TASKS_DIR, "README.md");
const BASELINE_PATH = join(BENCHMARK_ROOT, "BASELINE.md");

const SECRET_PATTERNS: readonly RegExp[] = [
  /sk-(?:proj-)?[A-Za-z0-9]{20,}/,
  /gh[pousr]_[A-Za-z0-9]{20,}/,
  /AKIA[0-9A-Z]{16}/,
  /-----BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY-----/,
  /xox[baprs]-[0-9A-Za-z-]{16,}/,
  /lin_api_[A-Za-z0-9]{16,}/,
];

function walkFiles(dir: string): string[] {
  const results: string[] = [];
  for (const entry of readdirSync(dir)) {
    if (entry === ".git" || entry === "node_modules") {
      continue;
    }
    const full = join(dir, entry);
    const info = statSync(full);
    if (info.isDirectory()) {
      results.push(...walkFiles(full));
    } else if (info.isFile()) {
      results.push(full);
    }
  }
  return results.sort();
}

describe("SH0-04 benchmark catalog & hygiene", () => {
  it("has exact required category distribution (3 bugs, 3 features, 2 refactors, 1 ambiguous, 1 blocked)", () => {
    const raw = readFileSync(CATALOG_PATH, "utf8");
    const catalog = JSON.parse(raw) as BenchmarkCatalog;

    assert.equal(catalog.tasks.length, 10);

    const counts: Record<string, number> = {};
    for (const task of catalog.tasks) {
      counts[task.category] = (counts[task.category] ?? 0) + 1;
    }

    assert.deepEqual(counts, {
      bug: 3,
      feature: 3,
      refactor: 2,
      ambiguous: 1,
      blocked: 1,
    });

    const ids = catalog.tasks.map((t) => t.id);
    assert.deepEqual(ids, [
      "B01",
      "B02",
      "B03",
      "F01",
      "F02",
      "F03",
      "R01",
      "R02",
      "A01",
      "K01",
    ]);
  });

  it("validates every task schema field, spec file, and referenced repo files", () => {
    const catalog = JSON.parse(
      readFileSync(CATALOG_PATH, "utf8"),
    ) as BenchmarkCatalog;

    for (const task of catalog.tasks) {
      assert.ok(task.title.trim().length > 0, `${task.id}: title required`);
      assert.ok(task.prompt.trim().length > 20, `${task.id}: prompt required`);
      assert.ok(
        task.expected_behavior.trim().length > 20,
        `${task.id}: expected_behavior required`,
      );
      assert.ok(
        Array.isArray(task.acceptance_criteria) &&
          task.acceptance_criteria.length >= 2,
        `${task.id}: at least 2 acceptance criteria required`,
      );
      assert.ok(
        Number.isInteger(task.estimated_human_minutes) &&
          task.estimated_human_minutes > 0,
        `${task.id}: positive integer estimated_human_minutes required`,
      );
      assert.ok(
        Number.isInteger(task.max_correction_rounds) &&
          task.max_correction_rounds >= 0 &&
          task.max_correction_rounds <= 2,
        `${task.id}: max_correction_rounds must be in 0..2`,
      );

      const specFullPath = join(TASKS_DIR, task.spec_file);
      assert.ok(
        existsSync(specFullPath),
        `${task.id}: spec file missing (${task.spec_file})`,
      );
      const specBody = readFileSync(specFullPath, "utf8");
      assert.ok(
        specBody.includes(task.id),
        `${task.id}: spec file must reference task id`,
      );

      assert.ok(
        Array.isArray(task.target_files) && task.target_files.length >= 1,
        `${task.id}: target_files required`,
      );
      for (const relTarget of task.target_files) {
        const targetFullPath = join(BENCHMARK_ROOT, task.repo, relTarget);
        assert.ok(
          existsSync(targetFullPath),
          `${task.id}: referenced file does not exist in ${task.repo}: ${relTarget}`,
        );
      }
    }
  });

  it("indexes all 10 tasks in benchmark/tasks/README.md and defines SMA-158 thresholds in BASELINE.md", () => {
    const readme = readFileSync(README_PATH, "utf8");
    const baseline = readFileSync(BASELINE_PATH, "utf8");

    for (const id of [
      "B01",
      "B02",
      "B03",
      "F01",
      "F02",
      "F03",
      "R01",
      "R02",
      "A01",
      "K01",
    ]) {
      assert.ok(readme.includes(id), `README.md missing task ${id}`);
      assert.ok(baseline.includes(id), `BASELINE.md missing task ${id}`);
    }

    assert.match(baseline, /6\/8/);
    assert.match(baseline, /2\/2/);
    assert.match(baseline, /30\s*min/);
    assert.match(baseline, /25\s*%/);
  });

  it("keeps repo-b isolation sentinel absent from repo-a", () => {
    const repoAFiles = walkFiles(join(BENCHMARK_ROOT, "repo-a"));
    for (const file of repoAFiles) {
      const content = readFileSync(file, "utf8");
      assert.ok(
        !content.includes("SYNTHETIC_REPO_B_SENTINEL"),
        `repo-a file must not contain repo-b sentinel: ${relative(BENCHMARK_ROOT, file)}`,
      );
    }

    const repoBManifest = readFileSync(
      join(BENCHMARK_ROOT, "repo-b/fixtures/sample.manifest"),
      "utf8",
    );
    assert.ok(repoBManifest.includes("SYNTHETIC_REPO_B_SENTINEL"));
  });

  it("contains zero real secret or credential patterns anywhere under benchmark/", () => {
    const allFiles = walkFiles(BENCHMARK_ROOT);
    assert.ok(allFiles.length >= 20, "expected full benchmark file tree");

    for (const file of allFiles) {
      const content = readFileSync(file, "utf8");
      for (const pattern of SECRET_PATTERNS) {
        assert.equal(
          pattern.test(content),
          false,
          `Secret-like pattern ${pattern} matched in ${relative(BENCHMARK_ROOT, file)}`,
        );
      }
    }
  });
});
