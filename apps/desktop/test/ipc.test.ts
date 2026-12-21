import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  ALLOWED_IPC_CHANNELS,
  IPC_CHANNELS,
  isAllowedIpcChannel,
  type SidecarStatus,
} from "../src/shared/ipc.ts";
import {
  IpcValidationError,
  registerIpcHandlers,
  validateIdentifier,
  type IpcMainLike,
  type SidecarClientLike,
} from "../src/main/ipc-handlers.ts";
import {
  createPreloadApi,
  exposePreloadApi,
  type ContextBridgeLike,
  type IpcRendererLike,
} from "../src/preload/index.ts";
import type { HttpMethod, SidecarRequestOptions } from "../src/main/sidecar.ts";

interface RecordedRequest {
  readonly method: HttpMethod;
  readonly path: string;
  readonly body: unknown;
  readonly options: SidecarRequestOptions | undefined;
}

function createFakeIpcHarness() {
  const handlers = new Map<string, (event: unknown, ...args: unknown[]) => unknown>();
  const requests: RecordedRequest[] = [];

  const statusSnapshot: SidecarStatus = Object.freeze({
    state: "running",
    addr: "127.0.0.1:48123",
    pid: 12345,
    startedAt: "2026-01-01T00:00:00.000Z",
    lastError: null,
    loopbackOnly: true,
    tokenExposed: false,
  });

  const ipcMain: IpcMainLike = {
    handle(channel, listener) {
      handlers.set(channel, listener);
    },
  };

  const sidecar: SidecarClientLike = {
    getStatus() {
      return statusSnapshot;
    },
    async request<T>(
      method: HttpMethod,
      path: string,
      body?: unknown,
      options?: SidecarRequestOptions,
    ): Promise<T> {
      requests.push({ method, path, body, options });
      return { ok: true, method, path, body } as T;
    },
  };

  const ipcRenderer: IpcRendererLike = {
    async invoke(channel: string, ...args: unknown[]): Promise<unknown> {
      const handler = handlers.get(channel);
      if (!handler) {
        throw new Error(`No handler registered for channel: ${channel}`);
      }
      return handler({}, ...args);
    },
  };

  registerIpcHandlers(ipcMain, sidecar);
  const api = createPreloadApi(ipcRenderer);

  return { handlers, requests, api, ipcRenderer, statusSnapshot };
}

