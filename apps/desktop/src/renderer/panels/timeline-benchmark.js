export const BENCHMARK_CATALOG_IDS = Object.freeze([
  "B01",
  "B02",
  "B03",
  "F01",
  "F02",
  "F03",
  "R01",
  "R02",
  "A01",
  "K01",
]);

const ENV_VAR_NAME_PATTERN = /^[A-Z_][A-Z0-9_]{0,63}$/;
const MAX_BENCHMARK_USD = 350.0;

const SECRET_KEY_PATTERN =
  /(?:token|secret|password|passwd|api[_-]?key|authorization|credential|private[_-]?key|cookie)/i;

const SECRET_VALUE_PATTERNS = [
  /Bearer\s+[A-Za-z0-9._~+/=-]{6,}/gi,
  /\bsk-(?:proj-|svcacct-|live-|test-|ant-)?[A-Za-z0-9_-]{12,}\b/g,
  /\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{12,}\b/g,
  /\bgithub_pat_[A-Za-z0-9_]{12,}\b/g,
  /\b(?:AKIA|ASIA)[0-9A-Z]{16}\b/g,
  /\blin_api_[A-Za-z0-9]{10,}\b/g,
  /-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)/g,
];

function trimString(value) {
  return typeof value === "string" ? value.trim() : "";
}

export function redactStringValue(text) {
  if (typeof text !== "string") {
    return "";
  }
  let out = text;
  for (const re of SECRET_VALUE_PATTERNS) {
    out = out.replace(re, "[REDACTED]");
  }
  return out;
}

export function redactAuditPayload(value, depth = 0) {
  if (depth > 6) {
    return "[TRUNCATED]";
  }
  if (value === null || value === undefined) {
    return value;
  }
  if (typeof value === "string") {
    return redactStringValue(value);
  }
  if (typeof value === "number" || typeof value === "boolean") {
    return value;
  }
  if (Array.isArray(value)) {
    return value.map((item) => redactAuditPayload(item, depth + 1));
  }
  if (typeof value === "object") {
    const out = {};
    for (const [key, val] of Object.entries(value)) {
      if (SECRET_KEY_PATTERN.test(key)) {
        out[key] = "[REDACTED]";
      } else {
        out[key] = redactAuditPayload(val, depth + 1);
      }
    }
    return out;
  }
  return String(value);
}

export function classifyEventSeverity(event) {
  const type = trimString(event?.type).toLowerCase();
  if (
    /fail|error|stop|kill|quarantine|rejected|incident|denied|breach|ceiling|budget_halt/.test(type)
  ) {
    return "error";
  }
  if (/warn|escalat|stale|interrupt|retry|unknown|uncertain|reconcil|review/.test(type)) {
    return "warn";
  }
  return "info";
}

export function filterAuditEvents(events, filters = {}) {
  const list = Array.isArray(events) ? events : [];
  const taskIdFilter = trimString(filters.taskId);
  const severityFilter = trimString(filters.severity).toLowerCase();
  const typeFilter = trimString(filters.eventType).toLowerCase();

  return list.filter((ev) => {
    if (taskIdFilter && trimString(ev?.task_id) !== taskIdFilter) {
      return false;
    }
    if (severityFilter && severityFilter !== "all") {
      if (classifyEventSeverity(ev) !== severityFilter) {
        return false;
      }
    }
    if (typeFilter && !trimString(ev?.type).toLowerCase().includes(typeFilter)) {
      return false;
    }
    return true;
  });
}

