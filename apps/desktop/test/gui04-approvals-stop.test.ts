import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import type {
  Approval,
  ApprovalStatusResponse,
  PlanApprovalInput,
  PublishApprovalInput,
  RecordPlanInput,
  RecordPlanResponse,
  StopReport,
  StopTaskInput,
  TaskDetailResponse,
} from "../src/shared/ipc.ts";
import {
  GOVERNANCE_BANNER_TEXT,
  STOP_DISCLOSURE_TEXT,
  createApprovalsStopController,
  mountApprovalsStopPanel,
} from "../src/renderer/panels/approvals-stop.js";

interface FakeApiState {
  task: TaskDetailResponse;
  approvalStatus: ApprovalStatusResponse;
  recordPlanCalls: RecordPlanInput[];
  planApprovalCalls: PlanApprovalInput[];
  publishApprovalCalls: PublishApprovalInput[];
  stopTaskCalls: StopTaskInput[];
  getTaskCalls: Array<[string, string]>;
  getApprovalStatusCalls: Array<[string, string]>;
  nextPlanApprovalError?: Error;
  nextPublishApprovalError?: Error;
  nextRecordPlanError?: Error;
  nextStopError?: Error;
  nextStopReport?: StopReport;
}

function makeTask(overrides: Partial<TaskDetailResponse> = {}): TaskDetailResponse {
  return {
    id: "task-gui04",
    project_id: "fragua-demo",
    title: "Implement SHA-bound approval gate",
    description: "Ensure human-only SHA-bound approvals and local kill switch.",
    execution_status: "awaiting_plan_approval",
    ci_status: "passed",
    acceptance_status: "pending",
    base_sha: "1111111111111111111111111111111111111111",
    diff_sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    head_sha: "2222222222222222222222222222222222222222",
    current_plan_version: 2,
    plans: [
      {
        version: 1,
        summary: "Initial plan draft",
        content_hash: "planhash-v1-0000000000000000000000000000000000000000000000000001",
        created_at: "2026-04-01T10:00:00.000Z",
      },
      {
        version: 2,
        summary: "Add stale hash detection and local stop report",
        content_hash: "planhash-v2-0000000000000000000000000000000000000000000000000002",
        created_at: "2026-04-01T10:15:00.000Z",
      },
    ],
    approvals: [
      {
        id: "appr-1",
        scope: "plan",
        approver: "alice",
        actor_type: "human",
        plan_version: 1,
        plan_hash: "planhash-v1-0000000000000000000000000000000000000000000000000001",
        decision: "rejected",
        reason: "Needs emergency stop disclosure",
        created_at: "2026-04-01T10:05:00.000Z",
      },
    ],
    artifacts: [
      {
        id: "art-diff",
        kind: "diff",
        path: "artifacts/task-gui04/patch.diff",
        sha256: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
        size_bytes: 2048,
        redacted: true,
        created_at: "2026-04-01T10:20:00.000Z",
      },
      {
        id: "art-log",
        kind: "test_log",
        path: "artifacts/task-gui04/ci.log",
        sha256: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
        size_bytes: 512,
        redacted: true,
        created_at: "2026-04-01T10:21:00.000Z",
      },
    ],
    has_valid_plan_approval: false,
    has_valid_publish_approval: false,
    created_at: "2026-04-01T09:50:00.000Z",
    updated_at: "2026-04-01T10:21:00.000Z",
    ...overrides,
  };
}

function makeApprovalStatus(overrides: Partial<ApprovalStatusResponse> = {}): ApprovalStatusResponse {
  return {
    has_valid_plan_approval: false,
    has_valid_publish_approval: false,
    current_plan_version: 2,
    current_plan_hash: "planhash-v2-0000000000000000000000000000000000000000000000000002",
    diff_sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    head_sha: "2222222222222222222222222222222222222222",
    ...overrides,
  };
}

