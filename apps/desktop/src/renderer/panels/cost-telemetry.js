export const STAGE1_CAP_USD = 100;
export const REVIEW_THRESHOLD_USD = 250;
export const PHASE0_CEILING_USD = 350;

export const BILLING_CAVEAT_FALLBACK =
  "Billing caveat: Local budget guards track observed ledger estimates only and do NOT guarantee exact external provider billing cutoffs. Always reconcile against provider invoices.";

export const ENERGY_DISCLOSURE_TEXT =
  "Declared-method host estimate (assumed watts × duration) — NOT a calibrated hardware power meter.";

function formatUsd(value) {
  const n = typeof value === "number" && Number.isFinite(value) ? value : 0;
  return `$${n.toFixed(2)}`;
}

function formatUsdFine(value) {
  const n = typeof value === "number" && Number.isFinite(value) ? value : 0;
  return `$${n.toFixed(4)}`;
}

function sanitizeError(err) {
  const raw = err instanceof Error && err.message ? err.message : String(err ?? "Unknown error");
  return raw
    .replace(/Bearer\s+\S+/gi, "Bearer [REDACTED]")
    .replace(/sk-[A-Za-z0-9_-]{12,}/g, "[REDACTED]");
}

export function evaluateBudgetGauge(report) {
  const budget = report?.budget;
  const effectiveUsd =
    typeof budget?.effective_external_usd === "number" && Number.isFinite(budget.effective_external_usd)
      ? budget.effective_external_usd
      : typeof report?.total_external_variable_usd === "number" &&
          Number.isFinite(report.total_external_variable_usd)
        ? report.total_external_variable_usd
        : 0;

  const authorizedLimitUsd =
    typeof budget?.authorized_limit_usd === "number" && Number.isFinite(budget.authorized_limit_usd)
      ? budget.authorized_limit_usd
      : STAGE1_CAP_USD;

  const remainingUsd =
    typeof budget?.remaining_authorized_usd === "number" &&
    Number.isFinite(budget.remaining_authorized_usd)
      ? budget.remaining_authorized_usd
      : Math.max(0, authorizedLimitUsd - effectiveUsd);

  const alertLevel = typeof budget?.alert_level === "string" ? budget.alert_level : "ok";
  const allowNewRuns = budget?.allow_new_runs !== false;
  const reviewRequired =
    Boolean(budget?.review_required) ||
    alertLevel === "review_threshold_reached" ||
    effectiveUsd >= REVIEW_THRESHOLD_USD;

  const pctOfCeiling = Math.max(0, Math.min(100, (effectiveUsd / PHASE0_CEILING_USD) * 100));

  let bannerVariant = "tip";
  let bannerTitle = "Budget Status: OK";
  let bannerMessage = `External variable spend ${formatUsd(effectiveUsd)} within authorized limit (${formatUsd(authorizedLimitUsd)}). New runs permitted.`;

  if (alertLevel === "ceiling_reached" || alertLevel === "over_authorized_limit" || !allowNewRuns) {
    bannerVariant = "danger";
    if (alertLevel === "ceiling_reached" || effectiveUsd >= PHASE0_CEILING_USD) {
      bannerTitle = "Phase 0 Ceiling Reached (USD 350) — New Runs Halted";
      bannerMessage = `allow_new_runs: false · Effective external spend (${formatUsd(effectiveUsd)}) reached the Phase 0 ceiling of $${PHASE0_CEILING_USD}. No further paid runs permitted.`;
    } else if (alertLevel === "stage1_cap_reached") {
      bannerTitle = "Stage 1 Cap Reached (USD 100) — New Runs Halted";
      bannerMessage = `allow_new_runs: false · Effective external spend (${formatUsd(effectiveUsd)}) reached the Stage 1 authorized cap ($${STAGE1_CAP_USD}). Explicit stage expansion required.`;
    } else {
      bannerTitle = "Authorized Budget Limit Reached — New Runs Halted";
      bannerMessage = `allow_new_runs: false · Effective external spend (${formatUsd(effectiveUsd)}) exceeded authorized limit (${formatUsd(authorizedLimitUsd)}).`;
    }
  } else if (alertLevel === "review_threshold_reached" || reviewRequired) {
    bannerVariant = "warn";
    bannerTitle = "Mandatory Review Threshold Reached (USD 250)";
    bannerMessage = `review_required: true · Effective external spend (${formatUsd(effectiveUsd)}) reached the $${REVIEW_THRESHOLD_USD} mandatory human budget review threshold before approaching the $${PHASE0_CEILING_USD} ceiling.`;
  }

  return {
    effectiveUsd,
    authorizedLimitUsd,
    remainingUsd,
    pctOfCeiling,
    alertLevel,
    allowNewRuns,
    reviewRequired,
    bannerVariant,
    bannerTitle,
    bannerMessage,
    markers: [
      {
        id: "stage1",
        label: "Stage 1 ($100)",
        usd: STAGE1_CAP_USD,
        pct: (STAGE1_CAP_USD / PHASE0_CEILING_USD) * 100,
      },
      {
        id: "review",
        label: "Review ($250)",
        usd: REVIEW_THRESHOLD_USD,
        pct: (REVIEW_THRESHOLD_USD / PHASE0_CEILING_USD) * 100,
      },
      {
        id: "ceiling",
        label: "Ceiling ($350)",
        usd: PHASE0_CEILING_USD,
        pct: 100,
      },
    ],
  };
}

