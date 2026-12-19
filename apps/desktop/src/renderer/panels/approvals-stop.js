export const GOVERNANCE_BANNER_TEXT =
  'No auto-merge · No automatic deployment · Human-only SHA-bound approvals (actor_type: "human")';

export const STOP_DISCLOSURE_TEXT =
  "external_reverted: false — Local stop halts the local worker/sandbox only and NEVER reverts commits or PRs already pushed to GitHub.";

const EMPTY_SNAPSHOT = Object.freeze({
  plan_version: 0,
  plan_hash: "",
  diff_sha: "",
  head_sha: "",
  base_sha: "",
});

function formatError(err) {
  if (err instanceof Error && err.message) {
    return err.message;
  }
  return String(err ?? "Unknown error");
}

function trimString(value) {
  return typeof value === "string" ? value.trim() : "";
}

function parseFilesInput(files) {
  if (Array.isArray(files)) {
    return files
      .map((item) => trimString(item))
      .filter((item) => item !== "");
  }
  if (typeof files === "string") {
    return files
      .split(",")
      .map((item) => item.trim())
      .filter((item) => item !== "");
  }
  return [];
}

function basenameOf(filePath) {
  const clean = trimString(filePath);
  if (!clean) {
    return "";
  }
  const parts = clean.split(/[\\/]/);
  return parts[parts.length - 1] || clean;
}

function formatBytes(sizeBytes) {
  if (typeof sizeBytes !== "number" || !Number.isFinite(sizeBytes) || sizeBytes < 0) {
    return "0 B";
  }
  if (sizeBytes < 1024) {
    return `${sizeBytes} B`;
  }
  const kib = sizeBytes / 1024;
  if (kib < 1024) {
    return `${sizeBytes} B (${kib.toFixed(1)} KiB)`;
  }
  const mib = kib / 1024;
  return `${sizeBytes} B (${mib.toFixed(2)} MiB)`;
}

function extractLiveSnapshot(task, approvalStatus) {
  const plans = Array.isArray(task?.plans) ? task.plans : [];

  let planVersion = 0;
  if (
    approvalStatus &&
    typeof approvalStatus.current_plan_version === "number" &&
    Number.isInteger(approvalStatus.current_plan_version) &&
    approvalStatus.current_plan_version >= 0
  ) {
    planVersion = approvalStatus.current_plan_version;
  } else if (
    task &&
    typeof task.current_plan_version === "number" &&
    Number.isInteger(task.current_plan_version) &&
    task.current_plan_version >= 0
  ) {
    planVersion = task.current_plan_version;
  } else if (plans.length > 0) {
    const latest = plans[plans.length - 1];
    if (latest && typeof latest.version === "number") {
      planVersion = latest.version;
    }
  }

  let planHash = "";
  if (approvalStatus && typeof approvalStatus.current_plan_hash === "string") {
    planHash = trimString(approvalStatus.current_plan_hash);
  } else if (planVersion > 0 && plans.length > 0) {
    const matchingPlan = plans.find((plan) => plan && plan.version === planVersion);
    planHash = trimString(matchingPlan?.content_hash);
  }

  const diffSha =
    approvalStatus && typeof approvalStatus.diff_sha === "string"
      ? trimString(approvalStatus.diff_sha)
      : trimString(task?.diff_sha);
  const headSha =
    approvalStatus && typeof approvalStatus.head_sha === "string"
      ? trimString(approvalStatus.head_sha)
      : trimString(task?.head_sha);
  const baseSha = trimString(task?.base_sha);

  return {
    plan_version: planVersion,
    plan_hash: planHash,
    diff_sha: diffSha,
    head_sha: headSha,
    base_sha: baseSha,
  };
}

function classifyApprovalError(err, scope) {
  const status =
    err && typeof err === "object" && typeof err.status === "number" ? err.status : null;
  const code =
    err && typeof err === "object" && typeof err.apiCode === "string"
      ? err.apiCode
      : err && typeof err === "object" && typeof err.code === "string"
        ? err.code
        : null;
  const message = formatError(err);
  const staleMismatch =
    status === 409 ||
    status === 400 ||
    /stale|mismatch|conflict|hash|sha|version|invalidat/i.test(`${code ?? ""} ${message}`);

  return {
    message,
    staleMismatch,
    status,
    code,
    scope,
  };
}

function computeStaleReasons(inspected, live, existingPlanReasons, existingPublishReasons, backendPlanStale, backendPublishStale) {
  const planReasons = [];
  const publishReasons = [];

  if (inspected.inspectedAt !== null) {
    if (live.plan_version !== inspected.plan_version) {
      planReasons.push(
        `plan_version changed (inspected v${inspected.plan_version} → live v${live.plan_version})`,
      );
    }
    if (live.plan_hash !== inspected.plan_hash) {
      planReasons.push(
        `plan_hash changed (inspected ${inspected.plan_hash || "none"} → live ${live.plan_hash || "none"})`,
      );
    }
    if (live.diff_sha !== inspected.diff_sha) {
      publishReasons.push(
        `diff_sha changed (inspected ${inspected.diff_sha || "none"} → live ${live.diff_sha || "none"})`,
      );
    }
    if (live.head_sha !== inspected.head_sha) {
      publishReasons.push(
        `head_sha changed (inspected ${inspected.head_sha || "none"} → live ${live.head_sha || "none"})`,
      );
    }
  }

  if (backendPlanStale) {
    for (const reason of existingPlanReasons) {
      if (!planReasons.includes(reason)) {
        planReasons.push(reason);
      }
    }
  }

  if (backendPublishStale) {
    for (const reason of existingPublishReasons) {
      if (!publishReasons.includes(reason)) {
        publishReasons.push(reason);
      }
    }
  }

  const planStale = planReasons.length > 0 || backendPlanStale;
  const publishStale = publishReasons.length > 0 || backendPublishStale;

  return {
    planStale,
    publishStale,
    anyStale: planStale || publishStale,
    planReasons,
    publishReasons,
  };
}

function computeGates(internal) {
  const hasTask = Boolean(internal.projectId && internal.taskId && internal.task);
  let canSubmitPlanApproval = true;
  let planBlockReason = null;

  if (!hasTask) {
    canSubmitPlanApproval = false;
    planBlockReason = "Select a task before submitting a plan approval.";
  } else if (internal.stale.planStale) {
    canSubmitPlanApproval = false;
    planBlockReason =
      "Inspected plan hash is STALE / INVALIDATED. Re-inspect and acknowledge the latest plan revision before approving.";
  } else if (internal.inspected.plan_version <= 0) {
    canSubmitPlanApproval = false;
    planBlockReason = "No recorded plan revision exists for this task.";
  } else if (!internal.inspected.plan_hash) {
    canSubmitPlanApproval = false;
    planBlockReason = "Current plan revision is missing a SHA-256 content_hash.";
  } else if (internal.submittingPlanApproval) {
    canSubmitPlanApproval = false;
    planBlockReason = "Submitting plan approval…";
  }

  let canSubmitPublishApproval = true;
  let publishBlockReason = null;

  if (!hasTask) {
    canSubmitPublishApproval = false;
    publishBlockReason = "Select a task before submitting a publish approval.";
  } else if (internal.stale.publishStale) {
    canSubmitPublishApproval = false;
    publishBlockReason =
      "Inspected diff_sha/head_sha is STALE / INVALIDATED. Re-inspect and acknowledge the latest SHAs before approving.";
  } else if (!internal.inspected.diff_sha || !internal.inspected.head_sha) {
    canSubmitPublishApproval = false;
    publishBlockReason =
      "Both diff_sha and head_sha must be present and inspected before issuing a publish approval.";
  } else if (internal.submittingPublishApproval) {
    canSubmitPublishApproval = false;
    publishBlockReason = "Submitting publish approval…";
  }

  return {
    canSubmitPlanApproval,
    planBlockReason,
    canSubmitPublishApproval,
    publishBlockReason,
  };
}