describe("IPC channel allowlist and handler registration", () => {
  it("registers all 22 allowlisted channels and nothing else", () => {
    const expectedChannels = [
      "fragua:sidecar:status",
      "fragua:doctor:get",
      "fragua:projects:list",
      "fragua:tasks:list",
      "fragua:tasks:get",
      "fragua:tasks:create",
      "fragua:plans:record",
      "fragua:approvals:status",
      "fragua:approvals:plan",
      "fragua:approvals:publish",
      "fragua:events:list",
      "fragua:reconcile:project",
      "fragua:stop:task",
      "fragua:telemetry:report",
      "fragua:model:smoke",
      "fragua:diff:package",
      "fragua:tasks:run",
      "fragua:tasks:publish",
      "fragua:benchmark:run",
      "fragua:dialog:pickDirectory",
      "fragua:settings:get",
      "fragua:settings:update",
    ];

    assert.equal(ALLOWED_IPC_CHANNELS.size, 22);
    assert.deepEqual([...ALLOWED_IPC_CHANNELS].sort(), [...expectedChannels].sort());
    assert.equal(isAllowedIpcChannel("fragua:doctor:get"), true);
    assert.equal(isAllowedIpcChannel("fragua:model:smoke"), true);
    assert.equal(isAllowedIpcChannel("fragua:diff:package"), true);
    assert.equal(isAllowedIpcChannel("fragua:tasks:run"), true);
    assert.equal(isAllowedIpcChannel("fragua:tasks:publish"), true);
    assert.equal(isAllowedIpcChannel("fragua:benchmark:run"), true);
    assert.equal(isAllowedIpcChannel("fragua:dialog:pickDirectory"), true);
    assert.equal(isAllowedIpcChannel("fragua:settings:get"), true);
    assert.equal(isAllowedIpcChannel("fragua:settings:update"), true);
    assert.equal(isAllowedIpcChannel("fragua:shell:exec"), false);

    const { handlers } = createFakeIpcHarness();
    assert.equal(handlers.size, 22);
    assert.deepEqual([...handlers.keys()].sort(), [...expectedChannels].sort());
  });

  it("dispatches every allowlisted IPC method to the expected loopback endpoint", async () => {
    const { api, requests, statusSnapshot } = createFakeIpcHarness();

    const status = await api.getSidecarStatus();
    assert.deepEqual(status, statusSnapshot);
    assert.equal("token" in status, false);
    assert.equal(requests.length, 0);

    await api.getDoctor();
    await api.listProjects();
    await api.listTasks("demo-project");
    await api.getTask("demo-project", "task_01");
    await api.createTask({
      project_id: "demo-project",
      id: "task_02",
      title: "Harden shell",
      description: "Lock down Electron",
      budget_usd: 15,
      actor: "alice",
    });
    await api.recordPlan({
      project_id: "demo-project",
      task_id: "task_02",
      summary: "Implement strict IPC and CSP",
      files: ["apps/desktop/src/main/security.ts"],
      actor: "alice",
    });
    await api.getApprovalStatus("demo-project", "task_02");
    await api.approvePlan({
      project_id: "demo-project",
      task_id: "task_02",
      approver: "alice",
      plan_version: 1,
      plan_hash: "a".repeat(64),
      decision: "approved",
      reason: "Plan verified",
    });
    await api.approvePublish({
      project_id: "demo-project",
      task_id: "task_02",
      approver: "alice",
      diff_sha: "b".repeat(64),
      head_sha: "c".repeat(40),
      decision: "approved",
      reason: "Diff reviewed",
    });
    await api.listEvents("demo-project");
    await api.reconcileProject({
      project_id: "demo-project",
      stale_threshold_seconds: 120,
      actor: "alice",
    });
    await api.stopTask({
      project_id: "demo-project",
      task_id: "task_02",
      actor: "alice",
      reason: "Operator stop",
    });
    await api.getTelemetryReport();
    await api.runModelSmoke({
      provider: "mock",
      model: "mock-v1",
      max_usd: 0.25,
      api_key_env: "OPENAI_API_KEY",
      actor: "alice",
    });
    await api.packageDiff({
      base_dir: "/tmp/base",
      head_dir: "/tmp/head",
      actor: "alice",
    });
    await api.runTask({
      project_id: "demo-project",
      task_id: "task_02",
      workspace: "/tmp/workspace",
      prompt: "Fix edge case",
      provider: "mock",
      sandbox: "mock",
      max_steps: 6,
      max_usd: 5,
      api_key_env: "OPENAI_API_KEY",
      actor: "alice",
    });
    await api.publishTask({
      project_id: "demo-project",
      task_id: "task_02",
      repo: "g-latam/fragua",
      base: "main",
      head: "fragua/task_02",
      title: "Fix edge case",
      body: "Summary",
      diff_sha: "b".repeat(64),
      head_sha: "c".repeat(40),
      dry_run: true,
      collect_ci: true,
      token_env: "GITHUB_TOKEN",
      actor: "alice",
    });
    await api.runBenchmark({
      project_id: "bench-project",
      provider: "mock",
      sandbox: "mock",
      max_usd: 100,
      max_corrections: 2,
      api_key_env: "OPENAI_API_KEY",
      actor: "alice",
    });

    assert.equal(requests.length, 18);
    assert.deepEqual(
      requests.map((r) => `${r.method} ${r.path}`),
      [
        "GET /api/v1/doctor",
        "GET /api/v1/projects",
        "GET /api/v1/projects/demo-project/tasks",
        "GET /api/v1/projects/demo-project/tasks/task_01",
        "POST /api/v1/projects/demo-project/tasks",
        "POST /api/v1/projects/demo-project/tasks/task_02/plans",
        "GET /api/v1/projects/demo-project/tasks/task_02/approval-status",
        "POST /api/v1/projects/demo-project/tasks/task_02/approvals/plan",
        "POST /api/v1/projects/demo-project/tasks/task_02/approvals/publish",
        "GET /api/v1/projects/demo-project/events",
        "POST /api/v1/projects/demo-project/reconcile",
        "POST /api/v1/projects/demo-project/tasks/task_02/stop",
        "GET /api/v1/telemetry/report",
        "POST /api/v1/model/smoke",
        "POST /api/v1/diff",
        "POST /api/v1/projects/demo-project/tasks/task_02/run",
        "POST /api/v1/projects/demo-project/tasks/task_02/publish",
        "POST /api/v1/benchmark/run",
      ],
    );
  });
});