export function extractPerTaskRows(report, extraTaskRows = []) {
  if (Array.isArray(report?.tasks) && report.tasks.length > 0) {
    return report.tasks;
  }
  if (Array.isArray(extraTaskRows) && extraTaskRows.length > 0) {
    return extraTaskRows;
  }
  return [];
}

export function buildSma158JsonReport(report, extraTaskRows = []) {
  const tasks = extractPerTaskRows(report, extraTaskRows);
  const gauge = evaluateBudgetGauge(report);
  const payload = {
    schema: "fragua-sma158-cost-telemetry-v1",
    generated_at: report?.generated_at ?? new Date().toISOString(),
    benchmark_complete: Boolean(report?.benchmark_complete),
    partial_data: report?.partial_data !== false,
    budget: {
      stage1_cap_usd: STAGE1_CAP_USD,
      review_threshold_usd: REVIEW_THRESHOLD_USD,
      phase0_ceiling_usd: PHASE0_CEILING_USD,
      effective_external_usd: gauge.effectiveUsd,
      authorized_limit_usd: gauge.authorizedLimitUsd,
      remaining_authorized_usd: gauge.remainingUsd,
      alert_level: gauge.alertLevel,
      allow_new_runs: gauge.allowNewRuns,
      review_required: gauge.reviewRequired,
      billing_caveat: report?.budget?.billing_caveat || BILLING_CAVEAT_FALLBACK,
    },
    costs_separated: {
      subscription_usd: report?.subscription_usd ?? 0,
      variable_model_usd: report?.variable_model_usd ?? 0,
      variable_ci_infra_usd: report?.variable_ci_infra_usd ?? 0,
      total_external_variable_usd: report?.total_external_variable_usd ?? 0,
      total_direct_cost_usd: report?.total_direct_cost_usd ?? 0,
      has_human_hourly_rate: Boolean(report?.has_human_hourly_rate),
      human_labor_cost_usd: report?.human_labor_cost_usd ?? null,
      hardware_assumed: Boolean(report?.hardware_assumed),
    },
    attempts: {
      total_tasks: report?.total_tasks ?? tasks.length,
      accepted_tasks: report?.accepted_tasks ?? 0,
      total_attempts: report?.total_attempts ?? 0,
      failed_attempts: report?.failed_attempts ?? 0,
      total_model_calls: report?.total_model_calls ?? 0,
      failed_model_calls: report?.failed_model_calls ?? 0,
    },
    kpis: {
      cost_per_accepted_task_usd: report?.cost_per_accepted_task_usd ?? 0,
      cost_per_accepted_task_available: Boolean(report?.cost_per_accepted_task_available),
      median_review_minutes: report?.median_review_minutes ?? 0,
      median_review_available: Boolean(report?.median_review_available),
      meets_median_review_threshold: Boolean(report?.meets_median_review_threshold),
      active_human_time_reduction_pct: report?.active_human_time_reduction_pct ?? 0,
      active_time_reduction_available: Boolean(report?.active_time_reduction_available),
      meets_active_time_reduction_threshold: Boolean(report?.meets_active_time_reduction_threshold),
    },
    host_resources_and_energy: {
      resource_sample_count: report?.resource_sample_count ?? 0,
      max_cpu_percent: report?.max_cpu_percent ?? 0,
      max_memory_mib: report?.max_memory_mib ?? 0,
      max_disk_mib: report?.max_disk_mib ?? 0,
      total_sample_duration_sec: report?.total_sample_duration_sec ?? 0,
      estimated_energy_kwh: report?.estimated_energy_kwh ?? 0,
      energy_methods: Array.isArray(report?.energy_methods) ? report.energy_methods : [],
      energy_estimate_partial: Boolean(report?.energy_estimate_partial),
      energy_disclosure: ENERGY_DISCLOSURE_TEXT,
    },
    tasks,
    disclosures: Array.isArray(report?.disclosures) ? report.disclosures : [],
  };
  return JSON.stringify(payload, null, 2);
}

