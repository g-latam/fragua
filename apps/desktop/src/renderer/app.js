import {
  extractLeaseIndicator,
  extractTaskStatusAxes,
  mountHostTasksPanel,
} from "./panels/host-tasks.js";
import { mountApprovalsStopPanel } from "./panels/approvals-stop.js";
import { mountWorkbenchPanel } from "./panels/workbench.js";
import { mountTimelineBenchmarkPanel } from "./panels/timeline-benchmark.js";
import { mountCostTelemetryPanel } from "./panels/cost-telemetry.js";
import { mountSettingsPanel } from "./panels/settings.js";
import {
  buildCommandPaletteItems,
  filterCommandPaletteItems,
} from "./panels/command-palette.js";

const THEME_STORAGE_KEY = "fragua:theme";

const elements = {
  studioBody: document.getElementById("studio-body"),
  sidecarBadge: document.getElementById("sidecar-badge"),
  sidecarAddr: document.getElementById("sidecar-addr"),
  sidecarPid: document.getElementById("sidecar-pid"),
  sidecarState: document.getElementById("sidecar-state"),
  sidecarBind: document.getElementById("sidecar-bind"),
  sidecarStarted: document.getElementById("sidecar-started"),
  sidecarTokenBoundary: document.getElementById("sidecar-token-boundary"),
  sidecarError: document.getElementById("sidecar-error"),
  hostDisclosureText: document.getElementById("host-disclosure-text"),
  hostTasksRoot: document.getElementById("host-tasks-panel-root"),
  workbenchRoot: document.getElementById("workbench-panel-root"),
  approvalsStopRoot: document.getElementById("approvals-stop-panel-root"),
  timelineBenchmarkRoot: document.getElementById("timeline-benchmark-panel-root"),
  costTelemetryRoot: document.getElementById("cost-telemetry-panel-root"),
  settingsRoot: document.getElementById("settings-panel-root"),
  lastRefresh: document.getElementById("last-refresh"),
  refreshBtn: document.getElementById("refresh-btn"),
  themeToggleBtn: document.getElementById("theme-toggle-btn"),
  sidebarCollapseBtn: document.getElementById("sidebar-collapse-btn"),
  sidebarNewTaskBtn: document.getElementById("sidebar-new-task-btn"),
  projectTreeRoot: document.getElementById("project-tree-root"),
  inspectorProjectChip: document.getElementById("inspector-project-chip"),
  inspectorTaskId: document.getElementById("inspector-task-id"),
  inspectorTaskTitle: document.getElementById("inspector-task-title"),
  inspectorAxes: document.getElementById("inspector-axes"),
  inspectorPlanHash: document.getElementById("inspector-plan-hash"),
  inspectorDiffSha: document.getElementById("inspector-diff-sha"),
  inspectorHeadSha: document.getElementById("inspector-head-sha"),
  inspectorLeaseList: document.getElementById("inspector-lease-list"),
  inspectorOpenWorkbench: document.getElementById("inspector-open-workbench"),
  inspectorOpenApprovals: document.getElementById("inspector-open-approvals"),
  inspectorOpenStop: document.getElementById("inspector-open-stop"),
  cmdkOpenBtn: document.getElementById("cmdk-open-btn"),
  cmdkBackdrop: document.getElementById("cmdk-backdrop"),
  cmdkInput: document.getElementById("cmdk-input"),
  cmdkCloseBtn: document.getElementById("cmdk-close-btn"),
  cmdkList: document.getElementById("cmdk-list"),
};

function clearNode(el) {
  while (el && el.firstChild) {
    el.removeChild(el.firstChild);
  }
}

function makeEl(tag, className = "", text = "") {
  const node = document.createElement(tag);
  if (className) {
    node.className = className;
  }
  if (text !== "") {
    node.textContent = text;
  }
  return node;
}

function setBadge(el, text, variant) {
  if (!el) {
    return;
  }
  el.textContent = text;
  el.className = `status-badge status-${variant}`;
}

function formatError(err) {
  if (err instanceof Error && err.message) {
    return err.message;
  }
  return String(err);
}

