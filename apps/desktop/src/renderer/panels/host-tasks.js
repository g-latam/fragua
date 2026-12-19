export const DEFAULT_HOST_AVAILABILITY_NOTE =
  "Local self-hosted execution is unavailable while the host is suspended or powered off; active tasks pause until host wake and durable reconciliation.";

export const DEFAULT_RECONCILE_STALE_THRESHOLD_SECONDS = 300;

export const IDENTIFIER_PATTERN = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$/;

const MAX_TITLE_LENGTH = 256;
const MAX_TEXT_LENGTH = 8192;
const MAX_ACTOR_LENGTH = 128;

function hasControlChars(value) {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) {
      return true;
    }
  }
  return false;
}

export function sanitizeErrorMessage(err) {
  const raw = err instanceof Error && err.message ? err.message : String(err ?? "Unknown error");
  return raw
    .replace(/Bearer\s+\S+/gi, "Bearer [REDACTED]")
    .replace(/FRAGUA_API_TOKEN=[^\s,;]+/gi, "FRAGUA_API_TOKEN=[REDACTED]");
}

export function normalizeProjects(response) {
  if (!response || !Array.isArray(response.projects)) {
    return [];
  }
  const seen = new Set();
  const normalized = [];
  for (const entry of response.projects) {
    let id = "";
    let taskCount = null;
    if (typeof entry === "string") {
      id = entry;
    } else if (entry && typeof entry === "object" && typeof entry.id === "string") {
      id = entry.id;
      if (typeof entry.task_count === "number" && Number.isFinite(entry.task_count)) {
        taskCount = entry.task_count;
      }
    }
    if (id !== "" && !seen.has(id)) {
      seen.add(id);
      normalized.push({ id, task_count: taskCount });
    }
  }
  return normalized;
}

export function getStatusAxisMeta(axis, value) {
  const normalized = typeof value === "string" && value.trim() !== "" ? value.trim() : "unknown";

  if (axis === "execution") {
    let variant = "muted";
    if (normalized === "completed") {
      variant = "ok";
    } else if (
      normalized === "running" ||
      normalized === "planning" ||
      normalized === "queued" ||
      normalized === "awaiting_plan_approval" ||
      normalized === "interrupted"
    ) {
      variant = "warn";
    } else if (normalized === "failed" || normalized === "unknown" || normalized === "stopped") {
      variant = "err";
    }
    return {
      axis: "execution",
      axisLabel: "Execution",
      value: normalized,
      variant,
    };
  }

  if (axis === "ci") {
    let variant = "muted";
    if (normalized === "passed") {
      variant = "ok";
    } else if (normalized === "pending") {
      variant = "warn";
    } else if (normalized === "failed" || normalized === "error") {
      variant = "err";
    }
    return {
      axis: "ci",
      axisLabel: "CI",
      value: normalized,
      variant,
    };
  }

  let variant = "muted";
  if (normalized === "accepted") {
    variant = "ok";
  } else if (normalized === "pending" || normalized === "changes_requested") {
    variant = "warn";
  } else if (normalized === "rejected") {
    variant = "err";
  }
  return {
    axis: "acceptance",
    axisLabel: "Acceptance",
    value: normalized,
    variant,
  };
}

export function extractTaskStatusAxes(task) {
  return {
    execution: getStatusAxisMeta("execution", task?.execution_status),
    ci: getStatusAxisMeta("ci", task?.ci_status),
    acceptance: getStatusAxisMeta("acceptance", task?.acceptance_status),
  };
}

export function extractLeaseIndicator(taskDetail) {
  const rawLease = taskDetail && typeof taskDetail === "object" ? taskDetail.lease : null;
  if (!rawLease || typeof rawLease !== "object") {
    return {
      present: false,
      active: Boolean(taskDetail?.lease_active),
      owner: null,
      acquired_at: null,
      heartbeat_at: null,
      expires_at: null,
    };
  }
  // Strictly token-free projection: never read, store, or display lease.token.
  return {
    present: true,
    active: Boolean(rawLease.active),
    owner: typeof rawLease.owner === "string" && rawLease.owner !== "" ? rawLease.owner : null,
    acquired_at: typeof rawLease.acquired_at === "string" ? rawLease.acquired_at : null,
    heartbeat_at: typeof rawLease.heartbeat_at === "string" ? rawLease.heartbeat_at : null,
    expires_at: typeof rawLease.expires_at === "string" ? rawLease.expires_at : null,
  };
}

function sanitizeTaskDetail(detail) {
  if (!detail || typeof detail !== "object") {
    return null;
  }
  const clone = { ...detail };
  if (detail.lease && typeof detail.lease === "object") {
    clone.lease = {
      owner: typeof detail.lease.owner === "string" ? detail.lease.owner : "",
      active: Boolean(detail.lease.active),
      acquired_at: typeof detail.lease.acquired_at === "string" ? detail.lease.acquired_at : "",
      heartbeat_at: typeof detail.lease.heartbeat_at === "string" ? detail.lease.heartbeat_at : "",
      expires_at: typeof detail.lease.expires_at === "string" ? detail.lease.expires_at : "",
    };
  }
  return clone;
}

export function extractUnknownUncertainOps(taskDetail) {
  const attempts = Array.isArray(taskDetail?.attempts) ? taskDetail.attempts : [];
  const unresolved = [];
  for (const attempt of attempts) {
    const ops = Array.isArray(attempt?.uncertain_ops) ? attempt.uncertain_ops : [];
    for (const op of ops) {
      if (op && op.outcome === "unknown") {
        unresolved.push({
          attempt_id: typeof attempt.id === "string" ? attempt.id : "attempt",
          attempt_number: typeof attempt.number === "number" ? attempt.number : 0,
          op,
        });
      }
    }
  }
  return unresolved;
}

export function getReconcileActionMeta(action) {
  switch (action) {
    case "escalate_human":
      return {
        action: "escalate_human",
        label: "escalate_human",
        summary: "Human Reconciliation Required",
        variant: "err",
      };
    case "quarantine_orphan":
      return {
        action: "quarantine_orphan",
        label: "quarantine_orphan",
        summary: "Orphan Quarantined",
        variant: "err",
      };
    case "safe_resume":
      return {
        action: "safe_resume",
        label: "safe_resume",
        summary: "Safe Resume Queued",
        variant: "warn",
      };
    case "still_active":
      return {
        action: "still_active",
        label: "still_active",
        summary: "Active Lease Preserved",
        variant: "ok",
      };
    case "noop":
    default:
      return {
        action: typeof action === "string" ? action : "noop",
        label: typeof action === "string" ? action : "noop",
        summary: "No Action Needed",
        variant: "muted",
      };
  }
}

