import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import type {
  CreateTaskInput,
  DoctorResponse,
  ProjectListResponse,
  ReconcileProjectInput,
  ReconcileResponse,
  Task,
  TaskDetailResponse,
  TaskListResponse,
} from "../src/shared/ipc.ts";
import {
  DEFAULT_HOST_AVAILABILITY_NOTE,
  DEFAULT_RECONCILE_STALE_THRESHOLD_SECONDS,
  createHostTasksController,
  extractLeaseIndicator,
  extractTaskStatusAxes,
  extractUnknownUncertainOps,
  getReconcileActionMeta,
  mountHostTasksPanel,
  normalizeProjects,
  validateCreateTaskInput,
} from "../src/renderer/panels/host-tasks.js";

interface MockHostTasksApi {
  getDoctor(): Promise<DoctorResponse>;
  listProjects(): Promise<ProjectListResponse>;
  listTasks(projectID: string): Promise<TaskListResponse>;
  getTask(projectID: string, taskID: string): Promise<TaskDetailResponse>;
  createTask(input: CreateTaskInput): Promise<Task>;
  reconcileProject(input: ReconcileProjectInput): Promise<ReconcileResponse>;
}

function makeDoctorFixture(overrides: Partial<DoctorResponse> = {}): DoctorResponse {
  return {
    ok: true,
    checks: [
      {
        name: "lima-manifest",
        passed: true,
        details: "Verified hardened Lima VZ manifest (4 CPUs, 6GiB RAM, 40GiB disk)",
      },
      {
        name: "factoryctl",
        passed: true,
        details: "factoryctl binary executable and pinned to local worktree",
      },
    ],
    runtime: {
      driver: "vz",
      arch: "aarch64",
      cpus: 4,
      memory: "6GiB",
      disk: "40GiB",
      concurrency: 1,
    },
    host_availability_note:
      "Self-hosted host availability: tasks pause when this Mac sleeps or shuts down until wake and durable reconciliation.",
    ...overrides,
  };
}

function makeTaskFixture(overrides: Partial<Task> = {}): Task {
  return {
    id: "task-01",
    project_id: "fragua-core",
    title: "Harden local reconciliation state machine",
    description: "Ensure stale leases escalate safely when uncertain operations exist.",
    execution_status: "completed",
    ci_status: "passed",
    acceptance_status: "pending",
    base_sha: "1111111111111111111111111111111111111111",
    diff_sha: "2222222222222222222222222222222222222222222222222222222222222222",
    head_sha: "3333333333333333333333333333333333333333",
    current_plan_version: 2,
    created_at: "2026-12-19T12:00:00Z",
    updated_at: "2026-12-19T12:30:00Z",
    ...overrides,
  };
}

function makeTaskDetailFixture(
  overrides: Partial<TaskDetailResponse> = {},
): TaskDetailResponse {
  const base = makeTaskFixture();
  return {
    ...base,
    has_valid_plan_approval: true,
    has_valid_publish_approval: false,
    lease_active: true,
    lease: {
      owner: "worker-vz-01",
      active: true,
      acquired_at: "2026-12-19T12:05:00Z",
      heartbeat_at: "2026-12-19T12:29:00Z",
      expires_at: "2026-12-19T12:35:00Z",
    },
    attempts: [
      {
        id: "att-1",
        number: 1,
        execution_status: "interrupted",
        ci_status: "failed",
        started_at: "2026-12-19T12:05:00Z",
        finished_at: "2026-12-19T12:15:00Z",
        uncertain_ops: [
          {
            id: "op-git-push-1",
            kind: "git_push",
            intent: "Push feature branch fragua/task-01",
            started_at: "2026-12-19T12:14:55Z",
            outcome: "unknown",
            notes: "Host entered sleep before remote acknowledgement",
          },
          {
            id: "op-comment-2",
            kind: "pr_comment",
            intent: "Post CI summary comment",
            started_at: "2026-12-19T12:12:00Z",
            outcome: "confirmed_applied",
            resolved_at: "2026-12-19T12:12:02Z",
          },
        ],
      },
    ],
    ...overrides,
  };
}

interface FakeEvent {
  type: string;
  preventDefault(): void;
  defaultPrevented: boolean;
}