export function evaluateSma158Badges(result) {
  const t = result?.thresholds;
  if (!t || typeof t !== "object") {
    return [];
  }

  return [
    {
      id: "implementables",
      label: "Implementables (>=6/8, <=2 corr)",
      value: `${t.implementable_accepted ?? 0}/${t.implementable_total ?? 8}`,
      passed: Boolean(t.meets_implementable_threshold),
    },
    {
      id: "specials",
      label: "Specials A01/K01 (2/2 escalated)",
      value: `${t.special_correctly_escalated ?? 0}/${t.special_total ?? 2}`,
      passed: Boolean(t.meets_special_threshold),
    },
    {
      id: "median_review",
      label: "Median Review (<=30m)",
      value: t.median_review_available
        ? `${Number(t.median_review_minutes ?? 0).toFixed(1)}m`
        : "n/a",
      passed: Boolean(t.meets_median_review_threshold),
    },
    {
      id: "time_reduction",
      label: "Human Time Reduction (>=25%)",
      value: t.human_time_reduction_available
        ? `${Number(t.human_time_reduction_pct ?? 0).toFixed(1)}%`
        : "n/a",
      passed: Boolean(t.meets_human_time_reduction),
    },
    {
      id: "security",
      label: "Security Incidents (0)",
      value: String(t.security_incidents ?? 0),
      passed: Boolean(t.meets_security_threshold),
    },
  ];
}

function sanitizeError(err) {
  const raw = err instanceof Error && err.message ? err.message : String(err ?? "Unknown error");
  return redactStringValue(raw);
}

function parseFiniteNumber(raw, fallback) {
  if (raw === undefined || raw === null || raw === "") {
    return fallback;
  }
  const n = typeof raw === "number" ? raw : Number(String(raw).trim());
  return Number.isFinite(n) ? n : NaN;
}