function isValidIdentifier(value) {
  return (
    typeof value === "string" &&
    value !== "" &&
    !value.includes("..") &&
    !value.includes("/") &&
    !value.includes("\\") &&
    !hasControlChars(value) &&
    IDENTIFIER_PATTERN.test(value)
  );
}

export function validateCreateTaskInput(rawInput) {
  const input = rawInput && typeof rawInput === "object" ? rawInput : {};
  const errors = {};

  const projectId = typeof input.project_id === "string" ? input.project_id.trim() : "";
  if (!isValidIdentifier(projectId)) {
    errors.project_id =
      "project_id must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$ without path traversal";
  }

  const id = typeof input.id === "string" ? input.id.trim() : "";
  if (!isValidIdentifier(id)) {
    errors.id = "id must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$ without path traversal";
  }

  const title = typeof input.title === "string" ? input.title.trim() : "";
  if (title === "") {
    errors.title = "title is required";
  } else if (title.length > MAX_TITLE_LENGTH) {
    errors.title = `title must be at most ${MAX_TITLE_LENGTH} characters`;
  }

  let description;
  if (typeof input.description === "string") {
    const trimmedDesc = input.description.trim();
    if (trimmedDesc.length > MAX_TEXT_LENGTH) {
      errors.description = `description must be at most ${MAX_TEXT_LENGTH} characters`;
    } else if (trimmedDesc !== "") {
      description = trimmedDesc;
    }
  }

  let budgetUsd;
  if (input.budget_usd !== undefined && input.budget_usd !== null && input.budget_usd !== "") {
    const parsed =
      typeof input.budget_usd === "number" ? input.budget_usd : Number(String(input.budget_usd).trim());
    if (!Number.isFinite(parsed) || parsed < 0) {
      errors.budget_usd = "budget_usd must be a finite non-negative number";
    } else {
      budgetUsd = parsed;
    }
  }

  let actor;
  if (typeof input.actor === "string") {
    const trimmedActor = input.actor.trim();
    if (trimmedActor.length > MAX_ACTOR_LENGTH) {
      errors.actor = `actor must be at most ${MAX_ACTOR_LENGTH} characters`;
    } else if (trimmedActor !== "" && hasControlChars(trimmedActor)) {
      errors.actor = "actor must not contain control characters";
    } else if (trimmedActor !== "") {
      actor = trimmedActor;
    }
  }

  if (Object.keys(errors).length > 0) {
    return { valid: false, errors, payload: null };
  }

  const payload = {
    project_id: projectId,
    id,
    title,
    ...(description !== undefined ? { description } : {}),
    ...(budgetUsd !== undefined ? { budget_usd: budgetUsd } : {}),
    ...(actor !== undefined ? { actor } : {}),
  };

  return { valid: true, errors: {}, payload };
}

