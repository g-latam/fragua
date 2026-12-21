export const ENV_VAR_NAME_PATTERN = /^[A-Z_][A-Z0-9_]{0,63}$/;

export const PUBLISH_GOVERNANCE_NOTICE =
  "Publish opens or previews a Pull Request bound to exact diff_sha and head_sha — it NEVER merges and NEVER implies human acceptance.";

const MAX_SMOKE_USD = 1.0;
const MAX_RUN_USD = 100.0;

function trimString(value) {
  return typeof value === "string" ? value.trim() : "";
}

function sanitizeError(err) {
  const raw = err instanceof Error && err.message ? err.message : String(err ?? "Unknown error");
  return raw
    .replace(/Bearer\s+\S+/gi, "Bearer [REDACTED]")
    .replace(/sk-[A-Za-z0-9_-]{8,}/g, "[REDACTED_KEY]")
    .replace(/gh[pousr]_[A-Za-z0-9_]{8,}/g, "[REDACTED_TOKEN]");
}

function formatUsd(value) {
  const n = typeof value === "number" && Number.isFinite(value) ? value : 0;
  return `$${n.toFixed(4)}`;
}

function parseFiniteNumber(raw, fallback) {
  if (raw === undefined || raw === null || raw === "") {
    return fallback;
  }
  const n = typeof raw === "number" ? raw : Number(String(raw).trim());
  return Number.isFinite(n) ? n : NaN;
}

