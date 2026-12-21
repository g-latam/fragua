import { readdirSync, readFileSync, statSync } from "node:fs";
import { extname, join, resolve } from "node:path";
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import type {
  DiffPackageInput,
  DiffPackageResponse,
  ModelSmokeInput,
  ModelSmokeResponse,
  PublishTaskInput,
  PublishTaskResponse,
  RunTaskInput,
  RunTaskResponse,
} from "../src/shared/ipc.ts";
import {
  PUBLISH_GOVERNANCE_NOTICE,
  createWorkbenchController,
  mountWorkbenchPanel,
} from "../src/renderer/panels/workbench.js";
import {
  STUDIO_VIEWS,
  buildCommandPaletteItems,
  filterCommandPaletteItems,
} from "../src/renderer/panels/command-palette.js";

class FakeElement {
  readonly tagName: string;
  readonly ownerDocument: FakeDocument;
  className = "";
  type = "";
  value = "";
  placeholder = "";
  checked = false;
  disabled = false;
  readonly attributes = new Map<string, string>();
  readonly children: FakeElement[] = [];
  readonly listeners = new Map<string, Array<(ev: unknown) => void>>();
  private _text = "";

  constructor(tagName: string, doc: FakeDocument) {
    this.tagName = tagName.toUpperCase();
    this.ownerDocument = doc;
  }

  get textContent(): string {
    if (this.children.length === 0) return this._text;
    return this._text + this.children.map((c) => c.textContent).join(" ");
  }

  set textContent(v: string) {
    this._text = String(v ?? "");
    this.children.length = 0;
  }

  get firstChild(): FakeElement | null {
    return this.children[0] ?? null;
  }

  readonly classList = {
    add: (...names: string[]) => {
      const set = new Set(this.className.split(/\s+/).filter(Boolean));
      for (const n of names) set.add(n);
      this.className = [...set].join(" ");
    },
    remove: (...names: string[]) => {
      const set = new Set(this.className.split(/\s+/).filter(Boolean));
      for (const n of names) set.delete(n);
      this.className = [...set].join(" ");
    },
    toggle: (name: string, force?: boolean) => {
      const set = new Set(this.className.split(/\s+/).filter(Boolean));
      const next = force === undefined ? !set.has(name) : force;
      if (next) set.add(name);
      else set.delete(name);
      this.className = [...set].join(" ");
      return next;
    },
    contains: (name: string) => this.className.split(/\s+/).includes(name),
  };

  setAttribute(k: string, v: string): void {
    this.attributes.set(k, String(v));
  }

  getAttribute(k: string): string | null {
    return this.attributes.get(k) ?? null;
  }

  appendChild(child: FakeElement): FakeElement {
    this.children.push(child);
    return child;
  }

  removeChild(child: FakeElement): FakeElement {
    const idx = this.children.indexOf(child);
    if (idx >= 0) this.children.splice(idx, 1);
    return child;
  }

  addEventListener(ev: string, fn: (e: unknown) => void): void {
    const list = this.listeners.get(ev) ?? [];
    list.push(fn);
    this.listeners.set(ev, list);
  }

  click(): void {
    for (const fn of [...(this.listeners.get("click") ?? [])]) {
      fn({ target: this, preventDefault() {} });
    }
  }

  findAll(pred: (el: FakeElement) => boolean): FakeElement[] {
    const out: FakeElement[] = [];
    if (pred(this)) out.push(this);
    for (const c of this.children) out.push(...c.findAll(pred));
    return out;
  }

  findByTestId(id: string): FakeElement | null {
    return this.findAll((el) => el.getAttribute("data-testid") === id)[0] ?? null;
  }
}

class FakeDocument {
  createElement(tag: string): FakeElement {
    return new FakeElement(tag, this);
  }
}