class FakeElement {
  readonly tagName: string;
  className = "";
  id = "";
  type = "";
  name = "";
  value = "";
  placeholder = "";
  disabled = false;
  required = false;
  textContent = "";
  readonly attributes = new Map<string, string>();
  readonly dataset: Record<string, string> = {};
  readonly children: FakeElement[] = [];
  readonly listeners = new Map<string, Array<(ev: FakeEvent) => void>>();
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
      const has = set.has(name);
      const next = force === undefined ? !has : force;
      if (next) set.add(name);
      else set.delete(name);
      this.className = [...set].join(" ");
      return next;
    },
    contains: (name: string) => this.className.split(/\s+/).includes(name),
  };

  constructor(tagName: string) {
    this.tagName = tagName.toUpperCase();
  }

  get firstChild(): FakeElement | null {
    return this.children[0] ?? null;
  }

  appendChild(child: FakeElement): FakeElement {
    this.children.push(child);
    return child;
  }

  removeChild(child: FakeElement): FakeElement {
    const idx = this.children.indexOf(child);
    if (idx >= 0) {
      this.children.splice(idx, 1);
    }
    return child;
  }

  setAttribute(key: string, val: string): void {
    this.attributes.set(key, val);
    if (key.startsWith("data-")) {
      const camel = key
        .slice(5)
        .replace(/-([a-z])/g, (_m, ch: string) => ch.toUpperCase());
      this.dataset[camel] = val;
    }
  }

  getAttribute(key: string): string | null {
    return this.attributes.get(key) ?? null;
  }

  addEventListener(eventName: string, handler: (ev: FakeEvent) => void): void {
    const list = this.listeners.get(eventName) ?? [];
    list.push(handler);
    this.listeners.set(eventName, list);
  }

  dispatch(eventName: string): FakeEvent {
    const ev: FakeEvent = {
      type: eventName,
      defaultPrevented: false,
      preventDefault() {
        this.defaultPrevented = true;
      },
    };
    for (const fn of this.listeners.get(eventName) ?? []) {
      fn(ev);
    }
    return ev;
  }

  click(): void {
    if (this.disabled) return;
    this.dispatch("click");
  }

  collectText(): string {
    const parts: string[] = [];
    if (this.textContent) parts.push(this.textContent);
    for (const child of this.children) {
      const t = child.collectText();
      if (t) parts.push(t);
    }
    return parts.join(" ");
  }

  findAll(predicate: (el: FakeElement) => boolean): FakeElement[] {
    const out: FakeElement[] = [];
    if (predicate(this)) out.push(this);
    for (const child of this.children) {
      out.push(...child.findAll(predicate));
    }
    return out;
  }

  findOne(predicate: (el: FakeElement) => boolean): FakeElement | null {
    return this.findAll(predicate)[0] ?? null;
  }
}

function createFakeDocument() {
  return {
    createElement(tag: string): FakeElement {
      return new FakeElement(tag);
    },
  };
}

