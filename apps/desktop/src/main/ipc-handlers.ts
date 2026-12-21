import {
  ALLOWED_IPC_CHANNELS,
  IPC_CHANNELS,
  type Approval,
  type ApprovalDecision,
  type ApprovalStatusResponse,
  type BenchmarkResult,
  type DiffPackageResponse,
  type DoctorResponse,
  type EventListResponse,
  type IpcChannel,
  type ModelProviderKind,
  type ModelSmokeResponse,
  type PickDirectoryInput,
  type PickDirectoryResponse,
  type ProjectListResponse,
  type PublishTaskResponse,
  type ReconcileResponse,
  type RecordPlanResponse,
  type RunTaskResponse,
  type SandboxKind,
  type SettingsResponse,
  type SidecarStatus,
  type StopReport,
  type Task,
  type TaskDetailResponse,
  type TaskListResponse,
  type TelemetryReport,
} from "../shared/ipc.ts";
import type { HttpMethod, SidecarRequestOptions } from "./sidecar.ts";

export const IDENTIFIER_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$/;
export const ENV_VAR_NAME_PATTERN = /^[A-Z_][A-Z0-9_]{0,63}$/;
const REPO_PATTERN = /^[a-zA-Z0-9_.-]+\/[a-zA-Z0-9_.-]+$/;
const MAX_TEXT_LENGTH = 8_192;
const MAX_ACTOR_LENGTH = 128;
const MAX_PATH_LENGTH = 1_024;
const MAX_SMOKE_USD = 1.0;
const MAX_RUN_USD = 100.0;
const MAX_BENCHMARK_USD = 350.0;
const FORBIDDEN_RAW_SECRET_FIELDS = new Set([
  "api_key",
  "apikey",
  "token",
  "auth_token",
  "bearer_token",
  "github_token",
  "openai_api_key",
  "secret",
  "password",
  "authorization",
]);

export interface IpcMainLike {
  handle(channel: string, listener: (event: unknown, ...args: unknown[]) => unknown): void;
}

export interface SidecarClientLike {
  getStatus(): SidecarStatus;
  request<T>(
    method: HttpMethod,
    path: string,
    body?: unknown,
    options?: SidecarRequestOptions,
  ): Promise<T>;
}

export type DirectoryPickerFn = (
  input: PickDirectoryInput,
) => Promise<PickDirectoryResponse>;

export class IpcValidationError extends Error {
  readonly code: string;
  readonly field: string;

  constructor(code: string, field: string, message: string) {
    super(message);
    this.name = "IpcValidationError";
    this.code = code;
    this.field = field;
  }
}

function hasControlChars(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) {
      return true;
    }
  }
  return false;
}

function assertRecord(value: unknown, field: string): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new IpcValidationError("INVALID_PAYLOAD", field, `${field} must be a plain object`);
  }
  return value as Record<string, unknown>;
}

export function validateIdentifier(value: unknown, field: string): string {
  if (typeof value !== "string") {
    throw new IpcValidationError("INVALID_IDENTIFIER", field, `${field} must be a string`);
  }
  if (
    value === "" ||
    value.includes("..") ||
    value.includes("/") ||
    value.includes("\\") ||
    hasControlChars(value) ||
    !IDENTIFIER_PATTERN.test(value)
  ) {
    throw new IpcValidationError(
      "INVALID_IDENTIFIER",
      field,
      `${field} must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$ without path traversal`,
    );
  }
  return value;
}

function validateOptionalIdentifier(value: unknown, field: string): string | undefined {
  if (value === undefined || value === "") {
    return undefined;
  }
  return validateIdentifier(value, field);
}

function validateRequiredString(value: unknown, field: string, maxLength = MAX_TEXT_LENGTH): string {
  if (typeof value !== "string") {
    throw new IpcValidationError("INVALID_STRING", field, `${field} must be a string`);
  }
  const trimmed = value.trim();
  if (trimmed === "") {
    throw new IpcValidationError("EMPTY_STRING", field, `${field} must not be empty`);
  }
  if (trimmed.length > maxLength) {
    throw new IpcValidationError("STRING_TOO_LONG", field, `${field} exceeds maximum length ${maxLength}`);
  }
  return trimmed;
}