export function buildSma158MarkdownReport(report, extraTaskRows = []) {
  const tasks = extractPerTaskRows(report, extraTaskRows);
  const gauge = evaluateBudgetGauge(report);
  const lines = [
    "# Fragua SMA-158 Cost & Telemetry Report",
    "",
    `- Generated at: ${report?.generated_at ?? "unknown"}`,
    `- Benchmark complete: ${Boolean(report?.benchmark_complete)}`,
    `- Partial data: ${report?.partial_data !== false}`,
    `- Hardware assumed: ${Boolean(report?.hardware_assumed)} (strictly separated; no hardware purchase assumed)`,
    "",
    "## Budget Status (Stage 1 $100 / Review $250 / Ceiling $350)",
    "",
    `- Effective external variable spend: ${formatUsd(gauge.effectiveUsd)}`,
    `- Authorized limit: ${formatUsd(gauge.authorizedLimitUsd)}`,
    `- Remaining authorized: ${formatUsd(gauge.remainingUsd)}`,
    `- Alert level: \`${gauge.alertLevel}\``,
    `- Allow new runs: \`${gauge.allowNewRuns}\``,
    `- Review required: \`${gauge.reviewRequired}\``,
    "",
    `> ${report?.budget?.billing_caveat || BILLING_CAVEAT_FALLBACK}`,
    "",
    "## Strictly Separated Costs",
    "",
    "| Category | Amount (USD) |",
    "| --- | ---: |",
    `| Fixed Subscriptions | ${formatUsdFine(report?.subscription_usd)} |`,
    `| Variable Model APIs | ${formatUsdFine(report?.variable_model_usd)} |`,
    `| Variable CI / Infra | ${formatUsdFine(report?.variable_ci_infra_usd)} |`,
    `| Human Labor (${report?.has_human_hourly_rate ? "valued" : "rate not set"}) | ${report?.has_human_hourly_rate ? formatUsdFine(report?.human_labor_cost_usd) : "n/a"} |`,
    `| Total Direct Cost | ${formatUsdFine(report?.total_direct_cost_usd)} |`,
    "",
    "## Attempts & SMA-158 Economy KPIs (Failed Attempts Included)",
    "",
    `- Total tasks: ${report?.total_tasks ?? tasks.length} (Accepted: ${report?.accepted_tasks ?? 0})`,
    `- Total attempts: ${report?.total_attempts ?? 0} (Failed attempts: ${report?.failed_attempts ?? 0})`,
    `- Median review minutes: ${report?.median_review_available ? `${Number(report.median_review_minutes).toFixed(1)}m` : "n/a"} (Threshold <=30m: ${Boolean(report?.meets_median_review_threshold)})`,
    `- Active human time reduction: ${report?.active_time_reduction_available ? `${Number(report.active_human_time_reduction_pct).toFixed(1)}%` : "n/a"} (Threshold >=25%: ${Boolean(report?.meets_active_time_reduction_threshold)})`,
    "",
    "## Host Resources & Declared-Method Energy Estimate",
    "",
    `- Resource samples: ${report?.resource_sample_count ?? 0}`,
    `- Max CPU: ${Number(report?.max_cpu_percent ?? 0).toFixed(1)}%`,
    `- Max RAM: ${Number(report?.max_memory_mib ?? 0).toFixed(1)} MiB`,
    `- Max Disk: ${Number(report?.max_disk_mib ?? 0).toFixed(1)} MiB`,
    `- Total duration: ${Number(report?.total_sample_duration_sec ?? 0).toFixed(1)}s`,
    `- Estimated energy: ${Number(report?.estimated_energy_kwh ?? 0).toFixed(5)} kWh (${ENERGY_DISCLOSURE_TEXT})`,
    `- Energy estimate partial: ${Boolean(report?.energy_estimate_partial)}`,
    "",
  ];

  if (tasks.length > 0) {
    lines.push("## Per-Task Breakdown vs BASELINE.md", "");
    lines.push(
      "| Task | Category | Attempts (Fail) | Corr | Accepted | Model USD | Active / Review (m) | Baseline (m / src) |",
    );
    lines.push("| --- | --- | ---: | ---: | --- | ---: | ---: | ---: |");
    for (const t of tasks) {
      const modelUsd = t.costs?.variable_model_usd ?? t.total_cost_usd ?? 0;
      const activeM = t.costs?.human_active_minutes ?? 0;
      const reviewM = t.costs?.human_review_minutes ?? 0;
      const baseM = t.baseline_human_minutes ?? 0;
      const baseSrc = t.baseline_source ?? "estimated";
      lines.push(
        `| ${t.task_id} | ${t.category} | ${t.attempts ?? 0} (${t.failed_attempts ?? 0}) | ${t.correction_rounds ?? 0} | ${t.accepted ? "yes" : "no"} | ${formatUsdFine(modelUsd)} | ${Number(activeM).toFixed(1)} / ${Number(reviewM).toFixed(1)} | ${Number(baseM).toFixed(1)} (${baseSrc}) |`,
      );
    }
    lines.push("");
  }

  return `${lines.join("\n")}\n`;
}