export function createHostTasksController(api, options = {}) {
  const listeners = new Set();
  let projectReqSeq = 0;
  let taskReqSeq = 0;

  let state = {
    loading: false,
    doctorLoading: false,
    projectsLoading: false,
    tasksLoading: false,
    taskDetailLoading: false,
    creatingTask: false,
    reconciling: false,

    doctor: null,
    doctorError: null,
    hostAvailabilityNote: DEFAULT_HOST_AVAILABILITY_NOTE,

    projects: [],
    projectsError: null,
    selectedProjectId: null,

    tasks: [],
    tasksError: null,
    selectedTaskId: null,

    selectedTaskDetail: null,
    taskDetailError: null,

    createTaskError: null,
    createTaskFieldErrors: {},
    lastCreatedTask: null,

    reconcileResult: null,
    reconcileError: null,
  };

  function emit() {
    const snapshot = { ...state };
    for (const listener of listeners) {
      listener(snapshot);
    }
  }

  function setState(patch) {
    const prevDisclosure = state.hostAvailabilityNote;
    state = { ...state, ...patch };
    if (
      state.hostAvailabilityNote !== prevDisclosure &&
      typeof options.onHostDisclosureChange === "function"
    ) {
      options.onHostDisclosureChange(state.hostAvailabilityNote);
    }
    emit();
  }

  function notifyTaskSelected(projectId, taskDetail) {
    if (typeof options.onSelectTask === "function") {
      options.onSelectTask(projectId, taskDetail);
    }
  }

  function getState() {
    return { ...state };
  }

  function subscribe(listener) {
    listeners.add(listener);
    return () => {
      listeners.delete(listener);
    };
  }

  async function selectTask(projectId, taskId) {
    const reqId = ++taskReqSeq;
    if (!projectId || !taskId) {
      setState({
        selectedTaskId: null,
        selectedTaskDetail: null,
        taskDetailError: null,
        taskDetailLoading: false,
      });
      notifyTaskSelected(projectId ?? null, null);
      return null;
    }

    if (!api || typeof api.getTask !== "function") {
      setState({
        selectedTaskId: taskId,
        selectedTaskDetail: null,
        taskDetailLoading: false,
        taskDetailError: "Local Fragua bridge is unavailable.",
      });
      return null;
    }

    setState({
      selectedTaskId: taskId,
      taskDetailLoading: true,
      taskDetailError: null,
    });

    try {
      const rawDetail = await api.getTask(projectId, taskId);
      if (reqId !== taskReqSeq) {
        return null;
      }
      const detail = sanitizeTaskDetail(rawDetail);
      setState({
        selectedTaskId: taskId,
        selectedTaskDetail: detail,
        taskDetailLoading: false,
        taskDetailError: null,
      });
      notifyTaskSelected(projectId, detail);
      return detail;
    } catch (err) {
      if (reqId !== taskReqSeq) {
        return null;
      }
      setState({
        selectedTaskId: taskId,
        selectedTaskDetail: null,
        taskDetailLoading: false,
        taskDetailError: `Unable to load task detail: ${sanitizeErrorMessage(err)}`,
      });
      return null;
    }
  }

  async function selectProject(projectId, preferredTaskId = null) {
    const reqId = ++projectReqSeq;
    if (!projectId) {
      taskReqSeq += 1;
      setState({
        selectedProjectId: null,
        tasks: [],
        tasksError: null,
        tasksLoading: false,
        selectedTaskId: null,
        selectedTaskDetail: null,
        taskDetailError: null,
        reconcileResult: null,
        reconcileError: null,
      });
      notifyTaskSelected(null, null);
      return [];
    }

    const switchingProject = state.selectedProjectId !== projectId;
    if (!api || typeof api.listTasks !== "function") {
      setState({
        selectedProjectId: projectId,
        tasks: [],
        tasksLoading: false,
        tasksError: "Local Fragua bridge is unavailable.",
        selectedTaskId: null,
        selectedTaskDetail: null,
        ...(switchingProject ? { reconcileResult: null, reconcileError: null } : {}),
      });
      return [];
    }

    setState({
      selectedProjectId: projectId,
      tasksLoading: true,
      tasksError: null,
      ...(switchingProject
        ? {
            selectedTaskId: null,
            selectedTaskDetail: null,
            taskDetailError: null,
            reconcileResult: null,
            reconcileError: null,
          }
        : {}),
    });

    try {
      const response = await api.listTasks(projectId);
      if (reqId !== projectReqSeq) {
        return [];
      }
      const tasks = Array.isArray(response?.tasks) ? response.tasks : [];

      let nextTaskId = null;
      if (preferredTaskId && tasks.some((t) => t.id === preferredTaskId)) {
        nextTaskId = preferredTaskId;
      } else if (state.selectedTaskId && tasks.some((t) => t.id === state.selectedTaskId)) {
        nextTaskId = state.selectedTaskId;
      } else if (tasks.length > 0 && tasks[0]?.id) {
        nextTaskId = tasks[0].id;
      }

      setState({
        selectedProjectId: projectId,
        tasks,
        tasksLoading: false,
        tasksError: null,
        selectedTaskId: nextTaskId,
        ...(nextTaskId === null ? { selectedTaskDetail: null, taskDetailError: null } : {}),
      });

      if (nextTaskId !== null) {
        await selectTask(projectId, nextTaskId);
      } else {
        taskReqSeq += 1;
        notifyTaskSelected(projectId, null);
      }

      return tasks;
    } catch (err) {
      if (reqId !== projectReqSeq) {
        return [];
      }
      setState({
        selectedProjectId: projectId,
        tasks: [],
        tasksLoading: false,
        tasksError: `Unable to load tasks for ${projectId}: ${sanitizeErrorMessage(err)}`,
        selectedTaskId: null,
        selectedTaskDetail: null,
      });
      return [];
    }
  }

  async function hydrate() {
    if (!api) {
      setState({
        loading: false,
        doctorLoading: false,
        projectsLoading: false,
        doctor: null,
        doctorError: "Bridge unavailable — launch inside hardened Fragua Electron shell.",
        projects: [],
        projectsError: "Bridge unavailable — launch inside hardened Fragua Electron shell.",
        selectedProjectId: null,
        tasks: [],
        selectedTaskId: null,
        selectedTaskDetail: null,
      });
      return getState();
    }

    setState({
      loading: true,
      doctorLoading: true,
      projectsLoading: true,
      doctorError: null,
      projectsError: null,
    });

    const [doctorResult, projectsResult] = await Promise.allSettled([
      api.getDoctor(),
      api.listProjects(),
    ]);

    const patch = {
      doctorLoading: false,
      projectsLoading: false,
    };

    if (doctorResult.status === "fulfilled" && doctorResult.value) {
      patch.doctor = doctorResult.value;
      patch.doctorError = null;
      if (
        typeof doctorResult.value.host_availability_note === "string" &&
        doctorResult.value.host_availability_note.trim() !== ""
      ) {
        patch.hostAvailabilityNote = doctorResult.value.host_availability_note;
      }
    } else {
      const reason =
        doctorResult.status === "rejected"
          ? sanitizeErrorMessage(doctorResult.reason)
          : "Doctor endpoint returned an empty response.";
      patch.doctor = null;
      patch.doctorError = `Unable to query local doctor endpoint: ${reason}`;
    }

    let nextProjectId = null;
    if (projectsResult.status === "fulfilled") {
      const normalized = normalizeProjects(projectsResult.value);
      patch.projects = normalized;
      patch.projectsError = null;

      if (state.selectedProjectId && normalized.some((p) => p.id === state.selectedProjectId)) {
        nextProjectId = state.selectedProjectId;
      } else if (normalized.length > 0) {
        nextProjectId = normalized[0].id;
      }
    } else {
      patch.projects = [];
      patch.projectsError = `Unable to query local projects endpoint: ${sanitizeErrorMessage(projectsResult.reason)}`;
      patch.selectedProjectId = null;
      patch.tasks = [];
      patch.selectedTaskId = null;
      patch.selectedTaskDetail = null;
    }

    setState(patch);

    if (projectsResult.status === "fulfilled") {
      if (nextProjectId) {
        await selectProject(nextProjectId, state.selectedTaskId);
      } else {
        setState({
          selectedProjectId: null,
          tasks: [],
          tasksError: null,
          selectedTaskId: null,
          selectedTaskDetail: null,
          taskDetailError: null,
        });
        notifyTaskSelected(null, null);
      }
    }

    setState({ loading: false });
    return getState();
  }

  async function createTask(rawInput) {
    const validation = validateCreateTaskInput(rawInput);
    if (!validation.valid || !validation.payload) {
      const firstError = Object.values(validation.errors)[0] ?? "Invalid task form input.";
      setState({
        createTaskError: firstError,
        createTaskFieldErrors: validation.errors,
      });
      return { ok: false, errors: validation.errors, error: firstError };
    }

    if (!api || typeof api.createTask !== "function") {
      const message = "Local Fragua bridge is unavailable.";
      setState({ createTaskError: message, createTaskFieldErrors: {} });
      return { ok: false, errors: {}, error: message };
    }

    setState({
      creatingTask: true,
      createTaskError: null,
      createTaskFieldErrors: {},
    });

    try {
      const created = await api.createTask(validation.payload);
      setState({
        creatingTask: false,
        createTaskError: null,
        createTaskFieldErrors: {},
        lastCreatedTask: created,
      });

      // Refresh project list and immediately load/select the created task.
      try {
        const projectsResp = await api.listProjects();
        const normalized = normalizeProjects(projectsResp);
        setState({ projects: normalized, projectsError: null });
      } catch (err) {
        setState({
          projectsError: `Task created, but project refresh failed: ${sanitizeErrorMessage(err)}`,
        });
      }

      const targetProjectId = created?.project_id || validation.payload.project_id;
      const targetTaskId = created?.id || validation.payload.id;
      await selectProject(targetProjectId, targetTaskId);

      return { ok: true, task: created };
    } catch (err) {
      const message = `Failed to create durable task: ${sanitizeErrorMessage(err)}`;
      setState({
        creatingTask: false,
        createTaskError: message,
      });
      return { ok: false, errors: {}, error: message };
    }
  }

  async function reconcileProject(
    projectId = state.selectedProjectId,
    staleThresholdSeconds = DEFAULT_RECONCILE_STALE_THRESHOLD_SECONDS,
    actor = undefined,
  ) {
    if (!projectId) {
      const message = "Select a project before running durable reconciliation.";
      setState({ reconcileError: message });
      return { ok: false, error: message };
    }

    if (!api || typeof api.reconcileProject !== "function") {
      const message = "Local Fragua bridge is unavailable.";
      setState({ reconcileError: message });
      return { ok: false, error: message };
    }

    const threshold =
      typeof staleThresholdSeconds === "number" &&
      Number.isInteger(staleThresholdSeconds) &&
      staleThresholdSeconds > 0
        ? staleThresholdSeconds
        : DEFAULT_RECONCILE_STALE_THRESHOLD_SECONDS;

    setState({
      reconciling: true,
      reconcileError: null,
    });

    try {
      const payload = {
        project_id: projectId,
        stale_threshold_seconds: threshold,
        ...(typeof actor === "string" && actor.trim() !== "" ? { actor: actor.trim() } : {}),
      };
      const result = await api.reconcileProject(payload);
      const nextNote =
        (typeof result?.host_availability_note === "string" &&
          result.host_availability_note.trim() !== "" &&
          result.host_availability_note) ||
        state.hostAvailabilityNote;

      setState({
        reconciling: false,
        reconcileResult: result,
        reconcileError: null,
        hostAvailabilityNote: nextNote,
      });

      await selectProject(projectId, state.selectedTaskId);
      return { ok: true, result };
    } catch (err) {
      const message = `Reconciliation failed: ${sanitizeErrorMessage(err)}`;
      setState({
        reconciling: false,
        reconcileError: message,
      });
      return { ok: false, error: message };
    }
  }

  return {
    getState,
    subscribe,
    hydrate,
    selectProject,
    selectTask,
    createTask,
    reconcileProject,
  };
}