function validateOptionalString(value: unknown, field: string, maxLength = MAX_TEXT_LENGTH): string | undefined {
  if (value === undefined) {
    return undefined;
  }
  if (typeof value !== "string") {
    throw new IpcValidationError("INVALID_STRING", field, `${field} must be a string`);
  }
  const trimmed = value.trim();
  if (trimmed === "") {
    return undefined;
  }
  if (trimmed.length > maxLength) {
    throw new IpcValidationError("STRING_TOO_LONG", field, `${field} exceeds maximum length ${maxLength}`);
  }
  return trimmed;
}

function validateOptionalActor(value: unknown, field: string): string | undefined {
  const actor = validateOptionalString(value, field, MAX_ACTOR_LENGTH);
  if (actor !== undefined && hasControlChars(actor)) {
    throw new IpcValidationError("INVALID_ACTOR", field, `${field} must not contain control characters`);
  }
  return actor;
}

function validateDecision(value: unknown): ApprovalDecision {
  if (value !== "approved" && value !== "rejected") {
    throw new IpcValidationError("INVALID_DECISION", "decision", "decision must be 'approved' or 'rejected'");
  }
  return value;
}

function validateHumanActorType(value: unknown): "human" {
  if (value !== undefined && value !== "human") {
    throw new IpcValidationError(
      "FORBIDDEN_ACTOR_TYPE",
      "actor_type",
      "non-human actor_type is forbidden from issuing approvals",
    );
  }
  return "human";
}

function validatePositiveInteger(value: unknown, field: string): number {
  if (typeof value !== "number" || !Number.isInteger(value) || value <= 0) {
    throw new IpcValidationError("INVALID_INTEGER", field, `${field} must be a positive integer`);
  }
  return value;
}

function validateOptionalNonNegativeNumber(value: unknown, field: string): number | undefined {
  if (value === undefined) {
    return undefined;
  }
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0) {
    throw new IpcValidationError("INVALID_NUMBER", field, `${field} must be a finite non-negative number`);
  }
  return value;
}

function rejectRawSecretFields(input: Record<string, unknown>): void {
  for (const key of Object.keys(input)) {
    const normalized = key.trim().toLowerCase();
    if (FORBIDDEN_RAW_SECRET_FIELDS.has(normalized)) {
      throw new IpcValidationError(
        "FORBIDDEN_RAW_SECRET",
        key,
        `raw credential field '${key}' is forbidden; pass an env var name (api_key_env/token_env) instead`,
      );
    }
  }
}

export function validateOptionalEnvVarName(value: unknown, field: string): string | undefined {
  if (value === undefined || value === "") {
    return undefined;
  }
  if (typeof value !== "string") {
    throw new IpcValidationError("INVALID_ENV_VAR", field, `${field} must be an environment variable name`);
  }
  const trimmed = value.trim();
  if (trimmed === "") {
    return undefined;
  }
  if (hasControlChars(trimmed) || !ENV_VAR_NAME_PATTERN.test(trimmed)) {
    throw new IpcValidationError(
      "INVALID_ENV_VAR",
      field,
      `${field} must be an env var name matching ^[A-Z_][A-Z0-9_]{0,63}$ (raw keys/tokens are forbidden)`,
    );
  }
  return trimmed;
}

function validateOptionalProvider(value: unknown): ModelProviderKind | undefined {
  if (value === undefined || value === "") {
    return undefined;
  }
  if (value !== "mock" && value !== "openai") {
    throw new IpcValidationError("INVALID_PROVIDER", "provider", "provider must be 'mock' or 'openai'");
  }
  return value;
}

function validateOptionalSandbox(value: unknown): SandboxKind | undefined {
  if (value === undefined || value === "") {
    return undefined;
  }
  if (value !== "mock" && value !== "lima") {
    throw new IpcValidationError("INVALID_SANDBOX", "sandbox", "sandbox must be 'mock' or 'lima'");
  }
  return value;
}

function validateOptionalUsdCap(value: unknown, field: string, maxAllowed: number): number | undefined {
  const num = validateOptionalNonNegativeNumber(value, field);
  if (num !== undefined && num > maxAllowed) {
    throw new IpcValidationError(
      "USD_CAP_EXCEEDED",
      field,
      `${field} must be <= ${maxAllowed.toFixed(2)} USD`,
    );
  }
  return num;
}