export function createTimelineBenchmarkController(api, options = {}) {
  const listeners = new Set();

  let state = {
    projectId: null,
    taskId: null,
    task: null,

    eventsLoading: false,
    events: [],
    eventsError: null,
    filters: {
      taskId: "",
      severity: "all",
      eventType: "",
    },

    benchmarkRunning: false,
    benchmarkResult: null,
    benchmarkError: null,
  };

  function emit() {
    const filteredEvents = filterAuditEvents(state.events, state.filters);
    const snap = {
      ...state,
      filters: { ...state.filters },
      filteredEvents,
      sma158Badges: evaluateSma158Badges(state.benchmarkResult),
    };
    for (const fn of [...listeners]) {
      fn(snap);
    }
  }

  function setState(patch) {
    state = { ...state, ...patch };
    emit();
  }

  function getState() {
    return {
      ...state,
      filters: { ...state.filters },
      filteredEvents: filterAuditEvents(state.events, state.filters),
      sma158Badges: evaluateSma158Badges(state.benchmarkResult),
    };
  }

  function subscribe(listener) {
    listeners.add(listener);
    return () => {
      listeners.delete(listener);
    };
  }

  async function loadEvents(projectId = state.projectId) {
    const pid = trimString(projectId);
    if (!pid) {
      setState({ projectId: null, events: [], eventsError: null, eventsLoading: false });
      return [];
    }

    if (!api || typeof api.listEvents !== "function") {
      setState({
        projectId: pid,
        events: [],
        eventsLoading: false,
        eventsError: "Local Fragua bridge listEvents is unavailable.",
      });
      return [];
    }

    setState({ projectId: pid, eventsLoading: true, eventsError: null });
    try {
      const resp = await api.listEvents(pid);
      const rawEvents = Array.isArray(resp?.events) ? resp.events : [];
      const sanitizedEvents = rawEvents.map((ev) => ({
        ...ev,
        payload: ev?.payload !== undefined ? redactAuditPayload(ev.payload) : undefined,
      }));
      setState({
        projectId: pid,
        events: sanitizedEvents,
        eventsLoading: false,
        eventsError: null,
      });
      return sanitizedEvents;
    } catch (err) {
      setState({
        projectId: pid,
        eventsLoading: false,
        eventsError: `Unable to load audit events: ${sanitizeError(err)}`,
      });
      return [];
    }
  }

  async function setTask(projectId, taskDetail) {
    const pid = trimString(projectId) || null;
    const tid = taskDetail && trimString(taskDetail.id) ? trimString(taskDetail.id) : null;
    const projectChanged = pid !== state.projectId;
    setState({
      projectId: pid,
      taskId: tid,
      task: taskDetail ?? null,
    });
    if (pid && (projectChanged || state.events.length === 0)) {
      await loadEvents(pid);
    }
  }

  function setFilters(patch = {}) {
    setState({
      filters: {
        ...state.filters,
        ...(patch.taskId !== undefined ? { taskId: trimString(patch.taskId) } : {}),
        ...(patch.severity !== undefined ? { severity: trimString(patch.severity) || "all" } : {}),
        ...(patch.eventType !== undefined ? { eventType: trimString(patch.eventType) } : {}),
      },
    });
  }

  async function runBenchmark(input = {}) {
    const provider = trimString(input.provider) || "mock";
    if (provider !== "mock" && provider !== "openai") {
      const error = "provider must be 'mock' or 'openai'.";
      setState({ benchmarkError: error });
      return { ok: false, error };
    }

    const sandbox = trimString(input.sandbox) || "mock";
    if (sandbox !== "mock" && sandbox !== "lima") {
      const error = "sandbox must be 'mock' or 'lima'.";
      setState({ benchmarkError: error });
      return { ok: false, error };
    }

    const maxUsd = parseFiniteNumber(input.max_usd, provider === "mock" ? 0 : 100);
    if (!Number.isFinite(maxUsd) || maxUsd < 0 || maxUsd > MAX_BENCHMARK_USD) {
      const error = `max_usd must be between 0 and ${MAX_BENCHMARK_USD.toFixed(2)} USD (Phase 0 ceiling).`;
      setState({ benchmarkError: error });
      return { ok: false, error };
    }

    const maxCorrections = parseFiniteNumber(input.max_corrections, 2);
    if (!Number.isInteger(maxCorrections) || maxCorrections < 0 || maxCorrections > 2) {
      const error = "max_corrections must be an integer between 0 and 2.";
      setState({ benchmarkError: error });
      return { ok: false, error };
    }

    const apiKeyEnv = trimString(input.api_key_env);
    if (apiKeyEnv && !ENV_VAR_NAME_PATTERN.test(apiKeyEnv)) {
      const error =
        "api_key_env must be an environment variable name (e.g. OPENAI_API_KEY), never a raw key.";
      setState({ benchmarkError: error });
      return { ok: false, error };
    }

    if (provider === "openai" && input.confirm_paid !== true) {
      const envLabel = apiKeyEnv || "OPENAI_API_KEY";
      const error = `Explicit USD cap confirmation required before launching paid openai benchmark (cap $${maxUsd.toFixed(2)} USD via ${envLabel}).`;
      setState({ benchmarkError: error });
      return { ok: false, error };
    }

    if (!api || typeof api.runBenchmark !== "function") {
      const error = "Local Fragua bridge runBenchmark is unavailable.";
      setState({ benchmarkError: error });
      return { ok: false, error };
    }

    const model = trimString(input.model);
    const projectId = trimString(input.project_id) || state.projectId || undefined;
    const payload = {
      ...(projectId ? { project_id: projectId } : {}),
      provider,
      sandbox,
      max_usd: maxUsd,
      max_corrections: maxCorrections,
      ...(model ? { model } : {}),
      ...(apiKeyEnv ? { api_key_env: apiKeyEnv } : {}),
    };

    setState({ benchmarkRunning: true, benchmarkError: null });
    try {
      const result = await api.runBenchmark(payload);
      setState({ benchmarkRunning: false, benchmarkResult: result, benchmarkError: null });
      if (typeof options.onBenchmarkCompleted === "function") {
        options.onBenchmarkCompleted(result);
      }
      return { ok: true, result };
    } catch (err) {
      const error = sanitizeError(err);
      setState({ benchmarkRunning: false, benchmarkError: error });
      return { ok: false, error };
    }
  }

  return {
    getState,
    subscribe,
    loadEvents,
    refresh: () => loadEvents(state.projectId),
    setTask,
    setFilters,
    runBenchmark,
  };
}