export function createApprovalsStopController(api) {
  const listeners = new Set();

  const internal = {
    projectId: null,
    taskId: null,
    task: null,
    approvalStatus: null,
    inspected: {
      ...EMPTY_SNAPSHOT,
      inspectedAt: null,
    },
    live: { ...EMPTY_SNAPSHOT },
    stale: {
      planStale: false,
      publishStale: false,
      anyStale: false,
      planReasons: [],
      publishReasons: [],
    },
    backendPlanStale: false,
    backendPublishStale: false,
    backendPlanReasons: [],
    backendPublishReasons: [],
    loading: false,
    submittingPlanRecord: false,
    submittingPlanApproval: false,
    submittingPublishApproval: false,
    submittingStop: false,
    confirmStop: false,
    stopReport: null,
    loadError: null,
    planRecordError: null,
    planRecordSuccess: null,
    planApprovalError: null,
    planApprovalSuccess: null,
    publishApprovalError: null,
    publishApprovalSuccess: null,
    stopError: null,
  };

  function recomputeStale() {
    internal.stale = computeStaleReasons(
      internal.inspected,
      internal.live,
      internal.backendPlanReasons,
      internal.backendPublishReasons,
      internal.backendPlanStale,
      internal.backendPublishStale,
    );
  }

  function snapshot() {
    const gates = computeGates(internal);
    return {
      projectId: internal.projectId,
      taskId: internal.taskId,
      task: internal.task,
      approvalStatus: internal.approvalStatus,
      inspected: { ...internal.inspected },
      live: { ...internal.live },
      stale: {
        planStale: internal.stale.planStale,
        publishStale: internal.stale.publishStale,
        anyStale: internal.stale.anyStale,
        planReasons: [...internal.stale.planReasons],
        publishReasons: [...internal.stale.publishReasons],
      },
      gates,
      loading: internal.loading,
      submittingPlanRecord: internal.submittingPlanRecord,
      submittingPlanApproval: internal.submittingPlanApproval,
      submittingPublishApproval: internal.submittingPublishApproval,
      submittingStop: internal.submittingStop,
      confirmStop: internal.confirmStop,
      stopReport: internal.stopReport,
      loadError: internal.loadError,
      planRecordError: internal.planRecordError,
      planRecordSuccess: internal.planRecordSuccess,
      planApprovalError: internal.planApprovalError ? { ...internal.planApprovalError } : null,
      planApprovalSuccess: internal.planApprovalSuccess,
      publishApprovalError: internal.publishApprovalError
        ? { ...internal.publishApprovalError }
        : null,
      publishApprovalSuccess: internal.publishApprovalSuccess,
      stopError: internal.stopError,
      governance: {
        noAutoMerge: true,
        noAutoDeploy: true,
        humanOnlyApprovals: true,
        actorType: "human",
        banner: GOVERNANCE_BANNER_TEXT,
        stopDisclosure: STOP_DISCLOSURE_TEXT,
      },
    };
  }

  function emit() {
    const current = snapshot();
    for (const listener of [...listeners]) {
      listener(current);
    }
  }

  function resetTaskMessages() {
    internal.loadError = null;
    internal.planRecordError = null;
    internal.planRecordSuccess = null;
    internal.planApprovalError = null;
    internal.planApprovalSuccess = null;
    internal.publishApprovalError = null;
    internal.publishApprovalSuccess = null;
    internal.stopError = null;
    internal.confirmStop = false;
    internal.stopReport = null;
    internal.backendPlanStale = false;
    internal.backendPublishStale = false;
    internal.backendPlanReasons = [];
    internal.backendPublishReasons = [];
  }

  function establishBaselineFromLive() {
    internal.inspected = {
      ...internal.live,
      inspectedAt: new Date().toISOString(),
    };
    internal.backendPlanStale = false;
    internal.backendPublishStale = false;
    internal.backendPlanReasons = [];
    internal.backendPublishReasons = [];
    recomputeStale();
  }

  async function fetchTaskAndStatus(projectId, taskId, options = {}) {
    const {
      establishBaseline = false,
      adoptPlanFromLive = false,
      skipGetTask = false,
    } = options;

    internal.loading = true;
    internal.loadError = null;
    emit();

    const taskPromise =
      !skipGetTask && api && typeof api.getTask === "function"
        ? api.getTask(projectId, taskId)
        : Promise.resolve(internal.task);
    const statusPromise =
      api && typeof api.getApprovalStatus === "function"
        ? api.getApprovalStatus(projectId, taskId)
        : Promise.resolve(internal.approvalStatus);

    const [taskRes, statusRes] = await Promise.allSettled([taskPromise, statusPromise]);

    const errors = [];
    if (taskRes.status === "fulfilled" && taskRes.value) {
      internal.task = taskRes.value;
    } else if (taskRes.status === "rejected") {
      errors.push(`Failed to load task: ${formatError(taskRes.reason)}`);
    }

    if (statusRes.status === "fulfilled" && statusRes.value) {
      internal.approvalStatus = statusRes.value;
    } else if (statusRes.status === "rejected") {
      errors.push(`Failed to load approval status: ${formatError(statusRes.reason)}`);
    }

    internal.live = extractLiveSnapshot(internal.task, internal.approvalStatus);

    if (establishBaseline) {
      establishBaselineFromLive();
    } else {
      if (adoptPlanFromLive) {
        internal.inspected = {
          ...internal.inspected,
          plan_version: internal.live.plan_version,
          plan_hash: internal.live.plan_hash,
          inspectedAt: new Date().toISOString(),
        };
        internal.backendPlanStale = false;
        internal.backendPlanReasons = [];
      }
      recomputeStale();
    }

    internal.loading = false;
    internal.loadError = errors.length > 0 ? errors.join(" · ") : null;
    emit();

    return {
      ok: errors.length === 0,
      error: internal.loadError,
      state: snapshot(),
    };
  }

  async function loadTask(projectId, taskId) {
    const pid = trimString(projectId);
    const tid = trimString(taskId);
    if (!pid || !tid) {
      internal.projectId = null;
      internal.taskId = null;
      internal.task = null;
      internal.approvalStatus = null;
      internal.live = { ...EMPTY_SNAPSHOT };
      internal.inspected = { ...EMPTY_SNAPSHOT, inspectedAt: null };
      resetTaskMessages();
      recomputeStale();
      emit();
      return { ok: true, state: snapshot() };
    }

    internal.projectId = pid;
    internal.taskId = tid;
    internal.task = null;
    internal.approvalStatus = null;
    resetTaskMessages();

    return fetchTaskAndStatus(pid, tid, { establishBaseline: true });
  }

  async function setTask(projectId, taskDetail) {
    const pid = trimString(projectId);
    if (!pid || !taskDetail || !trimString(taskDetail.id)) {
      internal.projectId = null;
      internal.taskId = null;
      internal.task = null;
      internal.approvalStatus = null;
      internal.live = { ...EMPTY_SNAPSHOT };
      internal.inspected = { ...EMPTY_SNAPSHOT, inspectedAt: null };
      resetTaskMessages();
      recomputeStale();
      emit();
      return { ok: true, state: snapshot() };
    }

    const tid = trimString(taskDetail.id);
    const isSameTask = internal.projectId === pid && internal.taskId === tid;

    internal.projectId = pid;
    internal.taskId = tid;
    internal.task = taskDetail;

    if (!isSameTask) {
      internal.approvalStatus = null;
      resetTaskMessages();
      internal.live = extractLiveSnapshot(taskDetail, null);
      establishBaselineFromLive();
      emit();
      return fetchTaskAndStatus(pid, tid, { establishBaseline: true, skipGetTask: true });
    }

    internal.live = extractLiveSnapshot(taskDetail, internal.approvalStatus);
    recomputeStale();
    emit();
    return fetchTaskAndStatus(pid, tid, { establishBaseline: false, skipGetTask: true });
  }

  async function refresh() {
    if (!internal.projectId || !internal.taskId) {
      return { ok: false, error: "No active task selected.", state: snapshot() };
    }
    return fetchTaskAndStatus(internal.projectId, internal.taskId, { establishBaseline: false });
  }

  function acknowledgeLatestHashes() {
    establishBaselineFromLive();
    if (internal.planApprovalError?.staleMismatch) {
      internal.planApprovalError = null;
    }
    if (internal.publishApprovalError?.staleMismatch) {
      internal.publishApprovalError = null;
    }
    emit();
    return snapshot();
  }

  async function submitRecordPlan(input = {}) {
    internal.planRecordError = null;
    internal.planRecordSuccess = null;

    if (!internal.projectId || !internal.taskId) {
      internal.planRecordError = "Select a task before recording a plan revision.";
      emit();
      return { ok: false, error: internal.planRecordError };
    }

    const summary = trimString(input.summary);
    if (!summary) {
      internal.planRecordError = "Plan summary must not be empty.";
      emit();
      return { ok: false, error: internal.planRecordError };
    }

    const files = parseFilesInput(input.files);
    const actor = trimString(input.actor);

    const payload = {
      project_id: internal.projectId,
      task_id: internal.taskId,
      summary,
      ...(files.length > 0 ? { files } : {}),
      ...(actor ? { actor } : {}),
    };

    internal.submittingPlanRecord = true;
    emit();

    try {
      const plan = await api.recordPlan(payload);
      internal.submittingPlanRecord = false;
      internal.planRecordSuccess = `Recorded plan v${plan.plan_version} (${plan.plan_hash})`;
      emit();

      await fetchTaskAndStatus(internal.projectId, internal.taskId, {
        establishBaseline: false,
        adoptPlanFromLive: true,
      });

      return { ok: true, plan };
    } catch (err) {
      internal.submittingPlanRecord = false;
      internal.planRecordError = formatError(err);
      emit();
      return { ok: false, error: internal.planRecordError };
    }
  }

  async function submitPlanApproval(input = {}) {
    internal.planApprovalError = null;
    internal.planApprovalSuccess = null;

    if (!internal.projectId || !internal.taskId || !internal.task) {
      internal.planApprovalError = {
        message: "Select a task before submitting a plan approval.",
        staleMismatch: false,
        status: null,
        code: "NO_TASK",
      };
      emit();
      return { ok: false, error: internal.planApprovalError };
    }

    if (input.actor_type !== undefined && input.actor_type !== "human") {
      internal.planApprovalError = {
        message: 'Only human operators (actor_type: "human") may issue plan approvals.',
        staleMismatch: false,
        status: null,
        code: "FORBIDDEN_ACTOR_TYPE",
      };
      emit();
      return { ok: false, error: internal.planApprovalError };
    }

    const decision = input.decision === "rejected" ? "rejected" : input.decision === "approved" ? "approved" : null;
    if (!decision) {
      internal.planApprovalError = {
        message: 'Approval decision must be "approved" or "rejected".',
        staleMismatch: false,
        status: null,
        code: "INVALID_DECISION",
      };
      emit();
      return { ok: false, error: internal.planApprovalError };
    }

    const approver = trimString(input.approver);
    if (!approver) {
      internal.planApprovalError = {
        message: "Human operator name (approver) is required.",
        staleMismatch: false,
        status: null,
        code: "MISSING_APPROVER",
      };
      emit();
      return { ok: false, error: internal.planApprovalError };
    }

    if (
      internal.stale.planStale ||
      internal.inspected.plan_version !== internal.live.plan_version ||
      internal.inspected.plan_hash !== internal.live.plan_hash
    ) {
      internal.planApprovalError = {
        message:
          "Plan hash is STALE / INVALIDATED. Re-inspect and acknowledge the latest plan revision before submitting.",
        staleMismatch: true,
        status: null,
        code: "STALE_PLAN_HASH",
      };
      emit();
      return { ok: false, error: internal.planApprovalError };
    }

    if (internal.inspected.plan_version <= 0 || !internal.inspected.plan_hash) {
      internal.planApprovalError = {
        message:
          "Cannot submit plan approval: no recorded plan revision with a valid SHA-256 content_hash exists.",
        staleMismatch: false,
        status: null,
        code: "MISSING_PLAN_HASH",
      };
      emit();
      return { ok: false, error: internal.planApprovalError };
    }

    const reason = trimString(input.reason);
    const payload = {
      project_id: internal.projectId,
      task_id: internal.taskId,
      approver,
      actor_type: "human",
      plan_version: internal.inspected.plan_version,
      plan_hash: internal.inspected.plan_hash,
      decision,
      ...(reason ? { reason } : {}),
    };

    internal.submittingPlanApproval = true;
    emit();

    try {
      const approval = await api.approvePlan(payload);
      internal.submittingPlanApproval = false;
      internal.planApprovalSuccess = `Plan v${payload.plan_version} ${decision} by ${approver} (actor_type: human)`;
      emit();

      await fetchTaskAndStatus(internal.projectId, internal.taskId, { establishBaseline: false });
      return { ok: true, approval };
    } catch (err) {
      internal.submittingPlanApproval = false;
      const classified = classifyApprovalError(err, "plan");
      internal.planApprovalError = {
        message: classified.message,
        staleMismatch: classified.staleMismatch,
        status: classified.status,
        code: classified.code,
      };
      if (classified.staleMismatch) {
        internal.backendPlanStale = true;
        internal.backendPlanReasons = [
          `Backend rejected bound plan hash${classified.status ? ` (HTTP ${classified.status})` : ""}: ${classified.message}`,
        ];
        recomputeStale();
      }
      emit();
      return { ok: false, error: internal.planApprovalError };
    }
  }

  async function submitPublishApproval(input = {}) {
    internal.publishApprovalError = null;
    internal.publishApprovalSuccess = null;

    if (!internal.projectId || !internal.taskId || !internal.task) {
      internal.publishApprovalError = {
        message: "Select a task before submitting a publish approval.",
        staleMismatch: false,
        status: null,
        code: "NO_TASK",
      };
      emit();
      return { ok: false, error: internal.publishApprovalError };
    }

    if (input.actor_type !== undefined && input.actor_type !== "human") {
      internal.publishApprovalError = {
        message: 'Only human operators (actor_type: "human") may issue publish approvals.',
        staleMismatch: false,
        status: null,
        code: "FORBIDDEN_ACTOR_TYPE",
      };
      emit();
      return { ok: false, error: internal.publishApprovalError };
    }

    const decision = input.decision === "rejected" ? "rejected" : input.decision === "approved" ? "approved" : null;
    if (!decision) {
      internal.publishApprovalError = {
        message: 'Approval decision must be "approved" or "rejected".',
        staleMismatch: false,
        status: null,
        code: "INVALID_DECISION",
      };
      emit();
      return { ok: false, error: internal.publishApprovalError };
    }

    const approver = trimString(input.approver);
    if (!approver) {
      internal.publishApprovalError = {
        message: "Human operator name (approver) is required.",
        staleMismatch: false,
        status: null,
        code: "MISSING_APPROVER",
      };
      emit();
      return { ok: false, error: internal.publishApprovalError };
    }

    if (
      internal.stale.publishStale ||
      internal.inspected.diff_sha !== internal.live.diff_sha ||
      internal.inspected.head_sha !== internal.live.head_sha
    ) {
      internal.publishApprovalError = {
        message:
          "Inspected diff_sha / head_sha is STALE / INVALIDATED. Re-inspect and acknowledge the latest SHAs before submitting.",
        staleMismatch: true,
        status: null,
        code: "STALE_PUBLISH_SHA",
      };
      emit();
      return { ok: false, error: internal.publishApprovalError };
    }

    if (!internal.inspected.diff_sha || !internal.inspected.head_sha) {
      internal.publishApprovalError = {
        message:
          "Cannot submit publish approval: both diff_sha and head_sha must be non-empty and inspected.",
        staleMismatch: false,
        status: null,
        code: "MISSING_PUBLISH_SHA",
      };
      emit();
      return { ok: false, error: internal.publishApprovalError };
    }

    const reason = trimString(input.reason);
    const payload = {
      project_id: internal.projectId,
      task_id: internal.taskId,
      approver,
      actor_type: "human",
      diff_sha: internal.inspected.diff_sha,
      head_sha: internal.inspected.head_sha,
      decision,
      ...(reason ? { reason } : {}),
    };

    internal.submittingPublishApproval = true;
    emit();

    try {
      const approval = await api.approvePublish(payload);
      internal.submittingPublishApproval = false;
      internal.publishApprovalSuccess = `Publish ${decision} by ${approver} for diff ${payload.diff_sha.slice(0, 12)} / head ${payload.head_sha.slice(0, 12)} (actor_type: human)`;
      emit();

      await fetchTaskAndStatus(internal.projectId, internal.taskId, { establishBaseline: false });
      return { ok: true, approval };
    } catch (err) {
      internal.submittingPublishApproval = false;
      const classified = classifyApprovalError(err, "publish");
      internal.publishApprovalError = {
        message: classified.message,
        staleMismatch: classified.staleMismatch,
        status: classified.status,
        code: classified.code,
      };
      if (classified.staleMismatch) {
        internal.backendPublishStale = true;
        internal.backendPublishReasons = [
          `Backend rejected bound publish SHAs${classified.status ? ` (HTTP ${classified.status})` : ""}: ${classified.message}`,
        ];
        recomputeStale();
      }
      emit();
      return { ok: false, error: internal.publishApprovalError };
    }
  }

  function setConfirmStop(confirmed) {
    internal.confirmStop = Boolean(confirmed);
    if (internal.confirmStop && internal.stopError) {
      internal.stopError = null;
    }
    emit();
    return snapshot();
  }

  async function submitEmergencyStop(input = {}) {
    internal.stopError = null;

    if (!internal.projectId || !internal.taskId) {
      internal.stopError = "Select a task before triggering emergency local stop.";
      emit();
      return { ok: false, error: internal.stopError };
    }

    if (input.actor_type !== undefined && input.actor_type !== "human") {
      internal.stopError = 'Only human operators (actor_type: "human") may invoke emergency local stop.';
      emit();
      return { ok: false, error: internal.stopError };
    }

    if (!internal.confirmStop) {
      internal.stopError =
        "Explicit confirmation is required before triggering emergency local stop.";
      emit();
      return { ok: false, error: internal.stopError };
    }

    const actor = trimString(input.actor);
    if (!actor) {
      internal.stopError = "Human operator name (actor) is required for emergency local stop.";
      emit();
      return { ok: false, error: internal.stopError };
    }

    const reason = trimString(input.reason);
    if (!reason) {
      internal.stopError = "An explicit reason is required for emergency local stop.";
      emit();
      return { ok: false, error: internal.stopError };
    }

    const payload = {
      project_id: internal.projectId,
      task_id: internal.taskId,
      actor,
      actor_type: "human",
      reason,
    };

    internal.submittingStop = true;
    emit();

    try {
      const report = await api.stopTask(payload);
      internal.submittingStop = false;
      internal.confirmStop = false;
      internal.stopReport = report;
      emit();

      await fetchTaskAndStatus(internal.projectId, internal.taskId, { establishBaseline: false });
      return { ok: true, report };
    } catch (err) {
      internal.submittingStop = false;
      internal.stopError = formatError(err);
      emit();
      return { ok: false, error: internal.stopError };
    }
  }

  function subscribe(listener) {
    if (typeof listener !== "function") {
      return () => {};
    }
    listeners.add(listener);
    return () => {
      listeners.delete(listener);
    };
  }

  return {
    getState: snapshot,
    subscribe,
    loadTask,
    setTask,
    refresh,
    acknowledgeLatestHashes,
    submitRecordPlan,
    submitPlanApproval,
    submitPublishApproval,
    setConfirmStop,
    submitEmergencyStop,
  };
}