describe("GUI-03 pure state & domain helpers", () => {
  it("normalizes mixed string and object project list entries", () => {
    const normalized = normalizeProjects({
      projects: ["alpha", { id: "beta", task_count: 4 }, { id: "gamma" }],
    });
    assert.deepEqual(normalized, [
      { id: "alpha", task_count: null },
      { id: "beta", task_count: 4 },
      { id: "gamma", task_count: null },
    ]);
    assert.deepEqual(normalizeProjects(null), []);
  });

  it("extracts three strictly separate status axes without conflating Completed/Published with Accepted", () => {
    const task = makeTaskFixture({
      execution_status: "completed",
      ci_status: "passed",
      acceptance_status: "pending",
    });
    const axes = extractTaskStatusAxes(task);

    assert.equal(axes.execution.axisLabel, "Execution");
    assert.equal(axes.execution.value, "completed");
    assert.equal(axes.ci.axisLabel, "CI");
    assert.equal(axes.ci.value, "passed");
    assert.equal(axes.acceptance.axisLabel, "Acceptance");
    assert.equal(axes.acceptance.value, "pending");
    assert.notEqual(axes.acceptance.variant, "ok");

    const acceptedAxes = extractTaskStatusAxes(
      makeTaskFixture({ acceptance_status: "accepted" }),
    );
    assert.equal(acceptedAxes.acceptance.value, "accepted");
    assert.equal(acceptedAxes.acceptance.variant, "ok");
  });

  it("extracts strictly token-free lease summary even if rogue token field is present", () => {
    const poisonedDetail = {
      ...makeTaskDetailFixture(),
      lease: {
        owner: "worker-vz-01",
        active: true,
        acquired_at: "2026-12-19T12:05:00Z",
        heartbeat_at: "2026-12-19T12:29:00Z",
        expires_at: "2026-12-19T12:35:00Z",
        token: "TOP_SECRET_LEASE_TOKEN_SHOULD_NEVER_LEAK",
      },
    };
    const summary = extractLeaseIndicator(poisonedDetail);
    assert.equal(summary.present, true);
    assert.equal(summary.active, true);
    assert.equal(summary.owner, "worker-vz-01");
    assert.equal(summary.expires_at, "2026-12-19T12:35:00Z");
    assert.equal("token" in summary, false);
    assert.equal(
      JSON.stringify(summary).includes("TOP_SECRET_LEASE_TOKEN_SHOULD_NEVER_LEAK"),
      false,
    );
  });

  it("extracts all OutcomeUnknown uncertain operations across attempts", () => {
    const detail = makeTaskDetailFixture();
    const unknownOps = extractUnknownUncertainOps(detail);
    assert.equal(unknownOps.length, 1);
    assert.equal(unknownOps[0]?.attempt_id, "att-1");
    assert.equal(unknownOps[0]?.attempt_number, 1);
    assert.equal(unknownOps[0]?.op.id, "op-git-push-1");
    assert.equal(unknownOps[0]?.op.outcome, "unknown");
  });

  it("maps every reconcile action to distinct labels and severity variants", () => {
    const actions = [
      "safe_resume",
      "escalate_human",
      "quarantine_orphan",
      "still_active",
      "noop",
    ] as const;
    for (const action of actions) {
      const meta = getReconcileActionMeta(action);
      assert.equal(meta.action, action);
      assert.ok(meta.label.length > 0);
      assert.ok(["ok", "warn", "err", "muted"].includes(meta.variant));
    }
    assert.equal(getReconcileActionMeta("escalate_human").variant, "err");
    assert.equal(getReconcileActionMeta("quarantine_orphan").variant, "err");
    assert.equal(getReconcileActionMeta("safe_resume").variant, "warn");
  });

  it("validates createTask form inputs cleanly before hitting IPC", () => {
    const invalid = validateCreateTaskInput({
      project_id: "../bad",
      id: "",
      title: "   ",
      budget_usd: "-5",
    });
    assert.equal(invalid.valid, false);
    assert.ok(invalid.errors.project_id);
    assert.ok(invalid.errors.id);
    assert.ok(invalid.errors.title);
    assert.ok(invalid.errors.budget_usd);

    const valid = validateCreateTaskInput({
      project_id: "fragua-core",
      id: "task-42",
      title: "  Implement GUI-03 panel  ",
      description: "  Durable task description  ",
      budget_usd: "12.5",
      actor: "seto",
    });
    assert.equal(valid.valid, true);
    assert.deepEqual(valid.payload, {
      project_id: "fragua-core",
      id: "task-42",
      title: "Implement GUI-03 panel",
      description: "Durable task description",
      budget_usd: 12.5,
      actor: "seto",
    });
  });
});

