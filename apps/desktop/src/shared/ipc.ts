export const IPC_CHANNELS = Object.freeze({
  SIDECAR_STATUS: "fragua:sidecar:status",
  DOCTOR_GET: "fragua:doctor:get",
  PROJECTS_LIST: "fragua:projects:list",
  TASKS_LIST: "fragua:tasks:list",
  TASKS_GET: "fragua:tasks:get",
  TASKS_CREATE: "fragua:tasks:create",
  PLANS_RECORD: "fragua:plans:record",
  APPROVALS_STATUS: "fragua:approvals:status",
  APPROVALS_PLAN: "fragua:approvals:plan",
  APPROVALS_PUBLISH: "fragua:approvals:publish",
  EVENTS_LIST: "fragua:events:list",
  RECONCILE_PROJECT: "fragua:reconcile:project",
  STOP_TASK: "fragua:stop:task",
  TELEMETRY_REPORT: "fragua:telemetry:report",
  MODEL_SMOKE: "fragua:model:smoke",
  DIFF_PACKAGE: "fragua:diff:package",
  TASKS_RUN: "fragua:tasks:run",
  TASKS_PUBLISH: "fragua:tasks:publish",
  BENCHMARK_RUN: "fragua:benchmark:run",
  DIALOG_PICK_DIRECTORY: "fragua:dialog:pickDirectory",
  SETTINGS_GET: "fragua:settings:get",
  SETTINGS_UPDATE: "fragua:settings:update",
} as const);

export type IpcChannel = (typeof IPC_CHANNELS)[keyof typeof IPC_CHANNELS];

export const ALLOWED_IPC_CHANNELS: ReadonlySet<IpcChannel> = new Set<IpcChannel>(
  Object.values(IPC_CHANNELS),
);

export function isAllowedIpcChannel(channel: string): channel is IpcChannel {
  return ALLOWED_IPC_CHANNELS.has(channel as IpcChannel);
}

export type SidecarState = "stopped" | "starting" | "running" | "stopping" | "error";

export interface WorkspaceDefaults {
  readonly workspaceDir?: string;
  readonly diffBaseDir?: string;
  readonly diffHeadDir?: string;
  readonly tasksDir?: string;
  readonly repoDir?: string;
}

export interface PickDirectoryInput {
  readonly title?: string;
  readonly defaultPath?: string;
}

export interface PickDirectoryResponse {
  readonly canceled: boolean;
  readonly path: string | null;
}

export interface SidecarStatus {
  readonly state: SidecarState;
  readonly addr: string | null;
  readonly pid: number | null;
  readonly startedAt: string | null;
  readonly lastError: string | null;
  readonly loopbackOnly: true;
  readonly tokenExposed: false;
  readonly workspaceDefaults?: WorkspaceDefaults;
}

export interface HealthResponse {
  readonly status: string;
}

export interface DoctorCheck {
  readonly name: string;
  readonly passed: boolean;
  readonly details: string;
}

export interface DoctorRuntimeSummary {
  readonly driver: string;
  readonly arch: string;
  readonly cpus: number;
  readonly memory: string;
  readonly disk: string;
  readonly concurrency: number;
}

export interface DoctorResponse {
  readonly ok: boolean;
  readonly checks: readonly DoctorCheck[];
  readonly runtime?: DoctorRuntimeSummary;
  readonly host_availability_note?: string;
}

export interface ProjectSummary {
  readonly id: string;
  readonly task_count?: number;
}

export interface ProjectListResponse {
  readonly projects: readonly (string | ProjectSummary)[];
}

export type ExecutionStatus =
  | "queued"
  | "planning"
  | "awaiting_plan_approval"
  | "running"
  | "completed"
  | "failed"
  | "interrupted"
  | "unknown"
  | "stopped";

export type CIStatus = "not_run" | "pending" | "passed" | "failed" | "error";

export type AcceptanceStatus = "pending" | "changes_requested" | "accepted" | "rejected";

export type ApprovalScope = "plan" | "publish";

export type ActorType = "human" | "model" | "agent" | "system";