describe("IPC input validation and anti-self-approval enforcement", () => {
  it("rejects path traversal, slashes, and malformed identifiers before hitting sidecar", async () => {
    const { api, requests } = createFakeIpcHarness();
    const invalidIds = [
      "",
      "../etc",
      "../../passwd",
      "proj/task",
      "proj\\task",
      "a..b",
      ".leading-dot",
      "-leading-dash",
      "has space",
      "a".repeat(64),
    ];

    for (const badId of invalidIds) {
      assert.throws(() => validateIdentifier(badId, "project_id"), IpcValidationError);
      await assert.rejects(() => api.listTasks(badId), IpcValidationError);
      await assert.rejects(() => api.getTask("valid-proj", badId), IpcValidationError);
      await assert.rejects(() => api.listEvents(badId), IpcValidationError);
    }

    assert.equal(requests.length, 0, "no HTTP request should be sent for rejected identifiers");
  });

  it("forces actor_type: human on plan and publish approvals and rejects non-human actor_type", async () => {
    const { api, requests, handlers } = createFakeIpcHarness();

    await api.approvePlan({
      project_id: "demo",
      task_id: "t-1",
      approver: "alice",
      plan_version: 2,
      plan_hash: "f".repeat(64),
      decision: "approved",
    });

    await api.approvePublish({
      project_id: "demo",
      task_id: "t-1",
      approver: "alice",
      diff_sha: "e".repeat(64),
      head_sha: "d".repeat(40),
      decision: "rejected",
      reason: "Needs tests",
    });

    assert.equal(requests.length, 2);
    const planBody = requests[0]!.body as Record<string, unknown>;
    assert.equal(planBody.actor_type, "human");
    assert.equal(requests[0]!.options?.actorType, "human");

    const publishBody = requests[1]!.body as Record<string, unknown>;
    assert.equal(publishBody.actor_type, "human");
    assert.equal(requests[1]!.options?.actorType, "human");

    // Non-human actor_type attempts passed directly to IPC handlers must fail closed.
    const planHandler = handlers.get(IPC_CHANNELS.APPROVALS_PLAN)!;
    const publishHandler = handlers.get(IPC_CHANNELS.APPROVALS_PUBLISH)!;

    for (const forbiddenActor of ["agent", "model", "system", "bot"]) {
      await assert.rejects(
        () =>
          Promise.resolve(
            planHandler(
              {},
              {
                project_id: "demo",
                task_id: "t-1",
                approver: "worker-1",
                actor_type: forbiddenActor,
                plan_version: 2,
                plan_hash: "f".repeat(64),
                decision: "approved",
              },
            ),
          ),
        IpcValidationError,
      );

      await assert.rejects(
        () =>
          Promise.resolve(
            publishHandler(
              {},
              {
                project_id: "demo",
                task_id: "t-1",
                approver: "worker-1",
                actor_type: forbiddenActor,
                diff_sha: "e".repeat(64),
                head_sha: "d".repeat(40),
                decision: "approved",
              },
            ),
          ),
        IpcValidationError,
      );
    }

    assert.equal(requests.length, 2, "rejected non-human approvals must never reach sidecar");
  });

  it("enforces GUI-08 input validation: rejects raw secrets, bad env var names, invalid providers/sandboxes, and excessive USD caps", async () => {
    const { api, handlers, requests } = createFakeIpcHarness();

    // Reject raw API keys/tokens passed in payload objects
    const smokeHandler = handlers.get(IPC_CHANNELS.MODEL_SMOKE)!;
    const publishHandler = handlers.get(IPC_CHANNELS.TASKS_PUBLISH)!;
    await assert.rejects(
      () => Promise.resolve(smokeHandler({}, { provider: "openai", api_key: "sk-live-secret" })),
      IpcValidationError,
    );
    await assert.rejects(
      () =>
        Promise.resolve(
          publishHandler(
            {},
            {
              project_id: "demo",
              task_id: "t-1",
              repo: "g-latam/fragua",
              base: "main",
              head: "feat/x",
              title: "PR",
              diff_sha: "a".repeat(64),
              head_sha: "b".repeat(40),
              token: "ghp_secretvalue",
            },
          ),
        ),
      IpcValidationError,
    );

    // Reject malformed env var names (e.g., raw secret or lowercase)
    await assert.rejects(
      () => api.runModelSmoke({ provider: "mock", api_key_env: "sk-12345" }),
      IpcValidationError,
    );
    await assert.rejects(
      () => api.runModelSmoke({ provider: "mock", api_key_env: "lowercase_env" }),
      IpcValidationError,
    );
    await assert.rejects(
      () =>
        api.publishTask({
          project_id: "demo",
          task_id: "t-1",
          repo: "g-latam/fragua",
          base: "main",
          head: "feat/x",
          title: "PR",
          diff_sha: "a".repeat(64),
          head_sha: "b".repeat(40),
          token_env: "bad-env",
        }),
      IpcValidationError,
    );

    // Reject invalid provider / sandbox
    await assert.rejects(
      () => Promise.resolve(smokeHandler({}, { provider: "anthropic" })),
      IpcValidationError,
    );
    const runHandler = handlers.get(IPC_CHANNELS.TASKS_RUN)!;
    await assert.rejects(
      () =>
        Promise.resolve(
          runHandler(
            {},
            { project_id: "demo", task_id: "t-1", workspace: "/tmp/w", sandbox: "docker" },
          ),
        ),
      IpcValidationError,
    );

    // Enforce USD caps (smoke <= 1.0, run <= 100.0, benchmark <= 350.0)
    await assert.rejects(
      () => api.runModelSmoke({ provider: "openai", max_usd: 1.01 }),
      IpcValidationError,
    );
    await assert.rejects(
      () =>
        api.runTask({
          project_id: "demo",
          task_id: "t-1",
          workspace: "/tmp/w",
          max_usd: 100.5,
        }),
      IpcValidationError,
    );
    await assert.rejects(
      () => api.runBenchmark({ provider: "openai", max_usd: 350.01 }),
      IpcValidationError,
    );

    // Reject traversal on task/project IDs in run/publish and malformed repo
    await assert.rejects(
      () =>
        api.runTask({
          project_id: "../etc",
          task_id: "t-1",
          workspace: "/tmp/w",
        }),
      IpcValidationError,
    );
    await assert.rejects(
      () =>
        api.publishTask({
          project_id: "demo",
          task_id: "t-1",
          repo: "not-a-repo",
          base: "main",
          head: "feat/x",
          title: "PR",
          diff_sha: "a".repeat(64),
          head_sha: "b".repeat(40),
        }),
      IpcValidationError,
    );

    assert.equal(requests.length, 0, "no rejected GUI-08 call should hit sidecar");
  });

  it("omits max_usd=0 on mock smoke/run/benchmark calls and forwards diff bind_to_task and pickDirectory", async () => {
    const { api, requests } = createFakeIpcHarness();

    await api.runModelSmoke({ provider: "mock", max_usd: 0 });
    await api.runTask({
      project_id: "demo",
      task_id: "t1",
      workspace: "/tmp/ws",
      provider: "mock",
      sandbox: "mock",
      max_usd: 0,
    });
    await api.runBenchmark({ provider: "mock", sandbox: "mock", max_usd: 0 });
    await api.packageDiff({
      base_dir: "/tmp/base",
      head_dir: "/tmp/head",
      project_id: "demo",
      task_id: "t1",
      bind_to_task: true,
    });

    assert.equal(requests.length, 4);
    assert.equal("max_usd" in (requests[0].body as Record<string, unknown>), false);
    assert.equal("max_usd" in (requests[1].body as Record<string, unknown>), false);
    assert.equal("max_usd" in (requests[2].body as Record<string, unknown>), false);
    assert.deepEqual(requests[3].body, {
      base_dir: "/tmp/base",
      head_dir: "/tmp/head",
      project_id: "demo",
      task_id: "t1",
      bind_to_task: true,
    });

    const picked = await api.pickDirectory({ title: "Pick Workspace" });
    assert.deepEqual(picked, { canceled: true, path: null });

    await api.getSettings();
    await api.updateSettings({
      active_source: "both",
      stages: [
        {
          id: "implementation",
          provider: "openai",
          model: "gpt-5-mini",
          api_key_env: "OPENAI_API_KEY",
          sandbox: "lima",
          max_usd: 10,
        },
      ],
      linear: { enabled: true, workspace: "g-latam", team: "Smartie", project: "P-SMA-7", api_key_env: "LINEAR_API_KEY" },
      github_issues: { enabled: true, repo: "g-latam/fragua", token_env: "GITHUB_TOKEN" },
      github_pr: { enabled: true, repo: "g-latam/fragua", default_base: "main", token_env: "GITHUB_TOKEN", dry_run_default: true },
    });
    assert.equal(requests[4].method, "GET");
    assert.equal(requests[4].path, "/api/v1/settings");
    assert.equal(requests[5].method, "PUT");
    assert.equal(requests[5].path, "/api/v1/settings");

    await assert.rejects(
      () =>
        api.updateSettings({
          linear: { api_key_env: "lin_api_rawsecret" },
        }),
      IpcValidationError,
    );
  });
});