export function createWorkbenchController(api, options = {}) {
  const listeners = new Set();

  let state = {
    projectId: null,
    taskId: null,
    task: null,

    smokeRunning: false,
    smokeResult: null,
    smokeError: null,

    runRunning: false,
    runResult: null,
    runError: null,

    diffRunning: false,
    diffResult: null,
    diffError: null,
    copiedDiffSha: false,

    publishRunning: false,
    publishResult: null,
    publishError: null,
    publishPrefillDiffSha: "",
    publishPrefillHeadSha: "",
  };

  function emit() {
    const snap = { ...state };
    for (const fn of [...listeners]) {
      fn(snap);
    }
  }

  function setState(patch) {
    state = { ...state, ...patch };
    emit();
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

  function setTask(projectId, taskDetail) {
    const pid = trimString(projectId) || null;
    const tid = taskDetail && trimString(taskDetail.id) ? trimString(taskDetail.id) : null;
    setState({
      projectId: pid,
      taskId: tid,
      task: taskDetail ?? null,
      publishPrefillDiffSha: trimString(taskDetail?.diff_sha) || state.publishPrefillDiffSha,
      publishPrefillHeadSha: trimString(taskDetail?.head_sha) || state.publishPrefillHeadSha,
    });
  }

  function applyDiffShaToPublish(diffSha) {
    const clean = trimString(diffSha);
    if (!clean) {
      return;
    }
    setState({ publishPrefillDiffSha: clean });
  }

  async function runModelSmoke(input = {}) {
    const provider = trimString(input.provider) || "mock";
    if (provider !== "mock" && provider !== "openai") {
      const error = "Provider must be 'mock' or 'openai'.";
      setState({ smokeError: error });
      return { ok: false, error };
    }

    const maxUsd = parseFiniteNumber(input.max_usd, provider === "mock" ? 0 : 0.1);
    if (!Number.isFinite(maxUsd) || maxUsd < 0 || maxUsd > MAX_SMOKE_USD) {
      const error = `max_usd must be between 0 and ${MAX_SMOKE_USD.toFixed(2)} USD for smoke tests.`;
      setState({ smokeError: error });
      return { ok: false, error };
    }

    const apiKeyEnv = trimString(input.api_key_env);
    if (apiKeyEnv && !ENV_VAR_NAME_PATTERN.test(apiKeyEnv)) {
      const error =
        "api_key_env must be an environment variable name (e.g. OPENAI_API_KEY), never a raw key.";
      setState({ smokeError: error });
      return { ok: false, error };
    }

    if (provider === "openai" && input.confirm_paid !== true) {
      const envLabel = apiKeyEnv || "OPENAI_API_KEY";
      const error = `Explicit confirmation required before calling paid provider openai (cap $${maxUsd.toFixed(2)} USD via ${envLabel}).`;
      setState({ smokeError: error });
      return { ok: false, error };
    }

    if (!api || typeof api.runModelSmoke !== "function") {
      const error = "Local Fragua bridge runModelSmoke is unavailable.";
      setState({ smokeError: error });
      return { ok: false, error };
    }

    const model = trimString(input.model);
    const prompt = trimString(input.prompt);
    const payload = {
      provider,
      max_usd: maxUsd,
      ...(model ? { model } : {}),
      ...(prompt ? { prompt } : {}),
      ...(apiKeyEnv ? { api_key_env: apiKeyEnv } : {}),
    };

    setState({ smokeRunning: true, smokeError: null });
    try {
      const result = await api.runModelSmoke(payload);
      setState({ smokeRunning: false, smokeResult: result, smokeError: null });
      if (typeof options.onTelemetryMutated === "function") {
        options.onTelemetryMutated();
      }
      return { ok: true, result };
    } catch (err) {
      const error = sanitizeError(err);
      setState({ smokeRunning: false, smokeError: error });
      return { ok: false, error };
    }
  }

  async function runTask(input = {}) {
    const projectId = trimString(input.project_id) || state.projectId;
    const taskId = trimString(input.task_id) || state.taskId;
    if (!projectId || !taskId) {
      const error = "Select a project and task before running a worker.";
      setState({ runError: error });
      return { ok: false, error };
    }

    const workspace = trimString(input.workspace);
    if (!workspace) {
      const error = "workspace path is required to run a worker.";
      setState({ runError: error });
      return { ok: false, error };
    }

    const provider = trimString(input.provider) || "mock";
    if (provider !== "mock" && provider !== "openai") {
      const error = "provider must be 'mock' or 'openai'.";
      setState({ runError: error });
      return { ok: false, error };
    }

    const sandbox = trimString(input.sandbox) || "mock";
    if (sandbox !== "mock" && sandbox !== "lima") {
      const error = "sandbox must be 'mock' or 'lima'.";
      setState({ runError: error });
      return { ok: false, error };
    }

    const maxSteps = parseFiniteNumber(input.max_steps, 8);
    if (!Number.isInteger(maxSteps) || maxSteps <= 0 || maxSteps > 100) {
      const error = "max_steps must be an integer between 1 and 100.";
      setState({ runError: error });
      return { ok: false, error };
    }

    const maxUsd = parseFiniteNumber(input.max_usd, provider === "mock" ? 0 : 5);
    if (!Number.isFinite(maxUsd) || maxUsd < 0 || maxUsd > MAX_RUN_USD) {
      const error = `max_usd must be between 0 and ${MAX_RUN_USD.toFixed(2)} USD.`;
      setState({ runError: error });
      return { ok: false, error };
    }

    const apiKeyEnv = trimString(input.api_key_env);
    if (apiKeyEnv && !ENV_VAR_NAME_PATTERN.test(apiKeyEnv)) {
      const error =
        "api_key_env must be an environment variable name (e.g. OPENAI_API_KEY), never a raw key.";
      setState({ runError: error });
      return { ok: false, error };
    }

    if (provider === "openai" && input.confirm_paid !== true) {
      const envLabel = apiKeyEnv || "OPENAI_API_KEY";
      const error = `Explicit paid confirmation required before running openai worker (cap $${maxUsd.toFixed(2)} USD via ${envLabel}).`;
      setState({ runError: error });
      return { ok: false, error };
    }

    if (!api || typeof api.runTask !== "function") {
      const error = "Local Fragua bridge runTask is unavailable.";
      setState({ runError: error });
      return { ok: false, error };
    }

    const prompt = trimString(input.prompt);
    const model = trimString(input.model);
    const payload = {
      project_id: projectId,
      task_id: taskId,
      workspace,
      provider,
      sandbox,
      max_steps: maxSteps,
      max_usd: maxUsd,
      ...(prompt ? { prompt } : {}),
      ...(model ? { model } : {}),
      ...(apiKeyEnv ? { api_key_env: apiKeyEnv } : {}),
    };

    setState({ runRunning: true, runError: null });
    try {
      const result = await api.runTask(payload);
      setState({
        runRunning: false,
        runResult: result,
        runError: null,
        ...(result?.diff_sha ? { publishPrefillDiffSha: result.diff_sha } : {}),
        ...(result?.head_sha ? { publishPrefillHeadSha: result.head_sha } : {}),
      });
      if (typeof options.onTaskMutated === "function") {
        options.onTaskMutated(projectId, taskId);
      }
      return { ok: true, result };
    } catch (err) {
      const error = sanitizeError(err);
      setState({ runRunning: false, runError: error });
      return { ok: false, error };
    }
  }

  async function packageDiff(input = {}) {
    const baseDir = trimString(input.base_dir);
    const headDir = trimString(input.head_dir);
    if (!baseDir || !headDir) {
      const error = "Both base_dir and head_dir are required to package a workspace diff.";
      setState({ diffError: error });
      return { ok: false, error };
    }

    if (!api || typeof api.packageDiff !== "function") {
      const error = "Local Fragua bridge packageDiff is unavailable.";
      setState({ diffError: error });
      return { ok: false, error };
    }

    const projectId = trimString(input.project_id) || state.projectId;
    const taskId = trimString(input.task_id) || state.taskId;
    const bindToTask = Boolean(input.bind_to_task && projectId && taskId);
    const headSha = trimString(input.head_sha);

    const payload = {
      base_dir: baseDir,
      head_dir: headDir,
      ...(bindToTask ? { project_id: projectId, task_id: taskId, bind_to_task: true } : {}),
      ...(bindToTask && headSha ? { head_sha: headSha } : {}),
    };

    setState({ diffRunning: true, diffError: null, copiedDiffSha: false });
    try {
      const result = await api.packageDiff(payload);
      setState({
        diffRunning: false,
        diffResult: result,
        diffError: null,
        ...(result?.diff_sha ? { publishPrefillDiffSha: result.diff_sha } : {}),
        ...(result?.head_sha ? { publishPrefillHeadSha: result.head_sha } : {}),
      });
      if (result?.bound_to_task && projectId && taskId && typeof options.onTaskMutated === "function") {
        options.onTaskMutated(projectId, taskId);
      }
      return { ok: true, result };
    } catch (err) {
      const error = sanitizeError(err);
      setState({ diffRunning: false, diffError: error });
      return { ok: false, error };
    }
  }

  async function publishTask(input = {}) {
    const projectId = trimString(input.project_id) || state.projectId;
    const taskId = trimString(input.task_id) || state.taskId;
    if (!projectId || !taskId) {
      const error = "Select a project and task before publishing a PR.";
      setState({ publishError: error });
      return { ok: false, error };
    }

    const repo = trimString(input.repo);
    const base = trimString(input.base) || "main";
    const head = trimString(input.head);
    const title = trimString(input.title);
    const body = trimString(input.body);
    const diffSha = trimString(input.diff_sha);
    const headSha = trimString(input.head_sha);
    const dryRun = input.dry_run !== false;
    const collectCi = input.collect_ci === true;
    const tokenEnv = trimString(input.token_env);

    if (!repo || !/^[a-zA-Z0-9_.-]+\/[a-zA-Z0-9_.-]+$/.test(repo)) {
      const error = "repo must be formatted as owner/repo.";
      setState({ publishError: error });
      return { ok: false, error };
    }
    if (!head || !title || !diffSha || !headSha) {
      const error = "head branch, title, diff_sha, and head_sha are required for publish.";
      setState({ publishError: error });
      return { ok: false, error };
    }
    if (tokenEnv && !ENV_VAR_NAME_PATTERN.test(tokenEnv)) {
      const error =
        "token_env must be an environment variable name (e.g. GITHUB_TOKEN), never a raw token.";
      setState({ publishError: error });
      return { ok: false, error };
    }

    if (!api || typeof api.publishTask !== "function") {
      const error = "Local Fragua bridge publishTask is unavailable.";
      setState({ publishError: error });
      return { ok: false, error };
    }

    const payload = {
      project_id: projectId,
      task_id: taskId,
      repo,
      base,
      head,
      title,
      ...(body ? { body } : {}),
      diff_sha: diffSha,
      head_sha: headSha,
      dry_run: dryRun,
      collect_ci: collectCi,
      ...(tokenEnv ? { token_env: tokenEnv } : {}),
    };

    setState({ publishRunning: true, publishError: null });
    try {
      const result = await api.publishTask(payload);
      setState({ publishRunning: false, publishResult: result, publishError: null });
      if (typeof options.onTaskMutated === "function") {
        options.onTaskMutated(projectId, taskId);
      }
      return { ok: true, result };
    } catch (err) {
      const error = sanitizeError(err);
      setState({ publishRunning: false, publishError: error });
      return { ok: false, error };
    }
  }

  return {
    getState,
    subscribe,
    setTask,
    applyDiffShaToPublish,
    runModelSmoke,
    runTask,
    packageDiff,
    publishTask,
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

function addDottedRow(doc, dl, keyText, valText) {
  const row = makeEl(doc, "div", "kv-dotted-row");
  row.appendChild(makeEl(doc, "dt", "", keyText));
  row.appendChild(makeEl(doc, "span", "kv-dotted-leader"));
  row.appendChild(makeEl(doc, "dd", "mono", valText));
  dl.appendChild(row);
}

export function mountWorkbenchPanel(rootEl, api, options = {}) {
  const doc = options.documentRef ?? rootEl?.ownerDocument ?? globalThis.document;
  if (!rootEl || !doc) {
    throw new Error("mountWorkbenchPanel requires a valid root element and document");
  }

  const controller = createWorkbenchController(api, options);
  const root = makeEl(doc, "div", "wb-root");
  rootEl.appendChild(root);

  // Header callout
  const intro = makeEl(doc, "div", "callout callout--tip");
  intro.appendChild(makeEl(doc, "span", "callout-title", "Operator Workbench · GUI-08 Full Parity"));
  intro.appendChild(
    makeEl(
      doc,
      "p",
      "callout-body",
      "Run model smoke checks, invoke isolated workers, package deterministic redacted diffs, and publish SHA-bound PRs. Mock mode ($0.00) is default; paid providers require explicit cap confirmation.",
    ),
  );
  root.appendChild(intro);

  const grid = makeEl(doc, "div", "wb-grid");
  root.appendChild(grid);

  // =========================================================================
  // 1. Model Smoke Test Card
  // =========================================================================
  const smokeCard = makeEl(doc, "article", "card card-tactile wb-card");
  const smokeHead = makeEl(doc, "div", "card-header");
  const smokeHeadLeft = makeEl(doc, "div", "card-header-left");
  smokeHeadLeft.appendChild(makeEl(doc, "span", "tile tile--green", "SM"));
  smokeHeadLeft.appendChild(makeEl(doc, "h2", "", "Model Smoke Test"));
  smokeHead.appendChild(smokeHeadLeft);
  smokeHead.appendChild(makeEl(doc, "span", "mono-chip", "POST /api/v1/model/smoke"));
  smokeCard.appendChild(smokeHead);

  const smokeForm = makeEl(doc, "form", "wb-form");
  const smokeRow1 = makeEl(doc, "div", "wb-row-2");

  const smokeProviderField = makeEl(doc, "label", "wb-field");
  smokeProviderField.appendChild(makeEl(doc, "span", "wb-label", "Provider"));
  const smokeProviderSel = makeEl(doc, "select", "wb-input");
  smokeProviderSel.setAttribute("data-testid", "wb-smoke-provider");
  for (const [val, label] of [
    ["mock", "mock ($0.00 offline)"],
    ["openai", "openai (paid API)"],
  ]) {
    const opt = makeEl(doc, "option", "", label);
    opt.value = val;
    smokeProviderSel.appendChild(opt);
  }
  smokeProviderSel.value = "mock";
  smokeProviderField.appendChild(smokeProviderSel);
  smokeRow1.appendChild(smokeProviderField);

  const smokeMaxUsdField = makeEl(doc, "label", "wb-field");
  smokeMaxUsdField.appendChild(makeEl(doc, "span", "wb-label", "Max USD (cap <= 1.00)"));
  const smokeMaxUsdInput = makeEl(doc, "input", "wb-input");
  smokeMaxUsdInput.type = "number";
  smokeMaxUsdInput.value = "0.00";
  smokeMaxUsdInput.setAttribute("step", "0.01");
  smokeMaxUsdInput.setAttribute("min", "0");
  smokeMaxUsdInput.setAttribute("max", "1");
  smokeMaxUsdInput.setAttribute("data-testid", "wb-smoke-max-usd");
  smokeMaxUsdField.appendChild(smokeMaxUsdInput);
  smokeRow1.appendChild(smokeMaxUsdField);
  smokeForm.appendChild(smokeRow1);

  const smokeRow2 = makeEl(doc, "div", "wb-row-2");
  const smokeModelField = makeEl(doc, "label", "wb-field");
  smokeModelField.appendChild(makeEl(doc, "span", "wb-label", "Model (optional)"));
  const smokeModelInput = makeEl(doc, "input", "wb-input");
  smokeModelInput.placeholder = "mock-v1 / gpt-4.1-mini";
  smokeModelInput.setAttribute("data-testid", "wb-smoke-model");
  smokeModelField.appendChild(smokeModelInput);
  smokeRow2.appendChild(smokeModelField);

  const smokeEnvField = makeEl(doc, "label", "wb-field");
  smokeEnvField.appendChild(makeEl(doc, "span", "wb-label", "API Key Env Var (name only)"));
  const smokeEnvInput = makeEl(doc, "input", "wb-input");
  smokeEnvInput.value = "OPENAI_API_KEY";
  smokeEnvInput.setAttribute("data-testid", "wb-smoke-env");
  smokeEnvField.appendChild(smokeEnvInput);
  smokeRow2.appendChild(smokeEnvField);
  smokeForm.appendChild(smokeRow2);

  const smokePaidGate = makeEl(doc, "label", "wb-paid-gate is-hidden");
  smokePaidGate.setAttribute("data-testid", "wb-smoke-paid-gate");
  const smokePaidCheck = makeEl(doc, "input", "wb-checkbox");
  smokePaidCheck.type = "checkbox";
  smokePaidCheck.setAttribute("data-testid", "wb-smoke-confirm-paid");
  const smokePaidCopy = makeEl(doc, "span", "wb-paid-copy", "");
  smokePaidGate.appendChild(smokePaidCheck);
  smokePaidGate.appendChild(smokePaidCopy);
  smokeForm.appendChild(smokePaidGate);

  const smokeSubmitBtn = makeEl(doc, "button", "btn-pop", "Run Smoke Test");
  smokeSubmitBtn.type = "submit";
  smokeSubmitBtn.setAttribute("data-testid", "wb-smoke-submit");
  smokeForm.appendChild(smokeSubmitBtn);

  const smokeErrorEl = makeEl(doc, "p", "error-callout is-hidden");
  smokeErrorEl.setAttribute("data-testid", "wb-smoke-error");
  const smokeOutputEl = makeEl(doc, "div", "wb-output");
  smokeOutputEl.setAttribute("data-testid", "wb-smoke-output");

  smokeCard.appendChild(smokeForm);
  smokeCard.appendChild(smokeErrorEl);
  smokeCard.appendChild(smokeOutputEl);
  grid.appendChild(smokeCard);

  // =========================================================================
  // 2. Run Worker on Selected Task Card
  // =========================================================================
  const runCard = makeEl(doc, "article", "card card-tactile wb-card");
  const runHead = makeEl(doc, "div", "card-header");
  const runHeadLeft = makeEl(doc, "div", "card-header-left");
  runHeadLeft.appendChild(makeEl(doc, "span", "tile tile--violet", "WK"));
  runHeadLeft.appendChild(makeEl(doc, "h2", "", "Run Worker on Task"));
  runHead.appendChild(runHeadLeft);
  const runTaskChip = makeEl(doc, "span", "mono-chip", "No task selected");
  runTaskChip.setAttribute("data-testid", "wb-run-task-chip");
  runHead.appendChild(runTaskChip);
  runCard.appendChild(runHead);

  const runForm = makeEl(doc, "form", "wb-form");
  const runWsField = makeEl(doc, "label", "wb-field");
  runWsField.appendChild(makeEl(doc, "span", "wb-label", "Workspace Directory"));
  const runWsRow = makeEl(doc, "div", "wb-path-row");
  const runWsInput = makeEl(doc, "input", "wb-input");
  runWsInput.placeholder = "/path/to/isolated-workspace";
  runWsInput.setAttribute("data-testid", "wb-run-workspace");
  const runWsBrowseBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Browse…");
  runWsBrowseBtn.type = "button";
  runWsBrowseBtn.setAttribute("data-testid", "wb-run-workspace-browse");
  runWsBrowseBtn.addEventListener("click", () => {
    if (!api || typeof api.pickDirectory !== "function") {
      return;
    }
    void api
      .pickDirectory({ title: "Select Worker Workspace Directory", defaultPath: runWsInput.value || undefined })
      .then((res) => {
        if (res && !res.canceled && res.path) {
          runWsInput.value = res.path;
        }
      });
  });
  runWsRow.appendChild(runWsInput);
  runWsRow.appendChild(runWsBrowseBtn);
  runWsField.appendChild(runWsRow);
  runForm.appendChild(runWsField);

  const runPromptField = makeEl(doc, "label", "wb-field");
  runPromptField.appendChild(makeEl(doc, "span", "wb-label", "Operator Prompt"));
  const runPromptInput = makeEl(doc, "textarea", "wb-input wb-textarea");
  runPromptInput.placeholder = "Describe scoped task instructions for the worker...";
  runPromptInput.setAttribute("data-testid", "wb-run-prompt");
  runPromptField.appendChild(runPromptInput);
  runForm.appendChild(runPromptField);

  const runRow1 = makeEl(doc, "div", "wb-row-2");
  const runProviderField = makeEl(doc, "label", "wb-field");
  runProviderField.appendChild(makeEl(doc, "span", "wb-label", "Provider"));
  const runProviderSel = makeEl(doc, "select", "wb-input");
  runProviderSel.setAttribute("data-testid", "wb-run-provider");
  for (const [val, label] of [
    ["mock", "mock ($0.00 offline)"],
    ["openai", "openai (paid API)"],
  ]) {
    const opt = makeEl(doc, "option", "", label);
    opt.value = val;
    runProviderSel.appendChild(opt);
  }
  runProviderSel.value = "mock";
  runProviderField.appendChild(runProviderSel);
  runRow1.appendChild(runProviderField);

  const runSandboxField = makeEl(doc, "label", "wb-field");
  runSandboxField.appendChild(makeEl(doc, "span", "wb-label", "Sandbox"));
  const runSandboxSel = makeEl(doc, "select", "wb-input");
  runSandboxSel.setAttribute("data-testid", "wb-run-sandbox");
  for (const [val, label] of [
    ["mock", "mock (offline)"],
    ["lima", "lima (VZ microVM)"],
  ]) {
    const opt = makeEl(doc, "option", "", label);
    opt.value = val;
    runSandboxSel.appendChild(opt);
  }
  runSandboxSel.value = "mock";
  runSandboxField.appendChild(runSandboxSel);
  runRow1.appendChild(runSandboxField);
  runForm.appendChild(runRow1);

  const runRow2 = makeEl(doc, "div", "wb-row-3");
  const runStepsField = makeEl(doc, "label", "wb-field");
  runStepsField.appendChild(makeEl(doc, "span", "wb-label", "Max Steps"));
  const runStepsInput = makeEl(doc, "input", "wb-input");
  runStepsInput.type = "number";
  runStepsInput.value = "8";
  runStepsInput.setAttribute("min", "1");
  runStepsInput.setAttribute("max", "100");
  runStepsInput.setAttribute("data-testid", "wb-run-max-steps");
  runStepsField.appendChild(runStepsInput);
  runRow2.appendChild(runStepsField);

  const runUsdField = makeEl(doc, "label", "wb-field");
  runUsdField.appendChild(makeEl(doc, "span", "wb-label", "Max USD (<= 100)"));
  const runUsdInput = makeEl(doc, "input", "wb-input");
  runUsdInput.type = "number";
  runUsdInput.value = "0.00";
  runUsdInput.setAttribute("step", "0.25");
  runUsdInput.setAttribute("min", "0");
  runUsdInput.setAttribute("max", "100");
  runUsdInput.setAttribute("data-testid", "wb-run-max-usd");
  runUsdField.appendChild(runUsdInput);
  runRow2.appendChild(runUsdField);

  const runEnvField = makeEl(doc, "label", "wb-field");
  runEnvField.appendChild(makeEl(doc, "span", "wb-label", "API Key Env"));
  const runEnvInput = makeEl(doc, "input", "wb-input");
  runEnvInput.value = "OPENAI_API_KEY";
  runEnvInput.setAttribute("data-testid", "wb-run-env");
  runEnvField.appendChild(runEnvInput);
  runRow2.appendChild(runEnvField);
  runForm.appendChild(runRow2);

  const runPaidGate = makeEl(doc, "label", "wb-paid-gate is-hidden");
  runPaidGate.setAttribute("data-testid", "wb-run-paid-gate");
  const runPaidCheck = makeEl(doc, "input", "wb-checkbox");
  runPaidCheck.type = "checkbox";
  runPaidCheck.setAttribute("data-testid", "wb-run-confirm-paid");
  const runPaidCopy = makeEl(doc, "span", "wb-paid-copy", "");
  runPaidGate.appendChild(runPaidCheck);
  runPaidGate.appendChild(runPaidCopy);
  runForm.appendChild(runPaidGate);

  const runSubmitBtn = makeEl(doc, "button", "btn-pop", "Launch Scoped Worker");
  runSubmitBtn.type = "submit";
  runSubmitBtn.setAttribute("data-testid", "wb-run-submit");
  runForm.appendChild(runSubmitBtn);

  const runErrorEl = makeEl(doc, "p", "error-callout is-hidden");
  runErrorEl.setAttribute("data-testid", "wb-run-error");
  const runOutputEl = makeEl(doc, "div", "wb-output");
  runOutputEl.setAttribute("data-testid", "wb-run-output");

  runCard.appendChild(runForm);
  runCard.appendChild(runErrorEl);
  runCard.appendChild(runOutputEl);
  grid.appendChild(runCard);

  // =========================================================================
  // 3. Package & Inspect Workspace Diff Card
  // =========================================================================
  const diffCard = makeEl(doc, "article", "card card-tactile wb-card");
  const diffHead = makeEl(doc, "div", "card-header");
  const diffHeadLeft = makeEl(doc, "div", "card-header-left");
  diffHeadLeft.appendChild(makeEl(doc, "span", "tile tile--blue", "DF"));
  diffHeadLeft.appendChild(makeEl(doc, "h2", "", "Package & Inspect Workspace Diff"));
  diffHead.appendChild(diffHeadLeft);
  diffHead.appendChild(makeEl(doc, "span", "mono-chip", "POST /api/v1/diff"));
  diffCard.appendChild(diffHead);

  const diffForm = makeEl(doc, "form", "wb-form");
  const diffRow = makeEl(doc, "div", "wb-row-2");

  const baseDirField = makeEl(doc, "label", "wb-field");
  baseDirField.appendChild(makeEl(doc, "span", "wb-label", "Base Directory"));
  const baseDirRow = makeEl(doc, "div", "wb-path-row");
  const baseDirInput = makeEl(doc, "input", "wb-input");
  baseDirInput.placeholder = "/path/to/base";
  baseDirInput.setAttribute("data-testid", "wb-diff-base");
  const baseDirBrowseBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Browse…");
  baseDirBrowseBtn.type = "button";
  baseDirBrowseBtn.setAttribute("data-testid", "wb-diff-base-browse");
  baseDirBrowseBtn.addEventListener("click", () => {
    if (!api || typeof api.pickDirectory !== "function") {
      return;
    }
    void api
      .pickDirectory({ title: "Select Base Directory", defaultPath: baseDirInput.value || undefined })
      .then((res) => {
        if (res && !res.canceled && res.path) {
          baseDirInput.value = res.path;
        }
      });
  });
  baseDirRow.appendChild(baseDirInput);
  baseDirRow.appendChild(baseDirBrowseBtn);
  baseDirField.appendChild(baseDirRow);
  diffRow.appendChild(baseDirField);

  const headDirField = makeEl(doc, "label", "wb-field");
  headDirField.appendChild(makeEl(doc, "span", "wb-label", "Head Directory"));
  const headDirRow = makeEl(doc, "div", "wb-path-row");
  const headDirInput = makeEl(doc, "input", "wb-input");
  headDirInput.placeholder = "/path/to/head";
  headDirInput.setAttribute("data-testid", "wb-diff-head");
  const headDirBrowseBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Browse…");
  headDirBrowseBtn.type = "button";
  headDirBrowseBtn.setAttribute("data-testid", "wb-diff-head-browse");
  headDirBrowseBtn.addEventListener("click", () => {
    if (!api || typeof api.pickDirectory !== "function") {
      return;
    }
    void api
      .pickDirectory({ title: "Select Head Directory", defaultPath: headDirInput.value || undefined })
      .then((res) => {
        if (res && !res.canceled && res.path) {
          headDirInput.value = res.path;
        }
      });
  });
  headDirRow.appendChild(headDirInput);
  headDirRow.appendChild(headDirBrowseBtn);
  headDirField.appendChild(headDirRow);
  diffRow.appendChild(headDirField);
  diffForm.appendChild(diffRow);

  const diffBindLabel = makeEl(doc, "label", "wb-inline-check");
  const diffBindCheck = makeEl(doc, "input", "wb-checkbox");
  diffBindCheck.type = "checkbox";
  diffBindCheck.checked = true;
  diffBindCheck.setAttribute("data-testid", "wb-diff-bind-task");
  diffBindLabel.appendChild(diffBindCheck);
  diffBindLabel.appendChild(
    makeEl(doc, "span", "", "Bind diff_sha, head_sha & redacted artifact to selected task (enables Publish Approval)"),
  );
  diffForm.appendChild(diffBindLabel);

  const diffSubmitBtn = makeEl(doc, "button", "btn-pop", "Package Deterministic Diff");
  diffSubmitBtn.type = "submit";
  diffSubmitBtn.setAttribute("data-testid", "wb-diff-submit");
  diffForm.appendChild(diffSubmitBtn);

  const diffErrorEl = makeEl(doc, "p", "error-callout is-hidden");
  diffErrorEl.setAttribute("data-testid", "wb-diff-error");
  const diffOutputEl = makeEl(doc, "div", "wb-output");
  diffOutputEl.setAttribute("data-testid", "wb-diff-output");

  diffCard.appendChild(diffForm);
  diffCard.appendChild(diffErrorEl);
  diffCard.appendChild(diffOutputEl);
  grid.appendChild(diffCard);

  // =========================================================================
  // 4. Publish Authorized PR Card
  // =========================================================================
  const pubCard = makeEl(doc, "article", "card card-tactile wb-card");
  const pubHead = makeEl(doc, "div", "card-header");
  const pubHeadLeft = makeEl(doc, "div", "card-header-left");
  pubHeadLeft.appendChild(makeEl(doc, "span", "tile tile--sand", "PR"));
  pubHeadLeft.appendChild(makeEl(doc, "h2", "", "Publish Authorized PR"));
  pubHead.appendChild(pubHeadLeft);
  const pubTaskChip = makeEl(doc, "span", "mono-chip", "No task selected");
  pubTaskChip.setAttribute("data-testid", "wb-pub-task-chip");
  pubHead.appendChild(pubTaskChip);
  pubCard.appendChild(pubHead);

  const pubNotice = makeEl(doc, "div", "callout callout--insight");
  pubNotice.appendChild(makeEl(doc, "span", "callout-title", "Publish Boundary"));
  pubNotice.appendChild(makeEl(doc, "p", "callout-body", PUBLISH_GOVERNANCE_NOTICE));
  pubCard.appendChild(pubNotice);

  const pubForm = makeEl(doc, "form", "wb-form");
  const pubRow1 = makeEl(doc, "div", "wb-row-3");

  const pubRepoField = makeEl(doc, "label", "wb-field");
  pubRepoField.appendChild(makeEl(doc, "span", "wb-label", "Repo (owner/repo)"));
  const pubRepoInput = makeEl(doc, "input", "wb-input");
  pubRepoInput.placeholder = "g-latam/fragua";
  pubRepoInput.setAttribute("data-testid", "wb-pub-repo");
  pubRepoField.appendChild(pubRepoInput);
  pubRow1.appendChild(pubRepoField);

  const pubBaseField = makeEl(doc, "label", "wb-field");
  pubBaseField.appendChild(makeEl(doc, "span", "wb-label", "Base Branch"));
  const pubBaseInput = makeEl(doc, "input", "wb-input");
  pubBaseInput.value = "main";
  pubBaseInput.setAttribute("data-testid", "wb-pub-base");
  pubBaseField.appendChild(pubBaseInput);
  pubRow1.appendChild(pubBaseField);

  const pubHeadField = makeEl(doc, "label", "wb-field");
  pubHeadField.appendChild(makeEl(doc, "span", "wb-label", "Head Branch"));
  const pubHeadInput = makeEl(doc, "input", "wb-input");
  pubHeadInput.placeholder = "fragua/task-01";
  pubHeadInput.setAttribute("data-testid", "wb-pub-head");
  pubHeadField.appendChild(pubHeadInput);
  pubRow1.appendChild(pubHeadField);
  pubForm.appendChild(pubRow1);

  const pubTitleField = makeEl(doc, "label", "wb-field");
  pubTitleField.appendChild(makeEl(doc, "span", "wb-label", "PR Title"));
  const pubTitleInput = makeEl(doc, "input", "wb-input");
  pubTitleInput.placeholder = "fix(scope): summary";
  pubTitleInput.setAttribute("data-testid", "wb-pub-title");
  pubTitleField.appendChild(pubTitleInput);
  pubForm.appendChild(pubTitleField);

  const pubBodyField = makeEl(doc, "label", "wb-field");
  pubBodyField.appendChild(makeEl(doc, "span", "wb-label", "PR Body (optional)"));
  const pubBodyInput = makeEl(doc, "textarea", "wb-input wb-textarea");
  pubBodyInput.placeholder = "Evidence summary and verification notes...";
  pubBodyInput.setAttribute("data-testid", "wb-pub-body");
  pubBodyField.appendChild(pubBodyInput);
  pubForm.appendChild(pubBodyField);

  const pubRow2 = makeEl(doc, "div", "wb-row-2");
  const pubDiffShaField = makeEl(doc, "label", "wb-field");
  pubDiffShaField.appendChild(makeEl(doc, "span", "wb-label", "Bound diff_sha"));
  const pubDiffShaInput = makeEl(doc, "input", "wb-input");
  pubDiffShaInput.placeholder = "64-char SHA-256";
  pubDiffShaInput.setAttribute("data-testid", "wb-pub-diff-sha");
  pubDiffShaField.appendChild(pubDiffShaInput);
  pubRow2.appendChild(pubDiffShaField);

  const pubHeadShaField = makeEl(doc, "label", "wb-field");
  pubHeadShaField.appendChild(makeEl(doc, "span", "wb-label", "Bound head_sha"));
  const pubHeadShaInput = makeEl(doc, "input", "wb-input");
  pubHeadShaInput.placeholder = "40-char Git SHA";
  pubHeadShaInput.setAttribute("data-testid", "wb-pub-head-sha");
  pubHeadShaField.appendChild(pubHeadShaInput);
  pubRow2.appendChild(pubHeadShaField);
  pubForm.appendChild(pubRow2);

  const pubRow3 = makeEl(doc, "div", "wb-row-2");
  const pubChecksWrap = makeEl(doc, "div", "wb-check-row");

  const dryRunLabel = makeEl(doc, "label", "wb-inline-check");
  const dryRunCheck = makeEl(doc, "input", "wb-checkbox");
  dryRunCheck.type = "checkbox";
  dryRunCheck.checked = true;
  dryRunCheck.setAttribute("data-testid", "wb-pub-dry-run");
  dryRunLabel.appendChild(dryRunCheck);
  dryRunLabel.appendChild(makeEl(doc, "span", "", "dry_run (safe preview, default ON)"));
  pubChecksWrap.appendChild(dryRunLabel);

  const collectCiLabel = makeEl(doc, "label", "wb-inline-check");
  const collectCiCheck = makeEl(doc, "input", "wb-checkbox");
  collectCiCheck.type = "checkbox";
  collectCiCheck.checked = true;
  collectCiCheck.setAttribute("data-testid", "wb-pub-collect-ci");
  collectCiLabel.appendChild(collectCiCheck);
  collectCiLabel.appendChild(makeEl(doc, "span", "", "collect_ci (exact SHA checks)"));
  pubChecksWrap.appendChild(collectCiLabel);
  pubRow3.appendChild(pubChecksWrap);

  const pubTokenEnvField = makeEl(doc, "label", "wb-field");
  pubTokenEnvField.appendChild(makeEl(doc, "span", "wb-label", "Token Env Var (name only)"));
  const pubTokenEnvInput = makeEl(doc, "input", "wb-input");
  pubTokenEnvInput.value = "GITHUB_TOKEN";
  pubTokenEnvInput.setAttribute("data-testid", "wb-pub-token-env");
  pubTokenEnvField.appendChild(pubTokenEnvInput);
  pubRow3.appendChild(pubTokenEnvField);
  pubForm.appendChild(pubRow3);

  const pubSubmitBtn = makeEl(doc, "button", "btn-pop", "Publish Authorized PR");
  pubSubmitBtn.type = "submit";
  pubSubmitBtn.setAttribute("data-testid", "wb-pub-submit");
  pubForm.appendChild(pubSubmitBtn);

  const pubErrorEl = makeEl(doc, "p", "error-callout is-hidden");
  pubErrorEl.setAttribute("data-testid", "wb-pub-error");
  const pubOutputEl = makeEl(doc, "div", "wb-output");
  pubOutputEl.setAttribute("data-testid", "wb-pub-output");

  pubCard.appendChild(pubForm);
  pubCard.appendChild(pubErrorEl);
  pubCard.appendChild(pubOutputEl);
  grid.appendChild(pubCard);

  // Paid confirmation gate helpers
  function syncSmokePaidGate() {
    const isPaid = smokeProviderSel.value === "openai";
    smokePaidGate.classList.toggle("is-hidden", !isPaid);
    if (isPaid) {
      if (smokeMaxUsdInput.value === "0.00" || smokeMaxUsdInput.value === "0") {
        smokeMaxUsdInput.value = "0.10";
      }
      const envName = trimString(smokeEnvInput.value) || "OPENAI_API_KEY";
      const cap = parseFiniteNumber(smokeMaxUsdInput.value, 0.1);
      const capStr = Number.isFinite(cap) ? `$${cap.toFixed(2)}` : "$0.10";
      smokePaidCopy.textContent = `I confirm calling paid openai API with max_usd cap ${capStr} USD using host env var ${envName}.`;
    } else {
      smokePaidCheck.checked = false;
    }
  }

  function syncRunPaidGate() {
    const isPaid = runProviderSel.value === "openai";
    runPaidGate.classList.toggle("is-hidden", !isPaid);
    if (isPaid) {
      if (runUsdInput.value === "0.00" || runUsdInput.value === "0") {
        runUsdInput.value = "5.00";
      }
      const envName = trimString(runEnvInput.value) || "OPENAI_API_KEY";
      const cap = parseFiniteNumber(runUsdInput.value, 5);
      const capStr = Number.isFinite(cap) ? `$${cap.toFixed(2)}` : "$5.00";
      runPaidCopy.textContent = `I confirm running paid openai worker with max_usd cap ${capStr} USD using host env var ${envName}.`;
    } else {
      runPaidCheck.checked = false;
    }
  }

  smokeProviderSel.addEventListener("change", syncSmokePaidGate);
  smokeMaxUsdInput.addEventListener("input", syncSmokePaidGate);
  smokeEnvInput.addEventListener("input", syncSmokePaidGate);

  runProviderSel.addEventListener("change", syncRunPaidGate);
  runUsdInput.addEventListener("input", syncRunPaidGate);
  runEnvInput.addEventListener("input", syncRunPaidGate);

  // Submit handlers
  smokeForm.addEventListener("submit", (ev) => {
    ev.preventDefault();
    void controller.runModelSmoke({
      provider: smokeProviderSel.value,
      model: smokeModelInput.value,
      max_usd: smokeMaxUsdInput.value,
      api_key_env: smokeEnvInput.value,
      confirm_paid: smokePaidCheck.checked,
    });
  });

  runForm.addEventListener("submit", (ev) => {
    ev.preventDefault();
    void controller.runTask({
      workspace: runWsInput.value,
      prompt: runPromptInput.value,
      provider: runProviderSel.value,
      sandbox: runSandboxSel.value,
      max_steps: runStepsInput.value,
      max_usd: runUsdInput.value,
      api_key_env: runEnvInput.value,
      confirm_paid: runPaidCheck.checked,
    });
  });

  diffForm.addEventListener("submit", (ev) => {
    ev.preventDefault();
    void controller.packageDiff({
      base_dir: baseDirInput.value,
      head_dir: headDirInput.value,
      bind_to_task: diffBindCheck.checked,
    });
  });

  pubForm.addEventListener("submit", (ev) => {
    ev.preventDefault();
    void controller.publishTask({
      repo: pubRepoInput.value,
      base: pubBaseInput.value,
      head: pubHeadInput.value,
      title: pubTitleInput.value,
      body: pubBodyInput.value,
      diff_sha: pubDiffShaInput.value,
      head_sha: pubHeadShaInput.value,
      dry_run: dryRunCheck.checked,
      collect_ci: collectCiCheck.checked,
      token_env: pubTokenEnvInput.value,
    });
  });

  function renderSmokeOutput(snap) {
    smokeSubmitBtn.disabled = snap.smokeRunning;
    smokeSubmitBtn.textContent = snap.smokeRunning ? "Running Smoke Test…" : "Run Smoke Test";
    if (snap.smokeError) {
      smokeErrorEl.textContent = snap.smokeError;
      smokeErrorEl.classList.remove("is-hidden");
    } else {
      smokeErrorEl.textContent = "";
      smokeErrorEl.classList.add("is-hidden");
    }

    clearNode(smokeOutputEl);
    const res = snap.smokeResult;
    if (!res) {
      return;
    }

    const smokePassed = res.ok !== false;
    const inTokens = res.input_tokens ?? res.usage?.input_tokens ?? 0;
    const outTokens = res.output_tokens ?? res.usage?.output_tokens ?? 0;

    const badgeRow = makeEl(doc, "div", "wb-badge-row");
    badgeRow.appendChild(
      makeEl(
        doc,
        "span",
        `status-badge ${smokePassed ? "status-ok" : "status-err"}`,
        smokePassed ? "Smoke OK" : "Smoke Failed",
      ),
    );
    badgeRow.appendChild(
      makeEl(
        doc,
        "span",
        `status-badge ${res.secret_guard_verified ? "status-ok" : "status-err"}`,
        res.secret_guard_verified ? "secret_guard_verified: true" : "secret_guard_verified: false",
      ),
    );
    smokeOutputEl.appendChild(badgeRow);

    const dl = makeEl(doc, "dl", "kv-dotted");
    addDottedRow(doc, dl, "Provider / Model", `${res.provider} / ${res.model}`);
    addDottedRow(doc, dl, "Tokens (in / out)", `${inTokens} / ${outTokens}`);
    addDottedRow(doc, dl, "Cost USD", formatUsd(res.cost_usd));
    if (res.ledger) {
      addDottedRow(
        doc,
        dl,
        "Ledger Calls / Total USD",
        `${res.ledger.total_calls ?? 0} calls · ${formatUsd(res.ledger.total_cost_usd)}`,
      );
    }
    smokeOutputEl.appendChild(dl);

    const calls = Array.isArray(res.tool_calls) ? res.tool_calls : [];
    if (calls.length > 0) {
      const list = makeEl(doc, "ul", "wb-mini-list");
      for (const tc of calls) {
        const li = makeEl(doc, "li", "wb-mini-item");
        li.appendChild(makeEl(doc, "span", "mono", tc.name || "tool"));
        li.appendChild(
          makeEl(
            doc,
            "span",
            `status-badge ${tc.valid === false ? "status-err" : "status-ok"}`,
            tc.valid === false ? "invalid" : "validated",
          ),
        );
        list.appendChild(li);
      }
      smokeOutputEl.appendChild(list);
    }
  }

  function renderRunOutput(snap) {
    const taskLabel = snap.projectId && snap.taskId ? `${snap.projectId} / ${snap.taskId}` : "No task selected";
    runTaskChip.textContent = taskLabel;
    pubTaskChip.textContent = taskLabel;

    runSubmitBtn.disabled = snap.runRunning;
    runSubmitBtn.textContent = snap.runRunning ? "Running Worker…" : "Launch Scoped Worker";

    if (snap.runError) {
      runErrorEl.textContent = snap.runError;
      runErrorEl.classList.remove("is-hidden");
    } else {
      runErrorEl.textContent = "";
      runErrorEl.classList.add("is-hidden");
    }

    clearNode(runOutputEl);
    if (snap.runError && /plan/i.test(snap.runError) && typeof options.onNavigateToApprovals === "function") {
      const jumpBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Open Approvals & Diff to Approve Plan →");
      jumpBtn.type = "button";
      jumpBtn.addEventListener("click", () => options.onNavigateToApprovals());
      runOutputEl.appendChild(jumpBtn);
    }

    const res = snap.runResult;
    if (!res) {
      return;
    }

    const hasSplitTokens = typeof res.input_tokens === "number" || typeof res.output_tokens === "number";
    const totalTokens = res.total_tokens ?? (res.input_tokens ?? 0) + (res.output_tokens ?? 0);

    const dl = makeEl(doc, "dl", "kv-dotted");
    addDottedRow(doc, dl, "Attempt ID", res.attempt_id || "—");
    addDottedRow(doc, dl, "Status", res.execution_status || "unknown");
    addDottedRow(doc, dl, "Steps", String(res.steps ?? 0));
    addDottedRow(
      doc,
      dl,
      hasSplitTokens ? "Tokens (in / out)" : "Total Tokens",
      hasSplitTokens ? `${res.input_tokens ?? 0} / ${res.output_tokens ?? 0}` : String(totalTokens),
    );
    addDottedRow(doc, dl, "Cost USD", formatUsd(res.cost_usd));
    if (res.diff_sha) {
      addDottedRow(doc, dl, "Bound diff_sha", res.diff_sha);
    }
    if (res.head_sha) {
      addDottedRow(doc, dl, "Bound head_sha", res.head_sha);
    }
    runOutputEl.appendChild(dl);

    if (res.summary) {
      runOutputEl.appendChild(makeEl(doc, "p", "wb-summary-note", res.summary));
    }
  }

  function renderDiffOutput(snap) {
    diffSubmitBtn.disabled = snap.diffRunning;
    diffSubmitBtn.textContent = snap.diffRunning ? "Packaging Diff…" : "Package Deterministic Diff";

    if (snap.diffError) {
      diffErrorEl.textContent = snap.diffError;
      diffErrorEl.classList.remove("is-hidden");
    } else {
      diffErrorEl.textContent = "";
      diffErrorEl.classList.add("is-hidden");
    }

    clearNode(diffOutputEl);
    const res = snap.diffResult;
    if (!res) {
      return;
    }

    const shaBar = makeEl(doc, "div", "wb-sha-bar");
    shaBar.appendChild(makeEl(doc, "span", "mono wb-sha-text", `diff_sha: ${res.diff_sha}`));

    const shaActions = makeEl(doc, "div", "wb-sha-actions");
    const copyBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Copy SHA");
    copyBtn.type = "button";
    copyBtn.setAttribute("data-testid", "wb-diff-copy-sha");
    copyBtn.addEventListener("click", () => {
      if (globalThis.navigator?.clipboard?.writeText) {
        void globalThis.navigator.clipboard.writeText(res.diff_sha);
      }
      copyBtn.textContent = "Copied";
    });

    const useBtn = makeEl(doc, "button", "btn-pop btn-sm", "Use in Publish");
    useBtn.type = "button";
    useBtn.setAttribute("data-testid", "wb-diff-use-in-publish");
    useBtn.addEventListener("click", () => {
      controller.applyDiffShaToPublish(res.diff_sha);
      pubDiffShaInput.value = res.diff_sha;
      if (res.head_sha) {
        pubHeadShaInput.value = res.head_sha;
      }
    });

    shaActions.appendChild(copyBtn);
    shaActions.appendChild(useBtn);
    if (res.bound_to_task && typeof options.onNavigateToApprovals === "function") {
      const goApproveBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Approve Publish →");
      goApproveBtn.type = "button";
      goApproveBtn.setAttribute("data-testid", "wb-diff-go-approve");
      goApproveBtn.addEventListener("click", () => options.onNavigateToApprovals());
      shaActions.appendChild(goApproveBtn);
    }
    shaBar.appendChild(shaActions);
    diffOutputEl.appendChild(shaBar);

    if (res.bound_to_task) {
      const boundRow = makeEl(doc, "div", "wb-badge-row");
      boundRow.appendChild(makeEl(doc, "span", "status-badge status-ok", "Bound to Task"));
      if (res.head_sha) {
        boundRow.appendChild(makeEl(doc, "span", "mono-chip", `head_sha: ${res.head_sha.slice(0, 12)}…`));
      }
      diffOutputEl.appendChild(boundRow);
    }

    if (res.artifact) {
      const artDl = makeEl(doc, "dl", "kv-dotted");
      addDottedRow(doc, artDl, "Artifact ID", res.artifact.name || res.artifact.id || "—");
      addDottedRow(doc, artDl, "Redacted", res.artifact.redacted ? "true (verified)" : "false");
      addDottedRow(doc, artDl, "Total Bytes", `${res.total_bytes ?? res.artifact.size_bytes ?? 0} B`);
      diffOutputEl.appendChild(artDl);
    }

    const rawEntries = Array.isArray(res.changes)
      ? res.changes
      : Array.isArray(res.files)
        ? res.files
        : [];
    if (rawEntries.length > 0) {
      const list = makeEl(doc, "ul", "wb-mini-list");
      for (const chg of rawEntries) {
        const kind = chg.kind || chg.status || "modified";
        const li = makeEl(doc, "li", "wb-mini-item");
        const symbol = kind === "added" ? "+" : kind === "deleted" ? "-" : "~";
        const badgeClass =
          kind === "added" ? "chg--add" : kind === "deleted" ? "chg--del" : "chg--mod";
        const left = makeEl(doc, "span", "wb-chg-left");
        left.appendChild(makeEl(doc, "span", `chg-badge ${badgeClass}`, symbol));
        left.appendChild(makeEl(doc, "span", "mono", chg.path));
        li.appendChild(left);
        const statText =
          typeof chg.additions === "number" || typeof chg.deletions === "number"
            ? `${kind} (+${chg.additions ?? 0}/-${chg.deletions ?? 0})`
            : kind;
        li.appendChild(makeEl(doc, "span", "mono-chip", statText));
        list.appendChild(li);
      }
      diffOutputEl.appendChild(list);
    }

    if (res.patch) {
      const pre = makeEl(doc, "pre", "wb-patch-pre", res.patch);
      diffOutputEl.appendChild(pre);
    }
  }

  function renderPublishOutput(snap) {
    if (snap.publishPrefillDiffSha && !pubDiffShaInput.value) {
      pubDiffShaInput.value = snap.publishPrefillDiffSha;
    }
    if (snap.publishPrefillHeadSha && !pubHeadShaInput.value) {
      pubHeadShaInput.value = snap.publishPrefillHeadSha;
    }

    pubSubmitBtn.disabled = snap.publishRunning;
    pubSubmitBtn.textContent = snap.publishRunning ? "Publishing PR…" : "Publish Authorized PR";

    if (snap.publishError) {
      pubErrorEl.textContent = snap.publishError;
      pubErrorEl.classList.remove("is-hidden");
    } else {
      pubErrorEl.textContent = "";
      pubErrorEl.classList.add("is-hidden");
    }

    clearNode(pubOutputEl);
    const res = snap.publishResult;
    if (!res) {
      return;
    }

    const badgeRow = makeEl(doc, "div", "wb-badge-row");
    badgeRow.appendChild(
      makeEl(
        doc,
        "span",
        `status-badge ${res.dry_run ? "status-warn" : "status-ok"}`,
        res.dry_run ? "Dry Run Preview" : `PR #${res.pr_number ?? "created"}`,
      ),
    );
    badgeRow.appendChild(makeEl(doc, "span", "status-badge status-muted", "merged: false"));
    badgeRow.appendChild(makeEl(doc, "span", "status-badge status-muted", "accepted: false"));
    pubOutputEl.appendChild(badgeRow);

    const dl = makeEl(doc, "dl", "kv-dotted");
    const baseBranch = res.base || pubBaseInput.value || "main";
    const headBranch = res.head || res.branch || pubHeadInput.value || "—";
    addDottedRow(doc, dl, "Repository", `${res.repo} (${baseBranch} <- ${headBranch})`);
    if (res.pr_url) {
      addDottedRow(doc, dl, "PR Location", res.pr_url);
    }
    addDottedRow(doc, dl, "Bound diff_sha", res.diff_sha);
    addDottedRow(doc, dl, "Bound head_sha", res.head_sha);
    if (res.ci_status) {
      addDottedRow(doc, dl, "CI Status (exact SHA)", res.ci_status);
    }
    pubOutputEl.appendChild(dl);

    const checks = Array.isArray(res.ci_checks) ? res.ci_checks : [];
    if (checks.length > 0) {
      const list = makeEl(doc, "ul", "wb-mini-list");
      for (const chk of checks) {
        const li = makeEl(doc, "li", "wb-mini-item");
        li.appendChild(makeEl(doc, "span", "mono", chk.name));
        const ok = chk.conclusion === "success" || chk.status === "passed";
        li.appendChild(
          makeEl(
            doc,
            "span",
            `status-badge ${ok ? "status-ok" : "status-warn"}`,
            chk.conclusion || chk.status || "pending",
          ),
        );
        list.appendChild(li);
      }
      pubOutputEl.appendChild(list);
    }
  }

  function render(snap) {
    renderSmokeOutput(snap);
    renderRunOutput(snap);
    renderDiffOutput(snap);
    renderPublishOutput(snap);
  }

  const unsub = controller.subscribe(render);
  syncSmokePaidGate();
  syncRunPaidGate();
  render(controller.getState());

  return {
    controller,
    setWorkspaceDefaults(defaults) {
      if (!defaults || typeof defaults !== "object") {
        return;
      }
      if (defaults.workspaceDir && !runWsInput.value) {
        runWsInput.value = defaults.workspaceDir;
      }
      if (defaults.diffBaseDir && !baseDirInput.value) {
        baseDirInput.value = defaults.diffBaseDir;
      }
      if (defaults.diffHeadDir && !headDirInput.value) {
        headDirInput.value = defaults.diffHeadDir;
      }
    },
    setTask(projectId, taskDetail) {
      const prevTaskId = controller.getState().taskId;
      const nextTaskId = taskDetail?.id ? String(taskDetail.id) : null;
      const taskChanged = prevTaskId !== nextTaskId;
      controller.setTask(projectId, taskDetail);
      if (taskDetail?.diff_sha) {
        pubDiffShaInput.value = taskDetail.diff_sha;
      } else if (taskChanged) {
        pubDiffShaInput.value = "";
      }
      if (taskDetail?.head_sha) {
        pubHeadShaInput.value = taskDetail.head_sha;
      } else if (taskChanged) {
        pubHeadShaInput.value = "";
      }
      if (!pubRepoInput.value) {
        pubRepoInput.value = "g-latam/fragua";
      }
      if (nextTaskId && (taskChanged || !pubHeadInput.value)) {
        pubHeadInput.value = `fragua/${nextTaskId.toLowerCase()}`;
      }
      if (taskDetail?.title && (taskChanged || !pubTitleInput.value)) {
        pubTitleInput.value = taskDetail.title;
      }
    },
    destroy() {
      unsub();
      clearNode(rootEl);
    },
  };
}