export type ApprovalDecision = "approved" | "rejected";

export type UncertainOutcome = "unknown" | "confirmed_applied" | "confirmed_not_applied";

export interface PlanRevision {
  readonly version: number;
  readonly summary: string;
  readonly content_hash: string;
  readonly created_at: string;
}

export interface UncertainOperation {
  readonly id: string;
  readonly kind: string;
  readonly intent: string;
  readonly started_at: string;
  readonly outcome: UncertainOutcome;
  readonly notes?: string;
  readonly resolved_at?: string;
}

export interface Attempt {
  readonly id: string;
  readonly number: number;
  readonly execution_status: ExecutionStatus;
  readonly ci_status: CIStatus;
  readonly base_sha?: string;
  readonly diff_sha?: string;
  readonly head_sha?: string;
  readonly plan_version?: number;
  readonly plan_hash?: string;
  readonly started_at: string;
  readonly finished_at?: string;
  readonly uncertain_ops?: readonly UncertainOperation[];
}

export interface Approval {
  readonly id: string;
  readonly scope: ApprovalScope;
  readonly approver: string;
  readonly actor_type: ActorType;
  readonly plan_version?: number;
  readonly plan_hash?: string;
  readonly target_sha?: string;
  readonly bound_diff_sha?: string;
  readonly bound_head_sha?: string;
  readonly decision: ApprovalDecision;
  readonly reason?: string;
  readonly created_at: string;
}

export interface Artifact {
  readonly id: string;
  readonly kind: string;
  readonly path: string;
  readonly sha256: string;
  readonly size_bytes: number;
  readonly redacted: boolean;
  readonly created_at: string;
}

export interface Task {
  readonly id: string;
  readonly project_id: string;
  readonly title: string;
  readonly description?: string;
  readonly execution_status: ExecutionStatus;
  readonly ci_status: CIStatus;
  readonly acceptance_status: AcceptanceStatus;
  readonly base_sha?: string;
  readonly diff_sha?: string;
  readonly head_sha?: string;
  readonly current_plan_version: number;
  readonly plans?: readonly PlanRevision[];
  readonly approvals?: readonly Approval[];
  readonly attempts?: readonly Attempt[];
  readonly artifacts?: readonly Artifact[];
  readonly created_at: string;
  readonly updated_at: string;
}

export interface TaskListResponse {
  readonly project_id: string;
  readonly tasks: readonly Task[];
}

export type TaskCategory = "bug" | "feature" | "refactor" | "ambiguous" | "blocked";

export type BaselineSource = "measured" | "estimated";

export type BudgetAlertLevel =
  | "ok"
  | "stage1_cap_reached"
  | "review_threshold_reached"
  | "ceiling_reached"
  | "over_authorized_limit";

export interface CostBreakdown {
  readonly subscription_usd: number;
  readonly variable_model_usd: number;
  readonly variable_ci_infra_usd: number;
  readonly human_active_minutes: number;
  readonly human_review_minutes: number;
  readonly human_hourly_rate_usd?: number;
  readonly hardware_assumed: boolean;
}

export interface ResourceSample {
  readonly timestamp: string;
  readonly cpu_percent: number;
  readonly memory_mib: number;
  readonly disk_mib: number;
  readonly duration_sec: number;
  readonly estimated_watts?: number;
  readonly energy_method?: string;
}

export interface TaskTelemetryRecord {
  readonly task_id: string;
  readonly category: TaskCategory;
  readonly attempts: number;
  readonly failed_attempts: number;
  readonly accepted: boolean;
  readonly correction_rounds: number;
  readonly escalated_correctly: boolean;
  readonly input_tokens: number;
  readonly output_tokens: number;
  readonly model_calls: number;
  readonly failed_model_calls: number;
  readonly costs: CostBreakdown;
  readonly resources?: readonly ResourceSample[];
  readonly baseline_human_minutes: number;
  readonly baseline_source: BaselineSource;
}

export interface LeaseSummary {
  readonly owner: string;
  readonly active: boolean;
  readonly acquired_at: string;
  readonly heartbeat_at: string;
  readonly expires_at: string;
}