function createFakeApi(
  taskOverrides: Partial<TaskDetailResponse> = {},
  statusOverrides: Partial<ApprovalStatusResponse> = {},
) {
  const state: FakeApiState = {
    task: makeTask(taskOverrides),
    approvalStatus: makeApprovalStatus(statusOverrides),
    recordPlanCalls: [],
    planApprovalCalls: [],
    publishApprovalCalls: [],
    stopTaskCalls: [],
    getTaskCalls: [],
    getApprovalStatusCalls: [],
  };

  const api = {
    async getTask(projectID: string, taskID: string): Promise<TaskDetailResponse> {
      state.getTaskCalls.push([projectID, taskID]);
      return structuredClone(state.task);
    },
    async getApprovalStatus(projectID: string, taskID: string): Promise<ApprovalStatusResponse> {
      state.getApprovalStatusCalls.push([projectID, taskID]);
      return structuredClone(state.approvalStatus);
    },
    async recordPlan(input: RecordPlanInput): Promise<RecordPlanResponse> {
      state.recordPlanCalls.push(input);
      if (state.nextRecordPlanError) {
        const err = state.nextRecordPlanError;
        state.nextRecordPlanError = undefined;
        throw err;
      }
      const nextVersion = (state.task.current_plan_version ?? 0) + 1;
      const nextHash = `planhash-v${nextVersion}-ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff`;
      const createdAt = "2026-04-01T11:00:00.000Z";
      const existingPlans = state.task.plans ? [...state.task.plans] : [];
      state.task = {
        ...state.task,
        current_plan_version: nextVersion,
        plans: [
          ...existingPlans,
          {
            version: nextVersion,
            summary: input.summary,
            content_hash: nextHash,
            created_at: createdAt,
          },
        ],
        has_valid_plan_approval: false,
      };
      state.approvalStatus = {
        ...state.approvalStatus,
        current_plan_version: nextVersion,
        current_plan_hash: nextHash,
        has_valid_plan_approval: false,
      };
      return {
        project_id: input.project_id,
        task_id: input.task_id,
        plan_version: nextVersion,
        plan_hash: nextHash,
        summary: input.summary,
        ...(input.files ? { files: input.files } : {}),
        created_at: createdAt,
      };
    },
    async approvePlan(input: PlanApprovalInput): Promise<Approval> {
      state.planApprovalCalls.push(input);
      if (state.nextPlanApprovalError) {
        const err = state.nextPlanApprovalError;
        state.nextPlanApprovalError = undefined;
        throw err;
      }
      const approval: Approval = {
        id: `appr-plan-${state.planApprovalCalls.length}`,
        scope: "plan",
        approver: input.approver ?? "unknown",
        actor_type: "human",
        plan_version: input.plan_version,
        plan_hash: input.plan_hash,
        decision: input.decision,
        ...(input.reason ? { reason: input.reason } : {}),
        created_at: "2026-04-01T11:10:00.000Z",
      };
      state.task = {
        ...state.task,
        approvals: [...(state.task.approvals ?? []), approval],
        has_valid_plan_approval: input.decision === "approved",
      };
      state.approvalStatus = {
        ...state.approvalStatus,
        has_valid_plan_approval: input.decision === "approved",
      };
      return approval;
    },
    async approvePublish(input: PublishApprovalInput): Promise<Approval> {
      state.publishApprovalCalls.push(input);
      if (state.nextPublishApprovalError) {
        const err = state.nextPublishApprovalError;
        state.nextPublishApprovalError = undefined;
        throw err;
      }
      const approval: Approval = {
        id: `appr-pub-${state.publishApprovalCalls.length}`,
        scope: "publish",
        approver: input.approver ?? "unknown",
        actor_type: "human",
        bound_diff_sha: input.diff_sha,
        bound_head_sha: input.head_sha,
        decision: input.decision,
        ...(input.reason ? { reason: input.reason } : {}),
        created_at: "2026-04-01T11:20:00.000Z",
      };
      state.task = {
        ...state.task,
        approvals: [...(state.task.approvals ?? []), approval],
        has_valid_publish_approval: input.decision === "approved",
      };
      state.approvalStatus = {
        ...state.approvalStatus,
        has_valid_publish_approval: input.decision === "approved",
      };
      return approval;
    },
    async stopTask(input: StopTaskInput): Promise<StopReport> {
      state.stopTaskCalls.push(input);
      if (state.nextStopError) {
        const err = state.nextStopError;
        state.nextStopError = undefined;
        throw err;
      }
      const report: StopReport = state.nextStopReport ?? {
        project_id: input.project_id,
        task_id: input.task_id,
        attempt_id: "att-1",
        stop_latch_persisted: true,
        cancel_invoked: true,
        sandbox_stopped: true,
        execution_status: "stopped",
        confirmed_stopped: true,
        external_reverted: false,
        potentially_completed_ops: [
          {
            id: "op-1",
            kind: "git_push",
            intent: "Push feature branch to remote",
            started_at: "2026-04-01T11:29:00.000Z",
            outcome: "unknown",
            notes: "Connection interrupted mid-push; verify remote state manually",
          },
        ],
        stopped_at: "2026-04-01T11:30:00.000Z",
      };
      state.task = {
        ...state.task,
        execution_status: report.execution_status,
      };
      return report;
    },
  };

  return { api, state };
}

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
  colSpan = 1;
  readonly attributes = new Map<string, string>();
  readonly children: FakeElement[] = [];
  readonly listeners = new Map<string, Array<(ev: unknown) => void>>();
  private _textContent = "";

  constructor(tagName: string, ownerDocument: FakeDocument) {
    this.tagName = tagName.toUpperCase();
    this.ownerDocument = ownerDocument;
  }

  get textContent(): string {
    if (this.children.length === 0) {
      return this._textContent;
    }
    return this._textContent + this.children.map((c) => c.textContent).join("");
  }

  set textContent(val: string) {
    this._textContent = String(val ?? "");
    this.children.length = 0;
  }

  get firstChild(): FakeElement | null {
    return this.children[0] ?? null;
  }

  readonly classList = {
    add: (...tokens: string[]) => {
      const set = new Set(this.className.split(/\s+/).filter(Boolean));
      for (const t of tokens) set.add(t);
      this.className = Array.from(set).join(" ");
    },
    remove: (...tokens: string[]) => {
      const set = new Set(this.className.split(/\s+/).filter(Boolean));
      for (const t of tokens) set.delete(t);
      this.className = Array.from(set).join(" ");
    },
    toggle: (token: string, force?: boolean) => {
      const set = new Set(this.className.split(/\s+/).filter(Boolean));
      const shouldAdd = force !== undefined ? force : !set.has(token);
      if (shouldAdd) set.add(token);
      else set.delete(token);
      this.className = Array.from(set).join(" ");
      return shouldAdd;
    },
    contains: (token: string) => this.className.split(/\s+/).includes(token),
  };

  setAttribute(name: string, value: string): void {
    this.attributes.set(name, String(value));
    if (name === "id") this.id = String(value);
    if (name === "class") this.className = String(value);
  }

  getAttribute(name: string): string | null {
    return this.attributes.get(name) ?? null;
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

  addEventListener(event: string, listener: (ev: unknown) => void): void {
    const list = this.listeners.get(event) ?? [];
    list.push(listener);
    this.listeners.set(event, list);
  }

  removeEventListener(event: string, listener: (ev: unknown) => void): void {
    const list = this.listeners.get(event);
    if (!list) return;
    const idx = list.indexOf(listener);
    if (idx >= 0) list.splice(idx, 1);
  }

  dispatch(event: string, payload: Record<string, unknown> = {}): void {
    const list = this.listeners.get(event) ?? [];
    const ev = { target: this, preventDefault() {}, ...payload };
    for (const fn of [...list]) {
      fn(ev);
    }
  }

  findAll(predicate: (el: FakeElement) => boolean): FakeElement[] {
    const out: FakeElement[] = [];
    if (predicate(this)) out.push(this);
    for (const child of this.children) {
      out.push(...child.findAll(predicate));
    }
    return out;
  }

  findByTestId(testId: string): FakeElement | null {
    return this.findAll((el) => el.getAttribute("data-testid") === testId)[0] ?? null;
  }
}