describe("GUI-03 HostTasksController state transitions", () => {
  it("tracks loading state, hydrates doctor/projects/tasks/detail, and notifies onSelectTask", async () => {
    const doctor = makeDoctorFixture();
    const task1 = makeTaskFixture({ id: "task-01" });
    const task2 = makeTaskFixture({
      id: "task-02",
      title: "Second task",
      execution_status: "running",
      ci_status: "pending",
      acceptance_status: "pending",
    });
    const detail1 = makeTaskDetailFixture({ id: "task-01" });
    const detail2 = makeTaskDetailFixture({
      id: "task-02",
      title: "Second task",
      execution_status: "running",
      ci_status: "pending",
      acceptance_status: "pending",
      attempts: [],
    });

    const api: MockHostTasksApi = {
      async getDoctor() {
        return doctor;
      },
      async listProjects() {
        return { projects: [{ id: "fragua-core", task_count: 2 }] };
      },
      async listTasks(projectID) {
        return { project_id: projectID, tasks: [task1, task2] };
      },
      async getTask(_projectID, taskID) {
        return taskID === "task-02" ? detail2 : detail1;
      },
      async createTask(input) {
        return makeTaskFixture({ id: input.id, project_id: input.project_id, title: input.title });
      },
      async reconcileProject(input) {
        return { project_id: input.project_id, outcomes: [] };
      },
    };

    const observedLoadingStates: boolean[] = [];
    const selectedCallbacks: Array<{ projectId: string; taskId: string }> = [];

    const controller = createHostTasksController(api, {
      onSelectTask(projectId: string, taskDetail: TaskDetailResponse | null) {
        if (taskDetail) {
          selectedCallbacks.push({ projectId, taskId: taskDetail.id });
        }
      },
    });
    controller.subscribe((s: { loading: boolean }) => {
      observedLoadingStates.push(s.loading);
    });

    await controller.hydrate();
    const state = controller.getState();

    assert.equal(observedLoadingStates[0], true, "expected loading=true transition on hydrate start");
    assert.equal(state.loading, false);
    assert.equal(state.doctor?.ok, true);
    assert.equal(state.doctor?.runtime?.driver, "vz");
    assert.equal(state.doctor?.runtime?.arch, "aarch64");
    assert.equal(state.doctor?.runtime?.cpus, 4);
    assert.equal(state.doctor?.runtime?.memory, "6GiB");
    assert.equal(state.doctor?.runtime?.disk, "40GiB");
    assert.equal(state.doctor?.runtime?.concurrency, 1);
    assert.equal(state.hostAvailabilityNote, doctor.host_availability_note);
    assert.equal(state.projects.length, 1);
    assert.equal(state.selectedProjectId, "fragua-core");
    assert.equal(state.tasks.length, 2);
    assert.equal(state.selectedTaskId, "task-01");
    assert.equal(state.selectedTaskDetail?.id, "task-01");
    assert.deepEqual(selectedCallbacks, [{ projectId: "fragua-core", taskId: "task-01" }]);

    await controller.selectTask("fragua-core", "task-02");
    assert.equal(controller.getState().selectedTaskId, "task-02");
    assert.equal(controller.getState().selectedTaskDetail?.title, "Second task");
    assert.deepEqual(selectedCallbacks[1], { projectId: "fragua-core", taskId: "task-02" });
  });

  it("handles sidecar offline and API error states gracefully without crashing or exposing tokens", async () => {
    const failingApi: MockHostTasksApi = {
      async getDoctor() {
        throw new Error("Sidecar unavailable (Bearer secret-token-12345)");
      },
      async listProjects() {
        throw new Error("ECONNREFUSED 127.0.0.1:49111");
      },
      async listTasks() {
        throw new Error("offline");
      },
      async getTask() {
        throw new Error("offline");
      },
      async createTask() {
        throw new Error("sidecar stopped");
      },
      async reconcileProject() {
        throw new Error("sidecar stopped");
      },
    };

    const controller = createHostTasksController(failingApi);
    await controller.hydrate();
    const state = controller.getState();

    assert.equal(state.loading, false);
    assert.equal(state.doctor, null);
    assert.ok(state.doctorError);
    assert.equal(state.doctorError.includes("secret-token-12345"), false);
    assert.ok(state.projectsError);
    assert.equal(state.projects.length, 0);
    assert.equal(state.hostAvailabilityNote, DEFAULT_HOST_AVAILABILITY_NOTE);

    // Also verify null bridge does not crash.
    const offlineController = createHostTasksController(null);
    await offlineController.hydrate();
    assert.ok(offlineController.getState().doctorError);
    assert.ok(offlineController.getState().projectsError);
  });

  it("handles empty projects list and empty tasks list states cleanly", async () => {
    let projectList: ProjectListResponse = { projects: [] };
    const api: MockHostTasksApi = {
      async getDoctor() {
        return makeDoctorFixture();
      },
      async listProjects() {
        return projectList;
      },
      async listTasks(projectID) {
        return { project_id: projectID, tasks: [] };
      },
      async getTask() {
        throw new Error("should not be called when tasks list is empty");
      },
      async createTask() {
        throw new Error("unused");
      },
      async reconcileProject(input) {
        return { project_id: input.project_id, outcomes: [] };
      },
    };

    const controller = createHostTasksController(api);
    await controller.hydrate();
    assert.equal(controller.getState().projects.length, 0);
    assert.equal(controller.getState().selectedProjectId, null);
    assert.equal(controller.getState().tasks.length, 0);
    assert.equal(controller.getState().selectedTaskDetail, null);

    // Now return one project with zero tasks.
    projectList = { projects: [{ id: "empty-proj", task_count: 0 }] };
    await controller.hydrate();
    assert.equal(controller.getState().selectedProjectId, "empty-proj");
    assert.equal(controller.getState().tasks.length, 0);
    assert.equal(controller.getState().selectedTaskId, null);
    assert.equal(controller.getState().selectedTaskDetail, null);
    assert.equal(controller.getState().tasksError, null);
  });

  it("creates a new durable task, refreshes projects and tasks, and selects the new task", async () => {
    const storeTasks = new Map<string, Task[]>();
    storeTasks.set("fragua-core", [makeTaskFixture({ id: "task-01" })]);
    const createCalls: CreateTaskInput[] = [];

    const api: MockHostTasksApi = {
      async getDoctor() {
        return makeDoctorFixture();
      },
      async listProjects() {
        return {
          projects: [...storeTasks.entries()].map(([id, list]) => ({
            id,
            task_count: list.length,
          })),
        };
      },
      async listTasks(projectID) {
        return { project_id: projectID, tasks: storeTasks.get(projectID) ?? [] };
      },
      async getTask(projectID, taskID) {
        const found = (storeTasks.get(projectID) ?? []).find((t) => t.id === taskID);
        return makeTaskDetailFixture({
          ...(found ?? {}),
          id: taskID,
          project_id: projectID,
          execution_status: found?.execution_status ?? "queued",
          ci_status: found?.ci_status ?? "not_run",
          acceptance_status: found?.acceptance_status ?? "pending",
          lease: undefined,
          lease_active: false,
          attempts: [],
        });
      },
      async createTask(input) {
        createCalls.push(input);
        const created = makeTaskFixture({
          id: input.id,
          project_id: input.project_id,
          title: input.title,
          description: input.description,
          execution_status: "queued",
          ci_status: "not_run",
          acceptance_status: "pending",
        });
        const existing = storeTasks.get(input.project_id) ?? [];
        storeTasks.set(input.project_id, [...existing, created]);
        return created;
      },
      async reconcileProject(input) {
        return { project_id: input.project_id, outcomes: [] };
      },
    };

    const controller = createHostTasksController(api);
    await controller.hydrate();

    // Validation rejection should not invoke API.
    const badRes = await controller.createTask({
      project_id: "fragua-core",
      id: "bad/id",
      title: "",
    });
    assert.equal(badRes.ok, false);
    assert.equal(createCalls.length, 0);
    assert.ok(controller.getState().createTaskError);

    // Valid task creation for a brand new project.
    const goodRes = await controller.createTask({
      project_id: "new-proj",
      id: "task-99",
      title: "Add reconciliation panel",
      description: "Covers stale lease escalation",
      budget_usd: "25",
      actor: "operator-1",
    });
    assert.equal(goodRes.ok, true);
    assert.equal(createCalls.length, 1);
    assert.equal(createCalls[0]?.project_id, "new-proj");
    assert.equal(createCalls[0]?.id, "task-99");
    assert.equal(createCalls[0]?.budget_usd, 25);
    assert.equal(createCalls[0]?.actor, "operator-1");

    const state = controller.getState();
    assert.equal(state.selectedProjectId, "new-proj");
    assert.equal(state.tasks.length, 1);
    assert.equal(state.selectedTaskId, "task-99");
    assert.equal(state.selectedTaskDetail?.id, "task-99");
    assert.equal(state.selectedTaskDetail?.execution_status, "queued");
    assert.equal(state.selectedTaskDetail?.ci_status, "not_run");
    assert.equal(state.selectedTaskDetail?.acceptance_status, "pending");
  });

  it("reconciles project and surfaces escalate_human, safe_resume, quarantine_orphan, and noop outcomes", async () => {
    const reconcileCalls: ReconcileProjectInput[] = [];
    let taskStatusAfterReconcile: Task["execution_status"] = "running";

    const reconcileResponse: ReconcileResponse = {
      project_id: "fragua-core",
      host_availability_note:
        "Reconciliation ran after host wake; local tasks remain paused whenever this host sleeps.",
      outcomes: [
        {
          project_id: "fragua-core",
          task_id: "task-escalate",
          previous_status: "running",
          new_status: "unknown",
          action: "escalate_human",
          reason: "Unresolved external side-effect with OutcomeUnknown detected",
          orphan_terminated: false,
          sandbox_cleaned: false,
          unresolved_uncertain_ops: ["op-git-push-1"],
          host_availability_note: "Host was suspended mid-push; human verification required.",
        },
        {
          project_id: "fragua-core",
          task_id: "task-resume",
          previous_status: "interrupted",
          new_status: "queued",
          action: "safe_resume",
          reason: "Stale lease expired with zero uncertain external ops",
          orphan_terminated: false,
          sandbox_cleaned: true,
          host_availability_note: "Safe to re-queue after host wake.",
        },
        {
          project_id: "fragua-core",
          task_id: "task-orphan",
          previous_status: "running",
          new_status: "interrupted",
          action: "quarantine_orphan",
          reason: "Orphaned worker process detected without active lease",
          orphan_terminated: true,
          sandbox_cleaned: true,
          host_availability_note: "Orphan terminated and sandbox quarantined.",
        },
        {
          project_id: "fragua-core",
          task_id: "task-noop",
          previous_status: "completed",
          new_status: "completed",
          action: "noop",
          reason: "Terminal state requires no reconciliation",
          orphan_terminated: false,
          sandbox_cleaned: false,
          host_availability_note: "No action needed.",
        },
      ],
    };

    const api: MockHostTasksApi = {
      async getDoctor() {
        return makeDoctorFixture();
      },
      async listProjects() {
        return { projects: ["fragua-core"] };
      },
      async listTasks(projectID) {
        return {
          project_id: projectID,
          tasks: [makeTaskFixture({ id: "task-escalate", execution_status: taskStatusAfterReconcile })],
        };
      },
      async getTask(_projectID, taskID) {
        return makeTaskDetailFixture({ id: taskID, execution_status: taskStatusAfterReconcile });
      },
      async createTask(input) {
        return makeTaskFixture({ id: input.id });
      },
      async reconcileProject(input) {
        reconcileCalls.push(input);
        taskStatusAfterReconcile = "unknown";
        return reconcileResponse;
      },
    };

    const controller = createHostTasksController(api);
    await controller.hydrate();
    await controller.reconcileProject();

    assert.equal(reconcileCalls.length, 1);
    assert.deepEqual(reconcileCalls[0], {
      project_id: "fragua-core",
      stale_threshold_seconds: DEFAULT_RECONCILE_STALE_THRESHOLD_SECONDS,
    });

    const state = controller.getState();
    assert.equal(state.reconciling, false);
    assert.equal(state.reconcileError, null);
    assert.equal(state.reconcileResult?.outcomes.length, 4);
    assert.deepEqual(
      state.reconcileResult?.outcomes.map((o: { action: string }) => o.action),
      ["escalate_human", "safe_resume", "quarantine_orphan", "noop"],
    );
    assert.equal(state.hostAvailabilityNote, reconcileResponse.host_availability_note);
    // Task list and selected detail were refreshed after reconcile.
    assert.equal(state.selectedTaskDetail?.execution_status, "unknown");
  });
});