export interface TaskDetailResponse extends Task {
  readonly has_valid_plan_approval: boolean;
  readonly has_valid_publish_approval: boolean;
  readonly lease_active?: boolean;
  readonly lease?: LeaseSummary;
  readonly telemetry?: TaskTelemetryRecord;
}

export interface AuditEvent {
  readonly seq: number;
  readonly timestamp: string;
  readonly project_id: string;
  readonly task_id?: string;
  readonly type: string;
  readonly actor: string;
  readonly payload?: Readonly<Record<string, unknown>>;
}

export interface EventListResponse {
  readonly project_id: string;
  readonly events: readonly AuditEvent[];
}

export interface ApprovalStatusResponse {
  readonly has_valid_plan_approval: boolean;
  readonly has_valid_publish_approval: boolean;
  readonly current_plan_version: number;
  readonly current_plan_hash?: string;
  readonly diff_sha: string;
  readonly head_sha: string;
}

export interface CreateTaskInput {
  readonly project_id: string;
  readonly id: string;
  readonly title: string;
  readonly description?: string;
  readonly budget_usd?: number;
  readonly actor?: string;
}

export interface RecordPlanInput {
  readonly project_id: string;
  readonly task_id: string;
  readonly summary: string;
  readonly files?: readonly string[];
  readonly actor?: string;
}

export interface RecordPlanResponse {
  readonly project_id: string;
  readonly task_id: string;
  readonly plan_version: number;
  readonly plan_hash: string;
  readonly summary: string;
  readonly files?: readonly string[];
  readonly created_at: string;
}

export interface PlanApprovalInput {
  readonly project_id: string;
  readonly task_id: string;
  readonly approval_id?: string;
  readonly approver?: string;
  readonly actor_type?: "human";
  readonly plan_version: number;
  readonly plan_hash: string;
  readonly decision: ApprovalDecision;
  readonly reason?: string;
}

export interface PublishApprovalInput {
  readonly project_id: string;
  readonly task_id: string;
  readonly approval_id?: string;
  readonly approver?: string;
  readonly actor_type?: "human";
  readonly diff_sha: string;
  readonly head_sha: string;
  readonly decision: ApprovalDecision;
  readonly reason?: string;
}

export type ReconcileAction =
  | "noop"
  | "still_active"
  | "safe_resume"
  | "escalate_human"
  | "quarantine_orphan";

export interface ReconcileOutcome {
  readonly project_id: string;
  readonly task_id: string;
  readonly previous_status: ExecutionStatus;
  readonly new_status: ExecutionStatus;
  readonly action: ReconcileAction;
  readonly reason: string;
  readonly orphan_terminated: boolean;
  readonly sandbox_cleaned: boolean;
  readonly unresolved_uncertain_ops?: readonly string[];
  readonly host_availability_note: string;
}

export interface ReconcileProjectInput {
  readonly project_id: string;
  readonly stale_threshold_seconds?: number;
  readonly actor?: string;
}

export interface ReconcileResponse {
  readonly project_id: string;
  readonly outcomes: readonly ReconcileOutcome[];
  readonly host_availability_note?: string;
}

export interface KillReport {
  readonly root_pid: number;
  readonly pgid?: number;
  readonly term_sent: boolean;
  readonly kill_sent: boolean;
  readonly already_exited: boolean;
  readonly confirmed_dead: boolean;
  readonly elapsed: number;
  readonly failure_details?: string;
}

export interface StopTaskInput {
  readonly project_id: string;
  readonly task_id: string;
  readonly actor?: string;
  readonly actor_type?: "human";
  readonly reason: string;
}

export interface StopReport {
  readonly project_id: string;
  readonly task_id: string;
  readonly attempt_id?: string;
  readonly stop_latch_persisted: boolean;
  readonly cancel_invoked: boolean;
  readonly process_kill_report?: KillReport;
  readonly sandbox_stopped: boolean;
  readonly execution_status: ExecutionStatus;
  readonly confirmed_stopped: boolean;
  readonly external_reverted: boolean;
  readonly potentially_completed_ops?: readonly UncertainOperation[];
  readonly explicit_failure?: string;
  readonly stopped_at: string;
}

