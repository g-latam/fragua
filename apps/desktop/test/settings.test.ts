import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  createSettingsController,
  formatConnectionBadge,
  mountSettingsPanel,
} from "../src/renderer/panels/settings.js";

class FakeClassList {
  #set = new Set<string>();
  constructor(initial = "") {
    for (const cls of initial.split(/\s+/).filter(Boolean)) this.#set.add(cls);
  }
  add(...names: string[]): void {
    for (const n of names) if (n) this.#set.add(n);
  }
  remove(...names: string[]): void {
    for (const n of names) this.#set.delete(n);
  }
  toggle(name: string, force?: boolean): boolean {
    if (force === undefined) {
      if (this.#set.has(name)) {
        this.#set.delete(name);
        return false;
      }
      this.#set.add(name);
      return true;
    }
    if (force) this.#set.add(name);
    else this.#set.delete(name);
    return force;
  }
  contains(name: string): boolean {
    return this.#set.has(name);
  }
}

class FakeElement {
  readonly tagName: string;
  readonly ownerDocument: FakeDocument;
  readonly children: FakeElement[] = [];
  readonly attrs = new Map<string, string>();
  readonly listeners = new Map<string, Array<(ev: unknown) => void>>();
  value = "";
  type = "";
  checked = false;
  disabled = false;
  #textContent = "";
  #classList = new FakeClassList();

