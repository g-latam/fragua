import { mountHostTasksPanel } from "./panels/host-tasks.js";

const elements = {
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
  lastRefresh: document.getElementById("last-refresh"),
  refreshBtn: document.getElementById("refresh-btn"),
};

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
    elements.sidecarAddr.textContent =
      status && status.addr ? `${status.addr} (loopback only)` : "127.0.0.1 (offline)";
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

const bridge = window.fragua ?? null;

const hostTasksPanel = elements.hostTasksRoot
  ? mountHostTasksPanel(elements.hostTasksRoot, bridge, {
      onHostDisclosureChange(note) {
        if (elements.hostDisclosureText && typeof note === "string" && note.trim() !== "") {
          elements.hostDisclosureText.textContent = note;
        }
      },
      onSelectTask(projectID, taskDetail) {
        window.dispatchEvent(
          new CustomEvent("fragua:task-selected", {
            detail: { projectID, task: taskDetail },
          }),
        );
      },
    })
  : null;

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

  if (hostTasksPanel) {
    await hostTasksPanel.refresh();
  }

  if (elements.lastRefresh) {
    elements.lastRefresh.textContent = `Synced ${new Date().toLocaleTimeString()}`;
  }
  if (elements.refreshBtn) {
    elements.refreshBtn.disabled = false;
  }
}

function wireNavigation() {
  const navButtons = document.querySelectorAll(".nav-item[data-view]");
  const panels = document.querySelectorAll(".view-panel[data-panel]");

  for (const btn of navButtons) {
    btn.addEventListener("click", () => {
      const target = btn.getAttribute("data-view");
      for (const item of navButtons) {
        const active = item === btn;
        item.classList.toggle("is-active", active);
        if (active) {
          item.setAttribute("aria-current", "page");
        } else {
          item.removeAttribute("aria-current");
        }
      }
      for (const panel of panels) {
        panel.classList.toggle("is-visible", panel.getAttribute("data-panel") === target);
      }
    });
  }
}

wireNavigation();
elements.refreshBtn?.addEventListener("click", () => {
  void refreshAll();
});
void refreshAll();