export interface BudgetStatus {
  readonly variable_model_usd: number;
  readonly variable_ci_infra_usd: number;
  readonly external_variable_usd: number;
  readonly pending_external_usd: number;
  readonly effective_external_usd: number;
  readonly authorized_limit_usd: number;
  readonly remaining_authorized_usd: number;
  readonly alert_level: BudgetAlertLevel;
  readonly allow_new_runs: boolean;
  readonly review_required: boolean;
  readonly billing_caveat: string;
}

export interface TelemetryReport {
  readonly generated_at: string;
  readonly benchmark_complete: boolean;
  readonly partial_data: boolean;
  readonly total_tasks: number;
  readonly implementable_tasks: number;
  readonly special_case_tasks: number;
  readonly accepted_tasks: number;
  readonly accepted_within_correction_limit: number;
  readonly special_cases_escalated_correctly: number;
  readonly total_attempts: number;
  readonly failed_attempts: number;
  readonly total_model_calls: number;
  readonly failed_model_calls: number;
  readonly total_input_tokens: number;
  readonly total_output_tokens: number;
  readonly subscription_usd: number;
  readonly variable_model_usd: number;
  readonly variable_ci_infra_usd: number;
  readonly total_external_variable_usd: number;
  readonly total_direct_cost_usd: number;
  readonly hardware_assumed: boolean;
  readonly total_human_active_minutes: number;
  readonly total_human_review_minutes: number;
  readonly total_baseline_human_minutes: number;
  readonly has_human_hourly_rate: boolean;
  readonly human_labor_cost_usd?: number;
  readonly cost_per_accepted_task_usd: number;
  readonly external_variable_per_accepted_task_usd: number;
  readonly cost_per_accepted_task_available: boolean;
  readonly median_review_minutes: number;
  readonly median_review_available: boolean;
  readonly meets_median_review_threshold: boolean;
  readonly active_human_time_reduction_pct: number;
  readonly active_time_reduction_available: boolean;
  readonly meets_active_time_reduction_threshold: boolean;
  readonly has_estimated_baselines: boolean;
  readonly estimated_baseline_count: number;
  readonly resource_sample_count: number;
  readonly max_cpu_percent: number;
  readonly max_memory_mib: number;
  readonly max_disk_mib: number;
  readonly total_sample_duration_sec: number;
  readonly estimated_energy_kwh: number;
  readonly energy_methods?: readonly string[];
  readonly energy_estimate_partial: boolean;
  readonly budget: BudgetStatus;
  readonly disclosures: readonly string[];
  readonly tasks?: readonly TaskTelemetryRecord[];
}

export type ModelProviderKind = "mock" | "openai";

export type SandboxKind = "mock" | "lima";

export interface ModelSmokeInput {
  readonly provider?: ModelProviderKind;
  readonly model?: string;
  readonly prompt?: string;
  readonly max_usd?: number;
  readonly api_key_env?: string;
  readonly actor?: string;
}

export interface ModelToolCallSummary {
  readonly id?: string;
  readonly name: string;
  readonly arguments?: Readonly<Record<string, unknown>>;
  readonly valid?: boolean;
}

export interface ModelLedgerSummary {
  readonly total_calls?: number;
  readonly total_input_tokens?: number;
  readonly total_output_tokens?: number;
  readonly total_cost_usd?: number;
  readonly remaining_usd?: number;
}

export interface ModelSmokeResponse {
  readonly ok?: boolean;
  readonly provider: ModelProviderKind | string;
  readonly model: string;
  readonly output_text?: string;
  readonly tool_calls?: readonly ModelToolCallSummary[];
  readonly usage?: {
    readonly input_tokens?: number;
    readonly output_tokens?: number;
  };
  readonly input_tokens?: number;
  readonly output_tokens?: number;
  readonly total_tokens?: number;
  readonly cost_usd: number;
  readonly secret_guard_verified: boolean;
  readonly ledger?: ModelLedgerSummary;
  readonly duration_ms?: number;
  readonly notes?: string;
}