  constructor(tagName: string, doc: FakeDocument) {
    this.tagName = tagName.toUpperCase();
    this.ownerDocument = doc;
  }
  get className(): string {
    return "";
  }
  set className(val: string) {
    this.#classList = new FakeClassList(val);
  }
  get classList(): FakeClassList {
    return this.#classList;
  }
  get firstChild(): FakeElement | null {
    return this.children[0] ?? null;
  }
  get textContent(): string {
    if (this.children.length === 0) return this.#textContent;
    return this.#textContent + this.children.map((c) => c.textContent).join(" ");
  }
  set textContent(v: string) {
    this.#textContent = String(v ?? "");
    this.children.length = 0;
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
  setAttribute(k: string, v: string): void {
    this.attrs.set(k, String(v));
  }
  getAttribute(k: string): string | null {
    return this.attrs.get(k) ?? null;
  }
  addEventListener(ev: string, fn: (e: unknown) => void): void {
    const list = this.listeners.get(ev) ?? [];
    list.push(fn);
    this.listeners.set(ev, list);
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

function makeSampleSettings() {
  return {
    orchestration: {
      framework: "Fragua Self-Hosted Go Orchestrator (Zero-Dependency Stdlib)",
      execution_mode: "local-host-loopback",
      isolation_driver: "Lima / Apple Virtualization (vz)",
      manifest_path: "infra/lima/factory.yaml",
      state_dir: "/tmp/fragua-demo/state",
      pilot_env_path: "/Users/seto/.config/fragua/pilot.env",
      pilot_env_present: false,
      guardrails: {
        no_auto_merge: true,
        no_auto_deploy: true,
        human_only_approvals: true,
        secret_guard_enabled: true,
        loopback_only_api: true,
        concurrency: 1,
        stage1_cap_usd: 100,
        review_threshold_usd: 250,
        phase0_ceiling_usd: 350,
      },
      pipeline: [
        { order: 1, id: "control_plane", label: "Local API & Durable Store", boundary: "127.0.0.1 loopback", status_note: "FileStore" },
        { order: 2, id: "plan_gate", label: "Plan Approval Gate", boundary: "human + SHA-256", status_note: "Blocks worker" },
      ],
    },
    stages: [
      {
        id: "smoke",
        label: "Model Smoke & Secret Guard",
        role: "Pre-flight check",
        provider: "mock",
        model: "mock-phase0",
        api_key_env: "OPENAI_API_KEY",
        api_key_configured: false,
        sandbox: "local",
        max_usd: 0.05,
      },
      {
        id: "implementation",
        label: "Scoped Worker Execution",
        role: "Bounded tool loop",
        provider: "openai",
        model: "gpt-5-mini",
        api_key_env: "OPENAI_API_KEY",
        api_key_configured: false,
        sandbox: "lima",
        max_usd: 5.0,
      },
    ],
    integrations: {
      issue_sources: {
        active_source: "both",
        linear: {
          enabled: true,
          connected: false,
          status: "missing_api_key",
          workspace: "g-latam",
          team: "Smartie",
          project: "P-SMA-7",
          api_key_env: "LINEAR_API_KEY",
          api_key_configured: false,
          scope_note: "Phase 0 policy: automatic Linear sync is out of scope.",
        },
        github_issues: {
          enabled: true,
          connected: true,
          status: "connected",
          repo: "g-latam/fragua",
          token_env: "GITHUB_TOKEN",
          token_configured: false,
          gh_cli_installed: true,
          gh_cli_authenticated: true,
          gh_account: "seto-dev",
          gh_scopes: ["gist", "read:org", "repo"],
          connection_mechanism: "gh_cli",
        },
      },
      github_pr: {
        enabled: true,
        connected: true,
        status: "gh_cli_authenticated_dry_run_only",
        repo: "g-latam/fragua",
        remote: "origin",
        remote_url: "git@github.com:g-latam/fragua.git",
        default_base: "main",
        token_env: "GITHUB_TOKEN",
        token_configured: false,
        gh_cli_installed: true,
        gh_cli_authenticated: true,
        gh_account: "seto-dev",
        gh_scopes: ["gist", "read:org", "repo"],
        missing_workflow_scope: true,
        dry_run_default: true,
        auto_merge_allowed: false,
        human_publish_approval_required: true,
        protected_branches: ["main", "master", "release/*"],
      },
    },
    persisted: false,
  };
}

describe("Settings panel (orchestration framework, stage models, Linear/GitHub connections)", () => {
  it("formats connection badge states accurately", () => {
    assert.equal(formatConnectionBadge(true, "connected").variant, "status-ok");
    assert.equal(formatConnectionBadge(true, "gh_cli_authenticated_dry_run_only").variant, "status-warn");
    assert.equal(formatConnectionBadge(false, "missing_api_key").variant, "status-warn");
    assert.equal(formatConnectionBadge(false, "disabled").variant, "status-muted");
    assert.equal(formatConnectionBadge(false, "disconnected").variant, "status-err");
  });

  it("rejects raw keys in env var inputs before calling updateSettings", async () => {
    let called = 0;
    const ctrl = createSettingsController({
      async getSettings() {
        return makeSampleSettings();
      },
      async updateSettings() {
        called += 1;
        return makeSampleSettings();
      },
    });

    const badStage = await ctrl.save({
      stages: [{ id: "smoke", provider: "openai", model: "gpt-5-mini", api_key_env: "sk-raw-123456" }],
    });
    assert.equal(badStage.ok, false);

    const badLinear = await ctrl.save({
      linear: { api_key_env: "lin_api_raw123" },
    });
    assert.equal(badLinear.ok, false);
    assert.equal(called, 0);
  });

  it("mounts Settings panel and renders orchestration pipeline, stage models, Linear, GitHub Issues, and GitHub PR status", async () => {
    const doc = new FakeDocument();
    const root = doc.createElement("div");
    let savedPayload: unknown = null;

    const panel = mountSettingsPanel(
      root,
      {
        async getSettings() {
          return makeSampleSettings();
        },
        async updateSettings(payload: unknown) {
          savedPayload = payload;
          return { ...makeSampleSettings(), persisted: true, updated_at: "2026-12-21T16:30:00Z" };
        },
      },
      { documentRef: doc },
    );

    await panel.refresh();
    const text = root.textContent;
    assert.match(text, /Fragua Self-Hosted Go Orchestrator/);
    assert.match(text, /Model Smoke & Secret Guard/);
    assert.match(text, /Scoped Worker Execution/);
    assert.match(text, /seto-dev/);
    assert.match(text, /API Key Env Missing/);
    assert.match(text, /gh CLI Ready \(Dry-Run\)/);
    assert.equal(root.findByTestId("st-ghpr-workflow-warn")?.classList.contains("is-hidden"), false);

    const res = await panel.controller.save({ active_source: "linear" });
    assert.equal(res.ok, true);
    assert.deepEqual(savedPayload, { active_source: "linear" });
    panel.destroy();
  });
});
