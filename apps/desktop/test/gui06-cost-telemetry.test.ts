import { describe, it } from "node:test";
import assert from "node:assert/strict";
import type { TelemetryReport } from "../src/shared/ipc.ts";
import {
  BILLING_CAVEAT_FALLBACK,
  ENERGY_DISCLOSURE_TEXT,
  buildSma158JsonReport,
  buildSma158MarkdownReport,
  createCostTelemetryController,
  evaluateBudgetGauge,
  mountCostTelemetryPanel,
} from "../src/renderer/panels/cost-telemetry.js";

class FakeElement {
  readonly tagName: string;
  readonly ownerDocument: FakeDocument;
  className = "";
  type = "";
  disabled = false;
  readonly style: Record<string, string> = {};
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

function makeReport(overrides: Partial<TelemetryReport> = {}): TelemetryReport {
  return {
    generated_at: "2026-12-19T12:00:00Z",
    benchmark_complete: false,
    partial_data: true,
    total_tasks: 2,
    implementable_tasks: 2,
    special_case_tasks: 0,
    accepted_tasks: 1,
    accepted_within_correction_limit: 1,
    special_cases_escalated_correctly: 0,
    total_attempts: 4,
    failed_attempts: 2,
    total_model_calls: 12,
    failed_model_calls: 2,
    total_input_tokens: 18000,
    total_output_tokens: 4500,
    subscription_usd: 20,
    variable_model_usd: 0,
    variable_ci_infra_usd: 0,
    total_external_variable_usd: 0,
    total_direct_cost_usd: 20,
    hardware_assumed: false,
    total_human_active_minutes: 35,
    total_human_review_minutes: 18,
    total_baseline_human_minutes: 60,
    has_human_hourly_rate: false,
    cost_per_accepted_task_usd: 20,
    external_variable_per_accepted_task_usd: 0,
    cost_per_accepted_task_available: true,
    median_review_minutes: 18,
    median_review_available: true,
    meets_median_review_threshold: true,
    active_human_time_reduction_pct: 41.67,
    active_time_reduction_available: true,
    meets_active_time_reduction_threshold: true,
    has_estimated_baselines: true,
    estimated_baseline_count: 2,
    resource_sample_count: 4,
    max_cpu_percent: 62.5,
    max_memory_mib: 3120,
    max_disk_mib: 10240,
    total_sample_duration_sec: 120,
    estimated_energy_kwh: 0.00125,
    energy_methods: ["assumed_host_watts_37.5W"],
    energy_estimate_partial: true,
    budget: {
      variable_model_usd: 0,
      variable_ci_infra_usd: 0,
      external_variable_usd: 0,
      pending_external_usd: 0,
      effective_external_usd: 0,
      authorized_limit_usd: 100,
      remaining_authorized_usd: 100,
      alert_level: "ok",
      allow_new_runs: true,
      review_required: false,
      billing_caveat: BILLING_CAVEAT_FALLBACK,
    },
    disclosures: [
      "Partial data: benchmark is not yet complete.",
      "Hardware purchase is not assumed (hardware_assumed: false).",
    ],
    tasks: [
      {
        task_id: "B01",
        category: "bug",
        attempts: 3,
        failed_attempts: 2,
        accepted: true,
        correction_rounds: 1,
        escalated_correctly: false,
        input_tokens: 12000,
        output_tokens: 3000,
        model_calls: 9,
        failed_model_calls: 2,
        costs: {
          subscription_usd: 0,
          variable_model_usd: 0,
          variable_ci_infra_usd: 0,
          human_active_minutes: 20,
          human_review_minutes: 12,
          hardware_assumed: false,
        },
        baseline_human_minutes: 40,
        baseline_source: "estimated",
      },
    ],
    ...overrides,
  };
}

describe("GUI-06 budget gauge thresholds ($0, $100, $250, $350)", () => {
  it("handles $0.00 partial data cleanly with markers at $100, $250, and $350", () => {
    const gauge = evaluateBudgetGauge(makeReport());
    assert.equal(gauge.effectiveUsd, 0);
    assert.equal(gauge.allowNewRuns, true);
    assert.equal(gauge.reviewRequired, false);
    assert.equal(gauge.bannerVariant, "tip");
    assert.deepEqual(
      gauge.markers.map((m: { usd: number }) => m.usd),
      [100, 250, 350],
    );
  });

  it("raises mandatory review warning at $250 threshold", () => {
    const report = makeReport({
      variable_model_usd: 252,
      total_external_variable_usd: 252,
      budget: {
        variable_model_usd: 252,
        variable_ci_infra_usd: 0,
        external_variable_usd: 252,
        pending_external_usd: 0,
        effective_external_usd: 252,
        authorized_limit_usd: 350,
        remaining_authorized_usd: 98,
        alert_level: "review_threshold_reached",
        allow_new_runs: true,
        review_required: true,
        billing_caveat: BILLING_CAVEAT_FALLBACK,
      },
    });
    const gauge = evaluateBudgetGauge(report);
    assert.equal(gauge.bannerVariant, "warn");
    assert.equal(gauge.reviewRequired, true);
    assert.equal(gauge.allowNewRuns, true);
    assert.match(gauge.bannerTitle, /USD 250/i);
  });

  it("halts new runs (allow_new_runs: false) at Stage 1 ($100) and Phase 0 Ceiling ($350)", () => {
    const stage1 = evaluateBudgetGauge(
      makeReport({
        budget: {
          variable_model_usd: 100,
          variable_ci_infra_usd: 0,
          external_variable_usd: 100,
          pending_external_usd: 0,
          effective_external_usd: 100,
          authorized_limit_usd: 100,
          remaining_authorized_usd: 0,
          alert_level: "stage1_cap_reached",
          allow_new_runs: false,
          review_required: false,
          billing_caveat: BILLING_CAVEAT_FALLBACK,
        },
      }),
    );
    assert.equal(stage1.allowNewRuns, false);
    assert.equal(stage1.bannerVariant, "danger");
    assert.match(stage1.bannerTitle, /Stage 1 Cap Reached/i);

    const ceiling = evaluateBudgetGauge(
      makeReport({
        budget: {
          variable_model_usd: 350,
          variable_ci_infra_usd: 0,
          external_variable_usd: 350,
          pending_external_usd: 0,
          effective_external_usd: 350,
          authorized_limit_usd: 350,
          remaining_authorized_usd: 0,
          alert_level: "ceiling_reached",
          allow_new_runs: false,
          review_required: true,
          billing_caveat: BILLING_CAVEAT_FALLBACK,
        },
      }),
    );
    assert.equal(ceiling.allowNewRuns, false);
    assert.equal(ceiling.bannerVariant, "danger");
    assert.equal(ceiling.pctOfCeiling, 100);
    assert.match(ceiling.bannerTitle, /Phase 0 Ceiling Reached/i);
  });
});

describe("GUI-06 SMA-158 report builders and DOM panel rendering", () => {
  it("builds deterministic JSON and Markdown reports with failed attempts, cost separation, energy disclosure, and billing caveat", () => {
    const report = makeReport();
    const jsonStr = buildSma158JsonReport(report);
    const parsed = JSON.parse(jsonStr) as {
      costs_separated: { hardware_assumed: boolean; subscription_usd: number; variable_model_usd: number };
      attempts: { total_attempts: number; failed_attempts: number };
      host_resources_and_energy: { energy_disclosure: string };
      tasks: Array<{ task_id: string; failed_attempts: number }>;
    };

    assert.equal(parsed.costs_separated.hardware_assumed, false);
    assert.equal(parsed.costs_separated.subscription_usd, 20);
    assert.equal(parsed.costs_separated.variable_model_usd, 0);
    assert.equal(parsed.attempts.total_attempts, 4);
    assert.equal(parsed.attempts.failed_attempts, 2);
    assert.equal(parsed.tasks[0]?.task_id, "B01");
    assert.equal(parsed.tasks[0]?.failed_attempts, 2);
    assert.equal(parsed.host_resources_and_energy.energy_disclosure, ENERGY_DISCLOSURE_TEXT);

    const md = buildSma158MarkdownReport(report);
    assert.match(md, /SMA-158 Cost & Telemetry Report/);
    assert.match(md, /Hardware assumed: false/);
    assert.match(md, /Failed attempts: 2/);
    assert.match(md, /BASELINE\.md/);
    assert.match(md, /NOT a calibrated hardware power meter/i);
    assert.match(md, /do NOT guarantee exact external provider billing cutoffs/i);
  });

  it("mounts panel, renders telemetry cards, billing caveat, failed attempts, and export actions", async () => {
    const report = makeReport();
    const api = {
      async getTelemetryReport(): Promise<TelemetryReport> {
        return report;
      },
    };

    const doc = new FakeDocument();
    const root = doc.createElement("div");
    const panel = mountCostTelemetryPanel(root, api, { documentRef: doc });

    await panel.refresh();
    const text = root.textContent;
    assert.match(text, /USD 100 · Stage 1 Cap/);
    assert.match(text, /USD 250 · Mandatory Review/);
    assert.match(text, /USD 350 · Phase 0 Ceiling/);
    assert.match(text, /hardware_assumed: false/);
    assert.match(text, /4 \(2 fail\)/);
    assert.match(text, /NOT a calibrated hardware power meter/i);
    assert.match(text, /do NOT guarantee exact external provider billing cutoffs/i);
    assert.match(text, /B01/);
    assert.match(text, /3120 MiB/);

    const exportMdBtn = root.findByTestId("ct-export-md-btn");
    assert.ok(exportMdBtn);
    exportMdBtn.click();
    assert.match(root.textContent, /Prepared SMA-158 Markdown export/);

    const ctrl = createCostTelemetryController(null);
    await ctrl.refresh();
    assert.ok(ctrl.getState().error);

    panel.destroy();
    assert.equal(root.children.length, 0);
  });
});