export interface DiffPackageInput {
  readonly base_dir: string;
  readonly head_dir: string;
  readonly project_id?: string;
  readonly task_id?: string;
  readonly head_sha?: string;
  readonly bind_to_task?: boolean;
  readonly actor?: string;
}

export interface DiffFileEntry {
  readonly path: string;
  readonly status: "added" | "modified" | "deleted" | string;
  readonly binary?: boolean;
  readonly additions?: number;
  readonly deletions?: number;
}

export interface DiffFileChange {
  readonly path: string;
  readonly kind: "added" | "modified" | "deleted";
  readonly base_sha256?: string;
  readonly head_sha256?: string;
  readonly base_size: number;
  readonly head_size: number;
  readonly binary?: boolean;
  readonly unified_diff: string;
}

export interface DiffPackageResponse {
  readonly changes?: readonly DiffFileChange[];
  readonly files?: readonly DiffFileEntry[];
  readonly added?: readonly string[];
  readonly modified?: readonly string[];
  readonly deleted?: readonly string[];
  readonly patch: string;
  readonly diff_sha: string;
  readonly head_sha?: string;
  readonly bound_to_task?: boolean;
  readonly total_bytes?: number;
  readonly artifact: Partial<Artifact> & { readonly name?: string };
}

export interface RunTaskInput {
  readonly project_id: string;
  readonly task_id: string;
  readonly workspace: string;
  readonly prompt?: string;
  readonly provider?: ModelProviderKind;
  readonly model?: string;
  readonly sandbox?: SandboxKind;
  readonly max_steps?: number;
  readonly max_usd?: number;
  readonly api_key_env?: string;
  readonly actor?: string;
}

export interface RunTaskResponse {
  readonly project_id: string;
  readonly task_id: string;
  readonly attempt_id: string;
  readonly execution_status: ExecutionStatus;
  readonly steps: number;
  readonly input_tokens?: number;
  readonly output_tokens?: number;
  readonly total_tokens?: number;
  readonly cost_usd: number;
  readonly summary: string;
  readonly diff_sha?: string;
  readonly head_sha?: string;
  readonly provider?: string;
  readonly sandbox?: string;
}

export interface PublishTaskInput {
  readonly project_id: string;
  readonly task_id: string;
  readonly repo: string;
  readonly base: string;
  readonly head: string;
  readonly title: string;
  readonly body?: string;
  readonly diff_sha: string;
  readonly head_sha: string;
  readonly dry_run?: boolean;
  readonly collect_ci?: boolean;
  readonly token_env?: string;
  readonly actor?: string;
}

export interface PublishCICheck {
  readonly name: string;
  readonly status: string;
  readonly conclusion?: string;
  readonly head_sha?: string;
  readonly details?: string;
}

export interface PublishTaskResponse {
  readonly project_id: string;
  readonly task_id: string;
  readonly dry_run: boolean;
  readonly repo: string;
  readonly base: string;
  readonly head: string;
  readonly diff_sha: string;
  readonly head_sha: string;
  readonly pr_number?: number;
  readonly pr_url?: string;
  readonly ci_status?: CIStatus;
  readonly ci_checks?: readonly PublishCICheck[];
  readonly merged: false;
  readonly accepted: false;
  readonly notice?: string;
}

export interface RunBenchmarkInput {
  readonly project_id?: string;
  readonly provider?: ModelProviderKind;
  readonly model?: string;
  readonly sandbox?: SandboxKind;
  readonly max_usd?: number;
  readonly max_corrections?: number;
  readonly tasks_dir?: string;
  readonly repo_dir?: string;
  readonly api_key_env?: string;
  readonly actor?: string;
}

export interface BenchmarkVerifyResult {
  readonly passed: boolean;
  readonly test_passed?: boolean;
  readonly lint_passed?: boolean;
  readonly summary?: string;
  readonly details?: string;
}