describe("GUI-03 DOM panel renderer (mountHostTasksPanel)", () => {
  it("renders doctor checks, runtime limits, 3 status axes, token-free lease, OutcomeUnknown alert, and reconcile outcomes", async () => {
    const fakeDoc = createFakeDocument();
    const rootEl = fakeDoc.createElement("div");

    const poisonedDetail = {
      ...makeTaskDetailFixture(),
      lease: {
        owner: "worker-vz-01",
        active: true,
        acquired_at: "2026-12-19T12:05:00Z",
        heartbeat_at: "2026-12-19T12:29:00Z",
        expires_at: "2026-12-19T12:35:00Z",
        token: "LEAK_GUARD_TOKEN_DO_NOT_RENDER",
      },
    } as TaskDetailResponse;

    const api: MockHostTasksApi = {
      async getDoctor() {
        return makeDoctorFixture({
          ok: false,
          checks: [
            { name: "lima-manifest", passed: true, details: "VZ manifest OK" },
            { name: "factoryctl", passed: false, details: "factoryctl missing in PATH" },
          ],
        });
      },
      async listProjects() {
        return { projects: [{ id: "fragua-core", task_count: 1 }] };
      },
      async listTasks(projectID) {
        return { project_id: projectID, tasks: [makeTaskFixture()] };
      },
      async getTask() {
        return poisonedDetail;
      },
      async createTask(input) {
        return makeTaskFixture({ id: input.id, project_id: input.project_id, title: input.title });
      },
      async reconcileProject(input) {
        return {
          project_id: input.project_id,
          host_availability_note: "Reconciled after wake — local tasks pause on sleep.",
          outcomes: [
            {
              project_id: input.project_id,
              task_id: "task-01",
              previous_status: "running",
              new_status: "unknown",
              action: "escalate_human",
              reason: "Uncertain git_push operation needs operator confirmation",
              orphan_terminated: false,
              sandbox_cleaned: false,
              unresolved_uncertain_ops: ["op-git-push-1"],
              host_availability_note: "Host sleep interrupted execution.",
            },
          ],
        };
      },
    };

    const selectedEvents: string[] = [];
    const panel = mountHostTasksPanel(rootEl, api, {
      documentRef: fakeDoc,
      onSelectTask(projectId: string, taskDetail: TaskDetailResponse | null) {
        if (taskDetail) {
          selectedEvents.push(`${projectId}:${taskDetail.id}`);
        }
      },
    });

    await panel.refresh();
    const text = rootEl.collectText();

    // Doctor checks & runtime limits
    assert.ok(text.includes("lima-manifest"));
    assert.ok(text.includes("factoryctl"));
    assert.ok(text.includes("PASS"));
    assert.ok(text.includes("FAIL"));
    assert.ok(text.includes("vz"));
    assert.ok(text.includes("aarch64"));
    assert.ok(text.includes("6GiB"));
    assert.ok(text.includes("40GiB"));

    // Three separate status axes
    assert.ok(text.includes("Execution"));
    assert.ok(text.includes("completed"));
    assert.ok(text.includes("CI"));
    assert.ok(text.includes("passed"));
    assert.ok(text.includes("Acceptance"));
    assert.ok(text.includes("pending"));

    // Token-free lease indicator
    assert.ok(text.includes("worker-vz-01"));
    assert.ok(text.includes("2026-12-19T12:35:00Z"));
    assert.equal(text.includes("LEAK_GUARD_TOKEN_DO_NOT_RENDER"), false);

    // OutcomeUnknown alert
    assert.ok(text.includes("OutcomeUnknown — Human Reconciliation Required"));
    assert.ok(text.includes("op-git-push-1"));

    // Host availability disclosure
    assert.ok(text.includes("sleeps or shuts down"));

    // Sibling sync callback fired
    assert.deepEqual(selectedEvents, ["fragua-core:task-01"]);

    // Trigger Reconcile Project button click
    const reconcileBtn = rootEl.findOne(
      (el) => el.tagName === "BUTTON" && el.getAttribute("data-action") === "reconcile-project",
    );
    assert.ok(reconcileBtn, "expected Reconcile Project button");
    reconcileBtn.click();
    await new Promise((r) => setTimeout(r, 10));

    const afterReconcileText = rootEl.collectText();
    assert.ok(afterReconcileText.includes("escalate_human"));
    assert.ok(afterReconcileText.includes("running -> unknown"));
    assert.ok(afterReconcileText.includes("Host sleep interrupted execution."));
  });

  it("supports inline Create Durable Task form submission and project/task DOM selection", async () => {
    const fakeDoc = createFakeDocument();
    const rootEl = fakeDoc.createElement("div");

    const tasksByProject = new Map<string, Task[]>([
      ["proj-a", [makeTaskFixture({ id: "t-a1", project_id: "proj-a", title: "Task A1" })]],
      [
        "proj-b",
        [
          makeTaskFixture({
            id: "t-b1",
            project_id: "proj-b",
            title: "Task B1",
            execution_status: "running",
            ci_status: "not_run",
            acceptance_status: "pending",
          }),
        ],
      ],
    ]);

    const api: MockHostTasksApi = {
      async getDoctor() {
        return makeDoctorFixture();
      },
      async listProjects() {
        return {
          projects: [...tasksByProject.entries()].map(([id, list]) => ({
            id,
            task_count: list.length,
          })),
        };
      },
      async listTasks(projectID) {
        return { project_id: projectID, tasks: tasksByProject.get(projectID) ?? [] };
      },
      async getTask(projectID, taskID) {
        const found = (tasksByProject.get(projectID) ?? []).find((t) => t.id === taskID);
        return makeTaskDetailFixture({
          ...(found ?? {}),
          id: taskID,
          project_id: projectID,
          lease: undefined,
          lease_active: false,
          attempts: [],
        });
      },
      async createTask(input) {
        const created = makeTaskFixture({
          id: input.id,
          project_id: input.project_id,
          title: input.title,
          execution_status: "queued",
          ci_status: "not_run",
          acceptance_status: "pending",
        });
        const list = tasksByProject.get(input.project_id) ?? [];
        tasksByProject.set(input.project_id, [...list, created]);
        return created;
      },
      async reconcileProject() {
        throw new Error("Simulated reconcile failure");
      },
    };

    const panel = mountHostTasksPanel(rootEl, api, { documentRef: fakeDoc });
    await panel.refresh();

    // Clean task detail with no lease and no unknown ops should NOT show OutcomeUnknown alert.
    const initialText = rootEl.collectText();
    assert.ok(initialText.includes("No Active Lease"));
    assert.ok(initialText.includes("No Unresolved Ops"));
    assert.equal(initialText.includes("OutcomeUnknown — Human Reconciliation Required"), false);

    // Click second project button.
    const projBBtn = rootEl.findOne(
      (el) => el.tagName === "BUTTON" && el.getAttribute("data-project-id") === "proj-b",
    );
    assert.ok(projBBtn, "expected proj-b button");
    projBBtn.click();
    await new Promise((r) => setTimeout(r, 10));
    assert.ok(rootEl.collectText().includes("Task B1"));

    // Submit Create Durable Task form via DOM.
    const form = rootEl.findOne((el) => el.tagName === "FORM");
    assert.ok(form, "expected create task form");
    const projectInput = rootEl.findOne((el) => el.id === "ht-create-project_id");
    const taskIdInput = rootEl.findOne((el) => el.id === "ht-create-id");
    const titleInput = rootEl.findOne((el) => el.id === "ht-create-title");
    assert.ok(projectInput && taskIdInput && titleInput);

    // Auto-filled project_id matches currently selected project.
    assert.equal(projectInput.value, "proj-b");
    taskIdInput.value = "t-b2";
    titleInput.value = "Created via DOM form";

    const submitEv = form.dispatch("submit");
    assert.equal(submitEv.defaultPrevented, true, "form submit must call preventDefault()");
    await new Promise((r) => setTimeout(r, 15));

    const postCreateText = rootEl.collectText();
    assert.ok(postCreateText.includes("t-b2"));
    assert.ok(postCreateText.includes("Created via DOM form"));
    assert.equal(taskIdInput.value, "", "task ID input resets after successful creation");

    // Reconcile error renders cleanly without crashing.
    const reconcileBtn = rootEl.findOne(
      (el) => el.tagName === "BUTTON" && el.getAttribute("data-action") === "reconcile-project",
    );
    assert.ok(reconcileBtn);
    reconcileBtn.click();
    await new Promise((r) => setTimeout(r, 10));
    assert.ok(rootEl.collectText().includes("Simulated reconcile failure"));

    panel.destroy();
    assert.equal(rootEl.children.length, 0);
  });
});