function validateOptionalBoolean(value: unknown, field: string): boolean | undefined {
  if (value === undefined) {
    return undefined;
  }
  if (typeof value !== "boolean") {
    throw new IpcValidationError("INVALID_BOOLEAN", field, `${field} must be a boolean`);
  }
  return value;
}

function validateCleanPath(value: unknown, field: string, required: boolean): string | undefined {
  const str = required
    ? validateRequiredString(value, field, MAX_PATH_LENGTH)
    : validateOptionalString(value, field, MAX_PATH_LENGTH);
  if (str !== undefined && hasControlChars(str)) {
    throw new IpcValidationError("INVALID_PATH", field, `${field} must not contain control characters`);
  }
  return str;
}

function validateRepo(value: unknown): string {
  const repo = validateRequiredString(value, "repo", 256);
  if (hasControlChars(repo) || repo.includes("..") || !REPO_PATTERN.test(repo)) {
    throw new IpcValidationError("INVALID_REPO", "repo", "repo must match owner/repo without traversal");
  }
  return repo;
}

function validateBranchName(value: unknown, field: string): string {
  const branch = validateRequiredString(value, field, 256);
  if (hasControlChars(branch) || branch.includes("..") || /\s/.test(branch)) {
    throw new IpcValidationError("INVALID_BRANCH", field, `${field} must be a valid git branch name`);
  }
  return branch;
}