function clearNode(el) {
  if (!el) {
    return;
  }
  while (el.firstChild) {
    el.removeChild(el.firstChild);
  }
}

function makeEl(doc, tag, className = "", text = "") {
  const node = doc.createElement(tag);
  if (className) {
    node.className = className;
  }
  if (text !== "") {
    node.textContent = text;
  }
  return node;
}

function buildStatusAxisBadge(doc, axisMeta) {
  const pill = makeEl(doc, "span", `axis-badge axis-${axisMeta.variant}`);
  pill.setAttribute("data-status-axis", axisMeta.axis);
  pill.setAttribute("data-status-value", axisMeta.value);

  const label = makeEl(doc, "span", "axis-badge-label", axisMeta.axisLabel);
  const value = makeEl(doc, "span", "axis-badge-value", axisMeta.value);
  pill.appendChild(label);
  pill.appendChild(value);
  return pill;
}

function buildThreeAxisGroup(doc, task) {
  const axes = extractTaskStatusAxes(task);
  const group = makeEl(doc, "div", "axis-badge-group");
  group.appendChild(buildStatusAxisBadge(doc, axes.execution));
  group.appendChild(buildStatusAxisBadge(doc, axes.ci));
  group.appendChild(buildStatusAxisBadge(doc, axes.acceptance));
  return group;
}