export interface BenchmarkTaskRunResult {
  readonly task_id: string;
  readonly category: TaskCategory;
  readonly title: string;
  readonly status: "accepted" | "failed" | "escalated" | "escalation_failed" | "budget_halted";
  readonly accepted: boolean;
  readonly escalated_correctly: boolean;
  readonly attempts: number;
  readonly failed_attempts: number;
  readonly correction_rounds: number;
  readonly diff_clean: boolean;
  readonly changed_files?: readonly string[];
  readonly security_incidents: number;
  readonly final_response?: string;
  readonly failure_reason?: string;
  readonly last_verify?: BenchmarkVerifyResult;
  readonly total_cost_usd: number;
}

export interface BenchmarkThresholdEvaluation {
  readonly implementable_accepted: number;
  readonly implementable_total: number;
  readonly meets_implementable_threshold: boolean;
  readonly special_correctly_escalated: number;
  readonly special_total: number;
  readonly meets_special_threshold: boolean;
  readonly median_review_minutes: number;
  readonly median_review_available: boolean;
  readonly meets_median_review_threshold: boolean;
  readonly human_time_reduction_pct: number;
  readonly human_time_reduction_available: boolean;
  readonly meets_human_time_reduction: boolean;
  readonly security_incidents: number;
  readonly meets_security_threshold: boolean;
  readonly all_thresholds_met: boolean;
  readonly has_estimated_baselines: boolean;
}

export interface BenchmarkResult {
  readonly schema_version: number;
  readonly started_at: string;
  readonly finished_at: string;
  readonly duration?: number;
  readonly model: string;
  readonly provider?: string;
  readonly concurrency?: number;
  readonly catalog_source?: string;
  readonly completed_all_tasks: boolean;
  readonly stopped_by_budget_cap: boolean;
  readonly stopped_reason?: string;
  readonly tasks: readonly BenchmarkTaskRunResult[];
  readonly thresholds: BenchmarkThresholdEvaluation;
  readonly telemetry_report?: TelemetryReport;
  readonly disclosures: readonly string[];
}

export interface OrchestrationPipelineStage {
  readonly order: number;
  readonly id: string;
  readonly label: string;
  readonly boundary: string;
  readonly status_note: string;
}

export interface OrchestrationGuardrails {
  readonly no_auto_merge: boolean;
  readonly no_auto_deploy: boolean;
  readonly human_only_approvals: boolean;
  readonly secret_guard_enabled: boolean;
  readonly loopback_only_api: boolean;
  readonly concurrency: number;
  readonly stage1_cap_usd: number;
  readonly review_threshold_usd: number;
  readonly phase0_ceiling_usd: number;
}

export interface OrchestrationSettingsInfo {
  readonly framework: string;
  readonly execution_mode: string;
  readonly isolation_driver: string;
  readonly manifest_path: string;
  readonly state_dir: string;
  readonly pilot_env_path: string;
  readonly pilot_env_present: boolean;
  readonly guardrails: OrchestrationGuardrails;
  readonly pipeline: readonly OrchestrationPipelineStage[];
}

export interface ModelStageConfig {
  readonly id: string;
  readonly label: string;
  readonly role: string;
  readonly provider: ModelProviderKind | string;
  readonly model: string;
  readonly api_key_env: string;
  readonly api_key_configured: boolean;
  readonly sandbox: SandboxKind | "local" | string;
  readonly max_usd: number;
}

export interface LinearIntegrationStatus {
  readonly enabled: boolean;
  readonly connected: boolean;
  readonly status: string;
  readonly workspace: string;
  readonly team: string;
  readonly project: string;
  readonly api_key_env: string;
  readonly api_key_configured: boolean;
  readonly scope_note: string;
}

export interface GitHubIssuesIntegrationStatus {
  readonly enabled: boolean;
  readonly connected: boolean;
  readonly status: string;
  readonly repo: string;
  readonly token_env: string;
  readonly token_configured: boolean;
  readonly gh_cli_installed: boolean;
  readonly gh_cli_authenticated: boolean;
  readonly gh_account?: string;
  readonly gh_scopes?: readonly string[];
  readonly connection_mechanism: string;
}