function collectFiles(dir: string, exts: Set<string>): string[] {
  const out: string[] = [];
  for (const entry of readdirSync(dir)) {
    const full = join(dir, entry);
    const stat = statSync(full);
    if (stat.isDirectory()) {
      out.push(...collectFiles(full, exts));
    } else if (exts.has(extname(full))) {
      out.push(full);
    }
  }
  return out.sort();
}

describe("GUI-08 Workbench controller (smoke, run, diff, publish + paid confirmation gates)", () => {
  function createFakeWorkbenchApi() {
    const smokeCalls: ModelSmokeInput[] = [];
    const runCalls: RunTaskInput[] = [];
    const diffCalls: DiffPackageInput[] = [];
    const publishCalls: PublishTaskInput[] = [];

    const api = {
      async runModelSmoke(input: ModelSmokeInput): Promise<ModelSmokeResponse> {
        smokeCalls.push(input);
        return {
          ok: true,
          provider: input.provider ?? "mock",
          model: input.model ?? "mock-v1",
          tool_calls: [{ name: "read_file", valid: true }],
          input_tokens: 120,
          output_tokens: 45,
          cost_usd: 0,
          secret_guard_verified: true,
          ledger: { total_calls: 1, total_cost_usd: 0, remaining_usd: 100 },
        };
      },
      async runTask(input: RunTaskInput): Promise<RunTaskResponse> {
        runCalls.push(input);
        return {
          project_id: input.project_id,
          task_id: input.task_id,
          attempt_id: "att-wb-1",
          execution_status: "completed",
          steps: 4,
          input_tokens: 800,
          output_tokens: 240,
          cost_usd: 0,
          summary: "Worker completed scoped changes cleanly.",
          diff_sha: "d".repeat(64),
          head_sha: "e".repeat(40),
        };
      },
      async packageDiff(input: DiffPackageInput): Promise<DiffPackageResponse> {
        diffCalls.push(input);
        return {
          diff_sha: "f".repeat(64),
          total_bytes: 512,
          patch: "--- a/foo.js\n+++ b/foo.js\n@@ -1 +1 @@\n-old\n+new\n",
          changes: [
            { path: "src/added.js", kind: "added", base_size: 0, head_size: 40, unified_diff: "+a" },
            { path: "src/modified.js", kind: "modified", base_size: 20, head_size: 24, unified_diff: "~m" },
            { path: "src/deleted.js", kind: "deleted", base_size: 10, head_size: 0, unified_diff: "-d" },
          ],
          artifact: {
            id: "art-diff-1",
            kind: "diff",
            path: "artifacts/diff.patch",
            sha256: "f".repeat(64),
            size_bytes: 512,
            redacted: true,
            created_at: "2026-12-19T12:00:00Z",
          },
        };
      },
      async publishTask(input: PublishTaskInput): Promise<PublishTaskResponse> {
        publishCalls.push(input);
        return {
          project_id: input.project_id,
          task_id: input.task_id,
          dry_run: input.dry_run !== false,
          repo: input.repo,
          base: input.base,
          head: input.head,
          diff_sha: input.diff_sha,
          head_sha: input.head_sha,
          pr_number: 77,
          pr_url: "github:g-latam/fragua#77",
          ci_status: "passed",
          ci_checks: [{ name: "desktop-test", status: "completed", conclusion: "success" }],
          merged: false,
          accepted: false,
        };
      },
    };

    return { api, smokeCalls, runCalls, diffCalls, publishCalls };
  }

  it("enforces paid confirmation gate for openai smoke & worker runs while allowing $0.00 mock runs", async () => {
    const { api, smokeCalls, runCalls } = createFakeWorkbenchApi();
    const ctrl = createWorkbenchController(api);
    ctrl.setTask("fragua-core", { id: "task-01", title: "Test task" });

    // Paid smoke without confirmation -> blocked
    const blockedSmoke = await ctrl.runModelSmoke({ provider: "openai", max_usd: 0.25 });
    assert.equal(blockedSmoke.ok, false);
    assert.equal(smokeCalls.length, 0);

    // Mock smoke -> succeeds
    const okSmoke = await ctrl.runModelSmoke({ provider: "mock", max_usd: 0 });
    assert.equal(okSmoke.ok, true);
    assert.equal(smokeCalls.length, 1);
    assert.equal(ctrl.getState().smokeResult?.secret_guard_verified, true);

    // Paid worker run without confirmation -> blocked
    const blockedRun = await ctrl.runTask({
      workspace: "/tmp/ws",
      provider: "openai",
      sandbox: "mock",
      max_usd: 10,
    });
    assert.equal(blockedRun.ok, false);
    assert.equal(runCalls.length, 0);

    // Confirmed mock worker run -> succeeds
    const okRun = await ctrl.runTask({
      workspace: "/tmp/ws",
      provider: "mock",
      sandbox: "mock",
      max_steps: 6,
      max_usd: 0,
    });
    assert.equal(okRun.ok, true);
    assert.equal(runCalls.length, 1);
    assert.equal(ctrl.getState().runResult?.attempt_id, "att-wb-1");
  });

  it("packages diffs, wires Use in Publish button, and publishes with dry_run default and non-merge notice", async () => {
    const { api, publishCalls } = createFakeWorkbenchApi();
    const doc = new FakeDocument();
    const root = doc.createElement("div");
    const panel = mountWorkbenchPanel(root, api, { documentRef: doc });
    panel.setTask("fragua-core", {
      id: "task-01",
      title: "Fix edge case",
      head_sha: "e".repeat(40),
    });

    const dryRunBox = root.findByTestId("wb-pub-dry-run");
    assert.ok(dryRunBox);
    assert.equal(dryRunBox.checked, true, "dry_run must default to checked");

    await panel.controller.packageDiff({ base_dir: "/tmp/base", head_dir: "/tmp/head" });
    assert.match(root.textContent, /src\/added\.js/);
    assert.match(root.textContent, /src\/modified\.js/);
    assert.match(root.textContent, /src\/deleted\.js/);

    const useInPublishBtn = root.findByTestId("wb-diff-use-in-publish");
    assert.ok(useInPublishBtn);
    useInPublishBtn.click();
    const pubDiffInput = root.findByTestId("wb-pub-diff-sha");
    assert.equal(pubDiffInput?.value, "f".repeat(64));

    const pubRes = await panel.controller.publishTask({
      repo: "g-latam/fragua",
      base: "main",
      head: "fragua/task-01",
      title: "Fix edge case",
      diff_sha: "f".repeat(64),
      head_sha: "e".repeat(40),
      dry_run: true,
      collect_ci: true,
    });
    assert.equal(pubRes.ok, true);
    assert.equal(publishCalls.length, 1);
    assert.equal(publishCalls[0]?.dry_run, true);
    assert.match(PUBLISH_GOVERNANCE_NOTICE, /NEVER merges/i);
    assert.match(root.textContent, /merged: false/);
    assert.match(root.textContent, /accepted: false/);
    assert.match(root.textContent, /desktop-test/);

    panel.destroy();
    assert.equal(root.children.length, 0);
  });
});