// ===========================================================================
// Theme Toggle (Warm Cream Paper default + Deep Charcoal dark mode)
// ===========================================================================

function readStoredTheme() {
  try {
    const val = window.localStorage.getItem(THEME_STORAGE_KEY);
    return val === "dark" ? "dark" : "light";
  } catch {
    return "light";
  }
}

function applyTheme(theme) {
  const next = theme === "dark" ? "dark" : "light";
  if (next === "dark") {
    document.documentElement.setAttribute("data-theme", "dark");
  } else {
    document.documentElement.removeAttribute("data-theme");
  }
  if (elements.themeToggleBtn) {
    elements.themeToggleBtn.textContent = next === "dark" ? "Dark" : "Paper";
  }
  try {
    window.localStorage.setItem(THEME_STORAGE_KEY, next);
  } catch {
    // Ignore storage errors in restricted contexts.
  }
}

function toggleTheme() {
  const current = document.documentElement.getAttribute("data-theme") === "dark" ? "dark" : "light";
  applyTheme(current === "dark" ? "light" : "dark");
}

// ===========================================================================
// Navigation Helper
// ===========================================================================

function navigateToView(targetView) {
  const navButtons = document.querySelectorAll(".nav-item[data-view]");
  const panels = document.querySelectorAll(".view-panel[data-panel]");

  for (const item of navButtons) {
    const active = item.getAttribute("data-view") === targetView;
    item.classList.toggle("is-active", active);
    if (active) {
      item.setAttribute("aria-current", "page");
    } else {
      item.removeAttribute("aria-current");
    }
  }
  for (const panel of panels) {
    panel.classList.toggle("is-visible", panel.getAttribute("data-panel") === targetView);
  }
  if (targetView === "timeline-benchmark" && timelineBenchmarkPanel) {
    void timelineBenchmarkPanel.refresh();
  } else if (targetView === "cost-telemetry" && costTelemetryPanel) {
    void costTelemetryPanel.refresh();
  } else if (targetView === "approvals-diff" && approvalsStopPanel) {
    void approvalsStopPanel.refresh();
  } else if (targetView === "settings" && settingsPanel) {
    void settingsPanel.refresh();
  }
}

// ===========================================================================
// Sidecar Status Rendering
// ===========================================================================

function renderSidecarStatus(status) {
  const state = status && typeof status.state === "string" ? status.state : "stopped";
  const addr = status && status.addr ? status.addr : "unavailable";

  if (state === "running") {
    setBadge(elements.sidecarBadge, "Sidecar: Connected", "ok");
  } else if (state === "starting") {
    setBadge(elements.sidecarBadge, "Sidecar: Starting", "warn");
  } else {
    setBadge(elements.sidecarBadge, `Sidecar: ${state}`, "err");
  }

  if (elements.sidecarAddr) {
    elements.sidecarAddr.textContent = status && status.addr ? status.addr : "127.0.0.1";
  }
  if (elements.sidecarPid) {
    elements.sidecarPid.textContent = status && status.pid ? `PID ${status.pid}` : "PID —";
  }
  if (elements.sidecarState) {
    elements.sidecarState.textContent = state;
  }
  if (elements.sidecarBind) {
    elements.sidecarBind.textContent = addr;
  }
  if (elements.sidecarStarted) {
    elements.sidecarStarted.textContent = status && status.startedAt ? status.startedAt : "—";
  }
  if (elements.sidecarTokenBoundary) {
    elements.sidecarTokenBoundary.textContent =
      status && status.tokenExposed === false
        ? "Ephemeral env token — isolated in main process"
        : "Credential status unknown";
  }
  if (elements.sidecarError) {
    if (status && status.lastError) {
      elements.sidecarError.textContent = status.lastError;
      elements.sidecarError.classList.remove("is-hidden");
    } else {
      elements.sidecarError.textContent = "";
      elements.sidecarError.classList.add("is-hidden");
    }
  }
}

// ===========================================================================
// Right Context Inspector Rendering
// ===========================================================================

