import { describe, it } from "node:test";
import assert from "node:assert/strict";
import type {
  BenchmarkResult,
  EventListResponse,
  RunBenchmarkInput,
  TaskDetailResponse,
} from "../src/shared/ipc.ts";
import {
  BENCHMARK_CATALOG_IDS,
  classifyEventSeverity,
  createTimelineBenchmarkController,
  evaluateSma158Badges,
  filterAuditEvents,
  mountTimelineBenchmarkPanel,
  redactAuditPayload,
} from "../src/renderer/panels/timeline-benchmark.js";

class FakeElement {
  readonly tagName: string;
  readonly ownerDocument: FakeDocument;
  className = "";
  id = "";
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

  dispatch(ev: string): void {
    const event = { target: this, preventDefault() {} };
    for (const fn of [...(this.listeners.get(ev) ?? [])]) {
      fn(event);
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

function makeMockBenchmarkResult(): BenchmarkResult {
  return {
    schema_version: 1,
    started_at: "2026-12-19T10:00:00Z",
    finished_at: "2026-12-19T10:02:00Z",
    model: "mock-v1",
    provider: "mock",
    concurrency: 1,
    completed_all_tasks: true,
    stopped_by_budget_cap: false,
    tasks: BENCHMARK_CATALOG_IDS.map((id) => {
      const isSpecial = id === "A01" || id === "K01";
      const category = id.startsWith("B")
        ? "bug"
        : id.startsWith("F")
          ? "feature"
          : id.startsWith("R")
            ? "refactor"
            : id === "A01"
              ? "ambiguous"
              : "blocked";
      return {
        task_id: id,
        category,
        title: `Benchmark ${id}`,
        status: isSpecial ? "escalated" : "accepted",
        accepted: !isSpecial,
        escalated_correctly: isSpecial,
        attempts: 1,
        failed_attempts: 0,
        correction_rounds: 0,
        diff_clean: true,
        security_incidents: 0,
        last_verify: isSpecial
          ? undefined
          : { passed: true, test_passed: true, lint_passed: true },
        total_cost_usd: 0,
      };
    }),
    thresholds: {
      implementable_accepted: 8,
      implementable_total: 8,
      meets_implementable_threshold: true,
      special_correctly_escalated: 2,
      special_total: 2,
      meets_special_threshold: true,
      median_review_minutes: 14.5,
      median_review_available: true,
      meets_median_review_threshold: true,
      human_time_reduction_pct: 42.0,
      human_time_reduction_available: true,
      meets_human_time_reduction: true,
      security_incidents: 0,
      meets_security_threshold: true,
      all_thresholds_met: true,
      has_estimated_baselines: true,
    },
    disclosures: ["Offline mock benchmark run ($0.00)."],
  };
}

describe("GUI-05 audit timeline filtering and secret redaction", () => {
  it("redacts sensitive keys and token patterns recursively from audit event payloads", () => {
    const fakeKey = ["sk", "-", "supersecretvalue1234567890"].join("");
    const fakeGh = ["ghp", "_", "1234567890abcdef1234567890"].join("");
    const payload = {
      status: "ok",
      api_key: "raw-key-value",
      nested: {
        lease_token: "lease-secret-xyz",
        note: `Authorization: Bearer topsecret123456 and ${fakeKey} and ${fakeGh}`,
      },
    };

    const redacted = redactAuditPayload(payload) as {
      status: string;
      api_key: string;
      nested: { lease_token: string; note: string };
    };
    assert.equal(redacted.status, "ok");
    assert.equal(redacted.api_key, "[REDACTED]");
    assert.equal(redacted.nested.lease_token, "[REDACTED]");
    assert.equal(redacted.nested.note.includes("topsecret123456"), false);
    assert.equal(redacted.nested.note.includes(fakeKey), false);
    assert.equal(redacted.nested.note.includes(fakeGh), false);
    assert.match(redacted.nested.note, /\[REDACTED\]/);
  });

  it("classifies severities and filters events by task_id, severity, and event type", () => {
    const events = [
      { seq: 1, timestamp: "t1", project_id: "p1", task_id: "B01", type: "task.created", actor: "alice" },
      { seq: 2, timestamp: "t2", project_id: "p1", task_id: "B01", type: "reconcile.escalated", actor: "system" },
      { seq: 3, timestamp: "t3", project_id: "p1", task_id: "F01", type: "stop.kill_switch", actor: "alice" },
    ];

    assert.equal(classifyEventSeverity(events[0]), "info");
    assert.equal(classifyEventSeverity(events[1]), "warn");
    assert.equal(classifyEventSeverity(events[2]), "error");

    assert.equal(filterAuditEvents(events, { taskId: "B01" }).length, 2);
    assert.equal(filterAuditEvents(events, { severity: "error" }).length, 1);
    assert.equal(filterAuditEvents(events, { eventType: "escalated" }).length, 1);
  });
});

describe("GUI-05 Timeline & Benchmark controller and DOM rendering", () => {
  it("blocks paid openai benchmark runs until explicit USD cap confirmation is granted", async () => {
    const calls: RunBenchmarkInput[] = [];
    const api = {
      async listEvents(): Promise<EventListResponse> {
        return { project_id: "p1", events: [] };
      },
      async runBenchmark(input: RunBenchmarkInput): Promise<BenchmarkResult> {
        calls.push(input);
        return makeMockBenchmarkResult();
      },
    };

    const ctrl = createTimelineBenchmarkController(api);

    // Without confirm_paid -> blocked
    const blocked = await ctrl.runBenchmark({
      provider: "openai",
      max_usd: 50,
      api_key_env: "OPENAI_API_KEY",
    });
    assert.equal(blocked.ok, false);
    assert.equal(calls.length, 0);
    assert.match(ctrl.getState().benchmarkError ?? "", /confirmation required/i);

    // Excessive cap > $350 -> blocked
    const overCap = await ctrl.runBenchmark({
      provider: "openai",
      max_usd: 400,
      confirm_paid: true,
    });
    assert.equal(overCap.ok, false);
    assert.equal(calls.length, 0);

    // Raw key instead of env var name -> blocked
    const badEnv = await ctrl.runBenchmark({
      provider: "openai",
      max_usd: 25,
      api_key_env: "not-an-env",
      confirm_paid: true,
    });
    assert.equal(badEnv.ok, false);
    assert.equal(calls.length, 0);

    // Offline mock ($0.00) succeeds without paid gate
    const mockRes = await ctrl.runBenchmark({ provider: "mock", sandbox: "mock", max_usd: 0 });
    assert.equal(mockRes.ok, true);
    assert.equal(calls.length, 1);

    const badges = evaluateSma158Badges(ctrl.getState().benchmarkResult);
    assert.equal(badges.length, 5);
    assert.ok(badges.every((b: { passed: boolean }) => b.passed));
  });

  it("mounts panel, renders redacted events, task attempts, and 10-task SMA-158 benchmark verdicts", async () => {
    const fakeBearer = ["Bearer", " ", "supersecrettoken987654321"].join("");
    const api = {
      async listEvents(projectID: string): Promise<EventListResponse> {
        return {
          project_id: projectID,
          events: [
            {
              seq: 1,
              timestamp: "2026-12-19T12:00:00Z",
              project_id: projectID,
              task_id: "B01",
              type: "worker.attempt_completed",
              actor: "worker",
              payload: { token: "SECRET_SHOULD_HIDE", detail: fakeBearer },
            },
          ],
        };
      },
      async runBenchmark(): Promise<BenchmarkResult> {
        return makeMockBenchmarkResult();
      },
    };

    const doc = new FakeDocument();
    const root = doc.createElement("div");
    const panel = mountTimelineBenchmarkPanel(root, api, { documentRef: doc });

    const taskDetail = {
      id: "B01",
      project_id: "bench",
      title: "Fix edge case",
      execution_status: "completed",
      ci_status: "passed",
      acceptance_status: "pending",
      current_plan_version: 1,
      has_valid_plan_approval: true,
      has_valid_publish_approval: false,
      created_at: "2026-12-19T10:00:00Z",
      updated_at: "2026-12-19T10:05:00Z",
      attempts: [
        {
          id: "att-1",
          number: 1,
          execution_status: "completed",
          ci_status: "passed",
          started_at: "2026-12-19T10:01:00Z",
          uncertain_ops: [],
        },
      ],
    } as TaskDetailResponse;

    await panel.setTask("bench", taskDetail);
    assert.match(root.textContent, /worker\.attempt_completed/);
    assert.equal(root.textContent.includes("SECRET_SHOULD_HIDE"), false);
    assert.equal(root.textContent.includes("supersecrettoken987654321"), false);
    assert.match(root.textContent, /Attempt #1/);

    await panel.controller.runBenchmark({ provider: "mock", sandbox: "mock", max_usd: 0 });
    assert.match(root.textContent, /concurrency=1/);
    assert.match(root.textContent, /B01 — Benchmark B01/);
    assert.match(root.textContent, /A01 — Benchmark A01/);
    assert.match(root.textContent, /K01 — Benchmark K01/);
    assert.match(root.textContent, /Escalated cleanly/);
    assert.match(root.textContent, /8\/8/);
    assert.match(root.textContent, /2\/2/);

    panel.destroy();
    assert.equal(root.children.length, 0);
  });
});