export function registerIpcHandlers(
  ipcMain: IpcMainLike,
  sidecar: SidecarClientLike,
  pickDirectoryFn?: DirectoryPickerFn,
): readonly IpcChannel[] {
  const registered: IpcChannel[] = [];

  const bind = (
    channel: IpcChannel,
    handler: (...args: unknown[]) => unknown,
  ): void => {
    if (!ALLOWED_IPC_CHANNELS.has(channel)) {
      throw new IpcValidationError("CHANNEL_NOT_ALLOWED", "channel", `IPC channel not allowlisted: ${channel}`);
    }
    ipcMain.handle(channel, async (_event, ...args) => handler(...args));
    registered.push(channel);
  };

  bind(IPC_CHANNELS.SIDECAR_STATUS, () => sidecar.getStatus());

  bind(IPC_CHANNELS.DOCTOR_GET, () =>
    sidecar.request<DoctorResponse>("GET", "/api/v1/doctor"),
  );

  bind(IPC_CHANNELS.PROJECTS_LIST, () =>
    sidecar.request<ProjectListResponse>("GET", "/api/v1/projects"),
  );

  bind(IPC_CHANNELS.TASKS_LIST, (projectID) => {
    const pid = validateIdentifier(projectID, "project_id");
    return sidecar.request<TaskListResponse>("GET", `/api/v1/projects/${pid}/tasks`);
  });

  bind(IPC_CHANNELS.TASKS_GET, (projectID, taskID) => {
    const pid = validateIdentifier(projectID, "project_id");
    const tid = validateIdentifier(taskID, "task_id");
    return sidecar.request<TaskDetailResponse>("GET", `/api/v1/projects/${pid}/tasks/${tid}`);
  });

  bind(IPC_CHANNELS.TASKS_CREATE, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    const pid = validateIdentifier(input.project_id, "project_id");
    const tid = validateIdentifier(input.id, "id");
    const title = validateRequiredString(input.title, "title", 256);
    const description = validateOptionalString(input.description, "description");
    const budgetUsd = validateOptionalNonNegativeNumber(input.budget_usd, "budget_usd");
    const actor = validateOptionalActor(input.actor, "actor");

    const payload: Record<string, unknown> = {
      id: tid,
      title,
      ...(description !== undefined ? { description } : {}),
      ...(budgetUsd !== undefined ? { budget_usd: budgetUsd } : {}),
    };

    return sidecar.request<Task>(
      "POST",
      `/api/v1/projects/${pid}/tasks`,
      payload,
      actor !== undefined ? { actor } : undefined,
    );
  });

  bind(IPC_CHANNELS.PLANS_RECORD, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    const pid = validateIdentifier(input.project_id, "project_id");
    const tid = validateIdentifier(input.task_id, "task_id");
    const summary = validateRequiredString(input.summary, "summary");
    const actor = validateOptionalActor(input.actor, "actor");

    let files: string[] | undefined;
    if (input.files !== undefined) {
      if (!Array.isArray(input.files)) {
        throw new IpcValidationError("INVALID_FILES", "files", "files must be an array of strings");
      }
      files = input.files.map((item, idx) => validateRequiredString(item, `files[${idx}]`, 512));
    }

    const payload: Record<string, unknown> = {
      summary,
      ...(files !== undefined && files.length > 0 ? { files } : {}),
    };

    return sidecar.request<RecordPlanResponse>(
      "POST",
      `/api/v1/projects/${pid}/tasks/${tid}/plans`,
      payload,
      actor !== undefined ? { actor } : undefined,
    );
  });

  bind(IPC_CHANNELS.APPROVALS_STATUS, (projectID, taskID) => {
    const pid = validateIdentifier(projectID, "project_id");
    const tid = validateIdentifier(taskID, "task_id");
    return sidecar.request<ApprovalStatusResponse>(
      "GET",
      `/api/v1/projects/${pid}/tasks/${tid}/approval-status`,
    );
  });

  bind(IPC_CHANNELS.APPROVALS_PLAN, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    const pid = validateIdentifier(input.project_id, "project_id");
    const tid = validateIdentifier(input.task_id, "task_id");
    const approvalId = validateOptionalIdentifier(input.approval_id, "approval_id");
    const approver = validateOptionalActor(input.approver, "approver");
    const actorType = validateHumanActorType(input.actor_type);
    const planVersion = validatePositiveInteger(input.plan_version, "plan_version");
    const planHash = validateRequiredString(input.plan_hash, "plan_hash", 128);
    const decision = validateDecision(input.decision);
    const reason = validateOptionalString(input.reason, "reason");

    const payload: Record<string, unknown> = {
      ...(approvalId !== undefined ? { approval_id: approvalId } : {}),
      ...(approver !== undefined ? { approver } : {}),
      actor_type: actorType,
      plan_version: planVersion,
      plan_hash: planHash,
      decision,
      ...(reason !== undefined ? { reason } : {}),
    };

    return sidecar.request<Approval>(
      "POST",
      `/api/v1/projects/${pid}/tasks/${tid}/approvals/plan`,
      payload,
      {
        actorType: "human",
        ...(approver !== undefined ? { actor: approver } : {}),
      },
    );
  });

  bind(IPC_CHANNELS.APPROVALS_PUBLISH, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    const pid = validateIdentifier(input.project_id, "project_id");
    const tid = validateIdentifier(input.task_id, "task_id");
    const approvalId = validateOptionalIdentifier(input.approval_id, "approval_id");
    const approver = validateOptionalActor(input.approver, "approver");
    const actorType = validateHumanActorType(input.actor_type);
    const diffSha = validateRequiredString(input.diff_sha, "diff_sha", 128);
    const headSha = validateRequiredString(input.head_sha, "head_sha", 128);
    const decision = validateDecision(input.decision);
    const reason = validateOptionalString(input.reason, "reason");

    const payload: Record<string, unknown> = {
      ...(approvalId !== undefined ? { approval_id: approvalId } : {}),
      ...(approver !== undefined ? { approver } : {}),
      actor_type: actorType,
      diff_sha: diffSha,
      head_sha: headSha,
      decision,
      ...(reason !== undefined ? { reason } : {}),
    };

    return sidecar.request<Approval>(
      "POST",
      `/api/v1/projects/${pid}/tasks/${tid}/approvals/publish`,
      payload,
      {
        actorType: "human",
        ...(approver !== undefined ? { actor: approver } : {}),
      },
    );
  });

  bind(IPC_CHANNELS.EVENTS_LIST, (projectID) => {
    const pid = validateIdentifier(projectID, "project_id");
    return sidecar.request<EventListResponse>("GET", `/api/v1/projects/${pid}/events`);
  });

  bind(IPC_CHANNELS.RECONCILE_PROJECT, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    const pid = validateIdentifier(input.project_id, "project_id");
    let staleThresholdSeconds: number | undefined;
    if (input.stale_threshold_seconds !== undefined) {
      staleThresholdSeconds = validatePositiveInteger(
        input.stale_threshold_seconds,
        "stale_threshold_seconds",
      );
    }
    const actor = validateOptionalActor(input.actor, "actor");

    const payload: Record<string, unknown> = {
      ...(staleThresholdSeconds !== undefined ? { stale_threshold_seconds: staleThresholdSeconds } : {}),
    };

    return sidecar.request<ReconcileResponse>(
      "POST",
      `/api/v1/projects/${pid}/reconcile`,
      payload,
      actor !== undefined ? { actor } : undefined,
    );
  });

  bind(IPC_CHANNELS.STOP_TASK, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    const pid = validateIdentifier(input.project_id, "project_id");
    const tid = validateIdentifier(input.task_id, "task_id");
    const reason = validateRequiredString(input.reason, "reason");
    const actor = validateOptionalActor(input.actor, "actor");
    const actorType = validateHumanActorType(input.actor_type);

    const payload: Record<string, unknown> = {
      reason,
      actor_type: actorType,
      ...(actor !== undefined ? { actor } : {}),
    };

    return sidecar.request<StopReport>(
      "POST",
      `/api/v1/projects/${pid}/tasks/${tid}/stop`,
      payload,
      {
        actorType: "human",
        ...(actor !== undefined ? { actor } : {}),
      },
    );
  });

  bind(IPC_CHANNELS.TELEMETRY_REPORT, () =>
    sidecar.request<TelemetryReport>("GET", "/api/v1/telemetry/report"),
  );

  bind(IPC_CHANNELS.MODEL_SMOKE, (rawInput) => {
    const input = rawInput === undefined ? {} : assertRecord(rawInput, "input");
    rejectRawSecretFields(input);
    const provider = validateOptionalProvider(input.provider);
    const model = validateOptionalString(input.model, "model", 128);
    const prompt = validateOptionalString(input.prompt, "prompt");
    const maxUsd = validateOptionalUsdCap(input.max_usd, "max_usd", MAX_SMOKE_USD);
    const apiKeyEnv = validateOptionalEnvVarName(input.api_key_env, "api_key_env");
    const actor = validateOptionalActor(input.actor, "actor");

    const effectiveMaxUsd =
      (provider === undefined || provider === "mock") && maxUsd === 0 ? undefined : maxUsd;

    const payload: Record<string, unknown> = {
      ...(provider !== undefined ? { provider } : {}),
      ...(model !== undefined ? { model } : {}),
      ...(prompt !== undefined ? { prompt } : {}),
      ...(effectiveMaxUsd !== undefined ? { max_usd: effectiveMaxUsd } : {}),
      ...(apiKeyEnv !== undefined ? { api_key_env: apiKeyEnv } : {}),
    };

    return sidecar.request<ModelSmokeResponse>(
      "POST",
      "/api/v1/model/smoke",
      payload,
      actor !== undefined ? { actor } : undefined,
    );
  });

  bind(IPC_CHANNELS.DIFF_PACKAGE, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    rejectRawSecretFields(input);
    const baseDir = validateCleanPath(input.base_dir, "base_dir", true)!;
    const headDir = validateCleanPath(input.head_dir, "head_dir", true)!;
    const pid = validateOptionalIdentifier(input.project_id, "project_id");
    const tid = validateOptionalIdentifier(input.task_id, "task_id");
    const headSha = validateOptionalString(input.head_sha, "head_sha", 128);
    const bindToTask = validateOptionalBoolean(input.bind_to_task, "bind_to_task");
    const actor = validateOptionalActor(input.actor, "actor");

    const payload: Record<string, unknown> = {
      base_dir: baseDir,
      head_dir: headDir,
      ...(pid !== undefined ? { project_id: pid } : {}),
      ...(tid !== undefined ? { task_id: tid } : {}),
      ...(headSha !== undefined ? { head_sha: headSha } : {}),
      ...(bindToTask !== undefined ? { bind_to_task: bindToTask } : {}),
    };

    return sidecar.request<DiffPackageResponse>(
      "POST",
      "/api/v1/diff",
      payload,
      actor !== undefined ? { actor } : undefined,
    );
  });

  bind(IPC_CHANNELS.TASKS_RUN, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    rejectRawSecretFields(input);
    const pid = validateIdentifier(input.project_id, "project_id");
    const tid = validateIdentifier(input.task_id, "task_id");
    const workspace = validateCleanPath(input.workspace, "workspace", true)!;
    const prompt = validateOptionalString(input.prompt, "prompt");
    const provider = validateOptionalProvider(input.provider);
    const model = validateOptionalString(input.model, "model", 128);
    const sandbox = validateOptionalSandbox(input.sandbox);
    let maxSteps: number | undefined;
    if (input.max_steps !== undefined) {
      maxSteps = validatePositiveInteger(input.max_steps, "max_steps");
      if (maxSteps > 100) {
        throw new IpcValidationError("MAX_STEPS_EXCEEDED", "max_steps", "max_steps must be <= 100");
      }
    }
    const maxUsd = validateOptionalUsdCap(input.max_usd, "max_usd", MAX_RUN_USD);
    const apiKeyEnv = validateOptionalEnvVarName(input.api_key_env, "api_key_env");
    const actor = validateOptionalActor(input.actor, "actor");

    const effectiveMaxUsd =
      (provider === undefined || provider === "mock") && maxUsd === 0 ? undefined : maxUsd;

    const payload: Record<string, unknown> = {
      workspace,
      ...(prompt !== undefined ? { prompt } : {}),
      ...(provider !== undefined ? { provider } : {}),
      ...(model !== undefined ? { model } : {}),
      ...(sandbox !== undefined ? { sandbox } : {}),
      ...(maxSteps !== undefined ? { max_steps: maxSteps } : {}),
      ...(effectiveMaxUsd !== undefined ? { max_usd: effectiveMaxUsd } : {}),
      ...(apiKeyEnv !== undefined ? { api_key_env: apiKeyEnv } : {}),
    };

    return sidecar.request<RunTaskResponse>(
      "POST",
      `/api/v1/projects/${pid}/tasks/${tid}/run`,
      payload,
      {
        timeoutMs: 120_000,
        ...(actor !== undefined ? { actor } : {}),
      },
    );
  });

  bind(IPC_CHANNELS.TASKS_PUBLISH, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    rejectRawSecretFields(input);
    const pid = validateIdentifier(input.project_id, "project_id");
    const tid = validateIdentifier(input.task_id, "task_id");
    const repo = validateRepo(input.repo);
    const base = validateBranchName(input.base, "base");
    const head = validateBranchName(input.head, "head");
    const title = validateRequiredString(input.title, "title", 256);
    const body = validateOptionalString(input.body, "body");
    const diffSha = validateRequiredString(input.diff_sha, "diff_sha", 128);
    const headSha = validateRequiredString(input.head_sha, "head_sha", 128);
    const dryRun = validateOptionalBoolean(input.dry_run, "dry_run");
    const collectCi = validateOptionalBoolean(input.collect_ci, "collect_ci");
    const tokenEnv = validateOptionalEnvVarName(input.token_env, "token_env");
    const actor = validateOptionalActor(input.actor, "actor");

    const payload: Record<string, unknown> = {
      repo,
      base,
      head,
      title,
      ...(body !== undefined ? { body } : {}),
      diff_sha: diffSha,
      head_sha: headSha,
      ...(dryRun !== undefined ? { dry_run: dryRun } : {}),
      ...(collectCi !== undefined ? { collect_ci: collectCi } : {}),
      ...(tokenEnv !== undefined ? { token_env: tokenEnv } : {}),
    };

    return sidecar.request<PublishTaskResponse>(
      "POST",
      `/api/v1/projects/${pid}/tasks/${tid}/publish`,
      payload,
      actor !== undefined ? { actor } : undefined,
    );
  });

  bind(IPC_CHANNELS.BENCHMARK_RUN, (rawInput) => {
    const input = rawInput === undefined ? {} : assertRecord(rawInput, "input");
    rejectRawSecretFields(input);
    const pid = validateOptionalIdentifier(input.project_id, "project_id");
    const provider = validateOptionalProvider(input.provider);
    const model = validateOptionalString(input.model, "model", 128);
    const sandbox = validateOptionalSandbox(input.sandbox);
    const maxUsd = validateOptionalUsdCap(input.max_usd, "max_usd", MAX_BENCHMARK_USD);
    let maxCorrections: number | undefined;
    if (input.max_corrections !== undefined) {
      if (
        typeof input.max_corrections !== "number" ||
        !Number.isInteger(input.max_corrections) ||
        input.max_corrections < 0 ||
        input.max_corrections > 2
      ) {
        throw new IpcValidationError(
          "INVALID_MAX_CORRECTIONS",
          "max_corrections",
          "max_corrections must be an integer between 0 and 2",
        );
      }
      maxCorrections = input.max_corrections;
    }
    const tasksDir = validateCleanPath(input.tasks_dir, "tasks_dir", false);
    const repoDir = validateCleanPath(input.repo_dir, "repo_dir", false);
    const apiKeyEnv = validateOptionalEnvVarName(input.api_key_env, "api_key_env");
    const actor = validateOptionalActor(input.actor, "actor");

    const effectiveMaxUsd =
      (provider === undefined || provider === "mock") && maxUsd === 0 ? undefined : maxUsd;

    const payload: Record<string, unknown> = {
      ...(pid !== undefined ? { project_id: pid } : {}),
      ...(provider !== undefined ? { provider } : {}),
      ...(model !== undefined ? { model } : {}),
      ...(sandbox !== undefined ? { sandbox } : {}),
      ...(effectiveMaxUsd !== undefined ? { max_usd: effectiveMaxUsd } : {}),
      ...(maxCorrections !== undefined ? { max_corrections: maxCorrections } : {}),
      ...(tasksDir !== undefined ? { tasks_dir: tasksDir } : {}),
      ...(repoDir !== undefined ? { repo_dir: repoDir } : {}),
      ...(apiKeyEnv !== undefined ? { api_key_env: apiKeyEnv } : {}),
    };

    return sidecar
      .request<BenchmarkResult | { readonly result?: BenchmarkResult; readonly markdown?: string }>(
        "POST",
        "/api/v1/benchmark/run",
        payload,
        {
          timeoutMs: 300_000,
          ...(actor !== undefined ? { actor } : {}),
        },
      )
      .then((raw) => {
        if (raw && typeof raw === "object" && "result" in raw && raw.result && typeof raw.result === "object") {
          return {
            ...raw.result,
            ...(typeof raw.markdown === "string" ? { markdown: raw.markdown } : {}),
          } as BenchmarkResult;
        }
        return raw as BenchmarkResult;
      });
  });

  bind(IPC_CHANNELS.DIALOG_PICK_DIRECTORY, async (rawInput) => {
    const input = rawInput === undefined ? {} : assertRecord(rawInput, "input");
    const title = validateOptionalString(input.title, "title", 128);
    const defaultPath = validateCleanPath(input.defaultPath, "defaultPath", false);
    if (!pickDirectoryFn) {
      return { canceled: true, path: null } satisfies PickDirectoryResponse;
    }
    return pickDirectoryFn({
      ...(title !== undefined ? { title } : {}),
      ...(defaultPath !== undefined ? { defaultPath } : {}),
    });
  });

  bind(IPC_CHANNELS.SETTINGS_GET, () =>
    sidecar.request<SettingsResponse>("GET", "/api/v1/settings"),
  );

  bind(IPC_CHANNELS.SETTINGS_UPDATE, (rawInput) => {
    const input = assertRecord(rawInput, "input");
    rejectRawSecretFields(input);
    const actor = validateOptionalActor(input.actor, "actor");

    const payload: Record<string, unknown> = {};

    if (input.stages !== undefined) {
      if (!Array.isArray(input.stages)) {
        throw new IpcValidationError("INVALID_STAGES", "stages", "stages must be an array");
      }
      const allowedStageIds = new Set(["smoke", "planning", "implementation", "review_diff", "benchmark"]);
      payload.stages = input.stages.map((rawStage, idx) => {
        const st = assertRecord(rawStage, `stages[${idx}]`);
        rejectRawSecretFields(st);
        const id = validateRequiredString(st.id, `stages[${idx}].id`, 64);
        if (!allowedStageIds.has(id)) {
          throw new IpcValidationError("INVALID_STAGE_ID", `stages[${idx}].id`, `unknown stage id '${id}'`);
        }
        const provider = validateOptionalProvider(st.provider);
        if (provider === undefined) {
          throw new IpcValidationError("INVALID_PROVIDER", `stages[${idx}].provider`, "provider must be 'mock' or 'openai'");
        }
        const model = validateRequiredString(st.model, `stages[${idx}].model`, 128);
        const apiKeyEnv = validateOptionalEnvVarName(st.api_key_env, `stages[${idx}].api_key_env`) ?? "OPENAI_API_KEY";
        let sandbox: string | undefined;
        if (st.sandbox !== undefined && st.sandbox !== "") {
          if (st.sandbox !== "mock" && st.sandbox !== "lima" && st.sandbox !== "local") {
            throw new IpcValidationError("INVALID_SANDBOX", `stages[${idx}].sandbox`, "sandbox must be 'mock', 'lima', or 'local'");
          }
          sandbox = st.sandbox;
        }
        const maxUsd = validateOptionalUsdCap(st.max_usd, `stages[${idx}].max_usd`, MAX_BENCHMARK_USD);
        return {
          id,
          provider,
          model,
          api_key_env: apiKeyEnv,
          ...(sandbox !== undefined ? { sandbox } : {}),
          ...(maxUsd !== undefined ? { max_usd: maxUsd } : {}),
        };
      });
    }

    if (input.active_source !== undefined) {
      if (
        input.active_source !== "linear" &&
        input.active_source !== "github_issues" &&
        input.active_source !== "both" &&
        input.active_source !== "manual"
      ) {
        throw new IpcValidationError(
          "INVALID_ACTIVE_SOURCE",
          "active_source",
          "active_source must be 'linear', 'github_issues', 'both', or 'manual'",
        );
      }
      payload.active_source = input.active_source;
    }

    if (input.linear !== undefined) {
      const lin = assertRecord(input.linear, "linear");
      rejectRawSecretFields(lin);
      const enabled = validateOptionalBoolean(lin.enabled, "linear.enabled");
      const workspace = validateOptionalString(lin.workspace, "linear.workspace", 128);
      const team = validateOptionalString(lin.team, "linear.team", 128);
      const project = validateOptionalString(lin.project, "linear.project", 128);
      const apiKeyEnv = validateOptionalEnvVarName(lin.api_key_env, "linear.api_key_env");
      payload.linear = {
        ...(enabled !== undefined ? { enabled } : {}),
        ...(workspace !== undefined ? { workspace } : {}),
        ...(team !== undefined ? { team } : {}),
        ...(project !== undefined ? { project } : {}),
        ...(apiKeyEnv !== undefined ? { api_key_env: apiKeyEnv } : {}),
      };
    }

    if (input.github_issues !== undefined) {
      const ghi = assertRecord(input.github_issues, "github_issues");
      rejectRawSecretFields(ghi);
      const enabled = validateOptionalBoolean(ghi.enabled, "github_issues.enabled");
      const repo = ghi.repo !== undefined && ghi.repo !== "" ? validateRepo(ghi.repo) : undefined;
      const tokenEnv = validateOptionalEnvVarName(ghi.token_env, "github_issues.token_env");
      payload.github_issues = {
        ...(enabled !== undefined ? { enabled } : {}),
        ...(repo !== undefined ? { repo } : {}),
        ...(tokenEnv !== undefined ? { token_env: tokenEnv } : {}),
      };
    }

    if (input.github_pr !== undefined) {
      const ghp = assertRecord(input.github_pr, "github_pr");
      rejectRawSecretFields(ghp);
      const enabled = validateOptionalBoolean(ghp.enabled, "github_pr.enabled");
      const repo = ghp.repo !== undefined && ghp.repo !== "" ? validateRepo(ghp.repo) : undefined;
      const remote = validateOptionalString(ghp.remote, "github_pr.remote", 64);
      const defaultBase =
        ghp.default_base !== undefined && ghp.default_base !== ""
          ? validateBranchName(ghp.default_base, "github_pr.default_base")
          : undefined;
      const tokenEnv = validateOptionalEnvVarName(ghp.token_env, "github_pr.token_env");
      const dryRunDefault = validateOptionalBoolean(ghp.dry_run_default, "github_pr.dry_run_default");
      payload.github_pr = {
        ...(enabled !== undefined ? { enabled } : {}),
        ...(repo !== undefined ? { repo } : {}),
        ...(remote !== undefined ? { remote } : {}),
        ...(defaultBase !== undefined ? { default_base: defaultBase } : {}),
        ...(tokenEnv !== undefined ? { token_env: tokenEnv } : {}),
        ...(dryRunDefault !== undefined ? { dry_run_default: dryRunDefault } : {}),
      };
    }

    return sidecar.request<SettingsResponse>(
      "PUT",
      "/api/v1/settings",
      payload,
      actor !== undefined ? { actor } : undefined,
    );
  });

  return Object.freeze(registered);
}