function renderInspector(projectId, taskDetail) {
  if (elements.inspectorProjectChip) {
    elements.inspectorProjectChip.textContent = projectId || "No project";
  }
  if (elements.inspectorTaskId) {
    elements.inspectorTaskId.textContent = taskDetail?.id ? `task:${taskDetail.id}` : "No task selected";
  }
  if (elements.inspectorTaskTitle) {
    elements.inspectorTaskTitle.textContent =
      taskDetail?.title || "Select a task from the tree or Host & Tasks";
  }

  if (elements.inspectorAxes) {
    clearNode(elements.inspectorAxes);
    if (taskDetail) {
      const axes = extractTaskStatusAxes(taskDetail);
      for (const axis of [axes.execution, axes.ci, axes.acceptance]) {
        const pill = makeEl("span", `axis-badge axis-${axis.variant}`);
        pill.appendChild(makeEl("span", "axis-badge-label", axis.axisLabel));
        pill.appendChild(makeEl("span", "axis-badge-value", axis.value));
        elements.inspectorAxes.appendChild(pill);
      }
    }
  }

  const plans = Array.isArray(taskDetail?.plans) ? taskDetail.plans : [];
  const activePlan =
    plans.find((p) => p && p.version === taskDetail?.current_plan_version) ??
    plans[plans.length - 1] ??
    null;

  if (elements.inspectorPlanHash) {
    elements.inspectorPlanHash.textContent = activePlan?.content_hash || "—";
  }
  if (elements.inspectorDiffSha) {
    elements.inspectorDiffSha.textContent = taskDetail?.diff_sha || "—";
  }
  if (elements.inspectorHeadSha) {
    elements.inspectorHeadSha.textContent = taskDetail?.head_sha || "—";
  }

  if (elements.inspectorLeaseList) {
    clearNode(elements.inspectorLeaseList);
    const lease = extractLeaseIndicator(taskDetail);
    const addRow = (k, v) => {
      const row = makeEl("div", "kv-dotted-row");
      row.appendChild(makeEl("dt", "", k));
      row.appendChild(makeEl("span", "kv-dotted-leader"));
      row.appendChild(makeEl("dd", "mono", v));
      elements.inspectorLeaseList.appendChild(row);
    };
    addRow("Active", lease.active ? "yes" : "no");
    addRow("Owner", lease.owner || "—");
    addRow("Expires", lease.expires_at || "—");
  }
}

// ===========================================================================
// Left Collapsible Project/Task Tree Sidebar
// ===========================================================================

const collapsedProjects = new Set();

function renderProjectTree(hostState) {
  const container = elements.projectTreeRoot;
  if (!container) {
    return;
  }
  clearNode(container);

  const projects = Array.isArray(hostState?.projects) ? hostState.projects : [];
  if (projects.length === 0) {
    container.appendChild(makeEl("p", "empty-state", "No projects found in local state dir."));
    return;
  }

  for (const proj of projects) {
    const isSelectedProject = hostState.selectedProjectId === proj.id;
    const isCollapsed = collapsedProjects.has(proj.id);

    const wrap = makeEl("div", "tree-project");
    const folderBtn = makeEl("button", `tree-folder-btn${isSelectedProject ? " is-active" : ""}`);
    folderBtn.type = "button";

    const left = makeEl("span", "tree-folder-left");
    left.appendChild(makeEl("span", "tree-caret", isCollapsed ? "▸" : "▾"));
    left.appendChild(makeEl("span", "tree-folder-name", proj.id));
    folderBtn.appendChild(left);

    const countText =
      typeof proj.task_count === "number"
        ? String(proj.task_count)
        : isSelectedProject
          ? String((hostState.tasks ?? []).length)
          : "·";
    folderBtn.appendChild(makeEl("span", "tree-count", countText));

    folderBtn.addEventListener("click", () => {
      if (isSelectedProject) {
        if (collapsedProjects.has(proj.id)) {
          collapsedProjects.delete(proj.id);
        } else {
          collapsedProjects.add(proj.id);
        }
        renderProjectTree(hostTasksPanel.controller.getState());
      } else {
        collapsedProjects.delete(proj.id);
        void hostTasksPanel.controller.selectProject(proj.id);
      }
    });
    wrap.appendChild(folderBtn);

    if (isSelectedProject) {
      const ul = makeEl("ul", `tree-children${isCollapsed ? " is-collapsed" : ""}`);
      const tasks = Array.isArray(hostState.tasks) ? hostState.tasks : [];
      if (tasks.length === 0) {
        const emptyLi = makeEl("li", "tree-leaf");
        emptyLi.appendChild(makeEl("span", "empty-state", "No tasks"));
        ul.appendChild(emptyLi);
      } else {
        for (const task of tasks) {
          const li = makeEl("li", "tree-leaf");
          const isActiveTask = hostState.selectedTaskId === task.id;
          const btn = makeEl("button", `tree-task-btn${isActiveTask ? " is-active" : ""}`);
          btn.type = "button";

          const axes = extractTaskStatusAxes(task);
          btn.appendChild(makeEl("span", `tree-dot tree-dot--${axes.execution.variant}`));
          btn.appendChild(makeEl("span", "tree-task-label", `${task.id} · ${task.title}`));

          btn.addEventListener("click", () => {
            void hostTasksPanel.controller.selectTask(proj.id, task.id);
          });

          li.appendChild(btn);
          ul.appendChild(li);
        }
      }
      wrap.appendChild(ul);
    }

    container.appendChild(wrap);
  }
}