describe("preload bridge trust boundary", () => {
  it("exposes only frozen window.fragua with typed methods and zero raw ipcRenderer or Node primitives", () => {
    const exposed = new Map<string, unknown>();
    const bridge: ContextBridgeLike = {
      exposeInMainWorld(apiKey, apiObj) {
        exposed.set(apiKey, apiObj);
      },
    };
    const { ipcRenderer } = createFakeIpcHarness();

    const api = exposePreloadApi(bridge, ipcRenderer);

    assert.deepEqual([...exposed.keys()], ["fragua"]);
    assert.strictEqual(exposed.get("fragua"), api);
    assert.ok(Object.isFrozen(api));

    const keys = Object.keys(api);
    assert.equal(keys.length, 22);
    for (const forbiddenKey of [
      "ipcRenderer",
      "invoke",
      "send",
      "on",
      "process",
      "require",
      "fs",
      "child_process",
      "token",
      "bearerToken",
    ]) {
      assert.equal(forbiddenKey in api, false, `preload bridge must never expose ${forbiddenKey}`);
    }
  });
});

describe("renderer CSP static compliance", () => {
  const rendererDir = resolve(import.meta.dirname, "..", "src", "renderer");

  it("has zero inline scripts, zero inline event handlers, and zero external http(s) links", () => {
    const html = readFileSync(resolve(rendererDir, "index.html"), "utf8");
    const css = readFileSync(resolve(rendererDir, "styles.css"), "utf8");
    const js = readFileSync(resolve(rendererDir, "app.js"), "utf8");

    assert.match(html, /http-equiv="Content-Security-Policy"/i);
    assert.match(html, /connect-src 'none'/);
    assert.doesNotMatch(html, /unsafe-(?:eval|inline)/i);

    const scriptMatches = [...html.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi)];
    assert.ok(scriptMatches.length >= 1, "expected external local app.js script tag");
    for (const [, attrs, body] of scriptMatches) {
      assert.match(attrs ?? "", /\bsrc="\.\/app\.js"/, "script tag must only reference local ./app.js");
      assert.equal((body ?? "").trim(), "", "inline script bodies are forbidden");
    }

    assert.doesNotMatch(html, /\son[a-z]+\s*=/i, "inline DOM event handlers are forbidden");
    assert.doesNotMatch(html, /https?:\/\//i, "external http/https links are forbidden in renderer HTML");
    assert.doesNotMatch(css, /https?:\/\//i, "external http/https URLs are forbidden in renderer CSS");
    assert.doesNotMatch(js, /\.innerHTML\b/, "innerHTML is forbidden in renderer JS");
    assert.doesNotMatch(js, /\beval\s*\(/, "eval() is forbidden in renderer JS");
    assert.doesNotMatch(js, /\bnew\s+Function\b/, "new Function() is forbidden in renderer JS");
  });
});
