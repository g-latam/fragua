import {
  ALLOWED_IPC_CHANNELS,
  IPC_CHANNELS,
  type Approval,
  type ApprovalStatusResponse,
  type BenchmarkResult,
  type CreateTaskInput,
  type DiffPackageInput,
  type DiffPackageResponse,
  type DoctorResponse,
  type EventListResponse,
  type FraguaDesktopApi,
  type IpcChannel,
  type ModelSmokeInput,
  type ModelSmokeResponse,
  type PickDirectoryInput,
  type PickDirectoryResponse,
  type PlanApprovalInput,
  type ProjectListResponse,
  type PublishApprovalInput,
  type PublishTaskInput,
  type PublishTaskResponse,
  type ReconcileProjectInput,
  type ReconcileResponse,
  type RecordPlanInput,
  type RecordPlanResponse,
  type RunBenchmarkInput,
  type RunTaskInput,
  type RunTaskResponse,
  type SettingsResponse,
  type SidecarStatus,
  type StopReport,
  type StopTaskInput,
  type Task,
  type TaskDetailResponse,
  type TaskListResponse,
  type TelemetryReport,
  type UpdateSettingsInput,
} from "../shared/ipc.ts";

export interface IpcRendererLike {
  invoke(channel: string, ...args: unknown[]): Promise<unknown>;
}

export interface ContextBridgeLike {
  exposeInMainWorld(apiKey: string, api: unknown): void;
}

interface ElectronPreloadRuntime {
  readonly contextBridge: ContextBridgeLike;
  readonly ipcRenderer: IpcRendererLike;
}

function invokeAllowlisted<T>(
  ipcRenderer: IpcRendererLike,
  channel: IpcChannel,
  ...args: unknown[]
): Promise<T> {
  if (!ALLOWED_IPC_CHANNELS.has(channel)) {
    return Promise.reject(new Error(`Blocked non-allowlisted IPC channel: ${channel}`));
  }
  return ipcRenderer.invoke(channel, ...args) as Promise<T>;
}

export function createPreloadApi(ipcRenderer: IpcRendererLike): FraguaDesktopApi {
  const api: FraguaDesktopApi = {
    getSidecarStatus: () =>
      invokeAllowlisted<SidecarStatus>(ipcRenderer, IPC_CHANNELS.SIDECAR_STATUS),
    getDoctor: () =>
      invokeAllowlisted<DoctorResponse>(ipcRenderer, IPC_CHANNELS.DOCTOR_GET),
    listProjects: () =>
      invokeAllowlisted<ProjectListResponse>(ipcRenderer, IPC_CHANNELS.PROJECTS_LIST),
    listTasks: (projectID: string) =>
      invokeAllowlisted<TaskListResponse>(ipcRenderer, IPC_CHANNELS.TASKS_LIST, projectID),
    getTask: (projectID: string, taskID: string) =>
      invokeAllowlisted<TaskDetailResponse>(ipcRenderer, IPC_CHANNELS.TASKS_GET, projectID, taskID),
    createTask: (input: CreateTaskInput) =>
      invokeAllowlisted<Task>(ipcRenderer, IPC_CHANNELS.TASKS_CREATE, input),
    recordPlan: (input: RecordPlanInput) =>
      invokeAllowlisted<RecordPlanResponse>(ipcRenderer, IPC_CHANNELS.PLANS_RECORD, input),
    getApprovalStatus: (projectID: string, taskID: string) =>
      invokeAllowlisted<ApprovalStatusResponse>(
        ipcRenderer,
        IPC_CHANNELS.APPROVALS_STATUS,
        projectID,
        taskID,
      ),
    approvePlan: (input: PlanApprovalInput) =>
      invokeAllowlisted<Approval>(ipcRenderer, IPC_CHANNELS.APPROVALS_PLAN, input),
    approvePublish: (input: PublishApprovalInput) =>
      invokeAllowlisted<Approval>(ipcRenderer, IPC_CHANNELS.APPROVALS_PUBLISH, input),
    listEvents: (projectID: string) =>
      invokeAllowlisted<EventListResponse>(ipcRenderer, IPC_CHANNELS.EVENTS_LIST, projectID),
    reconcileProject: (input: ReconcileProjectInput) =>
      invokeAllowlisted<ReconcileResponse>(ipcRenderer, IPC_CHANNELS.RECONCILE_PROJECT, input),
    stopTask: (input: StopTaskInput) =>
      invokeAllowlisted<StopReport>(ipcRenderer, IPC_CHANNELS.STOP_TASK, input),
    getTelemetryReport: () =>
      invokeAllowlisted<TelemetryReport>(ipcRenderer, IPC_CHANNELS.TELEMETRY_REPORT),
    runModelSmoke: (input?: ModelSmokeInput) =>
      invokeAllowlisted<ModelSmokeResponse>(ipcRenderer, IPC_CHANNELS.MODEL_SMOKE, input),
    packageDiff: (input: DiffPackageInput) =>
      invokeAllowlisted<DiffPackageResponse>(ipcRenderer, IPC_CHANNELS.DIFF_PACKAGE, input),
    runTask: (input: RunTaskInput) =>
      invokeAllowlisted<RunTaskResponse>(ipcRenderer, IPC_CHANNELS.TASKS_RUN, input),
    publishTask: (input: PublishTaskInput) =>
      invokeAllowlisted<PublishTaskResponse>(ipcRenderer, IPC_CHANNELS.TASKS_PUBLISH, input),
    runBenchmark: (input?: RunBenchmarkInput) =>
      invokeAllowlisted<BenchmarkResult>(ipcRenderer, IPC_CHANNELS.BENCHMARK_RUN, input),
    pickDirectory: (input?: PickDirectoryInput) =>
      invokeAllowlisted<PickDirectoryResponse>(ipcRenderer, IPC_CHANNELS.DIALOG_PICK_DIRECTORY, input),
    getSettings: () =>
      invokeAllowlisted<SettingsResponse>(ipcRenderer, IPC_CHANNELS.SETTINGS_GET),
    updateSettings: (input: UpdateSettingsInput) =>
      invokeAllowlisted<SettingsResponse>(ipcRenderer, IPC_CHANNELS.SETTINGS_UPDATE, input),
  };

  return Object.freeze(api);
}

export function exposePreloadApi(
  contextBridge: ContextBridgeLike,
  ipcRenderer: IpcRendererLike,
): FraguaDesktopApi {
  const api = createPreloadApi(ipcRenderer);
  contextBridge.exposeInMainWorld("fragua", api);
  return api;
}

function isElectronRendererRuntime(): boolean {
  return (
    typeof process !== "undefined" &&
    typeof process.versions === "object" &&
    process.versions !== null &&
    typeof process.versions.electron === "string"
  );
}

async function bootstrapElectronPreload(): Promise<void> {
  if (!isElectronRendererRuntime()) {
    return;
  }
  const electronModuleName = "electron";
  const electron = (await import(electronModuleName)) as ElectronPreloadRuntime;
  if (electron?.contextBridge && electron?.ipcRenderer) {
    exposePreloadApi(electron.contextBridge, electron.ipcRenderer);
  }
}

void bootstrapElectronPreload();