// ===========================================================================
// Mount All 5 Live Studio Panels
// ===========================================================================

const bridge = window.fragua ?? null;

const approvalsStopPanel = elements.approvalsStopRoot
  ? mountApprovalsStopPanel(elements.approvalsStopRoot, bridge, {
      defaultActor: "desktop-operator",
      onTaskUpdated(updatedTask) {
        if (!updatedTask || !updatedTask.project_id || !updatedTask.id) {
          return;
        }
        renderInspector(updatedTask.project_id, updatedTask);
        if (workbenchPanel) {
          workbenchPanel.setTask(updatedTask.project_id, updatedTask);
        }
        if (hostTasksPanel) {
          void hostTasksPanel.controller.selectProject(updatedTask.project_id, updatedTask.id);
        }
        if (timelineBenchmarkPanel) {
          void timelineBenchmarkPanel.refresh();
        }
      },
    })
  : null;

const workbenchPanel = elements.workbenchRoot
  ? mountWorkbenchPanel(elements.workbenchRoot, bridge, {
      onTaskMutated(projectId, taskId) {
        if (hostTasksPanel) {
          void hostTasksPanel.controller.selectProject(projectId, taskId);
        }
        if (timelineBenchmarkPanel) {
          void timelineBenchmarkPanel.refresh();
        }
        if (costTelemetryPanel) {
          void costTelemetryPanel.refresh();
        }
      },
      onTelemetryMutated() {
        if (costTelemetryPanel) {
          void costTelemetryPanel.refresh();
        }
      },
      onNavigateToApprovals() {
        navigateToView("approvals-diff");
      },
    })
  : null;

const costTelemetryPanel = elements.costTelemetryRoot
  ? mountCostTelemetryPanel(elements.costTelemetryRoot, bridge)
  : null;

const settingsPanel = elements.settingsRoot
  ? mountSettingsPanel(elements.settingsRoot, bridge)
  : null;

const timelineBenchmarkPanel = elements.timelineBenchmarkRoot
  ? mountTimelineBenchmarkPanel(elements.timelineBenchmarkRoot, bridge, {
      onBenchmarkCompleted(result) {
        if (costTelemetryPanel) {
          if (Array.isArray(result?.tasks)) {
            costTelemetryPanel.setTaskTelemetryRows(result.tasks);
          }
          void costTelemetryPanel.refresh();
        }
      },
    })
  : null;