export function createCostTelemetryController(api) {
  const listeners = new Set();

  let state = {
    loading: false,
    report: null,
    error: null,
    extraTaskRows: [],
    lastExportNotice: null,
  };

  function emit() {
    const snap = getState();
    for (const fn of [...listeners]) {
      fn(snap);
    }
  }

  function setState(patch) {
    state = { ...state, ...patch };
    emit();
  }

  function getState() {
    const gauge = evaluateBudgetGauge(state.report);
    const taskRows = extractPerTaskRows(state.report, state.extraTaskRows);
    return {
      ...state,
      gauge,
      taskRows,
    };
  }

  function subscribe(listener) {
    listeners.add(listener);
    return () => {
      listeners.delete(listener);
    };
  }

  async function refresh() {
    if (!api || typeof api.getTelemetryReport !== "function") {
      setState({
        loading: false,
        report: null,
        error: "Local Fragua bridge getTelemetryReport is unavailable.",
      });
      return null;
    }

    setState({ loading: true, error: null });
    try {
      const report = await api.getTelemetryReport();
      setState({ loading: false, report, error: null });
      return report;
    } catch (err) {
      setState({
        loading: false,
        error: `Unable to load telemetry report: ${sanitizeError(err)}`,
      });
      return null;
    }
  }

  function setTaskTelemetryRows(rows) {
    setState({ extraTaskRows: Array.isArray(rows) ? rows : [] });
  }

  function exportJson() {
    const json = buildSma158JsonReport(state.report, state.extraTaskRows);
    setState({ lastExportNotice: "Prepared SMA-158 JSON export." });
    return json;
  }

  function exportMarkdown() {
    const md = buildSma158MarkdownReport(state.report, state.extraTaskRows);
    setState({ lastExportNotice: "Prepared SMA-158 Markdown export." });
    return md;
  }

  return {
    getState,
    subscribe,
    refresh,
    setTaskTelemetryRows,
    exportJson,
    exportMarkdown,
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

function triggerLocalBlobDownload(doc, filename, content, mimeType) {
  if (typeof Blob === "undefined" || typeof URL === "undefined" || !URL.createObjectURL) {
    return false;
  }
  const blob = new Blob([content], { type: mimeType });
  const objectUrl = URL.createObjectURL(blob);
  const link = doc.createElement("a");
  link.setAttribute("href", objectUrl);
  link.setAttribute("download", filename);
  if (typeof link.click === "function") {
    link.click();
  }
  if (typeof URL.revokeObjectURL === "function") {
    URL.revokeObjectURL(objectUrl);
  }
  return true;
}

export function mountCostTelemetryPanel(rootEl, api, options = {}) {
  const doc = options.documentRef ?? rootEl?.ownerDocument ?? globalThis.document;
  if (!rootEl || !doc) {
    throw new Error("mountCostTelemetryPanel requires a valid root element and document");
  }

  const controller = createCostTelemetryController(api);
  const root = makeEl(doc, "div", "ct-root");
  rootEl.appendChild(root);

  // Top Controls & Export Bar
  const topCard = makeEl(doc, "article", "card card-wide ct-card");
  const topHead = makeEl(doc, "div", "card-header");
  const topLeft = makeEl(doc, "div", "card-header-left");
  topLeft.appendChild(makeEl(doc, "span", "tile tile--green", "CT"));
  topLeft.appendChild(makeEl(doc, "h2", "", "Phase 0 Budget Gauge & Cost Ledger (SMA-158)"));
  topHead.appendChild(topLeft);

  const topActions = makeEl(doc, "div", "ct-actions");
  const refreshBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Refresh Telemetry");
  refreshBtn.type = "button";
  refreshBtn.setAttribute("data-testid", "ct-refresh-btn");

  const exportJsonBtn = makeEl(doc, "button", "btn-ghost btn-sm", "Export JSON");
  exportJsonBtn.type = "button";
  exportJsonBtn.setAttribute("data-testid", "ct-export-json-btn");

  const exportMdBtn = makeEl(doc, "button", "btn-pop btn-sm", "Export SMA-158 Markdown");
  exportMdBtn.type = "button";
  exportMdBtn.setAttribute("data-testid", "ct-export-md-btn");

  topActions.appendChild(refreshBtn);
  topActions.appendChild(exportJsonBtn);
  topActions.appendChild(exportMdBtn);
  topHead.appendChild(topActions);
  topCard.appendChild(topHead);

  const errorEl = makeEl(doc, "p", "error-callout is-hidden");
  errorEl.setAttribute("data-testid", "ct-error");
  topCard.appendChild(errorEl);

  const alertBannerEl = makeEl(doc, "div", "callout callout--tip");
  alertBannerEl.setAttribute("data-testid", "ct-budget-alert");
  topCard.appendChild(alertBannerEl);

  // Tactile Budget Gauge
  const gaugeWrap = makeEl(doc, "div", "ct-gauge-wrap");
  const gaugeTrack = makeEl(doc, "div", "ct-gauge-track");
  const gaugeFill = makeEl(doc, "div", "ct-gauge-fill");
  gaugeFill.setAttribute("data-testid", "ct-gauge-fill");
  gaugeTrack.appendChild(gaugeFill);
  gaugeWrap.appendChild(gaugeTrack);

  const markerRow = makeEl(doc, "div", "ct-marker-row");
  markerRow.appendChild(makeEl(doc, "span", "mono-chip", "USD 100 · Stage 1 Cap"));
  markerRow.appendChild(makeEl(doc, "span", "mono-chip", "USD 250 · Mandatory Review"));
  markerRow.appendChild(makeEl(doc, "span", "mono-chip", "USD 350 · Phase 0 Ceiling"));
  gaugeWrap.appendChild(markerRow);
  topCard.appendChild(gaugeWrap);

  // Billing Caveat Callout (permanent)
  const billingCallout = makeEl(doc, "div", "callout callout--warn");
  billingCallout.setAttribute("data-testid", "ct-billing-caveat");
  billingCallout.appendChild(makeEl(doc, "span", "callout-title", "Billing Cutoff Caveat"));
  const billingCopy = makeEl(doc, "p", "callout-body", BILLING_CAVEAT_FALLBACK);
  billingCallout.appendChild(billingCopy);
  topCard.appendChild(billingCallout);

  const exportNoticeEl = makeEl(doc, "p", "ct-export-notice is-hidden");
  exportNoticeEl.setAttribute("data-testid", "ct-export-notice");
  topCard.appendChild(exportNoticeEl);

  root.appendChild(topCard);

  // Grid: Strictly Separated Costs + Host Resources & Energy
  const midGrid = makeEl(doc, "div", "panel-grid");
  root.appendChild(midGrid);

  const costCard = makeEl(doc, "article", "card ct-card");
  const costHead = makeEl(doc, "div", "card-header");
  const costLeft = makeEl(doc, "div", "card-header-left");
  costLeft.appendChild(makeEl(doc, "span", "tile tile--sand", "$$"));
  costLeft.appendChild(makeEl(doc, "h2", "", "Strictly Separated Cost Breakdown"));
  costHead.appendChild(costLeft);
  const hwChip = makeEl(doc, "span", "status-badge status-ok", "hardware_assumed: false");
  hwChip.setAttribute("data-testid", "ct-hardware-chip");
  costHead.appendChild(hwChip);
  costCard.appendChild(costHead);
  const costList = makeEl(doc, "dl", "kv-dotted");
  costList.setAttribute("data-testid", "ct-cost-breakdown");
  costCard.appendChild(costList);
  midGrid.appendChild(costCard);

  const energyCard = makeEl(doc, "article", "card ct-card");
  const energyHead = makeEl(doc, "div", "card-header");
  const energyLeft = makeEl(doc, "div", "card-header-left");
  energyLeft.appendChild(makeEl(doc, "span", "tile tile--violet", "kW"));
  energyLeft.appendChild(makeEl(doc, "h2", "", "Host Resources & Energy Estimate"));
  energyHead.appendChild(energyLeft);
  const energyPartialChip = makeEl(doc, "span", "status-badge status-warn", "Partial Data");
  energyPartialChip.setAttribute("data-testid", "ct-energy-partial");
  energyHead.appendChild(energyPartialChip);
  energyCard.appendChild(energyHead);

  const resourceChips = makeEl(doc, "div", "chip-row");
  resourceChips.setAttribute("data-testid", "ct-resource-chips");
  energyCard.appendChild(resourceChips);

  const energyDisclosure = makeEl(doc, "div", "callout callout--insight");
  energyDisclosure.appendChild(
    makeEl(doc, "span", "callout-title", "Declared-Method Energy Estimate (Not Hardware Meter)"),
  );
  const energyCopy = makeEl(doc, "p", "callout-body", ENERGY_DISCLOSURE_TEXT);
  energyDisclosure.appendChild(energyCopy);
  energyCard.appendChild(energyDisclosure);
  midGrid.appendChild(energyCard);

  // KPI Chips + Per-Task Breakdown vs BASELINE.md
  const kpiCard = makeEl(doc, "article", "card card-wide ct-card");
  const kpiHead = makeEl(doc, "div", "card-header");
  const kpiLeft = makeEl(doc, "div", "card-header-left");
  kpiLeft.appendChild(makeEl(doc, "span", "tile tile--blue", "BL"));
  kpiLeft.appendChild(makeEl(doc, "h2", "", "Per-Task Economy vs BASELINE.md (All Failed Attempts Included)"));
  kpiHead.appendChild(kpiLeft);
  const partialChip = makeEl(doc, "span", "mono-chip", "partial_data: true");
  kpiHead.appendChild(partialChip);
  kpiCard.appendChild(kpiHead);

  const kpiChips = makeEl(doc, "div", "chip-row");
  kpiChips.setAttribute("data-testid", "ct-kpi-chips");
  kpiCard.appendChild(kpiChips);

  const taskTableWrap = makeEl(doc, "div", "as-table-wrap");
  taskTableWrap.setAttribute("data-testid", "ct-tasks-table-wrap");
  kpiCard.appendChild(taskTableWrap);

  const disclosuresList = makeEl(doc, "ul", "ct-disclosures");
  disclosuresList.setAttribute("data-testid", "ct-disclosures");
  kpiCard.appendChild(disclosuresList);

  root.appendChild(kpiCard);

  // Events
  refreshBtn.addEventListener("click", () => {
    void controller.refresh();
  });

  exportJsonBtn.addEventListener("click", () => {
    const content = controller.exportJson();
    triggerLocalBlobDownload(doc, "fragua-sma158-telemetry.json", content, "application/json");
    if (globalThis.navigator?.clipboard?.writeText) {
      void globalThis.navigator.clipboard.writeText(content);
    }
  });

  exportMdBtn.addEventListener("click", () => {
    const content = controller.exportMarkdown();
    triggerLocalBlobDownload(doc, "fragua-sma158-report.md", content, "text/markdown");
    if (globalThis.navigator?.clipboard?.writeText) {
      void globalThis.navigator.clipboard.writeText(content);
    }
  });

  function render(snap) {
    refreshBtn.disabled = snap.loading;
    refreshBtn.textContent = snap.loading ? "Syncing…" : "Refresh Telemetry";

    if (snap.error) {
      errorEl.textContent = snap.error;
      errorEl.classList.remove("is-hidden");
    } else {
      errorEl.textContent = "";
      errorEl.classList.add("is-hidden");
    }

    const r = snap.report;
    const g = snap.gauge;

    // Alert banner
    alertBannerEl.className = `callout callout--${g.bannerVariant}`;
    clearNode(alertBannerEl);
    alertBannerEl.appendChild(makeEl(doc, "span", "callout-title", g.bannerTitle));
    alertBannerEl.appendChild(makeEl(doc, "p", "callout-body", g.bannerMessage));

    // Gauge fill
    const fillClass =
      g.bannerVariant === "danger"
        ? "ct-gauge-fill ct-fill-danger"
        : g.bannerVariant === "warn"
          ? "ct-gauge-fill ct-fill-warn"
          : "ct-gauge-fill ct-fill-ok";
    gaugeFill.className = fillClass;
    gaugeFill.setAttribute("data-pct", g.pctOfCeiling.toFixed(1));
    if (gaugeFill.style) {
      gaugeFill.style.width = `${g.pctOfCeiling.toFixed(1)}%`;
    }

    billingCopy.textContent = r?.budget?.billing_caveat || BILLING_CAVEAT_FALLBACK;

    if (snap.lastExportNotice) {
      exportNoticeEl.textContent = snap.lastExportNotice;
      exportNoticeEl.classList.remove("is-hidden");
    } else {
      exportNoticeEl.textContent = "";
      exportNoticeEl.classList.add("is-hidden");
    }

    // Strictly Separated Costs
    hwChip.textContent = `hardware_assumed: ${Boolean(r?.hardware_assumed)}`;
    clearNode(costList);
    addDottedRow(doc, costList, "Fixed Subscriptions", formatUsdFine(r?.subscription_usd));
    addDottedRow(doc, costList, "Variable Model APIs", formatUsdFine(r?.variable_model_usd));
    addDottedRow(doc, costList, "Variable CI / Infra", formatUsdFine(r?.variable_ci_infra_usd));
    addDottedRow(
      doc,
      costList,
      "Total External Variable",
      formatUsdFine(r?.total_external_variable_usd),
    );
    addDottedRow(
      doc,
      costList,
      "Human Labor (separate)",
      r?.has_human_hourly_rate ? formatUsdFine(r?.human_labor_cost_usd) : "rate not configured",
    );
    addDottedRow(doc, costList, "Total Direct Cost", formatUsdFine(r?.total_direct_cost_usd));
    addDottedRow(doc, costList, "Authorized Cap / Remaining", `${formatUsd(g.authorizedLimitUsd)} / ${formatUsd(g.remainingUsd)}`);

    // Host Resources & Energy
    const energyPartial = r ? Boolean(r.energy_estimate_partial) || r.partial_data !== false : true;
    energyPartialChip.textContent = energyPartial ? "Partial / Estimate" : "Declared Estimate";
    energyPartialChip.className = `status-badge ${energyPartial ? "status-warn" : "status-ok"}`;

    clearNode(resourceChips);
    const resourceItems = [
      ["Max CPU", `${Number(r?.max_cpu_percent ?? 0).toFixed(1)}%`, "good"],
      ["Max RAM", `${Number(r?.max_memory_mib ?? 0).toFixed(0)} MiB`, "good"],
      ["Max Disk", `${Number(r?.max_disk_mib ?? 0).toFixed(0)} MiB`, "good"],
      ["Duration", `${Number(r?.total_sample_duration_sec ?? 0).toFixed(1)}s`, "neutral"],
      ["Est. Energy", `${Number(r?.estimated_energy_kwh ?? 0).toFixed(5)} kWh`, "violet"],
    ];
    for (const [lbl, val, tone] of resourceItems) {
      const chip = makeEl(doc, "div", `chip chip--${tone}`);
      chip.appendChild(makeEl(doc, "span", "chip-label", lbl));
      chip.appendChild(makeEl(doc, "span", "chip-value", val));
      resourceChips.appendChild(chip);
    }

    const methods = Array.isArray(r?.energy_methods) && r.energy_methods.length > 0
      ? ` Methods: ${r.energy_methods.join(", ")}.`
      : "";
    energyCopy.textContent = `${ENERGY_DISCLOSURE_TEXT}${methods}${energyPartial ? " Partial-data disclosure: sample coverage is incomplete." : ""}`;

    // KPIs
    partialChip.textContent = r
      ? `partial_data: ${Boolean(r.partial_data)} · complete: ${Boolean(r.benchmark_complete)}`
      : "partial_data: true";

    clearNode(kpiChips);
    const kpiData = [
      [
        "Attempts (Failed Incl.)",
        `${r?.total_attempts ?? 0} (${r?.failed_attempts ?? 0} fail)`,
        (r?.failed_attempts ?? 0) > 0 ? "warn" : "good",
      ],
      [
        "Cost / Accepted Task",
        r?.cost_per_accepted_task_available ? formatUsdFine(r.cost_per_accepted_task_usd) : "n/a",
        "good",
      ],
      [
        "Median Review (<=30m)",
        r?.median_review_available ? `${Number(r.median_review_minutes).toFixed(1)}m` : "n/a",
        r?.meets_median_review_threshold ? "good" : "warn",
      ],
      [
        "Human Time Reduction (>=25%)",
        r?.active_time_reduction_available
          ? `${Number(r.active_human_time_reduction_pct).toFixed(1)}%`
          : "n/a",
        r?.meets_active_time_reduction_threshold ? "good" : "warn",
      ],
    ];
    for (const [lbl, val, tone] of kpiData) {
      const chip = makeEl(doc, "div", `chip chip--${tone}`);
      chip.appendChild(makeEl(doc, "span", "chip-label", lbl));
      chip.appendChild(makeEl(doc, "span", "chip-value", val));
      kpiChips.appendChild(chip);
    }

    // Per-Task Table
    clearNode(taskTableWrap);
    const table = makeEl(doc, "table", "as-table");
    const thead = makeEl(doc, "thead");
    const hr = makeEl(doc, "tr");
    for (const col of [
      "Task ID",
      "Category",
      "Attempts (Failed)",
      "Corrections",
      "Accepted",
      "Model USD",
      "Human Active / Review",
      "BASELINE.md (Source)",
    ]) {
      hr.appendChild(makeEl(doc, "th", "", col));
    }
    thead.appendChild(hr);
    table.appendChild(thead);

    const tbody = makeEl(doc, "tbody");
    if (snap.taskRows.length === 0) {
      const emptyTr = makeEl(doc, "tr");
      const emptyTd = makeEl(
        doc,
        "td",
        "empty-state",
        "No per-task telemetry rows recorded yet. Run a task or 10-task benchmark to populate per-task BASELINE.md comparisons.",
      );
      emptyTd.setAttribute("colspan", "8");
      emptyTr.appendChild(emptyTd);
      tbody.appendChild(emptyTr);
    } else {
      for (const row of snap.taskRows) {
        const tr = makeEl(doc, "tr");
        tr.appendChild(makeEl(doc, "td", "mono", row.task_id));
        tr.appendChild(makeEl(doc, "td", "mono", row.category));
        tr.appendChild(
          makeEl(doc, "td", "mono", `${row.attempts ?? 0} (${row.failed_attempts ?? 0} failed)`),
        );
        tr.appendChild(makeEl(doc, "td", "mono", String(row.correction_rounds ?? 0)));
        tr.appendChild(makeEl(doc, "td", "mono", row.accepted ? "accepted" : "not accepted"));
        const usd = row.costs?.variable_model_usd ?? row.total_cost_usd ?? 0;
        tr.appendChild(makeEl(doc, "td", "mono", formatUsdFine(usd)));
        tr.appendChild(
          makeEl(
            doc,
            "td",
            "mono",
            `${Number(row.costs?.human_active_minutes ?? 0).toFixed(1)}m / ${Number(row.costs?.human_review_minutes ?? 0).toFixed(1)}m`,
          ),
        );
        tr.appendChild(
          makeEl(
            doc,
            "td",
            "mono",
            `${Number(row.baseline_human_minutes ?? 0).toFixed(1)}m (${row.baseline_source ?? "estimated"})`,
          ),
        );
        tbody.appendChild(tr);
      }
    }
    table.appendChild(tbody);
    taskTableWrap.appendChild(table);

    // Disclosures list
    clearNode(disclosuresList);
    const disclosures = Array.isArray(r?.disclosures) ? r.disclosures : [];
    for (const d of disclosures) {
      disclosuresList.appendChild(makeEl(doc, "li", "ct-disclosure-item", d));
    }
  }

  const unsub = controller.subscribe(render);
  render(controller.getState());

  return {
    controller,
    refresh() {
      return controller.refresh();
    },
    setTaskTelemetryRows(rows) {
      controller.setTaskTelemetryRows(rows);
    },
    destroy() {
      unsub();
      clearNode(rootEl);
    },
  };
}