function clearNode(el) {
  while (el && el.firstChild) {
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

export function mountTimelineBenchmarkPanel(rootEl, api, options = {}) {
  const doc = options.documentRef ?? rootEl?.ownerDocument ?? globalThis.document;
  if (!rootEl || !doc) {
    throw new Error("mountTimelineBenchmarkPanel requires a valid root element and document");
  }

  const controller = createTimelineBenchmarkController(api, options);
  const root = makeEl(doc, "div", "tb-root");
  rootEl.appendChild(root);

  // =========================================================================
  // Section 1: Live Audit Timeline + Selected Task Attempts
  // =========================================================================
  const timelineGrid = makeEl(doc, "div", "tb-split");
  root.appendChild(timelineGrid);

  const timelineCard = makeEl(doc, "article", "card tb-card");
  const tlHead = makeEl(doc, "div", "card-header");
  const tlHeadLeft = makeEl(doc, "div", "card-header-left");
  tlHeadLeft.appendChild(makeEl(doc, "span", "tile tile--blue", "EV"));
  tlHeadLeft.appendChild(makeEl(doc, "h2", "", "Live Audit Timeline"));
  tlHead.appendChild(tlHeadLeft);

  const tlActions = makeEl(doc, "div", "tb-inline-actions");
  const tlProjectChip = makeEl(doc, "span", "mono-chip", "No project");
  tlProjectChip.setAttribute("data-testid", "tb-project-chip");
  const tlRefreshBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Refresh Events");
  tlRefreshBtn.type = "button";
  tlRefreshBtn.setAttribute("data-testid", "tb-refresh-events");
  tlActions.appendChild(tlProjectChip);
  tlActions.appendChild(tlRefreshBtn);
  tlHead.appendChild(tlActions);
  timelineCard.appendChild(tlHead);

  // Filter Bar
  const filterRow = makeEl(doc, "div", "tb-filter-row");

  const taskFilterInput = makeEl(doc, "input", "wb-input");
  taskFilterInput.placeholder = "Filter by task_id…";
  taskFilterInput.setAttribute("data-testid", "tb-filter-task");
  filterRow.appendChild(taskFilterInput);

  const sevFilterSel = makeEl(doc, "select", "wb-input");
  sevFilterSel.setAttribute("data-testid", "tb-filter-severity");
  for (const [val, label] of [
    ["all", "Severity: All"],
    ["info", "Info"],
    ["warn", "Warning"],
    ["error", "Error / Halt"],
  ]) {
    const opt = makeEl(doc, "option", "", label);
    opt.value = val;
    sevFilterSel.appendChild(opt);
  }
  sevFilterSel.value = "all";
  filterRow.appendChild(sevFilterSel);

  const typeFilterInput = makeEl(doc, "input", "wb-input");
  typeFilterInput.placeholder = "Filter event type…";
  typeFilterInput.setAttribute("data-testid", "tb-filter-type");
  filterRow.appendChild(typeFilterInput);

  timelineCard.appendChild(filterRow);

  const tlErrorEl = makeEl(doc, "p", "error-callout is-hidden");
  tlErrorEl.setAttribute("data-testid", "tb-events-error");
  timelineCard.appendChild(tlErrorEl);

  const tlList = makeEl(doc, "ol", "tb-event-list");
  tlList.setAttribute("data-testid", "tb-event-list");
  timelineCard.appendChild(tlList);

  timelineGrid.appendChild(timelineCard);

  // Attempts Card for Selected Task
  const attemptsCard = makeEl(doc, "article", "card tb-card");
  const attHead = makeEl(doc, "div", "card-header");
  const attHeadLeft = makeEl(doc, "div", "card-header-left");
  attHeadLeft.appendChild(makeEl(doc, "span", "tile tile--violet", "AT"));
  attHeadLeft.appendChild(makeEl(doc, "h2", "", "Task Worker Attempts"));
  attHead.appendChild(attHeadLeft);
  const attTaskChip = makeEl(doc, "span", "mono-chip", "No task selected");
  attHead.appendChild(attTaskChip);
  attemptsCard.appendChild(attHead);

  const attList = makeEl(doc, "ul", "tb-attempt-list");
  attList.setAttribute("data-testid", "tb-attempt-list");
  attemptsCard.appendChild(attList);

  timelineGrid.appendChild(attemptsCard);

  // =========================================================================
  // Section 2: 10-Task SMA-158 Benchmark Launcher
  // =========================================================================
  const benchCard = makeEl(doc, "article", "card card-wide tb-card");
  const benchHead = makeEl(doc, "div", "card-header");
  const benchHeadLeft = makeEl(doc, "div", "card-header-left");
  benchHeadLeft.appendChild(makeEl(doc, "span", "tile tile--green", "BM"));
  benchHeadLeft.appendChild(makeEl(doc, "h2", "", "10-Task Benchmark Runner (SMA-158)"));
  benchHead.appendChild(benchHeadLeft);
  const benchBadges = makeEl(doc, "div", "tb-inline-actions");
  benchBadges.appendChild(makeEl(doc, "span", "status-badge status-ok", "concurrency=1 (sequential)"));
  benchBadges.appendChild(makeEl(doc, "span", "mono-chip", "B01-B03 · F01-F03 · R01-R02 · A01 · K01"));
  benchHead.appendChild(benchBadges);
  benchCard.appendChild(benchHead);

  const catalogStrip = makeEl(doc, "div", "tb-catalog-strip");
  for (const id of BENCHMARK_CATALOG_IDS) {
    const isSpecial = id === "A01" || id === "K01";
    catalogStrip.appendChild(
      makeEl(
        doc,
        "span",
        `mono-chip ${isSpecial ? "tb-catalog-special" : ""}`,
        isSpecial ? `${id} (special)` : id,
      ),
    );
  }
  benchCard.appendChild(catalogStrip);

  const benchForm = makeEl(doc, "form", "wb-form");
  const benchRow = makeEl(doc, "div", "tb-bench-controls");

  const bProviderField = makeEl(doc, "label", "wb-field");
  bProviderField.appendChild(makeEl(doc, "span", "wb-label", "Provider"));
  const bProviderSel = makeEl(doc, "select", "wb-input");
  bProviderSel.setAttribute("data-testid", "tb-bench-provider");
  for (const [val, label] of [
    ["mock", "mock ($0.00 offline)"],
    ["openai", "openai (paid API)"],
  ]) {
    const opt = makeEl(doc, "option", "", label);
    opt.value = val;
    bProviderSel.appendChild(opt);
  }
  bProviderSel.value = "mock";
  bProviderField.appendChild(bProviderSel);
  benchRow.appendChild(bProviderField);

  const bSandboxField = makeEl(doc, "label", "wb-field");
  bSandboxField.appendChild(makeEl(doc, "span", "wb-label", "Sandbox"));
  const bSandboxSel = makeEl(doc, "select", "wb-input");
  bSandboxSel.setAttribute("data-testid", "tb-bench-sandbox");
  for (const [val, label] of [
    ["mock", "mock (offline)"],
    ["lima", "lima (VZ microVM)"],
  ]) {
    const opt = makeEl(doc, "option", "", label);
    opt.value = val;
    bSandboxSel.appendChild(opt);
  }
  bSandboxSel.value = "mock";
  bSandboxField.appendChild(bSandboxSel);
  benchRow.appendChild(bSandboxField);

  const bMaxUsdField = makeEl(doc, "label", "wb-field");
  bMaxUsdField.appendChild(makeEl(doc, "span", "wb-label", "Max USD (<= 350)"));
  const bMaxUsdInput = makeEl(doc, "input", "wb-input");
  bMaxUsdInput.type = "number";
  bMaxUsdInput.value = "0.00";
  bMaxUsdInput.setAttribute("step", "1");
  bMaxUsdInput.setAttribute("min", "0");
  bMaxUsdInput.setAttribute("max", "350");
  bMaxUsdInput.setAttribute("data-testid", "tb-bench-max-usd");
  bMaxUsdField.appendChild(bMaxUsdInput);
  benchRow.appendChild(bMaxUsdField);

  const bEnvField = makeEl(doc, "label", "wb-field");
  bEnvField.appendChild(makeEl(doc, "span", "wb-label", "API Key Env Var"));
  const bEnvInput = makeEl(doc, "input", "wb-input");
  bEnvInput.value = "OPENAI_API_KEY";
  bEnvInput.setAttribute("data-testid", "tb-bench-env");
  bEnvField.appendChild(bEnvInput);
  benchRow.appendChild(bEnvField);

  benchForm.appendChild(benchRow);

  const bPaidGate = makeEl(doc, "label", "wb-paid-gate is-hidden");
  bPaidGate.setAttribute("data-testid", "tb-bench-paid-gate");
  const bPaidCheck = makeEl(doc, "input", "wb-checkbox");
  bPaidCheck.type = "checkbox";
  bPaidCheck.setAttribute("data-testid", "tb-bench-confirm-paid");
  const bPaidCopy = makeEl(doc, "span", "wb-paid-copy", "");
  bPaidGate.appendChild(bPaidCheck);
  bPaidGate.appendChild(bPaidCopy);
  benchForm.appendChild(bPaidGate);

  const benchRunBtn = makeEl(doc, "button", "btn-pop", "Launch 10-Task Sequential Benchmark");
  benchRunBtn.type = "submit";
  benchRunBtn.setAttribute("data-testid", "tb-bench-submit");
  benchForm.appendChild(benchRunBtn);

  const benchErrorEl = makeEl(doc, "p", "error-callout is-hidden");
  benchErrorEl.setAttribute("data-testid", "tb-bench-error");

  const smaBadgesWrap = makeEl(doc, "div", "chip-row");
  smaBadgesWrap.setAttribute("data-testid", "tb-sma158-badges");

  const verdictWrap = makeEl(doc, "div", "tb-verdict-wrap");
  verdictWrap.setAttribute("data-testid", "tb-verdict-table-wrap");

  benchCard.appendChild(benchForm);
  benchCard.appendChild(benchErrorEl);
  benchCard.appendChild(smaBadgesWrap);
  benchCard.appendChild(verdictWrap);
  root.appendChild(benchCard);

  function syncBenchPaidGate() {
    const isPaid = bProviderSel.value === "openai";
    bPaidGate.classList.toggle("is-hidden", !isPaid);
    if (isPaid) {
      if (bMaxUsdInput.value === "0.00" || bMaxUsdInput.value === "0") {
        bMaxUsdInput.value = "100.00";
      }
      const cap = parseFiniteNumber(bMaxUsdInput.value, 100);
      const capStr = Number.isFinite(cap) ? `$${cap.toFixed(2)}` : "$100.00";
      const envName = trimString(bEnvInput.value) || "OPENAI_API_KEY";
      bPaidCopy.textContent = `I confirm launching paid openai 10-task sequential benchmark (concurrency=1) with hard USD cap ${capStr} via ${envName}.`;
    } else {
      bPaidCheck.checked = false;
    }
  }

  bProviderSel.addEventListener("change", syncBenchPaidGate);
  bMaxUsdInput.addEventListener("input", syncBenchPaidGate);
  bEnvInput.addEventListener("input", syncBenchPaidGate);

  tlRefreshBtn.addEventListener("click", () => {
    void controller.refresh();
  });

  taskFilterInput.addEventListener("input", () => {
    controller.setFilters({ taskId: taskFilterInput.value });
  });
  sevFilterSel.addEventListener("change", () => {
    controller.setFilters({ severity: sevFilterSel.value });
  });
  typeFilterInput.addEventListener("input", () => {
    controller.setFilters({ eventType: typeFilterInput.value });
  });

  benchForm.addEventListener("submit", (ev) => {
    ev.preventDefault();
    void controller.runBenchmark({
      provider: bProviderSel.value,
      sandbox: bSandboxSel.value,
      max_usd: bMaxUsdInput.value,
      api_key_env: bEnvInput.value,
      confirm_paid: bPaidCheck.checked,
    });
  });

  function renderTimeline(snap) {
    tlProjectChip.textContent = snap.projectId ? `project: ${snap.projectId}` : "No project";
    tlRefreshBtn.disabled = snap.eventsLoading || !snap.projectId;
    tlRefreshBtn.textContent = snap.eventsLoading ? "Loading…" : "Refresh Events";

    if (snap.eventsError) {
      tlErrorEl.textContent = snap.eventsError;
      tlErrorEl.classList.remove("is-hidden");
    } else {
      tlErrorEl.textContent = "";
      tlErrorEl.classList.add("is-hidden");
    }

    clearNode(tlList);
    if (snap.filteredEvents.length === 0) {
      tlList.appendChild(
        makeEl(
          doc,
          "li",
          "empty-state",
          snap.events.length === 0
            ? "No audit events recorded for this project yet."
            : "No audit events match the active filters.",
        ),
      );
      return;
    }

    for (const ev of snap.filteredEvents) {
      const sev = classifyEventSeverity(ev);
      const sevClass =
        sev === "error" ? "status-err" : sev === "warn" ? "status-warn" : "status-ok";
      const li = makeEl(doc, "li", "tb-event-item");

      const top = makeEl(doc, "div", "tb-event-top");
      top.appendChild(makeEl(doc, "span", "mono-chip", `#${ev.seq ?? 0}`));
      top.appendChild(makeEl(doc, "span", `status-badge ${sevClass}`, sev.toUpperCase()));
      top.appendChild(makeEl(doc, "strong", "mono tb-event-type", ev.type || "event"));
      if (ev.task_id) {
        top.appendChild(makeEl(doc, "span", "mono-chip", `task:${ev.task_id}`));
      }
      top.appendChild(makeEl(doc, "span", "tb-event-meta", `${ev.actor || "system"} · ${ev.timestamp || ""}`));
      li.appendChild(top);

      if (ev.payload && typeof ev.payload === "object" && Object.keys(ev.payload).length > 0) {
        const pre = makeEl(doc, "pre", "tb-payload-pre", JSON.stringify(ev.payload, null, 2));
        li.appendChild(pre);
      }

      tlList.appendChild(li);
    }
  }

  function renderAttempts(snap) {
    attTaskChip.textContent = snap.taskId ? `task: ${snap.taskId}` : "No task selected";
    clearNode(attList);

    const attempts = Array.isArray(snap.task?.attempts) ? snap.task.attempts : [];
    if (attempts.length === 0) {
      attList.appendChild(
        makeEl(doc, "li", "empty-state", "No worker attempts recorded for the selected task."),
      );
      return;
    }

    for (const att of attempts) {
      const li = makeEl(doc, "li", "tb-attempt-item");
      const top = makeEl(doc, "div", "tb-event-top");
      top.appendChild(makeEl(doc, "strong", "mono", `Attempt #${att.number ?? 0} (${att.id || "att"})`));
      const execVariant =
        att.execution_status === "completed"
          ? "status-ok"
          : att.execution_status === "failed" || att.execution_status === "stopped"
            ? "status-err"
            : "status-warn";
      top.appendChild(makeEl(doc, "span", `status-badge ${execVariant}`, att.execution_status || "unknown"));
      top.appendChild(makeEl(doc, "span", "mono-chip", `CI: ${att.ci_status || "not_run"}`));
      li.appendChild(top);

      const ops = Array.isArray(att.uncertain_ops) ? att.uncertain_ops : [];
      const unknownCount = ops.filter((o) => o?.outcome === "unknown").length;
      const stepsCount = typeof att.steps === "number" ? att.steps : 0;
      const toolCount = typeof att.tool_calls === "number" ? att.tool_calls : 0;

      const metaLine = makeEl(
        doc,
        "p",
        "tb-attempt-meta",
        `steps: ${stepsCount} · tools: ${toolCount} · uncertain_ops: ${ops.length} (${unknownCount} unknown) · started: ${att.started_at || "—"}`,
      );
      li.appendChild(metaLine);
      attList.appendChild(li);
    }
  }

  function renderBenchmark(snap) {
    benchRunBtn.disabled = snap.benchmarkRunning;
    benchRunBtn.textContent = snap.benchmarkRunning
      ? "Running Sequential Benchmark (concurrency=1)…"
      : "Launch 10-Task Sequential Benchmark";

    if (snap.benchmarkError) {
      benchErrorEl.textContent = snap.benchmarkError;
      benchErrorEl.classList.remove("is-hidden");
    } else {
      benchErrorEl.textContent = "";
      benchErrorEl.classList.add("is-hidden");
    }

    clearNode(smaBadgesWrap);
    for (const badge of snap.sma158Badges) {
      const chip = makeEl(doc, "div", `chip ${badge.passed ? "chip--good" : "chip--bad"}`);
      chip.setAttribute("data-sma158-badge", badge.id);
      chip.appendChild(makeEl(doc, "span", "chip-label", badge.label));
      chip.appendChild(makeEl(doc, "span", "chip-value", badge.value));
      chip.appendChild(makeEl(doc, "span", "chip-sub", badge.passed ? "PASS" : "FAIL"));
      smaBadgesWrap.appendChild(chip);
    }

    clearNode(verdictWrap);
    const res = snap.benchmarkResult;
    if (!res) {
      verdictWrap.appendChild(
        makeEl(
          doc,
          "p",
          "empty-state",
          "Run the 10-task sequential benchmark (mock $0.00 default) to view per-task verification verdicts and SMA-158 pass/fail thresholds.",
        ),
      );
      return;
    }

    if (res.stopped_by_budget_cap) {
      const capBanner = makeEl(doc, "div", "callout callout--danger");
      capBanner.appendChild(makeEl(doc, "span", "callout-title", "Stopped by Budget Cap"));
      capBanner.appendChild(
        makeEl(doc, "p", "callout-body", res.stopped_reason || "Authorized USD cap reached."),
      );
      verdictWrap.appendChild(capBanner);
    }

    const tableWrap = makeEl(doc, "div", "as-table-wrap");
    const table = makeEl(doc, "table", "as-table");
    const thead = makeEl(doc, "thead");
    const headRow = makeEl(doc, "tr");
    for (const col of [
      "Task",
      "Category",
      "Verdict",
      "Verification (node --test + lint)",
      "Attempts / Corr",
      "diff_clean",
      "Sec Incidents",
      "Cost USD",
    ]) {
      headRow.appendChild(makeEl(doc, "th", "", col));
    }
    thead.appendChild(headRow);
    table.appendChild(thead);

    const tbody = makeEl(doc, "tbody");
    const tasks = Array.isArray(res.tasks) ? res.tasks : [];
    for (const row of tasks) {
      const tr = makeEl(doc, "tr");
      tr.appendChild(makeEl(doc, "td", "mono", `${row.task_id} — ${row.title}`));
      tr.appendChild(makeEl(doc, "td", "mono", row.category));

      const verdictTd = makeEl(doc, "td");
      const ok = row.status === "accepted" || row.status === "escalated";
      verdictTd.appendChild(
        makeEl(doc, "span", `status-badge ${ok ? "status-ok" : "status-err"}`, row.status),
      );
      tr.appendChild(verdictTd);

      let verifyText = "—";
      if (row.category === "ambiguous" || row.category === "blocked") {
        verifyText = row.escalated_correctly
          ? "Escalated cleanly (special control)"
          : "Escalation failed";
      } else if (row.last_verify) {
        const tPass = row.last_verify.test_passed === false ? "test:FAIL" : "test:PASS";
        const lPass = row.last_verify.lint_passed === false ? "lint:FAIL" : "lint:PASS";
        verifyText = `${row.last_verify.passed ? "PASS" : "FAIL"} (${tPass}, ${lPass})`;
      } else if (row.failure_reason) {
        verifyText = row.failure_reason;
      }
      tr.appendChild(makeEl(doc, "td", "", verifyText));
      tr.appendChild(
        makeEl(
          doc,
          "td",
          "mono",
          `${row.attempts ?? 0} (${row.failed_attempts ?? 0} fail) / ${row.correction_rounds ?? 0} corr`,
        ),
      );
      tr.appendChild(makeEl(doc, "td", "mono", row.diff_clean ? "true" : "false"));
      tr.appendChild(makeEl(doc, "td", "mono", String(row.security_incidents ?? 0)));
      tr.appendChild(
        makeEl(doc, "td", "mono", `$${Number(row.total_cost_usd ?? 0).toFixed(4)}`),
      );
      tbody.appendChild(tr);
    }

    table.appendChild(tbody);
    tableWrap.appendChild(table);
    verdictWrap.appendChild(tableWrap);
  }

  function render(snap) {
    renderTimeline(snap);
    renderAttempts(snap);
    renderBenchmark(snap);
  }

  const unsub = controller.subscribe(render);
  syncBenchPaidGate();
  render(controller.getState());

  return {
    controller,
    setTask(projectId, taskDetail) {
      return controller.setTask(projectId, taskDetail);
    },
    refresh() {
      return controller.refresh();
    },
    destroy() {
      unsub();
      clearNode(rootEl);
    },
  };
}