const hostTasksPanel = elements.hostTasksRoot
  ? mountHostTasksPanel(elements.hostTasksRoot, bridge, {
      onHostDisclosureChange(note) {
        if (elements.hostDisclosureText && typeof note === "string" && note.trim() !== "") {
          elements.hostDisclosureText.textContent = note;
        }
      },
      onSelectTask(projectID, taskDetail) {
        renderInspector(projectID, taskDetail);
        if (approvalsStopPanel) {
          void approvalsStopPanel.setTask(projectID, taskDetail);
        }
        if (workbenchPanel) {
          workbenchPanel.setTask(projectID, taskDetail);
        }
        if (timelineBenchmarkPanel) {
          void timelineBenchmarkPanel.setTask(projectID, taskDetail);
        }
        window.dispatchEvent(
          new CustomEvent("fragua:task-selected", {
            detail: { projectID, task: taskDetail },
          }),
        );
      },
    })
  : null;

if (hostTasksPanel) {
  hostTasksPanel.controller.subscribe((hostState) => {
    renderProjectTree(hostState);
  });
}

// ===========================================================================
// Command Palette (Cmd+K / Ctrl+K)
// ===========================================================================

let cmdkFiltered = [];

function closeCommandPalette() {
  if (elements.cmdkBackdrop) {
    elements.cmdkBackdrop.classList.add("is-hidden");
  }
}

function executePaletteAction(item) {
  if (!item?.action) {
    return;
  }
  closeCommandPalette();
  const act = item.action;
  if (act.type === "navigate") {
    navigateToView(act.view);
  } else if (act.type === "refresh") {
    void refreshAll();
  } else if (act.type === "toggle-theme") {
    toggleTheme();
  } else if (act.type === "new-task") {
    navigateToView("host-tasks");
    const taskIdInput = document.getElementById("ht-create-id");
    taskIdInput?.focus();
  } else if (act.type === "select-project" && hostTasksPanel) {
    void hostTasksPanel.controller.selectProject(act.projectId);
    navigateToView("host-tasks");
  } else if (act.type === "select-task" && hostTasksPanel) {
    void hostTasksPanel.controller.selectTask(act.projectId, act.taskId);
    navigateToView("host-tasks");
  }
}

function renderCommandPaletteList(query = "") {
  if (!elements.cmdkList) {
    return;
  }
  const hostState = hostTasksPanel ? hostTasksPanel.controller.getState() : {};
  const allItems = buildCommandPaletteItems({
    projects: hostState.projects,
    tasks: hostState.tasks,
    selectedProjectId: hostState.selectedProjectId,
  });
  cmdkFiltered = filterCommandPaletteItems(allItems, query);

  clearNode(elements.cmdkList);
  if (cmdkFiltered.length === 0) {
    elements.cmdkList.appendChild(makeEl("li", "empty-state", "No matching commands or tasks."));
    return;
  }

  for (let i = 0; i < cmdkFiltered.length; i += 1) {
    const item = cmdkFiltered[i];
    const li = makeEl("li");
    const btn = makeEl("button", `cmdk-item-btn${i === 0 ? " is-active" : ""}`);
    btn.type = "button";

    const left = makeEl("span", "cmdk-item-left");
    left.appendChild(makeEl("span", "kbd-pill", item.badge));
    left.appendChild(makeEl("span", "cmdk-item-label", item.label));
    btn.appendChild(left);
    btn.appendChild(makeEl("span", "cmdk-item-meta", item.meta));

    btn.addEventListener("click", () => executePaletteAction(item));
    li.appendChild(btn);
    elements.cmdkList.appendChild(li);
  }
}

function openCommandPalette() {
  if (!elements.cmdkBackdrop) {
    return;
  }
  elements.cmdkBackdrop.classList.remove("is-hidden");
  if (elements.cmdkInput) {
    elements.cmdkInput.value = "";
    elements.cmdkInput.focus();
  }
  renderCommandPaletteList("");
}

// ===========================================================================
// Global Refresh & Event Wiring
// ===========================================================================