describe("GUI-07 Tactile Neo-Editorial theme tokens, Cmd+K Command Palette, and global CSP audit", () => {
  const rendererDir = resolve(import.meta.dirname, "..", "src", "renderer");

  it("defines Warm Cream Paper light default tokens and Deep Charcoal dark mode tokens in styles.css", () => {
    const css = readFileSync(resolve(rendererDir, "styles.css"), "utf8");

    // Light Paper tokens
    assert.match(css, /--paper:\s*#f4ebe0/i);
    assert.match(css, /--sheet:\s*#f9f2e8/i);
    assert.match(css, /--green:\s*#cfe3b2/i);
    assert.match(css, /--ink:\s*#1d1b18/i);
    assert.match(css, /--stroke:\s*#1d1b18/i);

    // Dark Charcoal tokens
    assert.match(css, /:root\[data-theme="dark"\]/);
    assert.match(css, /--paper:\s*#0b0c11/i);
    assert.match(css, /--sheet:\s*#111318/i);
    assert.match(css, /--stroke-on:\s*#62d26f/i);

    // Tactile signatures
    assert.match(css, /\.btn-pop/);
    assert.match(css, /\.btn-ghost/);
    assert.match(css, /\.btn-danger/);
    assert.match(css, /\.kv-dotted/);
    assert.match(css, /\.chg--add/);
    assert.match(css, /\.chg--del/);
    assert.match(css, /\.chg--mod/);
  });

  it("builds and filters Cmd+K command palette items across views, projects, tasks, and quick actions", () => {
    assert.equal(STUDIO_VIEWS.length, 5);
    const items = buildCommandPaletteItems({
      projects: [{ id: "fragua-core", task_count: 2 }],
      tasks: [
        { id: "B01", project_id: "fragua-core", title: "Fix cache bug", execution_status: "completed", ci_status: "passed" },
      ],
      selectedProjectId: "fragua-core",
    });

    assert.ok(items.some((i: { id: string }) => i.id === "view:workbench"));
    assert.ok(items.some((i: { id: string }) => i.id === "action:toggle-theme"));
    assert.ok(items.some((i: { id: string }) => i.id === "project:fragua-core"));
    assert.ok(items.some((i: { id: string }) => i.id === "task:fragua-core:B01"));

    const filteredBench = filterCommandPaletteItems(items, "sma-158");
    assert.equal(filteredBench[0]?.id, "view:timeline-benchmark");

    const filteredTask = filterCommandPaletteItems(items, "cache");
    assert.equal(filteredTask[0]?.id, "task:fragua-core:B01");
  });

  it("renders Go-native smoke (usage), run (total_tokens), diff (files + bind_to_task), and publish (branch) responses cleanly", async () => {
    const doc = new FakeDocument();
    const root = doc.createElement("div");
    const mutated: string[] = [];
    const telemetryHits: number[] = [];

    const api = {
      async runModelSmoke() {
        return {
          provider: "mock",
          model: "mock-phase0",
          usage: { input_tokens: 42, output_tokens: 18 },
          total_tokens: 60,
          cost_usd: 0,
          secret_guard_verified: true,
          tool_calls: [{ id: "c1", name: "read_file" }],
        };
      },
      async runTask() {
        return {
          project_id: "fragua-demo",
          task_id: "task-01",
          attempt_id: "att-1",
          execution_status: "completed",
          steps: 2,
          total_tokens: 144,
          cost_usd: 0,
          summary: "Bounded mock run complete",
        };
      },
      async packageDiff(payload: Record<string, unknown>) {
        assert.equal(payload.bind_to_task, true);
        assert.equal(payload.project_id, "fragua-demo");
        assert.equal(payload.task_id, "task-01");
        return {
          diff_sha: "c".repeat(64),
          head_sha: "d".repeat(40),
          bound_to_task: true,
          total_bytes: 256,
          files: [{ path: "src/app.ts", status: "modified", binary: false, additions: 4, deletions: 1 }],
          patch: "--- a/src/app.ts\n+++ b/src/app.ts\n",
          artifact: { name: "diff-cccccc", kind: "diff", sha256: "c".repeat(64), size_bytes: 256, redacted: true },
        };
      },
      async publishTask() {
        return {
          project_id: "fragua-demo",
          task_id: "task-01",
          repo: "g-latam/fragua",
          branch: "fragua/task-01",
          pr_number: 1,
          pr_url: "https://github.com/g-latam/fragua/pull/1",
          diff_sha: "c".repeat(64),
          head_sha: "d".repeat(40),
          dry_run: true,
          ci_status: "pending",
        };
      },
      async pickDirectory() {
        return { canceled: false, path: "/tmp/picked-dir" };
      },
    };

    const panel = mountWorkbenchPanel(root, api, {
      documentRef: doc,
      onTaskMutated(pid: string, tid: string) {
        mutated.push(`${pid}/${tid}`);
      },
      onTelemetryMutated() {
        telemetryHits.push(1);
      },
    });

    panel.setWorkspaceDefaults({
      workspaceDir: "/tmp/ws",
      diffBaseDir: "/tmp/base",
      diffHeadDir: "/tmp/head",
    });
    panel.setTask("fragua-demo", { id: "task-01", title: "Verify parity" });

    const smokeRes = await panel.controller.runModelSmoke({ provider: "mock", max_usd: 0 });
    assert.equal(smokeRes.ok, true);
    assert.equal(telemetryHits.length, 1);

    const runRes = await panel.controller.runTask({ workspace: "/tmp/ws", provider: "mock", sandbox: "mock" });
    assert.equal(runRes.ok, true);

    const diffRes = await panel.controller.packageDiff({
      base_dir: "/tmp/base",
      head_dir: "/tmp/head",
      bind_to_task: true,
    });
    assert.equal(diffRes.ok, true);

    const pubRes = await panel.controller.publishTask({
      repo: "g-latam/fragua",
      base: "main",
      head: "fragua/task-01",
      title: "Verify parity",
      diff_sha: "c".repeat(64),
      head_sha: "d".repeat(40),
      dry_run: true,
      collect_ci: true,
    });
    assert.equal(pubRes.ok, true);

    const renderedText = root.textContent;
    assert.match(renderedText, /Smoke OK/);
    assert.match(renderedText, /42 \/ 18/);
    assert.match(renderedText, /144/);
    assert.match(renderedText, /Bound to Task/);
    assert.match(renderedText, /src\/app\.ts/);
    assert.match(renderedText, /\(\+4\/-1\)/);
    assert.match(renderedText, /g-latam\/fragua \(main <- fragua\/task-01\)/);
    assert.ok(mutated.length >= 3);
    panel.destroy();
  });

  it("verifies zero placeholders in index.html and zero innerHTML/eval/console.*/external URLs across ALL renderer files", () => {
    const html = readFileSync(resolve(rendererDir, "index.html"), "utf8");
    assert.equal(html.includes("placeholder-copy"), false, "no placeholder sections may remain in index.html");
    assert.match(html, /id="workbench-panel-root"/);
    assert.match(html, /id="approvals-stop-panel-root"/);
    assert.match(html, /id="timeline-benchmark-panel-root"/);
    assert.match(html, /id="cost-telemetry-panel-root"/);
    assert.match(html, /id="cmdk-backdrop"/);
    assert.match(html, /id="theme-toggle-btn"/);

    const allFiles = collectFiles(rendererDir, new Set([".html", ".css", ".js"]));
    assert.ok(allFiles.length >= 12, `expected all renderer files, found ${allFiles.length}`);

    for (const filePath of allFiles) {
      const content = readFileSync(filePath, "utf8");
      assert.ok(content.endsWith("\n"), `${filePath} must end with trailing newline`);
      assert.doesNotMatch(content, /https?:\/\//i, `${filePath} must not contain external http(s) URLs`);
      if (filePath.endsWith(".js")) {
        assert.doesNotMatch(content, /\.innerHTML\b|\.outerHTML\b|\binsertAdjacentHTML\b/, `${filePath} forbids innerHTML`);
        assert.doesNotMatch(content, /\beval\s*\(|\bnew\s+Function\b/, `${filePath} forbids dynamic eval`);
        assert.doesNotMatch(content, /\bconsole\.(log|warn|error|debug|info)\b/, `${filePath} forbids console.*`);
      }
      if (filePath.endsWith(".html") || filePath.endsWith(".css")) {
        assert.doesNotMatch(content, /unsafe-eval|unsafe-inline/i, `${filePath} forbids unsafe CSP directives`);
      }
    }
  });
});
