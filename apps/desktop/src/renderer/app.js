(() => {
  "use strict";

  const elements = {
    sidecarBadge: document.getElementById("sidecar-badge"),
    sidecarAddr: document.getElementById("sidecar-addr"),
    sidecarPid: document.getElementById("sidecar-pid"),
    sidecarState: document.getElementById("sidecar-state"),
    sidecarBind: document.getElementById("sidecar-bind"),
    sidecarStarted: document.getElementById("sidecar-started"),
    sidecarTokenBoundary: document.getElementById("sidecar-token-boundary"),
    sidecarError: document.getElementById("sidecar-error"),
    doctorSummary: document.getElementById("doctor-summary"),
    doctorChecks: document.getElementById("doctor-checks"),
    hostDisclosureText: document.getElementById("host-disclosure-text"),
    projectsCount: document.getElementById("projects-count"),
    projectsContainer: document.getElementById("projects-container"),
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

  function clearChildren(el) {
    if (!el) {
      return;
    }
    while (el.firstChild) {
      el.removeChild(el.firstChild);
    }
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
      elements.sidecarAddr.textContent = status && status.addr
        ? `${status.addr} (loopback only)`
        : "127.0.0.1 (offline)";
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

  function renderDoctor(doctor) {
    clearChildren(elements.doctorChecks);
    if (!doctor || !Array.isArray(doctor.checks)) {
      setBadge(elements.doctorSummary, "Unavailable", "err");
      const li = document.createElement("li");
      li.className = "empty-state";
      li.textContent = "Doctor endpoint did not return check results.";
      elements.doctorChecks?.appendChild(li);
      return;
    }

    setBadge(
      elements.doctorSummary,
      doctor.ok ? "All Checks Passed" : "Attention Needed",
      doctor.ok ? "ok" : "warn",
    );

    if (doctor.host_availability_note && elements.hostDisclosureText) {
      elements.hostDisclosureText.textContent = doctor.host_availability_note;
    }

    if (doctor.checks.length === 0) {
      const li = document.createElement("li");
      li.className = "empty-state";
      li.textContent = "No doctor checks reported.";
      elements.doctorChecks?.appendChild(li);
      return;
    }

    for (const check of doctor.checks) {
      const li = document.createElement("li");
      li.className = "check-item";

      const meta = document.createElement("div");
      meta.className = "check-meta";

      const name = document.createElement("span");
      name.className = "check-name";
      name.textContent = String(check.name ?? "check");

      const details = document.createElement("span");
      details.className = "check-details";
      details.textContent = String(check.details ?? "");

      meta.appendChild(name);
      meta.appendChild(details);

      const badge = document.createElement("span");
      badge.className = `status-badge ${check.passed ? "status-ok" : "status-err"}`;
      badge.textContent = check.passed ? "PASS" : "FAIL";

      li.appendChild(meta);
      li.appendChild(badge);
      elements.doctorChecks?.appendChild(li);
    }
  }

  function renderDoctorError(message) {
    clearChildren(elements.doctorChecks);
    setBadge(elements.doctorSummary, "Offline", "err");
    const li = document.createElement("li");
    li.className = "empty-state";
    li.textContent = message;
    elements.doctorChecks?.appendChild(li);
  }

  function renderProjects(response) {
    clearChildren(elements.projectsContainer);
    const list = response && Array.isArray(response.projects) ? response.projects : [];
    if (elements.projectsCount) {
      elements.projectsCount.textContent = `${list.length} ${list.length === 1 ? "project" : "projects"}`;
    }

    if (list.length === 0) {
      const p = document.createElement("p");
      p.className = "empty-state";
      p.textContent = "No durable projects found in the active local state directory yet.";
      elements.projectsContainer?.appendChild(p);
      return;
    }

    for (const entry of list) {
      const card = document.createElement("div");
      card.className = "project-card";

      const idEl = document.createElement("span");
      idEl.className = "project-id";
      idEl.textContent = typeof entry === "string" ? entry : String(entry.id ?? "unknown");

      const metaEl = document.createElement("span");
      metaEl.className = "project-meta";
      if (typeof entry === "object" && entry !== null && typeof entry.task_count === "number") {
        metaEl.textContent = `${entry.task_count} tasks tracked`;
      } else {
        metaEl.textContent = "Durable local project";
      }

      card.appendChild(idEl);
      card.appendChild(metaEl);
      elements.projectsContainer?.appendChild(card);
    }
  }

  function renderProjectsError(message) {
    clearChildren(elements.projectsContainer);
    if (elements.projectsCount) {
      elements.projectsCount.textContent = "offline";
    }
    const p = document.createElement("p");
    p.className = "empty-state";
    p.textContent = message;
    elements.projectsContainer?.appendChild(p);
  }

  async function refreshAll() {
    if (elements.refreshBtn) {
      elements.refreshBtn.disabled = true;
    }

    const bridge = window.fragua;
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
      renderDoctorError("Bridge unavailable — launch inside hardened Fragua Electron shell.");
      renderProjectsError("Bridge unavailable — launch inside hardened Fragua Electron shell.");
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

    const [doctorResult, projectsResult] = await Promise.allSettled([
      bridge.getDoctor(),
      bridge.listProjects(),
    ]);

    if (doctorResult.status === "fulfilled") {
      renderDoctor(doctorResult.value);
    } else {
      renderDoctorError(`Unable to query local doctor endpoint: ${formatError(doctorResult.reason)}`);
    }

    if (projectsResult.status === "fulfilled") {
      renderProjects(projectsResult.value);
    } else {
      renderProjectsError(`Unable to query local projects endpoint: ${formatError(projectsResult.reason)}`);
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
})();