async function refreshAll() {
  if (elements.refreshBtn) {
    elements.refreshBtn.disabled = true;
  }

  if (!bridge) {
    renderSidecarStatus({
      state: "stopped",
      addr: null,
      pid: null,
      startedAt: null,
      lastError: "Preload bridge window.fragua is unavailable in this environment.",
      loopbackOnly: true,
      tokenExposed: false,
    });
    if (hostTasksPanel) {
      await hostTasksPanel.refresh();
    }
    if (costTelemetryPanel) {
      await costTelemetryPanel.refresh();
    }
    if (elements.lastRefresh) {
      elements.lastRefresh.textContent = "Bridge unavailable";
    }
    if (elements.refreshBtn) {
      elements.refreshBtn.disabled = false;
    }
    return;
  }

  try {
    const status = await bridge.getSidecarStatus();
    renderSidecarStatus(status);
    if (workbenchPanel && status?.workspaceDefaults) {
      workbenchPanel.setWorkspaceDefaults(status.workspaceDefaults);
    }
  } catch (err) {
    renderSidecarStatus({
      state: "error",
      addr: null,
      pid: null,
      startedAt: null,
      lastError: formatError(err),
      loopbackOnly: true,
      tokenExposed: false,
    });
  }

  await Promise.allSettled([
    hostTasksPanel ? hostTasksPanel.refresh() : Promise.resolve(),
    costTelemetryPanel ? costTelemetryPanel.refresh() : Promise.resolve(),
    settingsPanel ? settingsPanel.refresh() : Promise.resolve(),
  ]);

  if (elements.lastRefresh) {
    elements.lastRefresh.textContent = `Synced ${new Date().toLocaleTimeString()}`;
  }
  if (elements.refreshBtn) {
    elements.refreshBtn.disabled = false;
  }
}

function wireNavigation() {
  const navButtons = document.querySelectorAll(".nav-item[data-view]");
  for (const btn of navButtons) {
    btn.addEventListener("click", () => {
      const target = btn.getAttribute("data-view");
      if (target) {
        navigateToView(target);
      }
    });
  }

  elements.sidebarCollapseBtn?.addEventListener("click", () => {
    if (!elements.studioBody) {
      return;
    }
    const collapsed = elements.studioBody.classList.toggle("is-sidebar-collapsed");
    elements.sidebarCollapseBtn.textContent = collapsed ? "»" : "«";
  });

  elements.sidebarNewTaskBtn?.addEventListener("click", () => {
    navigateToView("host-tasks");
    document.getElementById("ht-create-id")?.focus();
  });

  elements.inspectorOpenWorkbench?.addEventListener("click", () => {
    navigateToView("workbench");
  });

  elements.inspectorOpenApprovals?.addEventListener("click", () => {
    navigateToView("approvals-diff");
  });

  elements.inspectorOpenStop?.addEventListener("click", () => {
    navigateToView("approvals-diff");
    const stopCheck = document.querySelector('[data-testid="stop-confirm-checkbox"]');
    if (stopCheck && typeof stopCheck.scrollIntoView === "function") {
      stopCheck.scrollIntoView({ behavior: "smooth", block: "center" });
    }
  });

  elements.themeToggleBtn?.addEventListener("click", toggleTheme);

  elements.cmdkOpenBtn?.addEventListener("click", openCommandPalette);
  elements.cmdkCloseBtn?.addEventListener("click", closeCommandPalette);
  elements.cmdkBackdrop?.addEventListener("click", (ev) => {
    if (ev.target === elements.cmdkBackdrop) {
      closeCommandPalette();
    }
  });
  elements.cmdkInput?.addEventListener("input", () => {
    renderCommandPaletteList(elements.cmdkInput.value);
  });
  elements.cmdkInput?.addEventListener("keydown", (ev) => {
    if (ev.key === "Escape") {
      closeCommandPalette();
    } else if (ev.key === "Enter" && cmdkFiltered.length > 0) {
      ev.preventDefault();
      executePaletteAction(cmdkFiltered[0]);
    }
  });

  window.addEventListener("keydown", (ev) => {
    if ((ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === "k") {
      ev.preventDefault();
      if (elements.cmdkBackdrop?.classList.contains("is-hidden")) {
        openCommandPalette();
      } else {
        closeCommandPalette();
      }
    } else if (ev.key === "Escape") {
      closeCommandPalette();
    }
  });
}

applyTheme(readStoredTheme());
wireNavigation();
renderInspector(null, null);
elements.refreshBtn?.addEventListener("click", () => {
  void refreshAll();
});
void refreshAll();