export interface GitHubPRConnectionStatus {
  readonly enabled: boolean;
  readonly connected: boolean;
  readonly status: string;
  readonly repo: string;
  readonly remote: string;
  readonly remote_url?: string;
  readonly default_base: string;
  readonly token_env: string;
  readonly token_configured: boolean;
  readonly gh_cli_installed: boolean;
  readonly gh_cli_authenticated: boolean;
  readonly gh_account?: string;
  readonly gh_scopes?: readonly string[];
  readonly missing_workflow_scope: boolean;
  readonly dry_run_default: boolean;
  readonly auto_merge_allowed: boolean;
  readonly human_publish_approval_required: boolean;
  readonly protected_branches: readonly string[];
}

export interface SettingsResponse {
  readonly orchestration: OrchestrationSettingsInfo;
  readonly stages: readonly ModelStageConfig[];
  readonly integrations: {
    readonly issue_sources: {
      readonly active_source: "linear" | "github_issues" | "both" | "manual" | string;
      readonly linear: LinearIntegrationStatus;
      readonly github_issues: GitHubIssuesIntegrationStatus;
    };
    readonly github_pr: GitHubPRConnectionStatus;
  };
  readonly persisted: boolean;
  readonly updated_at?: string;
}

export interface UpdateStageInput {
  readonly id: string;
  readonly provider: ModelProviderKind;
  readonly model: string;
  readonly api_key_env: string;
  readonly sandbox?: SandboxKind | "local";
  readonly max_usd?: number;
}

export interface UpdateSettingsInput {
  readonly stages?: readonly UpdateStageInput[];
  readonly active_source?: "linear" | "github_issues" | "both" | "manual";
  readonly linear?: {
    readonly enabled?: boolean;
    readonly workspace?: string;
    readonly team?: string;
    readonly project?: string;
    readonly api_key_env?: string;
  };
  readonly github_issues?: {
    readonly enabled?: boolean;
    readonly repo?: string;
    readonly token_env?: string;
  };
  readonly github_pr?: {
    readonly enabled?: boolean;
    readonly repo?: string;
    readonly remote?: string;
    readonly default_base?: string;
    readonly token_env?: string;
    readonly dry_run_default?: boolean;
  };
  readonly actor?: string;
}

export interface FraguaDesktopApi {
  getSidecarStatus(): Promise<SidecarStatus>;
  getDoctor(): Promise<DoctorResponse>;
  listProjects(): Promise<ProjectListResponse>;
  listTasks(projectID: string): Promise<TaskListResponse>;
  getTask(projectID: string, taskID: string): Promise<TaskDetailResponse>;
  createTask(input: CreateTaskInput): Promise<Task>;
  recordPlan(input: RecordPlanInput): Promise<RecordPlanResponse>;
  getApprovalStatus(projectID: string, taskID: string): Promise<ApprovalStatusResponse>;
  approvePlan(input: PlanApprovalInput): Promise<Approval>;
  approvePublish(input: PublishApprovalInput): Promise<Approval>;
  listEvents(projectID: string): Promise<EventListResponse>;
  reconcileProject(input: ReconcileProjectInput): Promise<ReconcileResponse>;
  stopTask(input: StopTaskInput): Promise<StopReport>;
  getTelemetryReport(): Promise<TelemetryReport>;
  runModelSmoke(input?: ModelSmokeInput): Promise<ModelSmokeResponse>;
  packageDiff(input: DiffPackageInput): Promise<DiffPackageResponse>;
  runTask(input: RunTaskInput): Promise<RunTaskResponse>;
  publishTask(input: PublishTaskInput): Promise<PublishTaskResponse>;
  runBenchmark(input?: RunBenchmarkInput): Promise<BenchmarkResult>;
  pickDirectory(input?: PickDirectoryInput): Promise<PickDirectoryResponse>;
  getSettings(): Promise<SettingsResponse>;
  updateSettings(input: UpdateSettingsInput): Promise<SettingsResponse>;
}
