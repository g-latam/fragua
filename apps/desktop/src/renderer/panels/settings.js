export const ENV_VAR_NAME_PATTERN = /^[A-Z_][A-Z0-9_]{0,63}$/;
const REPO_PATTERN = /^[a-zA-Z0-9_.-]+\/[a-zA-Z0-9_.-]+$/;

function trimString(value) {
  return typeof value === "string" ? value.trim() : "";
}

function sanitizeError(err) {
  const raw = err instanceof Error && err.message ? err.message : String(err ?? "Unknown error");
  return raw
    .replace(/Bearer\s+\S+/gi, "Bearer [REDACTED]")
    .replace(/sk-[A-Za-z0-9_-]{8,}/g, "[REDACTED_KEY]")
    .replace(/gh[pousr]_[A-Za-z0-9_]{8,}/g, "[REDACTED_TOKEN]")
    .replace(/lin_api_[A-Za-z0-9]{8,}/g, "[REDACTED_KEY]");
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

export function formatConnectionBadge(connected, statusText) {
  const norm = trimString(statusText).toLowerCase();
  if (norm === "disabled") {
    return { label: "Disabled", variant: "status-muted" };
  }
  if (connected || norm === "connected" || norm === "configured" || norm === "ready_live_publish") {
    if (norm === "gh_cli_authenticated_dry_run_only") {
      return { label: "gh CLI Ready (Dry-Run)", variant: "status-warn" };
    }
    return { label: norm === "ready_live_publish" ? "Connected (Live PR)" : "Connected", variant: "status-ok" };
  }
  if (norm === "missing_api_key") {
    return { label: "API Key Env Missing", variant: "status-warn" };
  }
  if (norm === "dry_run_only") {
    return { label: "Dry-Run Only", variant: "status-warn" };
  }
  return { label: "Disconnected", variant: "status-err" };
}

export function createSettingsController(api, options = {}) {
  const listeners = new Set();

  let state = {
    loading: false,
    saving: false,
    settings: null,
    error: null,
    saveError: null,
    saveSuccess: null,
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

  async function refresh() {
    if (!api || typeof api.getSettings !== "function") {
      setState({
        loading: false,
        settings: null,
        error: "Local Fragua bridge getSettings is unavailable.",
      });
      return null;
    }

    setState({ loading: true, error: null });
    try {
      const settings = await api.getSettings();
      setState({ loading: false, settings, error: null });
      if (typeof options.onSettingsLoaded === "function") {
        options.onSettingsLoaded(settings);
      }
      return settings;
    } catch (err) {
      setState({
        loading: false,
        error: `Unable to load settings: ${sanitizeError(err)}`,
      });
      return null;
    }
  }

  async function save(input = {}) {
    if (!api || typeof api.updateSettings !== "function") {
      const error = "Local Fragua bridge updateSettings is unavailable.";
      setState({ saveError: error, saveSuccess: null });
      return { ok: false, error };
    }

    if (Array.isArray(input.stages)) {
      for (const st of input.stages) {
        const envName = trimString(st.api_key_env);
        if (envName && !ENV_VAR_NAME_PATTERN.test(envName)) {
          const error = `Stage ${st.id}: api_key_env must be an env var name (e.g. OPENAI_API_KEY), never a raw key.`;
          setState({ saveError: error, saveSuccess: null });
          return { ok: false, error };
        }
      }
    }

    if (input.linear?.api_key_env && !ENV_VAR_NAME_PATTERN.test(trimString(input.linear.api_key_env))) {
      const error = "Linear api_key_env must be an env var name (e.g. LINEAR_API_KEY), never a raw key.";
      setState({ saveError: error, saveSuccess: null });
      return { ok: false, error };
    }

    if (input.github_issues?.repo && !REPO_PATTERN.test(trimString(input.github_issues.repo))) {
      const error = "GitHub Issues repo must be formatted as owner/repo.";
      setState({ saveError: error, saveSuccess: null });
      return { ok: false, error };
    }
    if (input.github_issues?.token_env && !ENV_VAR_NAME_PATTERN.test(trimString(input.github_issues.token_env))) {
      const error = "GitHub Issues token_env must be an env var name (e.g. GITHUB_TOKEN), never a raw token.";
      setState({ saveError: error, saveSuccess: null });
      return { ok: false, error };
    }

    if (input.github_pr?.repo && !REPO_PATTERN.test(trimString(input.github_pr.repo))) {
      const error = "GitHub PR repo must be formatted as owner/repo.";
      setState({ saveError: error, saveSuccess: null });
      return { ok: false, error };
    }
    if (input.github_pr?.token_env && !ENV_VAR_NAME_PATTERN.test(trimString(input.github_pr.token_env))) {
      const error = "GitHub PR token_env must be an env var name (e.g. GITHUB_TOKEN), never a raw token.";
      setState({ saveError: error, saveSuccess: null });
      return { ok: false, error };
    }

    setState({ saving: true, saveError: null, saveSuccess: null });
    try {
      const updated = await api.updateSettings(input);
      setState({
        saving: false,
        settings: updated,
        saveError: null,
        saveSuccess: `Settings saved locally (${updated.updated_at || "synced"}) — zero raw secrets stored.`,
      });
      if (typeof options.onSettingsLoaded === "function") {
        options.onSettingsLoaded(updated);
      }
      return { ok: true, settings: updated };
    } catch (err) {
      const error = sanitizeError(err);
      setState({ saving: false, saveError: error, saveSuccess: null });
      return { ok: false, error };
    }
  }

  return {
    getState,
    subscribe,
    refresh,
    save,
  };
}

export function mountSettingsPanel(rootEl, api, options = {}) {
  const doc = options.documentRef ?? rootEl?.ownerDocument ?? globalThis.document;
  if (!rootEl || !doc) {
    throw new Error("mountSettingsPanel requires a valid root element and document");
  }

  const controller = createSettingsController(api, options);
  clearNode(rootEl);

  const root = makeEl(doc, "div", "st-root");
  rootEl.appendChild(root);

  // Header & Live Re-check Bar
  const topBar = makeEl(doc, "div", "callout callout--tip st-top-banner");
  const topBarCopy = makeEl(doc, "div", "st-top-banner-copy");
  topBarCopy.appendChild(
    makeEl(doc, "span", "callout-title", "Agentic Orchestration Framework, Stage Models & Connections"),
  );
  topBarCopy.appendChild(
    makeEl(
      doc,
      "p",
      "callout-body",
      "Inspect Fragua's self-hosted execution pipeline, configure which provider/model runs at each stage, and check live Linear, GitHub Issues, and GitHub PR authentication status (env var names only — raw keys are never stored or displayed).",
    ),
  );
  const topBarActions = makeEl(doc, "div", "st-top-actions");
  const recheckBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Re-check Live Connections");
  recheckBtn.type = "button";
  recheckBtn.setAttribute("data-testid", "st-recheck-btn");
  topBarActions.appendChild(recheckBtn);
  topBar.appendChild(topBarCopy);
  topBar.appendChild(topBarActions);
  root.appendChild(topBar);

  const loadErrorEl = makeEl(doc, "p", "error-callout is-hidden");
  loadErrorEl.setAttribute("data-testid", "st-load-error");
  root.appendChild(loadErrorEl);

  // =========================================================================
  // 1. Orchestration Framework & 7-Step Pipeline Card
  // =========================================================================
  const orchCard = makeEl(doc, "article", "card card-tactile card-wide st-card");
  const orchHead = makeEl(doc, "div", "card-header");
  const orchHeadLeft = makeEl(doc, "div", "card-header-left");
  orchHeadLeft.appendChild(makeEl(doc, "span", "tile tile--green", "OR"));
  orchHeadLeft.appendChild(makeEl(doc, "h2", "", "Agentic Orchestration Framework"));
  orchHead.appendChild(orchHeadLeft);
  const orchModeChip = makeEl(doc, "span", "status-badge status-ok", "Self-Hosted · concurrency=1");
  orchHead.appendChild(orchModeChip);
  orchCard.appendChild(orchHead);

  const orchSummaryList = makeEl(doc, "dl", "kv-dotted");
  orchSummaryList.setAttribute("data-testid", "st-orch-summary");
  orchCard.appendChild(orchSummaryList);

  const guardrailStrip = makeEl(doc, "div", "chip-row");
  guardrailStrip.setAttribute("data-testid", "st-guardrails");
  orchCard.appendChild(guardrailStrip);

  const pipelineWrap = makeEl(doc, "div", "st-pipeline-grid");
  pipelineWrap.setAttribute("data-testid", "st-pipeline");
  orchCard.appendChild(pipelineWrap);

  root.appendChild(orchCard);

  // =========================================================================
  // Form wrapping Stage Models + Issue Sources + GitHub PR Connection
  // =========================================================================
  const form = makeEl(doc, "form", "st-form");
  root.appendChild(form);

  // 2. Stage-by-Stage Model Matrix Card
  const stagesCard = makeEl(doc, "article", "card card-tactile card-wide st-card");
  const stagesHead = makeEl(doc, "div", "card-header");
  const stagesLeft = makeEl(doc, "div", "card-header-left");
  stagesLeft.appendChild(makeEl(doc, "span", "tile tile--violet", "ML"));
  stagesLeft.appendChild(makeEl(doc, "h2", "", "Model Routing by Orchestration Stage"));
  stagesHead.appendChild(stagesLeft);
  stagesHead.appendChild(makeEl(doc, "span", "mono-chip", "PUT /api/v1/settings"));
  stagesCard.appendChild(stagesHead);

  const stagesTableWrap = makeEl(doc, "div", "as-table-wrap");
  const stagesTable = makeEl(doc, "table", "as-table st-stage-table");
  const stagesHeadRow = makeEl(doc, "tr");
  for (const col of ["Stage & Role", "Provider", "Model ID", "API Key Env Var", "Host Key", "Sandbox", "Max USD"]) {
    stagesHeadRow.appendChild(makeEl(doc, "th", "", col));
  }
  const stagesThead = makeEl(doc, "thead");
  stagesThead.appendChild(stagesHeadRow);
  stagesTable.appendChild(stagesThead);
  const stagesTbody = makeEl(doc, "tbody");
  stagesTbody.setAttribute("data-testid", "st-stages-tbody");
  stagesTable.appendChild(stagesTbody);
  stagesTableWrap.appendChild(stagesTable);
  stagesCard.appendChild(stagesTableWrap);
  form.appendChild(stagesCard);

  // 3. Issue Sources + GitHub PR Connection Grid
  const connGrid = makeEl(doc, "div", "st-conn-grid");
  form.appendChild(connGrid);

  // 3A. Issue Sources Card (Linear + GitHub Issues)
  const issuesCard = makeEl(doc, "article", "card card-tactile st-card");
  const issuesHead = makeEl(doc, "div", "card-header");
  const issuesLeft = makeEl(doc, "div", "card-header-left");
  issuesLeft.appendChild(makeEl(doc, "span", "tile tile--blue", "IS"));
  issuesLeft.appendChild(makeEl(doc, "h2", "", "Work Issue Sources (Linear & GitHub Issues)"));
  issuesHead.appendChild(issuesLeft);
  const activeSourceChip = makeEl(doc, "span", "mono-chip", "source: both");
  issuesHead.appendChild(activeSourceChip);
  issuesCard.appendChild(issuesHead);

  const activeSourceField = makeEl(doc, "label", "wb-field");
  activeSourceField.appendChild(makeEl(doc, "span", "wb-label", "Primary Issue Intake Source"));
  const activeSourceSel = makeEl(doc, "select", "wb-input");
  activeSourceSel.setAttribute("data-testid", "st-active-source");
  for (const [val, lbl] of [
    ["both", "Linear + GitHub Issues"],
    ["linear", "Linear only"],
    ["github_issues", "GitHub Issues only"],
    ["manual", "Manual / Local Tasks only"],
  ]) {
    const opt = makeEl(doc, "option", "", lbl);
    opt.value = val;
    activeSourceSel.appendChild(opt);
  }
  activeSourceField.appendChild(activeSourceSel);
  issuesCard.appendChild(activeSourceField);

  // Linear sub-block
  const linearBox = makeEl(doc, "div", "st-subcard");
  const linearTop = makeEl(doc, "div", "st-subcard-head");
  const linearEnableLabel = makeEl(doc, "label", "wb-inline-check st-subcard-title");
  const linearEnableCheck = makeEl(doc, "input", "wb-checkbox");
  linearEnableCheck.type = "checkbox";
  linearEnableCheck.setAttribute("data-testid", "st-linear-enabled");
  linearEnableLabel.appendChild(linearEnableCheck);
  linearEnableLabel.appendChild(makeEl(doc, "strong", "", "Linear"));
  linearTop.appendChild(linearEnableLabel);
  const linearStatusBadge = makeEl(doc, "span", "status-badge status-muted", "Checking…");
  linearStatusBadge.setAttribute("data-testid", "st-linear-badge");
  linearTop.appendChild(linearStatusBadge);
  linearBox.appendChild(linearTop);

  const linearRow1 = makeEl(doc, "div", "wb-row-3");
  const linearWsField = makeEl(doc, "label", "wb-field");
  linearWsField.appendChild(makeEl(doc, "span", "wb-label", "Workspace"));
  const linearWsInput = makeEl(doc, "input", "wb-input");
  linearWsInput.setAttribute("data-testid", "st-linear-workspace");
  linearWsField.appendChild(linearWsInput);
  linearRow1.appendChild(linearWsField);

  const linearTeamField = makeEl(doc, "label", "wb-field");
  linearTeamField.appendChild(makeEl(doc, "span", "wb-label", "Team"));
  const linearTeamInput = makeEl(doc, "input", "wb-input");
  linearTeamInput.setAttribute("data-testid", "st-linear-team");
  linearTeamField.appendChild(linearTeamInput);
  linearRow1.appendChild(linearTeamField);

  const linearProjField = makeEl(doc, "label", "wb-field");
  linearProjField.appendChild(makeEl(doc, "span", "wb-label", "Project Key"));
  const linearProjInput = makeEl(doc, "input", "wb-input");
  linearProjInput.setAttribute("data-testid", "st-linear-project");
  linearProjField.appendChild(linearProjInput);
  linearRow1.appendChild(linearProjField);
  linearBox.appendChild(linearRow1);

  const linearEnvField = makeEl(doc, "label", "wb-field");
  linearEnvField.appendChild(makeEl(doc, "span", "wb-label", "API Key Env Var (name only)"));
  const linearEnvInput = makeEl(doc, "input", "wb-input");
  linearEnvInput.setAttribute("data-testid", "st-linear-env");
  linearEnvField.appendChild(linearEnvInput);
  linearBox.appendChild(linearEnvField);

  const linearNoteEl = makeEl(doc, "p", "st-note", "");
  linearBox.appendChild(linearNoteEl);
  issuesCard.appendChild(linearBox);

  // GitHub Issues sub-block
  const ghiBox = makeEl(doc, "div", "st-subcard");
  const ghiTop = makeEl(doc, "div", "st-subcard-head");
  const ghiEnableLabel = makeEl(doc, "label", "wb-inline-check st-subcard-title");
  const ghiEnableCheck = makeEl(doc, "input", "wb-checkbox");
  ghiEnableCheck.type = "checkbox";
  ghiEnableCheck.setAttribute("data-testid", "st-ghi-enabled");
  ghiEnableLabel.appendChild(ghiEnableCheck);
  ghiEnableLabel.appendChild(makeEl(doc, "strong", "", "GitHub Issues"));
  ghiTop.appendChild(ghiEnableLabel);
  const ghiStatusBadge = makeEl(doc, "span", "status-badge status-muted", "Checking…");
  ghiStatusBadge.setAttribute("data-testid", "st-ghi-badge");
  ghiTop.appendChild(ghiStatusBadge);
  ghiBox.appendChild(ghiTop);

  const ghiRow = makeEl(doc, "div", "wb-row-2");
  const ghiRepoField = makeEl(doc, "label", "wb-field");
  ghiRepoField.appendChild(makeEl(doc, "span", "wb-label", "Repository (owner/repo)"));
  const ghiRepoInput = makeEl(doc, "input", "wb-input");
  ghiRepoInput.setAttribute("data-testid", "st-ghi-repo");
  ghiRepoField.appendChild(ghiRepoInput);
  ghiRow.appendChild(ghiRepoField);

  const ghiEnvField = makeEl(doc, "label", "wb-field");
  ghiEnvField.appendChild(makeEl(doc, "span", "wb-label", "Token Env Var (name only)"));
  const ghiEnvInput = makeEl(doc, "input", "wb-input");
  ghiEnvInput.setAttribute("data-testid", "st-ghi-env");
  ghiEnvField.appendChild(ghiEnvInput);
  ghiRow.appendChild(ghiEnvField);
  ghiBox.appendChild(ghiRow);

  const ghiMetaList = makeEl(doc, "dl", "kv-dotted");
  ghiBox.appendChild(ghiMetaList);
  issuesCard.appendChild(ghiBox);

  connGrid.appendChild(issuesCard);

  // 3B. GitHub PR Publisher Connection Card
  const prCard = makeEl(doc, "article", "card card-tactile st-card");
  const prHead = makeEl(doc, "div", "card-header");
  const prLeft = makeEl(doc, "div", "card-header-left");
  prLeft.appendChild(makeEl(doc, "span", "tile tile--sand", "PR"));
  prLeft.appendChild(makeEl(doc, "h2", "", "GitHub Pull Request Connection"));
  prHead.appendChild(prLeft);
  const prStatusBadge = makeEl(doc, "span", "status-badge status-muted", "Checking…");
  prStatusBadge.setAttribute("data-testid", "st-ghpr-badge");
  prHead.appendChild(prStatusBadge);
  prCard.appendChild(prHead);

  const prEnableLabel = makeEl(doc, "label", "wb-inline-check");
  const prEnableCheck = makeEl(doc, "input", "wb-checkbox");
  prEnableCheck.type = "checkbox";
  prEnableCheck.setAttribute("data-testid", "st-ghpr-enabled");
  prEnableLabel.appendChild(prEnableCheck);
  prEnableLabel.appendChild(makeEl(doc, "span", "", "Enable GitHub PR Publisher integration"));
  prCard.appendChild(prEnableLabel);

  const prRow1 = makeEl(doc, "div", "wb-row-2");
  const prRepoField = makeEl(doc, "label", "wb-field");
  prRepoField.appendChild(makeEl(doc, "span", "wb-label", "Target Repo (owner/repo)"));
  const prRepoInput = makeEl(doc, "input", "wb-input");
  prRepoInput.setAttribute("data-testid", "st-ghpr-repo");
  prRepoField.appendChild(prRepoInput);
  prRow1.appendChild(prRepoField);

  const prBaseField = makeEl(doc, "label", "wb-field");
  prBaseField.appendChild(makeEl(doc, "span", "wb-label", "Default Base Branch"));
  const prBaseInput = makeEl(doc, "input", "wb-input");
  prBaseInput.setAttribute("data-testid", "st-ghpr-base");
  prBaseField.appendChild(prBaseInput);
  prRow1.appendChild(prBaseField);
  prCard.appendChild(prRow1);

  const prRow2 = makeEl(doc, "div", "wb-row-2");
  const prRemoteField = makeEl(doc, "label", "wb-field");
  prRemoteField.appendChild(makeEl(doc, "span", "wb-label", "Git Remote Name"));
  const prRemoteInput = makeEl(doc, "input", "wb-input");
  prRemoteInput.setAttribute("data-testid", "st-ghpr-remote");
  prRemoteField.appendChild(prRemoteInput);
  prRow2.appendChild(prRemoteField);

  const prEnvField = makeEl(doc, "label", "wb-field");
  prEnvField.appendChild(makeEl(doc, "span", "wb-label", "Token Env Var (name only)"));
  const prEnvInput = makeEl(doc, "input", "wb-input");
  prEnvInput.setAttribute("data-testid", "st-ghpr-env");
  prEnvField.appendChild(prEnvInput);
  prRow2.appendChild(prEnvField);
  prCard.appendChild(prRow2);

  const prDryLabel = makeEl(doc, "label", "wb-inline-check");
  const prDryCheck = makeEl(doc, "input", "wb-checkbox");
  prDryCheck.type = "checkbox";
  prDryCheck.setAttribute("data-testid", "st-ghpr-dry-run");
  prDryLabel.appendChild(prDryCheck);
  prDryLabel.appendChild(makeEl(doc, "span", "", "Default dry_run=true on Workbench PR publishing"));
  prCard.appendChild(prDryLabel);

  const prProbeList = makeEl(doc, "dl", "kv-dotted");
  prProbeList.setAttribute("data-testid", "st-ghpr-probes");
  prCard.appendChild(prProbeList);

  const prScopeWarn = makeEl(doc, "div", "callout callout--warn is-hidden");
  prScopeWarn.setAttribute("data-testid", "st-ghpr-workflow-warn");
  prScopeWarn.appendChild(makeEl(doc, "span", "callout-title", "GitHub CLI Scope Advisory"));
  prScopeWarn.appendChild(
    makeEl(
      doc,
      "p",
      "callout-body",
      "Local gh CLI auth lacks the 'workflow' scope. PRs touching .github/workflows/* require refreshing scopes or a scoped GITHUB_TOKEN.",
    ),
  );
  prCard.appendChild(prScopeWarn);

  const prGovNote = makeEl(doc, "div", "callout callout--insight");
  prGovNote.appendChild(makeEl(doc, "span", "callout-title", "Immutable PR Safety Boundaries"));
  prGovNote.appendChild(
    makeEl(
      doc,
      "p",
      "callout-body",
      "auto_merge_allowed: false · human_publish_approval_required: true · Protected branches (main, master, release/*) are always blocked fail-closed.",
    ),
  );
  prCard.appendChild(prGovNote);

  connGrid.appendChild(prCard);

  // Save Bar
  const saveBar = makeEl(doc, "div", "st-save-bar");
  const saveBtn = makeEl(doc, "button", "btn-pop", "Save Orchestration & Integration Settings");
  saveBtn.type = "submit";
  saveBtn.setAttribute("data-testid", "st-save-btn");
  const saveStatusChip = makeEl(doc, "span", "mono-chip", "Not yet persisted");
  saveStatusChip.setAttribute("data-testid", "st-persisted-chip");
  saveBar.appendChild(saveBtn);
  saveBar.appendChild(saveStatusChip);
  form.appendChild(saveBar);

  const saveErrorEl = makeEl(doc, "p", "error-callout is-hidden");
  saveErrorEl.setAttribute("data-testid", "st-save-error");
  const saveSuccessEl = makeEl(doc, "p", "ht-success-callout is-hidden");
  saveSuccessEl.setAttribute("data-testid", "st-save-success");
  form.appendChild(saveErrorEl);
  form.appendChild(saveSuccessEl);

  let stageInputControls = [];

  recheckBtn.addEventListener("click", () => {
    void controller.refresh();
  });

  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    const stages = stageInputControls.map((ctrl) => ({
      id: ctrl.id,
      provider: ctrl.providerSel.value,
      model: ctrl.modelInput.value,
      api_key_env: ctrl.envInput.value,
      sandbox: ctrl.sandboxSel.value,
      max_usd: Number(ctrl.maxUsdInput.value),
    }));

    void controller.save({
      stages,
      active_source: activeSourceSel.value,
      linear: {
        enabled: linearEnableCheck.checked,
        workspace: linearWsInput.value,
        team: linearTeamInput.value,
        project: linearProjInput.value,
        api_key_env: linearEnvInput.value,
      },
      github_issues: {
        enabled: ghiEnableCheck.checked,
        repo: ghiRepoInput.value,
        token_env: ghiEnvInput.value,
      },
      github_pr: {
        enabled: prEnableCheck.checked,
        repo: prRepoInput.value,
        remote: prRemoteInput.value,
        default_base: prBaseInput.value,
        token_env: prEnvInput.value,
        dry_run_default: prDryCheck.checked,
      },
      actor: "desktop-operator",
    });
  });

  function render(snap) {
    recheckBtn.disabled = snap.loading;
    recheckBtn.textContent = snap.loading ? "Checking…" : "Re-check Live Connections";
    saveBtn.disabled = snap.saving || !snap.settings;
    saveBtn.textContent = snap.saving ? "Saving…" : "Save Orchestration & Integration Settings";

    if (snap.error) {
      loadErrorEl.textContent = snap.error;
      loadErrorEl.classList.remove("is-hidden");
    } else {
      loadErrorEl.textContent = "";
      loadErrorEl.classList.add("is-hidden");
    }

    if (snap.saveError) {
      saveErrorEl.textContent = snap.saveError;
      saveErrorEl.classList.remove("is-hidden");
    } else {
      saveErrorEl.textContent = "";
      saveErrorEl.classList.add("is-hidden");
    }

    if (snap.saveSuccess) {
      saveSuccessEl.textContent = snap.saveSuccess;
      saveSuccessEl.classList.remove("is-hidden");
    } else {
      saveSuccessEl.textContent = "";
      saveSuccessEl.classList.add("is-hidden");
    }

    const s = snap.settings;
    if (!s) {
      return;
    }

    saveStatusChip.textContent = s.persisted
      ? `Persisted in stateDir (${s.updated_at || "saved"})`
      : "Using built-in Phase 0 defaults (not yet saved)";

    // 1. Orchestration Framework & Pipeline
    const orch = s.orchestration || {};
    const gr = orch.guardrails || {};
    orchModeChip.textContent = `${orch.execution_mode || "local"} · concurrency=${gr.concurrency ?? 1}`;

    clearNode(orchSummaryList);
    addDottedRow(doc, orchSummaryList, "Framework", orch.framework || "Fragua Local Orchestrator");
    addDottedRow(doc, orchSummaryList, "Isolation Driver", orch.isolation_driver || "Lima / VZ");
    addDottedRow(doc, orchSummaryList, "Manifest Path", orch.manifest_path || "—");
    addDottedRow(doc, orchSummaryList, "State Store", orch.state_dir || "—");
    addDottedRow(
      doc,
      orchSummaryList,
      "Pilot Env File",
      `${orch.pilot_env_path || "~/.config/fragua/pilot.env"} (${orch.pilot_env_present ? "PRESENT" : "MISSING"})`,
    );

    clearNode(guardrailStrip);
    const guardrailChips = [
      ["Concurrency", String(gr.concurrency ?? 1), "good"],
      ["Auto-Merge", gr.no_auto_merge !== false ? "FORBIDDEN" : "enabled", "good"],
      ["Human Approvals", gr.human_only_approvals !== false ? "REQUIRED" : "off", "good"],
      ["Secret Guard", gr.secret_guard_enabled !== false ? "ACTIVE" : "off", "good"],
      ["Stage 1 / Ceiling", `$${gr.stage1_cap_usd ?? 100} / $${gr.phase0_ceiling_usd ?? 350}`, "violet"],
      ["pilot.env", orch.pilot_env_present ? "Present" : "Missing ($0 mode)", orch.pilot_env_present ? "good" : "warn"],
    ];
    for (const [lbl, val, tone] of guardrailChips) {
      const chip = makeEl(doc, "div", `chip chip--${tone}`);
      chip.appendChild(makeEl(doc, "span", "chip-label", lbl));
      chip.appendChild(makeEl(doc, "span", "chip-value", val));
      guardrailStrip.appendChild(chip);
    }

    clearNode(pipelineWrap);
    const pipeline = Array.isArray(orch.pipeline) ? orch.pipeline : [];
    for (const step of pipeline) {
      const card = makeEl(doc, "div", "st-pipe-step");
      const head = makeEl(doc, "div", "st-pipe-head");
      head.appendChild(makeEl(doc, "span", "mono-chip", `0${step.order}`));
      head.appendChild(makeEl(doc, "strong", "st-pipe-title", step.label));
      card.appendChild(head);
      card.appendChild(makeEl(doc, "span", "st-pipe-boundary mono", step.boundary));
      card.appendChild(makeEl(doc, "p", "st-pipe-note", step.status_note));
      pipelineWrap.appendChild(card);
    }

    // 2. Stage-by-Stage Models Table
    clearNode(stagesTbody);
    stageInputControls = [];
    const stages = Array.isArray(s.stages) ? s.stages : [];
    for (const st of stages) {
      const tr = makeEl(doc, "tr");

      const nameTd = makeEl(doc, "td");
      nameTd.appendChild(makeEl(doc, "div", "st-stage-name", st.label || st.id));
      nameTd.appendChild(makeEl(doc, "div", "st-stage-role", st.role || ""));
      tr.appendChild(nameTd);

      const provTd = makeEl(doc, "td");
      const providerSel = makeEl(doc, "select", "wb-input st-compact-input");
      providerSel.setAttribute("data-testid", `st-stage-${st.id}-provider`);
      for (const [v, l] of [
        ["mock", "mock ($0)"],
        ["openai", "openai"],
      ]) {
        const opt = makeEl(doc, "option", "", l);
        opt.value = v;
        providerSel.appendChild(opt);
      }
      providerSel.value = st.provider || "mock";
      provTd.appendChild(providerSel);
      tr.appendChild(provTd);

      const modelTd = makeEl(doc, "td");
      const modelInput = makeEl(doc, "input", "wb-input st-compact-input mono");
      modelInput.value = st.model || "";
      modelInput.setAttribute("data-testid", `st-stage-${st.id}-model`);
      modelTd.appendChild(modelInput);
      tr.appendChild(modelTd);

      const envTd = makeEl(doc, "td");
      const envInput = makeEl(doc, "input", "wb-input st-compact-input mono");
      envInput.value = st.api_key_env || "OPENAI_API_KEY";
      envInput.setAttribute("data-testid", `st-stage-${st.id}-env`);
      envTd.appendChild(envInput);
      tr.appendChild(envTd);

      const keyTd = makeEl(doc, "td");
      const keyBadge =
        st.provider === "mock"
          ? makeEl(doc, "span", "status-badge status-muted", "Not needed")
          : makeEl(
              doc,
              "span",
              `status-badge ${st.api_key_configured ? "status-ok" : "status-warn"}`,
              st.api_key_configured ? "Env SET" : "Env MISSING",
            );
      keyTd.appendChild(keyBadge);
      tr.appendChild(keyTd);

      const sbTd = makeEl(doc, "td");
      const sandboxSel = makeEl(doc, "select", "wb-input st-compact-input");
      sandboxSel.setAttribute("data-testid", `st-stage-${st.id}-sandbox`);
      for (const [v, l] of [
        ["local", "local"],
        ["mock", "mock"],
        ["lima", "lima (VZ)"],
      ]) {
        const opt = makeEl(doc, "option", "", l);
        opt.value = v;
        sandboxSel.appendChild(opt);
      }
      sandboxSel.value = st.sandbox || "mock";
      sbTd.appendChild(sandboxSel);
      tr.appendChild(sbTd);

      const usdTd = makeEl(doc, "td");
      const maxUsdInput = makeEl(doc, "input", "wb-input st-compact-input st-usd-input mono");
      maxUsdInput.type = "number";
      maxUsdInput.setAttribute("step", "0.05");
      maxUsdInput.setAttribute("min", "0");
      maxUsdInput.value = String(typeof st.max_usd === "number" ? st.max_usd : 0);
      maxUsdInput.setAttribute("data-testid", `st-stage-${st.id}-max-usd`);
      usdTd.appendChild(maxUsdInput);
      tr.appendChild(usdTd);

      stagesTbody.appendChild(tr);
      stageInputControls.push({ id: st.id, providerSel, modelInput, envInput, sandboxSel, maxUsdInput });
    }

    // 3. Issue Sources (Linear & GitHub Issues)
    const sources = s.integrations?.issue_sources || {};
    const lin = sources.linear || {};
    const ghi = sources.github_issues || {};

    activeSourceSel.value = sources.active_source || "both";
    activeSourceChip.textContent = `source: ${sources.active_source || "both"}`;

    linearEnableCheck.checked = Boolean(lin.enabled);
    linearWsInput.value = lin.workspace || "";
    linearTeamInput.value = lin.team || "";
    linearProjInput.value = lin.project || "";
    linearEnvInput.value = lin.api_key_env || "LINEAR_API_KEY";
    const linBadge = formatConnectionBadge(lin.connected, lin.status);
    linearStatusBadge.className = `status-badge ${linBadge.variant}`;
    linearStatusBadge.textContent = linBadge.label;
    linearNoteEl.textContent = lin.scope_note || "";

    ghiEnableCheck.checked = Boolean(ghi.enabled);
    ghiRepoInput.value = ghi.repo || "";
    ghiEnvInput.value = ghi.token_env || "GITHUB_TOKEN";
    const ghiBadge = formatConnectionBadge(ghi.connected, ghi.status);
    ghiStatusBadge.className = `status-badge ${ghiBadge.variant}`;
    ghiStatusBadge.textContent = ghiBadge.label;

    clearNode(ghiMetaList);
    addDottedRow(doc, ghiMetaList, "Auth Mechanism", ghi.connection_mechanism || "none");
    addDottedRow(doc, ghiMetaList, "Env Token", ghi.token_configured ? "SET" : "MISSING");
    addDottedRow(
      doc,
      ghiMetaList,
      "gh CLI Auth",
      ghi.gh_cli_authenticated ? `Authenticated (${ghi.gh_account || "github.com"})` : "Not authenticated",
    );
    addDottedRow(
      doc,
      ghiMetaList,
      "gh Token Scopes",
      Array.isArray(ghi.gh_scopes) && ghi.gh_scopes.length > 0 ? ghi.gh_scopes.join(", ") : "—",
    );

    // 4. GitHub PR Publisher Connection
    const pr = s.integrations?.github_pr || {};
    prEnableCheck.checked = Boolean(pr.enabled);
    prRepoInput.value = pr.repo || "";
    prBaseInput.value = pr.default_base || "main";
    prRemoteInput.value = pr.remote || "origin";
    prEnvInput.value = pr.token_env || "GITHUB_TOKEN";
    prDryCheck.checked = pr.dry_run_default !== false;

    const prBadge = formatConnectionBadge(pr.connected, pr.status);
    prStatusBadge.className = `status-badge ${prBadge.variant}`;
    prStatusBadge.textContent = prBadge.label;

    clearNode(prProbeList);
    addDottedRow(doc, prProbeList, "Local Git Remote URL", pr.remote_url || "not detected");
    addDottedRow(
      doc,
      prProbeList,
      `Env ${pr.token_env || "GITHUB_TOKEN"}`,
      pr.token_configured ? "SET (live push/PR ready)" : "MISSING (use dry_run or set env)",
    );
    addDottedRow(
      doc,
      prProbeList,
      "gh CLI Account",
      pr.gh_cli_authenticated ? `${pr.gh_account || "authenticated"}` : "Not authenticated",
    );
    addDottedRow(
      doc,
      prProbeList,
      "gh CLI Scopes",
      Array.isArray(pr.gh_scopes) && pr.gh_scopes.length > 0 ? pr.gh_scopes.join(", ") : "—",
    );
    addDottedRow(
      doc,
      prProbeList,
      "Protected Branches",
      Array.isArray(pr.protected_branches) ? pr.protected_branches.join(", ") : "main, master, release/*",
    );

    prScopeWarn.classList.toggle("is-hidden", !pr.missing_workflow_scope);
  }

  const unsub = controller.subscribe(render);
  render(controller.getState());

  return {
    controller,
    refresh() {
      return controller.refresh();
    },
    destroy() {
      unsub();
      clearNode(rootEl);
    },
  };
}