describe("GUI-03 static CSP and security compliance", () => {
  const rendererDir = resolve(import.meta.dirname, "..", "src", "renderer");

  it("enforces zero innerHTML, zero eval, zero console.*, and zero external URLs in panel assets", () => {
    const panelJs = readFileSync(resolve(rendererDir, "panels", "host-tasks.js"), "utf8");
    const panelCss = readFileSync(resolve(rendererDir, "panels", "host-tasks.css"), "utf8");
    const html = readFileSync(resolve(rendererDir, "index.html"), "utf8");

    assert.ok(panelJs.endsWith("\n"), "host-tasks.js must end with newline");
    assert.ok(panelCss.endsWith("\n"), "host-tasks.css must end with newline");
    assert.doesNotMatch(panelJs, /\.innerHTML\b/, "innerHTML is forbidden in host-tasks.js");
    assert.doesNotMatch(panelJs, /\beval\s*\(|\bnew\s+Function\b/, "dynamic code eval is forbidden");
    assert.doesNotMatch(panelJs, /\bconsole\.(log|warn|error|debug|info)\b/, "console.* forbidden");
    assert.doesNotMatch(panelJs, /https?:\/\//i, "external URLs forbidden in host-tasks.js");
    assert.doesNotMatch(panelCss, /https?:\/\//i, "external URLs forbidden in host-tasks.css");
    assert.doesNotMatch(panelCss, /unsafe-(?:eval|inline)/i, "unsafe CSP directives forbidden");
    assert.match(html, /href="\.\/panels\/host-tasks\.css"/, "index.html must load host-tasks.css");
    assert.match(html, /<script\s+type="module"\s+src="\.\/app\.js"><\/script>/, "index.html must load app.js as ES module");
  });
});