export function mountHostTasksPanel(rootEl, api, options = {}) {
  const doc = options.documentRef ?? globalThis.document;
  if (!rootEl || !doc) {
    throw new Error("mountHostTasksPanel requires a valid root element and document");
  }

  const controller = createHostTasksController(api, {
    onSelectTask: options.onSelectTask,
    onHostDisclosureChange: options.onHostDisclosureChange,
  });

  clearNode(rootEl);

  const container = makeEl(doc, "div", "ht-root");

  // 1. Self-Hosted Host Availability Disclosure Card
  const disclosureCard = makeEl(doc, "section", "ht-disclosure-card");
  disclosureCard.setAttribute("role", "note");
  disclosureCard.setAttribute("aria-label", "Self-hosted host availability disclosure");
  const disclosureBadge = makeEl(doc, "span", "status-badge status-warn", "Self-Hosted Host Availability");
  const disclosureText = makeEl(doc, "p", "ht-disclosure-copy", DEFAULT_HOST_AVAILABILITY_NOTE);
  disclosureCard.appendChild(disclosureBadge);
  disclosureCard.appendChild(disclosureText);
  container.appendChild(disclosureCard);

  // 2. Host Health (Doctor) & Lima/VZ Runtime Limits Grid
  const doctorCard = makeEl(doc, "article", "card ht-doctor-card");
  const doctorHeader = makeEl(doc, "div", "card-header");
  const doctorTitle = makeEl(doc, "h2", "", "Host Health (Doctor) & Lima/VZ Runtime Limits");
  const doctorSummaryBadge = makeEl(doc, "span", "status-badge status-muted", "Pending");
  doctorHeader.appendChild(doctorTitle);
  doctorHeader.appendChild(doctorSummaryBadge);

  const doctorGrid = makeEl(doc, "div", "ht-doctor-grid");
  const checksSection = makeEl(doc, "div", "ht-doctor-checks-col");
  checksSection.appendChild(makeEl(doc, "h3", "ht-section-title", "Host Readiness Checks"));
  const checksList = makeEl(doc, "ul", "check-list");
  checksSection.appendChild(checksList);

  const runtimeSection = makeEl(doc, "div", "ht-runtime-col");
  runtimeSection.appendChild(makeEl(doc, "h3", "ht-section-title", "Lima / VZ Runtime Limits"));
  const runtimeGrid = makeEl(doc, "dl", "ht-runtime-grid");
  runtimeSection.appendChild(runtimeGrid);

  doctorGrid.appendChild(checksSection);
  doctorGrid.appendChild(runtimeSection);
  doctorCard.appendChild(doctorHeader);
  doctorCard.appendChild(doctorGrid);
  container.appendChild(doctorCard);

  // 3. Projects Navigator & Reconcile Bar + Inline Create Durable Task Form
  const workspaceGrid = makeEl(doc, "div", "ht-workspace-grid");

  // Left column: Projects Navigator + Create Task Form
  const leftCol = makeEl(doc, "div", "ht-left-col");

  const projectsCard = makeEl(doc, "article", "card");
  const projectsHeader = makeEl(doc, "div", "card-header");
  projectsHeader.appendChild(makeEl(doc, "h2", "", "Projects Navigator"));
  const projectsCountChip = makeEl(doc, "span", "mono-chip", "0 projects");
  projectsHeader.appendChild(projectsCountChip);
  const projectsListEl = makeEl(doc, "div", "ht-projects-list");
  projectsCard.appendChild(projectsHeader);
  projectsCard.appendChild(projectsListEl);
  leftCol.appendChild(projectsCard);

  // Inline Create Durable Task Form
  const createCard = makeEl(doc, "article", "card");
  const createHeader = makeEl(doc, "div", "card-header");
  createHeader.appendChild(makeEl(doc, "h2", "", "Create Durable Task"));
  createHeader.appendChild(makeEl(doc, "span", "mono-chip", "POST /tasks"));
  createCard.appendChild(createHeader);

  const createForm = makeEl(doc, "form", "ht-create-form");
  createForm.setAttribute("novalidate", "novalidate");

  function addFormField(labelText, fieldName, inputType, placeholderText, required = false) {
    const field = makeEl(doc, "div", "ht-field");
    const label = makeEl(doc, "label", "ht-field-label", labelText);
    const inputId = `ht-create-${fieldName}`;
    label.setAttribute("for", inputId);

    const input = makeEl(
      doc,
      inputType === "textarea" ? "textarea" : "input",
      "ht-input",
    );
    input.id = inputId;
    input.name = fieldName;
    if (inputType !== "textarea") {
      input.type = inputType;
    } else {
      input.setAttribute("rows", "2");
    }
    input.placeholder = placeholderText;
    if (required) {
      input.required = true;
    }

    const fieldError = makeEl(doc, "span", "ht-field-error is-hidden");
    field.appendChild(label);
    field.appendChild(input);
    field.appendChild(fieldError);
    createForm.appendChild(field);
    return { input, fieldError };
  }

  const projectIdField = addFormField("Project ID *", "project_id", "text", "e.g. fragua-core", true);
  const taskIdField = addFormField("Task ID *", "id", "text", "e.g. task-042", true);
  const titleField = addFormField("Title *", "title", "text", "Short imperative task summary", true);
  const descField = addFormField("Description", "description", "textarea", "Optional durable task context");
  const budgetField = addFormField("Budget (USD)", "budget_usd", "text", "e.g. 15.00");
  const actorField = addFormField("Actor", "actor", "text", "Optional operator handle");

  const createFeedback = makeEl(doc, "p", "ht-form-feedback is-hidden");
  const createSubmitBtn = makeEl(doc, "button", "btn-primary ht-submit-btn", "Create Durable Task");
  createSubmitBtn.type = "submit";
  createSubmitBtn.setAttribute("data-action", "create-task");

  createForm.appendChild(createFeedback);
  createForm.appendChild(createSubmitBtn);
  createCard.appendChild(createForm);
  leftCol.appendChild(createCard);

  // Right column: Tasks List + Reconcile Action + Selected Task Detail + Reconcile Outcomes
  const rightCol = makeEl(doc, "div", "ht-right-col");

  const tasksCard = makeEl(doc, "article", "card");
  const tasksHeader = makeEl(doc, "div", "card-header ht-tasks-header");
  const tasksHeaderCopy = makeEl(doc, "div", "ht-tasks-header-copy");
  const tasksTitle = makeEl(doc, "h2", "", "Durable Tasks");
  const tasksProjectBadge = makeEl(doc, "span", "mono-chip", "No project selected");
  tasksHeaderCopy.appendChild(tasksTitle);
  tasksHeaderCopy.appendChild(tasksProjectBadge);

  const reconcileBtn = makeEl(doc, "button", "btn-secondary", "Reconcile Project");
  reconcileBtn.type = "button";
  reconcileBtn.setAttribute("data-action", "reconcile-project");
  reconcileBtn.disabled = true;

  tasksHeader.appendChild(tasksHeaderCopy);
  tasksHeader.appendChild(reconcileBtn);

  const axisLegend = makeEl(
    doc,
    "p",
    "ht-axis-legend",
    "Three independent status axes: Execution, CI, and Acceptance are tracked separately (completed/published never implies accepted).",
  );
  const tasksListEl = makeEl(doc, "div", "ht-tasks-list");

  tasksCard.appendChild(tasksHeader);
  tasksCard.appendChild(axisLegend);
  tasksCard.appendChild(tasksListEl);
  rightCol.appendChild(tasksCard);

  // Selected Task Detail Card
  const detailCard = makeEl(doc, "article", "card ht-detail-card");
  const detailHeader = makeEl(doc, "div", "card-header");
  detailHeader.appendChild(makeEl(doc, "h2", "", "Task Detail, Active Lease & Uncertain Ops"));
  const detailTaskChip = makeEl(doc, "span", "mono-chip", "None selected");
  detailHeader.appendChild(detailTaskChip);
  const detailBody = makeEl(doc, "div", "ht-detail-body");
  detailCard.appendChild(detailHeader);
  detailCard.appendChild(detailBody);
  rightCol.appendChild(detailCard);

  // Reconcile Project Outcomes Card
  const reconcileCard = makeEl(doc, "article", "card ht-reconcile-card");
  const reconcileHeader = makeEl(doc, "div", "card-header");
  reconcileHeader.appendChild(makeEl(doc, "h2", "", "Durable Reconciliation Outcomes"));
  const reconcileSummaryChip = makeEl(doc, "span", "mono-chip", "Idle");
  reconcileHeader.appendChild(reconcileSummaryChip);
  const reconcileBody = makeEl(doc, "div", "ht-reconcile-body");
  reconcileCard.appendChild(reconcileHeader);
  reconcileCard.appendChild(reconcileBody);
  rightCol.appendChild(reconcileCard);

  workspaceGrid.appendChild(leftCol);
  workspaceGrid.appendChild(rightCol);
  container.appendChild(workspaceGrid);

  rootEl.appendChild(container);

  let lastAutoFilledProjectId = "";

  createForm.addEventListener("submit", (event) => {
    event.preventDefault();
    void (async () => {
      const result = await controller.createTask({
        project_id: projectIdField.input.value,
        id: taskIdField.input.value,
        title: titleField.input.value,
        description: descField.input.value,
        budget_usd: budgetField.input.value,
        actor: actorField.input.value,
      });
      if (result.ok) {
        taskIdField.input.value = "";
        titleField.input.value = "";
        descField.input.value = "";
        budgetField.input.value = "";
      }
    })();
  });

  reconcileBtn.addEventListener("click", () => {
    const current = controller.getState();
    void controller.reconcileProject(
      current.selectedProjectId,
      DEFAULT_RECONCILE_STALE_THRESHOLD_SECONDS,
    );
  });

  function setFieldError(fieldObj, message) {
    if (message) {
      fieldObj.fieldError.textContent = message;
      fieldObj.fieldError.classList.remove("is-hidden");
    } else {
      fieldObj.fieldError.textContent = "";
      fieldObj.fieldError.classList.add("is-hidden");
    }
  }

  function renderDoctor(state) {
    clearNode(checksList);
    clearNode(runtimeGrid);

    if (state.doctorLoading && !state.doctor) {
      doctorSummaryBadge.className = "status-badge status-muted";
      doctorSummaryBadge.textContent = "Checking…";
      checksList.appendChild(makeEl(doc, "li", "empty-state", "Querying local host readiness…"));
      runtimeGrid.appendChild(makeEl(doc, "div", "empty-state", "Loading Lima/VZ runtime limits…"));
      return;
    }

    if (state.doctorError) {
      doctorSummaryBadge.className = "status-badge status-err";
      doctorSummaryBadge.textContent = "Offline";
      checksList.appendChild(makeEl(doc, "li", "error-callout", state.doctorError));
      runtimeGrid.appendChild(makeEl(doc, "div", "empty-state", "Runtime limits unavailable while doctor is offline."));
      return;
    }

    const doctor = state.doctor;
    if (!doctor) {
      doctorSummaryBadge.className = "status-badge status-muted";
      doctorSummaryBadge.textContent = "Pending";
      checksList.appendChild(makeEl(doc, "li", "empty-state", "Awaiting host doctor report…"));
      runtimeGrid.appendChild(makeEl(doc, "div", "empty-state", "No runtime limits loaded yet."));
      return;
    }

    doctorSummaryBadge.className = `status-badge ${doctor.ok ? "status-ok" : "status-warn"}`;
    doctorSummaryBadge.textContent = doctor.ok ? "All Checks Passed" : "Attention Needed";

    const checks = Array.isArray(doctor.checks) ? doctor.checks : [];
    if (checks.length === 0) {
      checksList.appendChild(makeEl(doc, "li", "empty-state", "No doctor checks reported."));
    } else {
      for (const check of checks) {
        const li = makeEl(doc, "li", "check-item");
        const meta = makeEl(doc, "div", "check-meta");
        meta.appendChild(makeEl(doc, "span", "check-name", String(check.name ?? "check")));
        meta.appendChild(makeEl(doc, "span", "check-details", String(check.details ?? "")));
        const badge = makeEl(
          doc,
          "span",
          `status-badge ${check.passed ? "status-ok" : "status-err"}`,
          check.passed ? "PASS" : "FAIL",
        );
        li.appendChild(meta);
        li.appendChild(badge);
        checksList.appendChild(li);
      }
    }

    const rt = doctor.runtime;
    if (!rt || typeof rt !== "object") {
      runtimeGrid.appendChild(
        makeEl(doc, "div", "empty-state", "Lima/VZ runtime limits not reported by sidecar."),
      );
      return;
    }

    const limitEntries = [
      ["Driver", String(rt.driver ?? "—")],
      ["Arch", String(rt.arch ?? "—")],
      ["CPUs", rt.cpus !== undefined ? String(rt.cpus) : "—"],
      ["Memory", String(rt.memory ?? "—")],
      ["Disk", String(rt.disk ?? "—")],
      ["Concurrency", rt.concurrency !== undefined ? String(rt.concurrency) : "—"],
    ];

    for (const [label, value] of limitEntries) {
      const cell = makeEl(doc, "div", "ht-runtime-cell");
      cell.appendChild(makeEl(doc, "dt", "ht-runtime-label", label));
      cell.appendChild(makeEl(doc, "dd", "ht-runtime-value mono", value));
      runtimeGrid.appendChild(cell);
    }
  }

  function renderProjects(state) {
    clearNode(projectsListEl);

    if (state.projectsError) {
      projectsCountChip.textContent = "offline";
      projectsListEl.appendChild(makeEl(doc, "p", "error-callout", state.projectsError));
      return;
    }

    if (state.projectsLoading && state.projects.length === 0) {
      projectsCountChip.textContent = "loading…";
      projectsListEl.appendChild(makeEl(doc, "p", "empty-state", "Loading durable local projects…"));
      return;
    }

    const count = state.projects.length;
    projectsCountChip.textContent = `${count} ${count === 1 ? "project" : "projects"}`;

    if (count === 0) {
      projectsListEl.appendChild(
        makeEl(
          doc,
          "p",
          "empty-state",
          "No durable projects found yet. Enter a new Project ID in Create Durable Task to bootstrap one.",
        ),
      );
      return;
    }

    for (const project of state.projects) {
      const isSelected = project.id === state.selectedProjectId;
      const btn = makeEl(
        doc,
        "button",
        `ht-project-btn${isSelected ? " is-selected" : ""}`,
      );
      btn.type = "button";
      btn.setAttribute("data-project-id", project.id);
      if (isSelected) {
        btn.setAttribute("aria-pressed", "true");
      } else {
        btn.setAttribute("aria-pressed", "false");
      }

      btn.appendChild(makeEl(doc, "span", "project-id", project.id));
      const metaText =
        typeof project.task_count === "number"
          ? `${project.task_count} ${project.task_count === 1 ? "task" : "tasks"}`
          : "Durable project";
      btn.appendChild(makeEl(doc, "span", "project-meta", metaText));

      btn.addEventListener("click", () => {
        void controller.selectProject(project.id);
      });
      projectsListEl.appendChild(btn);
    }
  }

  function renderTasks(state) {
    clearNode(tasksListEl);

    tasksProjectBadge.textContent = state.selectedProjectId
      ? `Project: ${state.selectedProjectId}`
      : "No project selected";

    reconcileBtn.disabled = !state.selectedProjectId || state.reconciling || state.loading;
    reconcileBtn.textContent = state.reconciling ? "Reconciling…" : "Reconcile Project";

    if (!state.selectedProjectId) {
      tasksListEl.appendChild(
        makeEl(doc, "p", "empty-state", "Select a project or create a durable task to inspect its status axes."),
      );
      return;
    }

    if (state.tasksLoading && state.tasks.length === 0) {
      tasksListEl.appendChild(
        makeEl(doc, "p", "empty-state", `Loading durable tasks for ${state.selectedProjectId}…`),
      );
      return;
    }

    if (state.tasksError) {
      tasksListEl.appendChild(makeEl(doc, "p", "error-callout", state.tasksError));
      return;
    }

    if (state.tasks.length === 0) {
      tasksListEl.appendChild(
        makeEl(
          doc,
          "p",
          "empty-state",
          `No durable tasks tracked in project "${state.selectedProjectId}" yet.`,
        ),
      );
      return;
    }

    for (const task of state.tasks) {
      const isSelected = task.id === state.selectedTaskId;
      const row = makeEl(
        doc,
        "button",
        `ht-task-row${isSelected ? " is-selected" : ""}`,
      );
      row.type = "button";
      row.setAttribute("data-task-id", task.id);
      row.setAttribute("aria-pressed", isSelected ? "true" : "false");

      const topLine = makeEl(doc, "div", "ht-task-row-top");
      topLine.appendChild(makeEl(doc, "span", "ht-task-id mono", task.id));
      topLine.appendChild(makeEl(doc, "span", "ht-task-title", task.title || "(untitled task)"));
      row.appendChild(topLine);

      row.appendChild(buildThreeAxisGroup(doc, task));

      row.addEventListener("click", () => {
        void controller.selectTask(state.selectedProjectId, task.id);
      });
      tasksListEl.appendChild(row);
    }
  }

  function renderTaskDetail(state) {
    clearNode(detailBody);

    if (state.taskDetailLoading) {
      detailTaskChip.textContent = state.selectedTaskId ? `Loading ${state.selectedTaskId}…` : "Loading…";
      detailBody.appendChild(makeEl(doc, "p", "empty-state", "Loading task detail, lease summary, and attempts…"));
      return;
    }

    if (state.taskDetailError) {
      detailTaskChip.textContent = "Error";
      detailBody.appendChild(makeEl(doc, "p", "error-callout", state.taskDetailError));
      return;
    }

    const detail = state.selectedTaskDetail;
    if (!detail) {
      detailTaskChip.textContent = "None selected";
      detailBody.appendChild(
        makeEl(doc, "p", "empty-state", "Click any task to inspect its three status axes, token-free lease, and uncertain operations."),
      );
      return;
    }

    detailTaskChip.textContent = `${detail.project_id} / ${detail.id}`;

    const headBlock = makeEl(doc, "div", "ht-detail-head");
    headBlock.appendChild(makeEl(doc, "h3", "ht-detail-title", detail.title || detail.id));
    if (detail.description) {
      headBlock.appendChild(makeEl(doc, "p", "ht-detail-desc", detail.description));
    }
    headBlock.appendChild(buildThreeAxisGroup(doc, detail));
    detailBody.appendChild(headBlock);

    // Token-free Active Lease Indicator
    const lease = extractLeaseIndicator(detail);
    const leaseBox = makeEl(doc, "div", "ht-subpanel");
    const leaseHeader = makeEl(doc, "div", "ht-subpanel-header");
    leaseHeader.appendChild(makeEl(doc, "h4", "ht-subpanel-title", "Active Lease Indicator (Token-Free)"));
    const leaseBadgeVariant = lease.active ? "status-ok" : "status-muted";
    const leaseBadgeText = lease.active
      ? "Lease Active"
      : lease.present
        ? "Lease Inactive"
        : "No Active Lease";
    leaseHeader.appendChild(makeEl(doc, "span", `status-badge ${leaseBadgeVariant}`, leaseBadgeText));
    leaseBox.appendChild(leaseHeader);

    if (lease.present) {
      const kv = makeEl(doc, "dl", "kv-list");
      const rows = [
        ["Owner", lease.owner ?? "—"],
        ["Active", lease.active ? "true" : "false"],
        ["Expires At", lease.expires_at ?? "—"],
        ["Heartbeat At", lease.heartbeat_at ?? "—"],
      ];
      for (const [k, v] of rows) {
        const row = makeEl(doc, "div", "kv-row");
        row.appendChild(makeEl(doc, "dt", "", k));
        row.appendChild(makeEl(doc, "dd", "mono", v));
        kv.appendChild(row);
      }
      leaseBox.appendChild(kv);
    } else {
      leaseBox.appendChild(
        makeEl(doc, "p", "empty-state", "No worker currently holds a durable lease for this task."),
      );
    }
    detailBody.appendChild(leaseBox);

    // Uncertain Operations Alert (OutcomeUnknown)
    const unknownOps = extractUnknownUncertainOps(detail);
    const uncertainBox = makeEl(
      doc,
      "div",
      `ht-subpanel ${unknownOps.length > 0 ? "ht-uncertain-alert" : ""}`,
    );
    const uncertainHeader = makeEl(doc, "div", "ht-subpanel-header");
    uncertainHeader.appendChild(makeEl(doc, "h4", "ht-subpanel-title", "Uncertain External Operations"));
    if (unknownOps.length > 0) {
      uncertainHeader.appendChild(
        makeEl(
          doc,
          "span",
          "status-badge status-err",
          "OutcomeUnknown — Human Reconciliation Required",
        ),
      );
    } else {
      uncertainHeader.appendChild(
        makeEl(doc, "span", "status-badge status-ok", "No Unresolved Ops"),
      );
    }
    uncertainBox.appendChild(uncertainHeader);

    if (unknownOps.length === 0) {
      uncertainBox.appendChild(
        makeEl(doc, "p", "empty-state", "Zero uncertain external operations with OutcomeUnknown."),
      );
    } else {
      const opList = makeEl(doc, "ul", "ht-uncertain-list");
      for (const item of unknownOps) {
        const li = makeEl(doc, "li", "ht-uncertain-item");
        const top = makeEl(doc, "div", "ht-uncertain-top");
        top.appendChild(
          makeEl(
            doc,
            "span",
            "mono",
            `${item.op.id} (${item.op.kind}) · attempt #${item.attempt_number}`,
          ),
        );
        top.appendChild(makeEl(doc, "span", "status-badge status-err", "unknown"));
        li.appendChild(top);
        if (item.op.intent) {
          li.appendChild(makeEl(doc, "p", "ht-uncertain-intent", item.op.intent));
        }
        if (item.op.notes) {
          li.appendChild(makeEl(doc, "p", "ht-uncertain-notes", item.op.notes));
        }
        opList.appendChild(li);
      }
      uncertainBox.appendChild(opList);
    }
    detailBody.appendChild(uncertainBox);
  }

  function renderReconcileOutcomes(state) {
    clearNode(reconcileBody);

    if (state.reconciling) {
      reconcileSummaryChip.textContent = "Reconciling…";
      reconcileBody.appendChild(
        makeEl(doc, "p", "empty-state", "Running durable reconciliation against local state…"),
      );
      return;
    }

    if (state.reconcileError) {
      reconcileSummaryChip.textContent = "Failed";
      reconcileBody.appendChild(makeEl(doc, "p", "error-callout", state.reconcileError));
      return;
    }

    const result = state.reconcileResult;
    if (!result) {
      reconcileSummaryChip.textContent = "Idle";
      reconcileBody.appendChild(
        makeEl(
          doc,
          "p",
          "empty-state",
          "Run Reconcile Project after host wake or interruption to inspect safe_resume, escalate_human, quarantine_orphan, still_active, and noop outcomes.",
        ),
      );
      return;
    }

    const outcomes = Array.isArray(result.outcomes) ? result.outcomes : [];
    reconcileSummaryChip.textContent = `${outcomes.length} ${outcomes.length === 1 ? "outcome" : "outcomes"}`;

    if (result.host_availability_note) {
      reconcileBody.appendChild(
        makeEl(doc, "p", "ht-reconcile-note", result.host_availability_note),
      );
    }

    if (outcomes.length === 0) {
      reconcileBody.appendChild(
        makeEl(doc, "p", "empty-state", `No tasks required reconciliation in project "${result.project_id}".`),
      );
      return;
    }

    const list = makeEl(doc, "ul", "ht-outcome-list");
    for (const outcome of outcomes) {
      const actionMeta = getReconcileActionMeta(outcome.action);
      const li = makeEl(doc, "li", "ht-outcome-item");

      const top = makeEl(doc, "div", "ht-outcome-top");
      top.appendChild(makeEl(doc, "span", "mono ht-outcome-task", outcome.task_id));
      top.appendChild(
        makeEl(
          doc,
          "span",
          "mono ht-outcome-transition",
          `${outcome.previous_status} -> ${outcome.new_status}`,
        ),
      );
      top.appendChild(
        makeEl(doc, "span", `status-badge status-${actionMeta.variant}`, actionMeta.label),
      );
      li.appendChild(top);

      if (outcome.reason) {
        li.appendChild(makeEl(doc, "p", "ht-outcome-reason", outcome.reason));
      }

      if (
        Array.isArray(outcome.unresolved_uncertain_ops) &&
        outcome.unresolved_uncertain_ops.length > 0
      ) {
        li.appendChild(
          makeEl(
            doc,
            "p",
            "ht-outcome-ops mono",
            `Unresolved uncertain ops: ${outcome.unresolved_uncertain_ops.join(", ")}`,
          ),
        );
      }

      if (outcome.orphan_terminated || outcome.sandbox_cleaned) {
        const flags = [];
        if (outcome.orphan_terminated) {
          flags.push("orphan_terminated");
        }
        if (outcome.sandbox_cleaned) {
          flags.push("sandbox_cleaned");
        }
        li.appendChild(makeEl(doc, "p", "ht-outcome-flags mono", `Cleanup: ${flags.join(", ")}`));
      }

      if (outcome.host_availability_note) {
        li.appendChild(
          makeEl(doc, "p", "ht-outcome-availability", outcome.host_availability_note),
        );
      }

      list.appendChild(li);
    }
    reconcileBody.appendChild(list);
  }

  function renderCreateFormFeedback(state) {
    createSubmitBtn.disabled = state.creatingTask;
    createSubmitBtn.textContent = state.creatingTask ? "Creating…" : "Create Durable Task";

    const fe = state.createTaskFieldErrors || {};
    setFieldError(projectIdField, fe.project_id ?? "");
    setFieldError(taskIdField, fe.id ?? "");
    setFieldError(titleField, fe.title ?? "");
    setFieldError(descField, fe.description ?? "");
    setFieldError(budgetField, fe.budget_usd ?? "");
    setFieldError(actorField, fe.actor ?? "");

    if (state.createTaskError) {
      createFeedback.className = "error-callout";
      createFeedback.textContent = state.createTaskError;
    } else if (state.lastCreatedTask) {
      createFeedback.className = "ht-success-callout";
      createFeedback.textContent = `Created task ${state.lastCreatedTask.id} in project ${state.lastCreatedTask.project_id}.`;
    } else {
      createFeedback.className = "ht-form-feedback is-hidden";
      createFeedback.textContent = "";
    }

    if (
      state.selectedProjectId &&
      (projectIdField.input.value === "" || projectIdField.input.value === lastAutoFilledProjectId)
    ) {
      projectIdField.input.value = state.selectedProjectId;
      lastAutoFilledProjectId = state.selectedProjectId;
    }
  }

  function render(state) {
    disclosureText.textContent = state.hostAvailabilityNote || DEFAULT_HOST_AVAILABILITY_NOTE;
    renderDoctor(state);
    renderProjects(state);
    renderTasks(state);
    renderTaskDetail(state);
    renderReconcileOutcomes(state);
    renderCreateFormFeedback(state);
  }

  const unsubscribe = controller.subscribe(render);
  render(controller.getState());

  return {
    controller,
    refresh: () => controller.hydrate(),
    destroy() {
      unsubscribe();
      clearNode(rootEl);
    },
  };
}
