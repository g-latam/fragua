import {
  ALLOWED_IPC_CHANNELS,
  IPC_CHANNELS,
  type Approval,
  type ApprovalDecision,
  type ApprovalStatusResponse,
  type DoctorResponse,
  type EventListResponse,
  type IpcChannel,
  type ProjectListResponse,
  type ReconcileResponse,
  type RecordPlanResponse,
  type SidecarStatus,
  type StopReport,
  type Task,
  type TaskDetailResponse,
  type TaskListResponse,
  type TelemetryReport,
} from "../shared/ipc.ts";
import type { HttpMethod, SidecarRequestOptions } from "./sidecar.ts";

export const IDENTIFIER_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$/;
const MAX_TEXT_LENGTH = 8_192;
const MAX_ACTOR_LENGTH = 128;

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

export function registerIpcHandlers(
  ipcMain: IpcMainLike,
  sidecar: SidecarClientLike,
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

  return Object.freeze(registered);
}