class FakeDocument {
  createElement(tag: string): FakeElement {
    return new FakeElement(tag, this);
  }
}

describe("GUI-04 approvals & stop controller — loading, plans, and artifacts", () => {
  it("loads task and approval status, captures inspected SHA snapshot, and exposes permanent governance banners", async () => {
    const { api, state } = createFakeApi();
    const ctrl = createApprovalsStopController(api);

    await ctrl.loadTask("fragua-demo", "task-gui04");
    const snap = ctrl.getState();

    assert.equal(state.getTaskCalls.length, 1);
    assert.equal(state.getApprovalStatusCalls.length, 1);
    assert.equal(snap.projectId, "fragua-demo");
    assert.equal(snap.taskId, "task-gui04");
    assert.equal(snap.task?.plans?.length, 2);
    assert.equal(snap.task?.artifacts?.length, 2);
    assert.equal(snap.inspected.plan_version, 2);
    assert.equal(
      snap.inspected.plan_hash,
      "planhash-v2-0000000000000000000000000000000000000000000000000002",
    );
    assert.equal(snap.inspected.base_sha, "1111111111111111111111111111111111111111");
    assert.equal(
      snap.inspected.diff_sha,
      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    );
    assert.equal(snap.inspected.head_sha, "2222222222222222222222222222222222222222");
    assert.equal(snap.stale.anyStale, false);
    assert.equal(snap.gates.canSubmitPlanApproval, true);
    assert.equal(snap.gates.canSubmitPublishApproval, true);
    assert.match(GOVERNANCE_BANNER_TEXT, /No auto-merge/i);
    assert.match(GOVERNANCE_BANNER_TEXT, /No automatic deployment/i);
    assert.match(GOVERNANCE_BANNER_TEXT, /actor_type:\s*"human"/);
    assert.match(STOP_DISCLOSURE_TEXT, /external_reverted:\s*false/);
    assert.match(STOP_DISCLOSURE_TEXT, /NEVER reverts commits or PRs/i);
  });

  it("records a new immutable plan revision with files array and refreshes task + approval status", async () => {
    const { api, state } = createFakeApi();
    const ctrl = createApprovalsStopController(api);
    await ctrl.loadTask("fragua-demo", "task-gui04");

    const emptyRes = await ctrl.submitRecordPlan({
      summary: "   ",
      files: "a.js, b.js",
      actor: "alice",
    });
    assert.equal(emptyRes.ok, false);
    assert.equal(state.recordPlanCalls.length, 0);

    const res = await ctrl.submitRecordPlan({
      summary: "Tighten SHA lock and add kill-switch confirmation",
      files: "apps/desktop/src/renderer/panels/approvals-stop.js, apps/desktop/test/gui04-approvals-stop.test.ts",
      actor: "alice",
    });

    assert.equal(res.ok, true);
    assert.equal(state.recordPlanCalls.length, 1);
    assert.deepEqual(state.recordPlanCalls[0], {
      project_id: "fragua-demo",
      task_id: "task-gui04",
      summary: "Tighten SHA lock and add kill-switch confirmation",
      files: [
        "apps/desktop/src/renderer/panels/approvals-stop.js",
        "apps/desktop/test/gui04-approvals-stop.test.ts",
      ],
      actor: "alice",
    });

    const snap = ctrl.getState();
    assert.equal(snap.inspected.plan_version, 3);
    assert.match(snap.inspected.plan_hash, /^planhash-v3-/);
    assert.equal(snap.stale.planStale, false);
    assert.equal(snap.task?.plans?.length, 3);
    assert.equal(state.getTaskCalls.length, 2);
    assert.equal(state.getApprovalStatusCalls.length, 2);
  });
});

