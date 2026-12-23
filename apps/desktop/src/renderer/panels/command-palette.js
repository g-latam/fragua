export const STUDIO_VIEWS = Object.freeze([
  { id: "host-tasks", code: "01", label: "Host & Tasks", keywords: "doctor lima projects tasks reconcile" },
  { id: "workbench", code: "02", label: "Workbench", keywords: "smoke run worker diff publish pr" },
  { id: "approvals-diff", code: "03", label: "Approvals & Diff", keywords: "plan approve sha stop kill switch" },
  { id: "timeline-benchmark", code: "04", label: "Timeline & Benchmark", keywords: "audit events benchmark sma-158" },
  { id: "cost-telemetry", code: "05", label: "Cost & Telemetry", keywords: "budget gauge usd energy report export" },
  { id: "settings", code: "06", label: "Settings", keywords: "orchestration framework models linear github issues pr connections" },
]);

export function buildCommandPaletteItems(context = {}) {
  const items = [];

  for (const view of STUDIO_VIEWS) {
    items.push({
      id: `view:${view.id}`,
      group: "Views",
      badge: view.code,
      label: `Go to ${view.label}`,
      meta: view.id,
      keywords: `${view.label} ${view.id} ${view.keywords}`.toLowerCase(),
      action: { type: "navigate", view: view.id },
    });
  }

  items.push(
    {
      id: "action:refresh",
      group: "Quick Actions",
      badge: "SYNC",
      label: "Refresh All Studio Panels",
      meta: "sidecar + doctor + tasks + telemetry",
      keywords: "refresh sync reload status".toLowerCase(),
      action: { type: "refresh" },
    },
    {
      id: "action:toggle-theme",
      group: "Quick Actions",
      badge: "THEME",
      label: "Toggle Light Paper / Dark Charcoal Theme",
      meta: "persisted in localStorage",
      keywords: "theme light dark paper charcoal mode".toLowerCase(),
      action: { type: "toggle-theme" },
    },
    {
      id: "action:new-task",
      group: "Quick Actions",
      badge: "+NEW",
      label: "Create New Durable Task",
      meta: "Jump to Host & Tasks form",
      keywords: "new create task durable".toLowerCase(),
      action: { type: "new-task" },
    },
    {
      id: "action:emergency-stop",
      group: "Quick Actions",
      badge: "STOP",
      label: "Open Emergency Local Stop Kill-Switch",
      meta: "Approvals & Diff -> Emergency Stop",
      keywords: "stop emergency kill halt".toLowerCase(),
      action: { type: "navigate", view: "approvals-diff" },
    },
  );

  const projects = Array.isArray(context.projects) ? context.projects : [];
  for (const proj of projects) {
    const pid = typeof proj === "string" ? proj : proj?.id;
    if (!pid) {
      continue;
    }
    items.push({
      id: `project:${pid}`,
      group: "Projects",
      badge: "PRJ",
      label: `Select Project: ${pid}`,
      meta: typeof proj?.task_count === "number" ? `${proj.task_count} tasks` : "project",
      keywords: `project ${pid}`.toLowerCase(),
      action: { type: "select-project", projectId: pid },
    });
  }

  const tasks = Array.isArray(context.tasks) ? context.tasks : [];
  for (const task of tasks) {
    if (!task?.id) {
      continue;
    }
    const pid = task.project_id || context.selectedProjectId || "";
    items.push({
      id: `task:${pid}:${task.id}`,
      group: "Tasks",
      badge: "TSK",
      label: `${task.id} — ${task.title || "Untitled"}`,
      meta: `${task.execution_status || "queued"} · CI:${task.ci_status || "not_run"}`,
      keywords: `task ${task.id} ${task.title || ""} ${task.execution_status || ""}`.toLowerCase(),
      action: { type: "select-task", projectId: pid, taskId: task.id },
    });
  }

  return items;
}

export function filterCommandPaletteItems(items, rawQuery = "") {
  const query = typeof rawQuery === "string" ? rawQuery.trim().toLowerCase() : "";
  if (!query) {
    return items;
  }
  const tokens = query.split(/\s+/).filter(Boolean);
  return items.filter((item) => {
    const haystack = `${item.label} ${item.meta} ${item.group} ${item.keywords}`.toLowerCase();
    return tokens.every((tok) => haystack.includes(tok));
  });
}