function clearElement(el) {
  if (!el) {
    return;
  }
  while (el.firstChild) {
    el.removeChild(el.firstChild);
  }
}

function el(doc, tag, className, text) {
  const node = doc.createElement(tag);
  if (className) {
    node.className = className;
  }
  if (text !== undefined) {
    node.textContent = String(text);
  }
  return node;
}

function formatApprovalBinding(approval) {
  if (!approval) {
    return "—";
  }
  if (approval.scope === "plan") {
    const ver = typeof approval.plan_version === "number" ? `v${approval.plan_version}` : "v?";
    const hash = trimString(approval.plan_hash) || "—";
    return `${ver} · ${hash}`;
  }
  const diffSha = trimString(approval.bound_diff_sha) || trimString(approval.diff_sha);
  const headSha =
    trimString(approval.bound_head_sha) ||
    trimString(approval.head_sha) ||
    trimString(approval.target_sha);
  const parts = [];
  if (diffSha) {
    parts.push(`diff:${diffSha}`);
  }
  if (headSha) {
    parts.push(`head:${headSha}`);
  }
  return parts.length > 0 ? parts.join(" · ") : "—";
}

export function mountApprovalsStopPanel(rootEl, api, options = {}) {
  const doc = rootEl?.ownerDocument ?? globalThis.document;
  if (!rootEl || !doc) {
    throw new Error("mountApprovalsStopPanel requires a valid root DOM element");
  }

  const controller = createApprovalsStopController(api);
  const cleanups = [];
  const defaultActor = trimString(options.defaultActor);

  function listen(target, eventName, handler) {
    target.addEventListener(eventName, handler);
    cleanups.push(() => target.removeEventListener(eventName, handler));
  }

  clearElement(rootEl);

  const shell = el(doc, "div", "as-panel");
  shell.setAttribute("data-testid", "approvals-stop-panel");

  // 1. Permanent Governance Banner
  const governanceBanner = el(doc, "section", "as-governance-banner");
  governanceBanner.setAttribute("role", "note");
  governanceBanner.setAttribute("aria-label", "Human governance policy");
  governanceBanner.setAttribute("data-testid", "governance-banner");
  governanceBanner.appendChild(el(doc, "span", "as-governance-tag", "Governance Policy"));
  governanceBanner.appendChild(el(doc, "p", "as-governance-copy", GOVERNANCE_BANNER_TEXT));
  shell.appendChild(governanceBanner);

  // 2. Active Task Summary Bar
  const headerBar = el(doc, "section", "card as-task-bar");
  const headerLeft = el(doc, "div", "as-task-meta");
  const taskTitleEl = el(doc, "h2", "as-task-title", "No task selected");
  const taskSubtitleEl = el(
    doc,
    "p",
    "as-task-subtitle",
    "Select a task from Host & Tasks to inspect plan revisions, diff/head SHAs, approvals, and local stop controls.",
  );
  headerLeft.appendChild(taskTitleEl);
  headerLeft.appendChild(taskSubtitleEl);

  const headerRight = el(doc, "div", "as-task-actions");
  const execBadgeEl = el(doc, "span", "status-badge status-muted", "idle");
  const planGateBadgeEl = el(doc, "span", "status-badge status-muted", "Plan: none");
  const publishGateBadgeEl = el(doc, "span", "status-badge status-muted", "Publish: pending");
  const refreshBtn = el(doc, "button", "btn-primary as-btn-compact", "Refresh SHAs");
  refreshBtn.type = "button";
  refreshBtn.setAttribute("data-testid", "refresh-shas-btn");
  headerRight.appendChild(execBadgeEl);
  headerRight.appendChild(planGateBadgeEl);
  headerRight.appendChild(publishGateBadgeEl);
  headerRight.appendChild(refreshBtn);

  headerBar.appendChild(headerLeft);
  headerBar.appendChild(headerRight);
  const loadErrorEl = el(doc, "p", "error-callout is-hidden", "");
  headerBar.appendChild(loadErrorEl);
  shell.appendChild(headerBar);

  // 3. Stale Hash / SHA Invalidation Banner
  const staleBanner = el(doc, "section", "as-stale-banner is-hidden");
  staleBanner.setAttribute("role", "alert");
  staleBanner.setAttribute("data-testid", "stale-banner");
  const staleHeader = el(doc, "div", "as-stale-header");
  staleHeader.appendChild(
    el(doc, "strong", "as-stale-title", "STALE / INVALIDATED — Approvals Locked"),
  );
  const ackBtn = el(doc, "button", "as-btn-warn", "Re-inspect & Acknowledge Latest Hashes");
  ackBtn.type = "button";
  ackBtn.setAttribute("data-testid", "acknowledge-hashes-btn");
  staleHeader.appendChild(ackBtn);
  const staleReasonsList = el(doc, "ul", "as-stale-list");
  staleBanner.appendChild(staleHeader);
  staleBanner.appendChild(staleReasonsList);
  shell.appendChild(staleBanner);

  // 4. Plan Revisions & Record New Plan Section
  const planSection = el(doc, "section", "card card-wide as-section");
  const planSectionHeader = el(doc, "div", "card-header");
  planSectionHeader.appendChild(el(doc, "h2", "", "Plan Revisions & Immutable Recording"));
  const planVersionChip = el(doc, "span", "mono-chip", "Current: none");
  planSectionHeader.appendChild(planVersionChip);
  planSection.appendChild(planSectionHeader);

  const planListEl = el(doc, "ul", "as-revision-list");
  planListEl.setAttribute("data-testid", "plan-revisions-list");
  planSection.appendChild(planListEl);

  const recordForm = el(doc, "form", "as-form as-record-plan-form");
  recordForm.setAttribute("data-testid", "record-plan-form");
  recordForm.appendChild(el(doc, "h3", "as-subheading", "Record New Immutable Plan Revision"));

  const recordGrid = el(doc, "div", "as-form-grid");
  const summaryField = el(doc, "label", "as-field as-field-full");
  summaryField.appendChild(el(doc, "span", "as-label", "Plan Summary (required)"));
  const recordSummaryInput = el(doc, "textarea", "as-input as-textarea");
  recordSummaryInput.placeholder = "Describe exact scope, files, and verification steps…";
  recordSummaryInput.setAttribute("data-testid", "record-plan-summary");
  summaryField.appendChild(recordSummaryInput);

  const filesField = el(doc, "label", "as-field");
  filesField.appendChild(el(doc, "span", "as-label", "Target Files (comma-separated)"));
  const recordFilesInput = el(doc, "input", "as-input mono");
  recordFilesInput.type = "text";
  recordFilesInput.placeholder = "src/a.ts, test/a.test.ts";
  recordFilesInput.setAttribute("data-testid", "record-plan-files");
  filesField.appendChild(recordFilesInput);

  const recordActorField = el(doc, "label", "as-field");
  recordActorField.appendChild(el(doc, "span", "as-label", "Actor (optional)"));
  const recordActorInput = el(doc, "input", "as-input");
  recordActorInput.type = "text";
  recordActorInput.value = defaultActor;
  recordActorInput.placeholder = "operator-name";
  recordActorInput.setAttribute("data-testid", "record-plan-actor");
  recordActorField.appendChild(recordActorInput);

  recordGrid.appendChild(summaryField);
  recordGrid.appendChild(filesField);
  recordGrid.appendChild(recordActorField);
  recordForm.appendChild(recordGrid);

  const recordActions = el(doc, "div", "as-form-actions");
  const recordSubmitBtn = el(doc, "button", "btn-primary", "Record Plan Revision");
  recordSubmitBtn.type = "submit";
  recordSubmitBtn.setAttribute("data-testid", "record-plan-submit");
  recordActions.appendChild(recordSubmitBtn);
  recordForm.appendChild(recordActions);

  const recordErrorEl = el(doc, "p", "error-callout is-hidden", "");
  const recordSuccessEl = el(doc, "p", "as-success-callout is-hidden", "");
  recordForm.appendChild(recordErrorEl);
  recordForm.appendChild(recordSuccessEl);
  planSection.appendChild(recordForm);
  shell.appendChild(planSection);

  // 5. Diff & Artifact SHA Viewer
  const diffSection = el(doc, "section", "card card-wide as-section");
  const diffHeader = el(doc, "div", "card-header");
  diffHeader.appendChild(el(doc, "h2", "", "Diff & Redacted Artifact SHA Viewer"));
  const diffBadgeEl = el(doc, "span", "status-badge status-muted", "Awaiting SHAs");
  diffHeader.appendChild(diffBadgeEl);
  diffSection.appendChild(diffHeader);

  diffSection.appendChild(
    el(
      doc,
      "p",
      "as-helper-note",
      "Inspect base_sha, diff_sha, head_sha, and every redacted task artifact before issuing any publish approval.",
    ),
  );

  const shaList = el(doc, "dl", "kv-list as-sha-list");
  function buildShaRow(labelText, testId) {
    const row = el(doc, "div", "kv-row as-sha-row");
    row.appendChild(el(doc, "dt", "", labelText));
    const dd = el(doc, "dd", "mono as-hash-value", "—");
    dd.setAttribute("data-testid", testId);
    row.appendChild(dd);
    shaList.appendChild(row);
    return dd;
  }
  const baseShaVal = buildShaRow("base_sha", "base-sha-value");
  const diffShaVal = buildShaRow("diff_sha", "diff-sha-value");
  const headShaVal = buildShaRow("head_sha", "head-sha-value");
  diffSection.appendChild(shaList);

  diffSection.appendChild(el(doc, "h3", "as-subheading", "Task Artifacts (Redacted Inspection)"));
  const artifactsContainer = el(doc, "div", "as-table-wrap");
  const artifactsTable = el(doc, "table", "as-table");
  const artHead = el(doc, "thead");
  const artHeadRow = el(doc, "tr");
  for (const col of ["Kind", "Artifact", "SHA-256", "Size", "Redaction"]) {
    artHeadRow.appendChild(el(doc, "th", "", col));
  }
  artHead.appendChild(artHeadRow);
  const artBody = el(doc, "tbody");
  artBody.setAttribute("data-testid", "artifacts-tbody");
  artifactsTable.appendChild(artHead);
  artifactsTable.appendChild(artBody);
  artifactsContainer.appendChild(artifactsTable);
  diffSection.appendChild(artifactsContainer);
  shell.appendChild(diffSection);

  // 6. Strict SHA-Bound Human Approvals (Plan & Publish)
  const approvalsGrid = el(doc, "div", "panel-grid as-approvals-grid");

  // Plan Approval Card
  const planApprCard = el(doc, "article", "card as-approval-card");
  const planApprHeader = el(doc, "div", "card-header");
  planApprHeader.appendChild(el(doc, "h2", "", "Human Plan Approval"));
  planApprHeader.appendChild(el(doc, "span", "mono-chip", 'actor_type: "human"'));
  planApprCard.appendChild(planApprHeader);

  const planBoundBox = el(doc, "div", "as-bound-box");
  planBoundBox.appendChild(el(doc, "span", "as-bound-label", "Strictly Bound Plan Target"));
  const planBoundTargetEl = el(doc, "code", "as-hash-value", "No plan revision recorded");
  planBoundTargetEl.setAttribute("data-testid", "plan-bound-target");
  planBoundBox.appendChild(planBoundTargetEl);
  planApprCard.appendChild(planBoundBox);

  const planGateNoteEl = el(doc, "p", "as-gate-note is-hidden", "");
  planApprCard.appendChild(planGateNoteEl);

  const planApproverField = el(doc, "label", "as-field");
  planApproverField.appendChild(el(doc, "span", "as-label", "Human Approver (required)"));
  const planApproverInput = el(doc, "input", "as-input");
  planApproverInput.type = "text";
  planApproverInput.value = defaultActor;
  planApproverInput.placeholder = "e.g. alice";
  planApproverInput.setAttribute("data-testid", "plan-approver-input");
  planApproverField.appendChild(planApproverInput);

  const planReasonField = el(doc, "label", "as-field");
  planReasonField.appendChild(el(doc, "span", "as-label", "Decision Reason (optional)"));
  const planReasonInput = el(doc, "input", "as-input");
  planReasonInput.type = "text";
  planReasonInput.placeholder = "Audit note for plan decision";
  planReasonInput.setAttribute("data-testid", "plan-reason-input");
  planReasonField.appendChild(planReasonInput);

  planApprCard.appendChild(planApproverField);
  planApprCard.appendChild(planReasonField);

  const planApprActions = el(doc, "div", "as-btn-row");
  const approvePlanBtn = el(doc, "button", "as-btn-ok", "Approve Plan");
  approvePlanBtn.type = "button";
  approvePlanBtn.setAttribute("data-testid", "approve-plan-btn");
  const rejectPlanBtn = el(doc, "button", "as-btn-danger-outline", "Reject Plan");
  rejectPlanBtn.type = "button";
  rejectPlanBtn.setAttribute("data-testid", "reject-plan-btn");
  planApprActions.appendChild(approvePlanBtn);
  planApprActions.appendChild(rejectPlanBtn);
  planApprCard.appendChild(planApprActions);

  const planApprErrorEl = el(doc, "p", "error-callout is-hidden", "");
  const planApprSuccessEl = el(doc, "p", "as-success-callout is-hidden", "");
  planApprCard.appendChild(planApprErrorEl);
  planApprCard.appendChild(planApprSuccessEl);

  // Publish Approval Card
  const pubApprCard = el(doc, "article", "card as-approval-card");
  const pubApprHeader = el(doc, "div", "card-header");
  pubApprHeader.appendChild(el(doc, "h2", "", "Human Publish Approval"));
  pubApprHeader.appendChild(el(doc, "span", "mono-chip", 'actor_type: "human"'));
  pubApprCard.appendChild(pubApprHeader);

  const pubBoundBox = el(doc, "div", "as-bound-box");
  pubBoundBox.appendChild(el(doc, "span", "as-bound-label", "Strictly Bound Diff & Head SHAs"));
  const pubBoundTargetEl = el(doc, "code", "as-hash-value", "diff_sha / head_sha missing");
  pubBoundTargetEl.setAttribute("data-testid", "publish-bound-target");
  pubBoundBox.appendChild(pubBoundTargetEl);
  pubApprCard.appendChild(pubBoundBox);

  const pubGateNoteEl = el(doc, "p", "as-gate-note is-hidden", "");
  pubApprCard.appendChild(pubGateNoteEl);

  const pubApproverField = el(doc, "label", "as-field");
  pubApproverField.appendChild(el(doc, "span", "as-label", "Human Approver (required)"));
  const pubApproverInput = el(doc, "input", "as-input");
  pubApproverInput.type = "text";
  pubApproverInput.value = defaultActor;
  pubApproverInput.placeholder = "e.g. alice";
  pubApproverInput.setAttribute("data-testid", "publish-approver-input");
  pubApproverField.appendChild(pubApproverInput);

  const pubReasonField = el(doc, "label", "as-field");
  pubReasonField.appendChild(el(doc, "span", "as-label", "Decision Reason (optional)"));
  const pubReasonInput = el(doc, "input", "as-input");
  pubReasonInput.type = "text";
  pubReasonInput.placeholder = "Audit note for publish decision";
  pubReasonInput.setAttribute("data-testid", "publish-reason-input");
  pubReasonField.appendChild(pubReasonInput);

  pubApprCard.appendChild(pubApproverField);
  pubApprCard.appendChild(pubReasonField);

  const pubApprActions = el(doc, "div", "as-btn-row");
  const approvePubBtn = el(doc, "button", "as-btn-ok", "Approve Publish");
  approvePubBtn.type = "button";
  approvePubBtn.setAttribute("data-testid", "approve-publish-btn");
  const rejectPubBtn = el(doc, "button", "as-btn-danger-outline", "Reject Publish");
  rejectPubBtn.type = "button";
  rejectPubBtn.setAttribute("data-testid", "reject-publish-btn");
  pubApprActions.appendChild(approvePubBtn);
  pubApprActions.appendChild(rejectPubBtn);
  pubApprCard.appendChild(pubApprActions);

  const pubApprErrorEl = el(doc, "p", "error-callout is-hidden", "");
  const pubApprSuccessEl = el(doc, "p", "as-success-callout is-hidden", "");
  pubApprCard.appendChild(pubApprErrorEl);
  pubApprCard.appendChild(pubApprSuccessEl);

  approvalsGrid.appendChild(planApprCard);
  approvalsGrid.appendChild(pubApprCard);
  shell.appendChild(approvalsGrid);

  // 7. Approval History Table
  const historyCard = el(doc, "section", "card card-wide as-section");
  const historyHeader = el(doc, "div", "card-header");
  historyHeader.appendChild(el(doc, "h2", "", "Approval History"));
  const historyCountChip = el(doc, "span", "mono-chip", "0 records");
  historyHeader.appendChild(historyCountChip);
  historyCard.appendChild(historyHeader);

  const historyWrap = el(doc, "div", "as-table-wrap");
  const historyTable = el(doc, "table", "as-table");
  const histHead = el(doc, "thead");
  const histHeadRow = el(doc, "tr");
  for (const col of [
    "ID",
    "Scope",
    "Decision",
    "Approver",
    "Actor Type",
    "Bound Version / SHA",
    "Timestamp",
  ]) {
    histHeadRow.appendChild(el(doc, "th", "", col));
  }
  histHead.appendChild(histHeadRow);
  const histBody = el(doc, "tbody");
  histBody.setAttribute("data-testid", "approval-history-tbody");
  historyTable.appendChild(histHead);
  historyTable.appendChild(histBody);
  historyWrap.appendChild(historyTable);
  historyCard.appendChild(historyWrap);
  shell.appendChild(historyCard);

  // 8. Emergency Local Stop Kill-Switch
  const stopCard = el(doc, "section", "card card-wide as-stop-card");
  stopCard.setAttribute("data-testid", "emergency-stop-section");
  const stopHeader = el(doc, "div", "card-header");
  stopHeader.appendChild(el(doc, "h2", "as-stop-heading", "Emergency Local Stop Kill-Switch"));
  stopHeader.appendChild(el(doc, "span", "status-badge status-err", "POST .../stop"));
  stopCard.appendChild(stopHeader);

  const stopDisclosureBox = el(doc, "div", "as-stop-disclosure");
  stopDisclosureBox.setAttribute("role", "note");
  stopDisclosureBox.setAttribute("data-testid", "stop-disclosure");
  stopDisclosureBox.appendChild(el(doc, "strong", "as-stop-disclosure-label", "Permanent Scope Disclosure"));
  stopDisclosureBox.appendChild(el(doc, "p", "as-stop-disclosure-copy", STOP_DISCLOSURE_TEXT));
  stopCard.appendChild(stopDisclosureBox);

  const stopFormGrid = el(doc, "div", "as-form-grid");
  const stopActorField = el(doc, "label", "as-field");
  stopActorField.appendChild(el(doc, "span", "as-label", "Human Operator (actor, required)"));
  const stopActorInput = el(doc, "input", "as-input");
  stopActorInput.type = "text";
  stopActorInput.value = defaultActor;
  stopActorInput.placeholder = "e.g. alice";
  stopActorInput.setAttribute("data-testid", "stop-actor-input");
  stopActorField.appendChild(stopActorInput);

  const stopReasonField = el(doc, "label", "as-field");
  stopReasonField.appendChild(el(doc, "span", "as-label", "Stop Reason (required)"));
  const stopReasonInput = el(doc, "input", "as-input");
  stopReasonInput.type = "text";
  stopReasonInput.placeholder = "Why local execution is being halted immediately";
  stopReasonInput.setAttribute("data-testid", "stop-reason-input");
  stopReasonField.appendChild(stopReasonInput);

  stopFormGrid.appendChild(stopActorField);
  stopFormGrid.appendChild(stopReasonField);
  stopCard.appendChild(stopFormGrid);

  const stopConfirmLabel = el(doc, "label", "as-confirm-check");
  const stopConfirmCheckbox = el(doc, "input", "as-checkbox");
  stopConfirmCheckbox.type = "checkbox";
  stopConfirmCheckbox.setAttribute("data-testid", "stop-confirm-checkbox");
  stopConfirmLabel.appendChild(stopConfirmCheckbox);
  stopConfirmLabel.appendChild(
    el(
      doc,
      "span",
      "",
      "Confirm local emergency stop: I understand external_reverted is false and remote GitHub commits/PRs are never reverted.",
    ),
  );
  stopCard.appendChild(stopConfirmLabel);

  const stopBtnRow = el(doc, "div", "as-btn-row");
  const stopBtn = el(doc, "button", "as-btn-danger", "Trigger Emergency Local Stop");
  stopBtn.type = "button";
  stopBtn.setAttribute("data-testid", "stop-submit-btn");
  stopBtnRow.appendChild(stopBtn);
  stopCard.appendChild(stopBtnRow);

  const stopErrorEl = el(doc, "p", "error-callout is-hidden", "");
  stopCard.appendChild(stopErrorEl);

  const stopReportBox = el(doc, "div", "as-stop-report is-hidden");
  stopReportBox.setAttribute("data-testid", "stop-report-box");
  stopCard.appendChild(stopReportBox);

  shell.appendChild(stopCard);
  rootEl.appendChild(shell);

  function notifyTaskUpdated(state) {
    if (typeof options.onTaskUpdated === "function" && state.task) {
      options.onTaskUpdated(state.task, state.approvalStatus);
    }
  }

  function render(state) {
    const hasTask = Boolean(state.projectId && state.taskId && state.task);

    if (hasTask) {
      taskTitleEl.textContent = `${state.task.id} — ${state.task.title}`;
      taskSubtitleEl.textContent = `Project ${state.projectId} · CI: ${state.task.ci_status ?? "unknown"} · Acceptance: ${state.task.acceptance_status ?? "unknown"}`;
      execBadgeEl.textContent = `Exec: ${state.task.execution_status ?? "unknown"}`;
      execBadgeEl.className = `status-badge ${
        state.task.execution_status === "stopped" || state.task.execution_status === "failed"
          ? "status-err"
          : state.task.execution_status === "completed"
            ? "status-ok"
            : "status-warn"
      }`;
    } else {
      taskTitleEl.textContent = "No task selected";
      taskSubtitleEl.textContent =
        "Select a task to inspect plan revisions, diff/head SHAs, approvals, and local stop controls.";
      execBadgeEl.textContent = "idle";
      execBadgeEl.className = "status-badge status-muted";
    }

    const planValid = Boolean(state.approvalStatus?.has_valid_plan_approval ?? state.task?.has_valid_plan_approval);
    const pubValid = Boolean(
      state.approvalStatus?.has_valid_publish_approval ?? state.task?.has_valid_publish_approval,
    );

    if (state.stale.planStale) {
      planGateBadgeEl.textContent = "Plan: STALE";
      planGateBadgeEl.className = "status-badge status-err";
    } else if (planValid) {
      planGateBadgeEl.textContent = "Plan: Approved";
      planGateBadgeEl.className = "status-badge status-ok";
    } else if (state.inspected.plan_version > 0) {
      planGateBadgeEl.textContent = `Plan v${state.inspected.plan_version}: Pending`;
      planGateBadgeEl.className = "status-badge status-warn";
    } else {
      planGateBadgeEl.textContent = "Plan: None";
      planGateBadgeEl.className = "status-badge status-muted";
    }

    if (state.stale.publishStale) {
      publishGateBadgeEl.textContent = "Publish: STALE";
      publishGateBadgeEl.className = "status-badge status-err";
    } else if (pubValid) {
      publishGateBadgeEl.textContent = "Publish: Approved";
      publishGateBadgeEl.className = "status-badge status-ok";
    } else if (state.inspected.diff_sha && state.inspected.head_sha) {
      publishGateBadgeEl.textContent = "Publish: Ready for Review";
      publishGateBadgeEl.className = "status-badge status-warn";
    } else {
      publishGateBadgeEl.textContent = "Publish: Awaiting SHAs";
      publishGateBadgeEl.className = "status-badge status-muted";
    }

    refreshBtn.disabled = !hasTask || state.loading;

    if (state.loadError) {
      loadErrorEl.textContent = state.loadError;
      loadErrorEl.classList.remove("is-hidden");
    } else {
      loadErrorEl.textContent = "";
      loadErrorEl.classList.add("is-hidden");
    }

    // Stale Banner
    clearElement(staleReasonsList);
    if (state.stale.anyStale) {
      staleBanner.classList.remove("is-hidden");
      const allReasons = [...state.stale.planReasons, ...state.stale.publishReasons];
      for (const reason of allReasons) {
        staleReasonsList.appendChild(el(doc, "li", "mono", reason));
      }
    } else {
      staleBanner.classList.add("is-hidden");
    }

    // Plan Revisions List
    planVersionChip.textContent =
      state.live.plan_version > 0 ? `Current: v${state.live.plan_version}` : "Current: none";
    clearElement(planListEl);
    const plans = Array.isArray(state.task?.plans) ? state.task.plans : [];
    if (plans.length === 0) {
      planListEl.appendChild(
        el(doc, "li", "empty-state", "No immutable plan revisions recorded for this task yet."),
      );
    } else {
      for (const rev of plans) {
        const isCurrent = rev.version === state.live.plan_version;
        const item = el(doc, "li", `as-revision-item${isCurrent ? " is-current" : ""}`);
        const top = el(doc, "div", "as-revision-top");
        top.appendChild(
          el(
            doc,
            "span",
            `status-badge ${isCurrent ? "status-ok" : "status-muted"}`,
            `v${rev.version}${isCurrent ? " (current)" : ""}`,
          ),
        );
        top.appendChild(el(doc, "span", "as-timestamp mono", rev.created_at || "—"));
        item.appendChild(top);
        item.appendChild(el(doc, "p", "as-revision-summary", rev.summary || "(no summary)"));
        const hashRow = el(doc, "div", "as-revision-hash");
        hashRow.appendChild(el(doc, "span", "as-hash-label", "SHA-256"));
        hashRow.appendChild(el(doc, "code", "as-hash-value", rev.content_hash || "(missing hash)"));
        item.appendChild(hashRow);
        planListEl.appendChild(item);
      }
    }

    recordSubmitBtn.disabled = !hasTask || state.submittingPlanRecord;
    if (state.planRecordError) {
      recordErrorEl.textContent = state.planRecordError;
      recordErrorEl.classList.remove("is-hidden");
    } else {
      recordErrorEl.textContent = "";
      recordErrorEl.classList.add("is-hidden");
    }
    if (state.planRecordSuccess) {
      recordSuccessEl.textContent = state.planRecordSuccess;
      recordSuccessEl.classList.remove("is-hidden");
    } else {
      recordSuccessEl.textContent = "";
      recordSuccessEl.classList.add("is-hidden");
    }

    // Diff & Artifact SHA Viewer
    baseShaVal.textContent = state.live.base_sha || "— (not recorded)";
    diffShaVal.textContent = state.live.diff_sha || "— (missing — publish approval blocked)";
    headShaVal.textContent = state.live.head_sha || "— (missing — publish approval blocked)";

    if (state.stale.publishStale) {
      diffBadgeEl.textContent = "STALE — Re-acknowledge";
      diffBadgeEl.className = "status-badge status-err";
    } else if (state.inspected.diff_sha && state.inspected.head_sha) {
      diffBadgeEl.textContent = "SHAs Bound & Inspected";
      diffBadgeEl.className = "status-badge status-ok";
    } else {
      diffBadgeEl.textContent = "Missing diff_sha / head_sha";
      diffBadgeEl.className = "status-badge status-warn";
    }

    clearElement(artBody);
    const artifacts = Array.isArray(state.task?.artifacts) ? state.task.artifacts : [];
    if (artifacts.length === 0) {
      const tr = el(doc, "tr");
      const td = el(doc, "td", "empty-state", "No redacted task artifacts recorded yet.");
      td.colSpan = 5;
      tr.appendChild(td);
      artBody.appendChild(tr);
    } else {
      for (const art of artifacts) {
        const tr = el(doc, "tr");
        const kindTd = el(doc, "td");
        kindTd.appendChild(el(doc, "span", "mono-chip", art.kind || "artifact"));
        tr.appendChild(kindTd);

        const displayName = trimString(art.name) || basenameOf(art.path) || trimString(art.id) || "unnamed";
        const nameTd = el(doc, "td");
        nameTd.appendChild(el(doc, "div", "as-artifact-name mono", displayName));
        if (art.path && art.path !== displayName) {
          nameTd.appendChild(el(doc, "div", "as-artifact-path mono", art.path));
        }
        tr.appendChild(nameTd);

        tr.appendChild(el(doc, "td", "mono as-hash-value", art.sha256 || "—"));
        tr.appendChild(el(doc, "td", "mono", formatBytes(art.size_bytes)));

        const redTd = el(doc, "td");
        redTd.appendChild(
          el(
            doc,
            "span",
            `status-badge ${art.redacted ? "status-ok" : "status-warn"}`,
            art.redacted ? "Redacted" : "Unredacted",
          ),
        );
        tr.appendChild(redTd);
        artBody.appendChild(tr);
      }
    }

    // Plan Approval Gate
    if (state.inspected.plan_version > 0 && state.inspected.plan_hash) {
      planBoundTargetEl.textContent = `v${state.inspected.plan_version} · ${state.inspected.plan_hash}`;
    } else {
      planBoundTargetEl.textContent = "No valid plan revision / content_hash available";
    }

    if (state.gates.planBlockReason) {
      planGateNoteEl.textContent = state.gates.planBlockReason;
      planGateNoteEl.classList.remove("is-hidden");
    } else {
      planGateNoteEl.textContent = "";
      planGateNoteEl.classList.add("is-hidden");
    }
    approvePlanBtn.disabled = !state.gates.canSubmitPlanApproval;
    rejectPlanBtn.disabled = !state.gates.canSubmitPlanApproval;

    if (state.planApprovalError) {
      const retryNote = state.planApprovalError.staleMismatch
        ? " (Zero automatic retries performed.)"
        : "";
      planApprErrorEl.textContent = `${state.planApprovalError.message}${retryNote}`;
      planApprErrorEl.classList.remove("is-hidden");
    } else {
      planApprErrorEl.textContent = "";
      planApprErrorEl.classList.add("is-hidden");
    }
    if (state.planApprovalSuccess) {
      planApprSuccessEl.textContent = state.planApprovalSuccess;
      planApprSuccessEl.classList.remove("is-hidden");
    } else {
      planApprSuccessEl.textContent = "";
      planApprSuccessEl.classList.add("is-hidden");
    }

    // Publish Approval Gate
    if (state.inspected.diff_sha && state.inspected.head_sha) {
      pubBoundTargetEl.textContent = `diff_sha: ${state.inspected.diff_sha} | head_sha: ${state.inspected.head_sha}`;
    } else {
      pubBoundTargetEl.textContent = "diff_sha and head_sha are both required before publish approval";
    }

    if (state.gates.publishBlockReason) {
      pubGateNoteEl.textContent = state.gates.publishBlockReason;
      pubGateNoteEl.classList.remove("is-hidden");
    } else {
      pubGateNoteEl.textContent = "";
      pubGateNoteEl.classList.add("is-hidden");
    }
    approvePubBtn.disabled = !state.gates.canSubmitPublishApproval;
    rejectPubBtn.disabled = !state.gates.canSubmitPublishApproval;

    if (state.publishApprovalError) {
      const retryNote = state.publishApprovalError.staleMismatch
        ? " (Zero automatic retries performed.)"
        : "";
      pubApprErrorEl.textContent = `${state.publishApprovalError.message}${retryNote}`;
      pubApprErrorEl.classList.remove("is-hidden");
    } else {
      pubApprErrorEl.textContent = "";
      pubApprErrorEl.classList.add("is-hidden");
    }
    if (state.publishApprovalSuccess) {
      pubApprSuccessEl.textContent = state.publishApprovalSuccess;
      pubApprSuccessEl.classList.remove("is-hidden");
    } else {
      pubApprSuccessEl.textContent = "";
      pubApprSuccessEl.classList.add("is-hidden");
    }

    // Approval History Table
    clearElement(histBody);
    const approvals = Array.isArray(state.task?.approvals) ? state.task.approvals : [];
    historyCountChip.textContent = `${approvals.length} ${approvals.length === 1 ? "record" : "records"}`;
    if (approvals.length === 0) {
      const tr = el(doc, "tr");
      const td = el(doc, "td", "empty-state", "No human approvals or rejections recorded yet.");
      td.colSpan = 7;
      tr.appendChild(td);
      histBody.appendChild(tr);
    } else {
      for (const appr of approvals) {
        const tr = el(doc, "tr");
        tr.appendChild(el(doc, "td", "mono", appr.id || "—"));
        tr.appendChild(el(doc, "td", "mono", appr.scope || "—"));

        const decTd = el(doc, "td");
        decTd.appendChild(
          el(
            doc,
            "span",
            `status-badge ${appr.decision === "approved" ? "status-ok" : "status-err"}`,
            appr.decision || "—",
          ),
        );
        tr.appendChild(decTd);

        const approverTd = el(doc, "td");
        approverTd.appendChild(el(doc, "div", "", appr.approver || "—"));
        if (appr.reason) {
          approverTd.appendChild(el(doc, "div", "as-history-reason", appr.reason));
        }
        tr.appendChild(approverTd);

        const actorTypeTd = el(doc, "td");
        actorTypeTd.appendChild(
          el(
            doc,
            "span",
            `status-badge ${appr.actor_type === "human" ? "status-ok" : "status-err"}`,
            appr.actor_type || "unknown",
          ),
        );
        tr.appendChild(actorTypeTd);

        tr.appendChild(el(doc, "td", "mono as-hash-value", formatApprovalBinding(appr)));
        tr.appendChild(el(doc, "td", "mono as-timestamp", appr.created_at || "—"));
        histBody.appendChild(tr);
      }
    }

    // Emergency Local Stop Controls & Report
    stopConfirmCheckbox.checked = state.confirmStop;
    stopConfirmCheckbox.disabled = !hasTask || state.submittingStop;
    stopBtn.disabled = !hasTask || !state.confirmStop || state.submittingStop;

    if (state.stopError) {
      stopErrorEl.textContent = state.stopError;
      stopErrorEl.classList.remove("is-hidden");
    } else {
      stopErrorEl.textContent = "";
      stopErrorEl.classList.add("is-hidden");
    }

    clearElement(stopReportBox);
    if (state.stopReport) {
      const rep = state.stopReport;
      stopReportBox.classList.remove("is-hidden");
      stopReportBox.appendChild(el(doc, "h3", "as-subheading", "Emergency Local Stop Report"));

      const kv = el(doc, "dl", "kv-list");
      const rows = [
        ["confirmed_stopped", String(Boolean(rep.confirmed_stopped))],
        ["stop_latch_persisted", String(Boolean(rep.stop_latch_persisted))],
        ["external_reverted", String(Boolean(rep.external_reverted))],
        ["execution_status", String(rep.execution_status ?? "unknown")],
        ["sandbox_stopped", String(Boolean(rep.sandbox_stopped))],
        ["stopped_at", String(rep.stopped_at ?? "—")],
      ];
      for (const [labelText, valueText] of rows) {
        const row = el(doc, "div", "kv-row");
        row.appendChild(el(doc, "dt", "mono", labelText));
        row.appendChild(el(doc, "dd", "mono", valueText));
        kv.appendChild(row);
      }
      stopReportBox.appendChild(kv);

      if (rep.explicit_failure) {
        const failAlert = el(doc, "div", "error-callout as-stop-failure");
        failAlert.setAttribute("data-testid", "stop-explicit-failure");
        failAlert.appendChild(el(doc, "strong", "", "Explicit Failure: "));
        failAlert.appendChild(el(doc, "span", "", rep.explicit_failure));
        stopReportBox.appendChild(failAlert);
      }

      const ops = Array.isArray(rep.potentially_completed_ops) ? rep.potentially_completed_ops : [];
      if (ops.length > 0) {
        const opsWarn = el(doc, "div", "as-uncertain-ops");
        opsWarn.setAttribute("data-testid", "stop-uncertain-ops");
        opsWarn.appendChild(
          el(
            doc,
            "strong",
            "as-uncertain-ops-title",
            `Potentially Completed Uncertain Operations (${ops.length}) — Manual Verification Required`,
          ),
        );
        const list = el(doc, "ul", "as-uncertain-ops-list");
        for (const op of ops) {
          const li = el(doc, "li", "as-uncertain-op-item");
          li.appendChild(
            el(
              doc,
              "div",
              "mono",
              `${op.id || "op"} · ${op.kind || "unknown"} · outcome=${op.outcome || "unknown"}`,
            ),
          );
          li.appendChild(el(doc, "div", "as-uncertain-op-intent", op.intent || ""));
          if (op.notes) {
            li.appendChild(el(doc, "div", "as-uncertain-op-notes", op.notes));
          }
          list.appendChild(li);
        }
        opsWarn.appendChild(list);
        stopReportBox.appendChild(opsWarn);
      }
    } else {
      stopReportBox.classList.add("is-hidden");
    }
  }

  // Event bindings
  listen(refreshBtn, "click", () => {
    void controller.refresh().then(() => notifyTaskUpdated(controller.getState()));
  });

  listen(ackBtn, "click", () => {
    controller.acknowledgeLatestHashes();
  });

  listen(recordForm, "submit", (ev) => {
    ev.preventDefault();
    void controller
      .submitRecordPlan({
        summary: recordSummaryInput.value,
        files: recordFilesInput.value,
        actor: recordActorInput.value,
      })
      .then((res) => {
        if (res.ok) {
          recordSummaryInput.value = "";
          recordFilesInput.value = "";
          notifyTaskUpdated(controller.getState());
        }
      });
  });

  listen(approvePlanBtn, "click", () => {
    void controller
      .submitPlanApproval({
        approver: planApproverInput.value,
        reason: planReasonInput.value,
        decision: "approved",
      })
      .then((res) => {
        if (res.ok) {
          planReasonInput.value = "";
          notifyTaskUpdated(controller.getState());
        }
      });
  });

  listen(rejectPlanBtn, "click", () => {
    void controller
      .submitPlanApproval({
        approver: planApproverInput.value,
        reason: planReasonInput.value,
        decision: "rejected",
      })
      .then((res) => {
        if (res.ok) {
          planReasonInput.value = "";
          notifyTaskUpdated(controller.getState());
        }
      });
  });

  listen(approvePubBtn, "click", () => {
    void controller
      .submitPublishApproval({
        approver: pubApproverInput.value,
        reason: pubReasonInput.value,
        decision: "approved",
      })
      .then((res) => {
        if (res.ok) {
          pubReasonInput.value = "";
          notifyTaskUpdated(controller.getState());
        }
      });
  });

  listen(rejectPubBtn, "click", () => {
    void controller
      .submitPublishApproval({
        approver: pubApproverInput.value,
        reason: pubReasonInput.value,
        decision: "rejected",
      })
      .then((res) => {
        if (res.ok) {
          pubReasonInput.value = "";
          notifyTaskUpdated(controller.getState());
        }
      });
  });

  listen(stopConfirmCheckbox, "change", () => {
    controller.setConfirmStop(stopConfirmCheckbox.checked);
  });

  listen(stopBtn, "click", () => {
    void controller
      .submitEmergencyStop({
        actor: stopActorInput.value,
        reason: stopReasonInput.value,
      })
      .then((res) => {
        if (res.ok) {
          stopReasonInput.value = "";
          notifyTaskUpdated(controller.getState());
        }
      });
  });

  const unsubscribe = controller.subscribe(render);
  render(controller.getState());

  return {
    controller,
    setTask(projectID, taskDetail) {
      return controller.setTask(projectID, taskDetail);
    },
    refresh() {
      return controller.refresh();
    },
    destroy() {
      unsubscribe();
      for (const cleanup of cleanups) {
        cleanup();
      }
      cleanups.length = 0;
      clearElement(rootEl);
    },
  };
}