describe("GUI-04 strict SHA-bound human approvals (plan & publish)", () => {
  it("submits valid human plan approval bound strictly to inspected plan_version and plan_hash with actor_type: human", async () => {
    const { api, state } = createFakeApi();
    const ctrl = createApprovalsStopController(api);
    await ctrl.loadTask("fragua-demo", "task-gui04");

    const res = await ctrl.submitPlanApproval({
      approver: "seto",
      decision: "approved",
      reason: "Plan v2 covers all safety requirements",
    });

    assert.equal(res.ok, true);
    assert.equal(state.planApprovalCalls.length, 1);
    assert.deepEqual(state.planApprovalCalls[0], {
      project_id: "fragua-demo",
      task_id: "task-gui04",
      approver: "seto",
      actor_type: "human",
      plan_version: 2,
      plan_hash: "planhash-v2-0000000000000000000000000000000000000000000000000002",
      decision: "approved",
      reason: "Plan v2 covers all safety requirements",
    });
    assert.equal(ctrl.getState().approvalStatus?.has_valid_plan_approval, true);
  });

  it("refuses plan approval when no plan exists, when plan_hash is empty, when approver is empty, or when actor_type is non-human", async () => {
    const noPlanHarness = createFakeApi(
      { current_plan_version: 0, plans: [] },
      { current_plan_version: 0, current_plan_hash: "" },
    );
    const ctrlNoPlan = createApprovalsStopController(noPlanHarness.api);
    await ctrlNoPlan.loadTask("fragua-demo", "task-gui04");

    assert.equal(ctrlNoPlan.getState().gates.canSubmitPlanApproval, false);
    const r1 = await ctrlNoPlan.submitPlanApproval({ approver: "seto", decision: "approved" });
    assert.equal(r1.ok, false);
    assert.equal(noPlanHarness.state.planApprovalCalls.length, 0);

    const emptyHashHarness = createFakeApi(
      { current_plan_version: 1, plans: [{ version: 1, summary: "No hash", content_hash: "", created_at: "2026-04-01T00:00:00Z" }] },
      { current_plan_version: 1, current_plan_hash: "" },
    );
    const ctrlEmptyHash = createApprovalsStopController(emptyHashHarness.api);
    await ctrlEmptyHash.loadTask("fragua-demo", "task-gui04");

    assert.equal(ctrlEmptyHash.getState().gates.canSubmitPlanApproval, false);
    const r2 = await ctrlEmptyHash.submitPlanApproval({ approver: "seto", decision: "approved" });
    assert.equal(r2.ok, false);
    assert.equal(emptyHashHarness.state.planApprovalCalls.length, 0);

    const validHarness = createFakeApi();
    const ctrlValid = createApprovalsStopController(validHarness.api);
    await ctrlValid.loadTask("fragua-demo", "task-gui04");

    const r3 = await ctrlValid.submitPlanApproval({ approver: "   ", decision: "approved" });
    assert.equal(r3.ok, false);
    const r4 = await ctrlValid.submitPlanApproval({
      approver: "bot",
      actor_type: "agent",
      decision: "approved",
    });
    assert.equal(r4.ok, false);
    assert.equal(validHarness.state.planApprovalCalls.length, 0);
  });

  it("submits valid human publish approval bound strictly to inspected diff_sha and head_sha with actor_type: human", async () => {
    const { api, state } = createFakeApi();
    const ctrl = createApprovalsStopController(api);
    await ctrl.loadTask("fragua-demo", "task-gui04");

    const res = await ctrl.submitPublishApproval({
      approver: "seto",
      decision: "approved",
      reason: "Inspected redacted diff and artifacts",
    });

    assert.equal(res.ok, true);
    assert.equal(state.publishApprovalCalls.length, 1);
    assert.deepEqual(state.publishApprovalCalls[0], {
      project_id: "fragua-demo",
      task_id: "task-gui04",
      approver: "seto",
      actor_type: "human",
      diff_sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      head_sha: "2222222222222222222222222222222222222222",
      decision: "approved",
      reason: "Inspected redacted diff and artifacts",
    });
    assert.equal(ctrl.getState().approvalStatus?.has_valid_publish_approval, true);

    const rejRes = await ctrl.submitPublishApproval({
      approver: "bob",
      decision: "rejected",
      reason: "Found missing edge case in diff",
    });
    assert.equal(rejRes.ok, true);
    assert.equal(state.publishApprovalCalls.length, 2);
    assert.equal(state.publishApprovalCalls[1]?.decision, "rejected");
    assert.equal(state.publishApprovalCalls[1]?.actor_type, "human");
    assert.equal(ctrl.getState().approvalStatus?.has_valid_publish_approval, false);
  });

  it("refuses publish approval when diff_sha or head_sha is missing, approver is empty, or actor_type is non-human", async () => {
    const missingDiff = createFakeApi(
      { diff_sha: "", head_sha: "2222222222222222222222222222222222222222" },
      { diff_sha: "", head_sha: "2222222222222222222222222222222222222222" },
    );
    const ctrlDiff = createApprovalsStopController(missingDiff.api);
    await ctrlDiff.loadTask("fragua-demo", "task-gui04");
    assert.equal(ctrlDiff.getState().gates.canSubmitPublishApproval, false);
    assert.equal((await ctrlDiff.submitPublishApproval({ approver: "seto", decision: "approved" })).ok, false);
    assert.equal(missingDiff.state.publishApprovalCalls.length, 0);

    const missingHead = createFakeApi(
      { diff_sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", head_sha: "" },
      { diff_sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", head_sha: "" },
    );
    const ctrlHead = createApprovalsStopController(missingHead.api);
    await ctrlHead.loadTask("fragua-demo", "task-gui04");
    assert.equal(ctrlHead.getState().gates.canSubmitPublishApproval, false);
    assert.equal((await ctrlHead.submitPublishApproval({ approver: "seto", decision: "approved" })).ok, false);
    assert.equal(missingHead.state.publishApprovalCalls.length, 0);

    const valid = createFakeApi();
    const ctrlValid = createApprovalsStopController(valid.api);
    await ctrlValid.loadTask("fragua-demo", "task-gui04");
    assert.equal((await ctrlValid.submitPublishApproval({ approver: "", decision: "approved" })).ok, false);
    assert.equal(
      (await ctrlValid.submitPublishApproval({ approver: "model", actor_type: "model", decision: "approved" })).ok,
      false,
    );
    assert.equal(valid.state.publishApprovalCalls.length, 0);
  });
});

describe("GUI-04 stale hash/SHA invalidation and zero silent retries", () => {
  it("flags plan stale on refresh when plan_hash changes, blocks submission until re-acknowledged, then binds to new hash", async () => {
    const { api, state } = createFakeApi();
    const ctrl = createApprovalsStopController(api);
    await ctrl.loadTask("fragua-demo", "task-gui04");

    // Simulate external change to plan revision on the backend
    const newHash = "planhash-v3-9999999999999999999999999999999999999999999999999999";
    state.task = {
      ...state.task,
      current_plan_version: 3,
      plans: [
        ...(state.task.plans ?? []),
        { version: 3, summary: "External update", content_hash: newHash, created_at: "2026-04-01T12:00:00Z" },
      ],
    };
    state.approvalStatus = {
      ...state.approvalStatus,
      current_plan_version: 3,
      current_plan_hash: newHash,
    };

    await ctrl.refresh();
    const staleSnap = ctrl.getState();
    assert.equal(staleSnap.stale.planStale, true);
    assert.equal(staleSnap.stale.anyStale, true);
    assert.equal(staleSnap.gates.canSubmitPlanApproval, false);

    // Must block approval submission without hitting API
    const blocked = await ctrl.submitPlanApproval({ approver: "seto", decision: "approved" });
    assert.equal(blocked.ok, false);
    assert.equal(state.planApprovalCalls.length, 0);
    assert.equal(ctrl.getState().planApprovalError?.staleMismatch, true);

    // Explicit human acknowledgement updates inspected snapshot
    ctrl.acknowledgeLatestHashes();
    const ackSnap = ctrl.getState();
    assert.equal(ackSnap.stale.planStale, false);
    assert.equal(ackSnap.inspected.plan_version, 3);
    assert.equal(ackSnap.inspected.plan_hash, newHash);
    assert.equal(ackSnap.gates.canSubmitPlanApproval, true);

    const okRes = await ctrl.submitPlanApproval({ approver: "seto", decision: "approved" });
    assert.equal(okRes.ok, true);
    assert.equal(state.planApprovalCalls.length, 1);
    assert.equal(state.planApprovalCalls[0]?.plan_version, 3);
    assert.equal(state.planApprovalCalls[0]?.plan_hash, newHash);
  });

  it("flags publish stale on refresh when diff_sha or head_sha changes, blocks submission until re-acknowledged", async () => {
    const { api, state } = createFakeApi();
    const ctrl = createApprovalsStopController(api);
    await ctrl.loadTask("fragua-demo", "task-gui04");

    const newDiff = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";
    const newHead = "3333333333333333333333333333333333333333";
    state.task = { ...state.task, diff_sha: newDiff, head_sha: newHead };
    state.approvalStatus = { ...state.approvalStatus, diff_sha: newDiff, head_sha: newHead };

    await ctrl.refresh();
    assert.equal(ctrl.getState().stale.publishStale, true);
    assert.equal(ctrl.getState().gates.canSubmitPublishApproval, false);

    const blocked = await ctrl.submitPublishApproval({ approver: "seto", decision: "approved" });
    assert.equal(blocked.ok, false);
    assert.equal(state.publishApprovalCalls.length, 0);
    assert.equal(ctrl.getState().publishApprovalError?.staleMismatch, true);

    ctrl.acknowledgeLatestHashes();
    assert.equal(ctrl.getState().stale.publishStale, false);

    const okRes = await ctrl.submitPublishApproval({ approver: "seto", decision: "approved" });
    assert.equal(okRes.ok, true);
    assert.equal(state.publishApprovalCalls.length, 1);
    assert.equal(state.publishApprovalCalls[0]?.diff_sha, newDiff);
    assert.equal(state.publishApprovalCalls[0]?.head_sha, newHead);
  });

  it("surfaces backend HTTP 409/400 stale-hash rejection explicitly with EXACTLY 1 API call (zero silent retries)", async () => {
    const { api, state } = createFakeApi();
    const ctrl = createApprovalsStopController(api);
    await ctrl.loadTask("fragua-demo", "task-gui04");

    const planConflict = Object.assign(new Error("plan_hash mismatch: current plan changed"), {
      status: 409,
      apiCode: "STALE_PLAN_HASH",
    });
    state.nextPlanApprovalError = planConflict;

    const planRes = await ctrl.submitPlanApproval({ approver: "seto", decision: "approved" });
    assert.equal(planRes.ok, false);
    assert.equal(state.planApprovalCalls.length, 1);
    assert.equal(ctrl.getState().planApprovalError?.staleMismatch, true);
    assert.equal(ctrl.getState().planApprovalError?.status, 409);
    assert.match(ctrl.getState().planApprovalError?.message ?? "", /plan_hash mismatch/i);
    assert.equal(ctrl.getState().stale.planStale, true);

    const publishBadReq = Object.assign(new Error("diff_sha mismatch against current attempt"), {
      status: 400,
      apiCode: "STALE_DIFF_SHA",
    });
    state.nextPublishApprovalError = publishBadReq;

    const pubRes = await ctrl.submitPublishApproval({ approver: "seto", decision: "approved" });
    assert.equal(pubRes.ok, false);
    assert.equal(state.publishApprovalCalls.length, 1);
    assert.equal(ctrl.getState().publishApprovalError?.staleMismatch, true);
    assert.equal(ctrl.getState().publishApprovalError?.status, 400);
    assert.match(ctrl.getState().publishApprovalError?.message ?? "", /diff_sha mismatch/i);
    assert.equal(ctrl.getState().stale.publishStale, true);
  });
});

describe("GUI-04 emergency local stop kill-switch", () => {
  it("requires explicit confirmation, human actor, and reason before invoking stopTask", async () => {
    const { api, state } = createFakeApi();
    const ctrl = createApprovalsStopController(api);
    await ctrl.loadTask("fragua-demo", "task-gui04");

    // Missing confirmation
    const noConfirm = await ctrl.submitEmergencyStop({ actor: "seto", reason: "Runaway loop" });
    assert.equal(noConfirm.ok, false);
    assert.equal(state.stopTaskCalls.length, 0);

    // Confirmed, missing actor
    ctrl.setConfirmStop(true);
    const noActor = await ctrl.submitEmergencyStop({ actor: "  ", reason: "Runaway loop" });
    assert.equal(noActor.ok, false);
    assert.equal(state.stopTaskCalls.length, 0);

    // Confirmed, missing reason
    const noReason = await ctrl.submitEmergencyStop({ actor: "seto", reason: "   " });
    assert.equal(noReason.ok, false);
    assert.equal(state.stopTaskCalls.length, 0);

    // Non-human actor_type rejected
    const nonHuman = await ctrl.submitEmergencyStop({
      actor: "agent-1",
      actor_type: "agent",
      reason: "Auto stop",
    });
    assert.equal(nonHuman.ok, false);
    assert.equal(state.stopTaskCalls.length, 0);

    // Valid confirmed human stop
    const okRes = await ctrl.submitEmergencyStop({
      actor: "seto",
      reason: "Emergency halt during unexpected file edits",
    });
    assert.equal(okRes.ok, true);
    assert.equal(state.stopTaskCalls.length, 1);
    assert.deepEqual(state.stopTaskCalls[0], {
      project_id: "fragua-demo",
      task_id: "task-gui04",
      actor: "seto",
      actor_type: "human",
      reason: "Emergency halt during unexpected file edits",
    });

    const snap = ctrl.getState();
    assert.equal(snap.confirmStop, false);
    assert.equal(snap.stopReport?.confirmed_stopped, true);
    assert.equal(snap.stopReport?.stop_latch_persisted, true);
    assert.equal(snap.stopReport?.external_reverted, false);
    assert.equal(snap.stopReport?.execution_status, "stopped");
    assert.equal(snap.stopReport?.potentially_completed_ops?.length, 1);
  });

  it("captures explicit_failure and unconfirmed stop state when stop cannot confirm termination", async () => {
    const { api, state } = createFakeApi();
    state.nextStopReport = {
      project_id: "fragua-demo",
      task_id: "task-gui04",
      stop_latch_persisted: true,
      cancel_invoked: true,
      sandbox_stopped: false,
      execution_status: "unknown",
      confirmed_stopped: false,
      external_reverted: false,
      potentially_completed_ops: [
        {
          id: "op-2",
          kind: "pr_comment",
          intent: "Post status comment",
          started_at: "2026-04-01T12:00:00Z",
          outcome: "unknown",
        },
      ],
      explicit_failure: "SIGTERM/SIGKILL could not confirm child process 99991 exit",
      stopped_at: "2026-04-01T12:00:05Z",
    };

    const ctrl = createApprovalsStopController(api);
    await ctrl.loadTask("fragua-demo", "task-gui04");
    ctrl.setConfirmStop(true);

    const res = await ctrl.submitEmergencyStop({ actor: "seto", reason: "Sandbox hung" });
    assert.equal(res.ok, true);
    assert.equal(state.stopTaskCalls.length, 1);
    const report = ctrl.getState().stopReport;
    assert.equal(report?.confirmed_stopped, false);
    assert.equal(report?.stop_latch_persisted, true);
    assert.equal(report?.external_reverted, false);
    assert.equal(report?.explicit_failure, "SIGTERM/SIGKILL could not confirm child process 99991 exit");
    assert.equal(report?.potentially_completed_ops?.length, 1);
  });
});

describe("GUI-04 DOM panel mounting and rendering", () => {
  it("mounts panel with pure DOM APIs, renders banners, plans, artifacts, stale alerts, and stop reports, and cleans up on destroy()", async () => {
    const { api, state } = createFakeApi();
    const doc = new FakeDocument();
    const root = doc.createElement("div");

    const panel = mountApprovalsStopPanel(root, api);
    assert.match(root.textContent, /No auto-merge/i);
    assert.match(root.textContent, /external_reverted:\s*false/);

    await panel.setTask("fragua-demo", makeTask());

    assert.match(root.textContent, /Implement SHA-bound approval gate/);
    assert.match(root.textContent, /planhash-v2-0000000000000000000000000000000000000000000000000002/);
    assert.match(root.textContent, /aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/);
    assert.match(root.textContent, /patch\.diff/);
    assert.match(root.textContent, /Redacted/);
    assert.match(root.textContent, /appr-1/);

    // Trigger stale state on refresh
    state.approvalStatus = {
      ...state.approvalStatus,
      diff_sha: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
    };
    state.task = {
      ...state.task,
      diff_sha: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
    };
    await panel.refresh();
    assert.match(root.textContent, /STALE \/ INVALIDATED/i);

    // Trigger emergency stop via controller and verify StopReport renders
    state.nextStopReport = {
      project_id: "fragua-demo",
      task_id: "task-gui04",
      stop_latch_persisted: true,
      cancel_invoked: true,
      sandbox_stopped: false,
      execution_status: "unknown",
      confirmed_stopped: false,
      external_reverted: false,
      potentially_completed_ops: [
        {
          id: "op-uncertain-1",
          kind: "git_push",
          intent: "Push branch",
          started_at: "2026-04-01T12:10:00Z",
          outcome: "unknown",
        },
      ],
      explicit_failure: "VM driver did not confirm halt",
      stopped_at: "2026-04-01T12:10:05Z",
    };
    panel.controller.setConfirmStop(true);
    await panel.controller.submitEmergencyStop({ actor: "seto", reason: "Verify stop rendering" });

    assert.match(root.textContent, /op-uncertain-1/);
    assert.match(root.textContent, /VM driver did not confirm halt/);
    assert.match(root.textContent, /external_reverted/i);

    panel.destroy();
    assert.equal(root.children.length, 0);
  });

  it("wires DOM form controls for plan approval, stale acknowledgement, and emergency stop confirmation", async () => {
    const { api, state } = createFakeApi();
    const doc = new FakeDocument();
    const root = doc.createElement("div");

    const panel = mountApprovalsStopPanel(root, api, { defaultActor: "seto" });
    await panel.setTask("fragua-demo", makeTask());

    const approvePlanBtn = root.findByTestId("approve-plan-btn");
    const stopBtn = root.findByTestId("stop-submit-btn");
    const stopCheckbox = root.findByTestId("stop-confirm-checkbox");
    const stopReasonInput = root.findByTestId("stop-reason-input");
    const ackBtn = root.findByTestId("acknowledge-hashes-btn");

    assert.ok(approvePlanBtn);
    assert.ok(stopBtn);
    assert.ok(stopCheckbox);
    assert.ok(stopReasonInput);
    assert.ok(ackBtn);

    assert.equal(approvePlanBtn.disabled, false);
    assert.equal(stopBtn.disabled, true);

    // Click Approve Plan via DOM button
    approvePlanBtn.dispatch("click");
    await new Promise((r) => setImmediate(r));
    assert.equal(state.planApprovalCalls.length, 1);
    assert.equal(state.planApprovalCalls[0]?.actor_type, "human");

    // Simulate stale plan hash on refresh -> button must lock until Ack button clicked
    const v3Hash = "planhash-v3-1234567890abcdef1234567890abcdef1234567890abcdef12345678";
    state.approvalStatus = {
      ...state.approvalStatus,
      current_plan_version: 3,
      current_plan_hash: v3Hash,
    };
    await panel.refresh();
    assert.equal(approvePlanBtn.disabled, true);

    ackBtn.dispatch("click");
    assert.equal(approvePlanBtn.disabled, false);

    // Toggle stop confirmation checkbox and trigger stop button
    stopCheckbox.checked = true;
    stopCheckbox.dispatch("change");
    assert.equal(stopBtn.disabled, false);

    stopReasonInput.value = "Operator emergency halt";
    stopBtn.dispatch("click");
    await new Promise((r) => setImmediate(r));
    assert.equal(state.stopTaskCalls.length, 1);
    assert.equal(state.stopTaskCalls[0]?.actor, "seto");
    assert.equal(state.stopTaskCalls[0]?.actor_type, "human");
    assert.equal(stopBtn.disabled, true);

    panel.destroy();
  });
});

describe("GUI-04 static security and lint compliance", () => {
  const panelJsPath = resolve(
    import.meta.dirname,
    "..",
    "src",
    "renderer",
    "panels",
    "approvals-stop.js",
  );
  const panelCssPath = resolve(
    import.meta.dirname,
    "..",
    "src",
    "renderer",
    "panels",
    "approvals-stop.css",
  );

  it("enforces zero innerHTML, zero console.*, zero dynamic eval, and zero external URLs in approvals-stop.js and approvals-stop.css", () => {
    const js = readFileSync(panelJsPath, "utf8");
    const css = readFileSync(panelCssPath, "utf8");

    assert.ok(js.endsWith("\n"), "approvals-stop.js must end with a trailing newline");
    assert.ok(css.endsWith("\n"), "approvals-stop.css must end with a trailing newline");

    assert.doesNotMatch(js, /\.innerHTML\b/, "innerHTML is forbidden");
    assert.doesNotMatch(js, /\.outerHTML\b/, "outerHTML is forbidden");
    assert.doesNotMatch(js, /\binsertAdjacentHTML\b/, "insertAdjacentHTML is forbidden");
    assert.doesNotMatch(js, /\bconsole\.(log|warn|error|debug|info)\b/, "console.* is forbidden in src");
    assert.doesNotMatch(js, /\beval\s*\(|\bnew\s+Function\b/, "dynamic code evaluation is forbidden");
    assert.doesNotMatch(js, /https?:\/\//i, "external http(s) URLs are forbidden in renderer JS");

    assert.doesNotMatch(css, /https?:\/\//i, "external http(s) URLs are forbidden in renderer CSS");
    assert.doesNotMatch(css, /unsafe-eval|unsafe-inline/i, "unsafe CSP directives are forbidden");

    for (const [name, text] of [
      ["approvals-stop.js", js],
      ["approvals-stop.css", css],
    ] as const) {
      const lines = text.split("\n");
      for (let i = 0; i < lines.length; i += 1) {
        assert.doesNotMatch(
          lines[i] ?? "",
          /[ \t]+$/,
          `${name}:${i + 1} must not have trailing whitespace`,
        );
      }
    }
  });
});
