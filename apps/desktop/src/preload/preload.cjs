"use strict";

// Self-contained CommonJS preload for Electron sandbox: true.
// Electron sandboxed preloads only expose require("electron") and cannot use relative ESM imports.
const { contextBridge, ipcRenderer } = require("electron");

const CHANNELS = Object.freeze({
  SIDECAR_STATUS: "fragua:sidecar:status",
  DOCTOR_GET: "fragua:doctor:get",
  PROJECTS_LIST: "fragua:projects:list",
  TASKS_LIST: "fragua:tasks:list",
  TASKS_GET: "fragua:tasks:get",
  TASKS_CREATE: "fragua:tasks:create",
  PLANS_RECORD: "fragua:plans:record",
  APPROVALS_STATUS: "fragua:approvals:status",
  APPROVALS_PLAN: "fragua:approvals:plan",
  APPROVALS_PUBLISH: "fragua:approvals:publish",
  EVENTS_LIST: "fragua:events:list",
  RECONCILE_PROJECT: "fragua:reconcile:project",
  STOP_TASK: "fragua:stop:task",
  TELEMETRY_REPORT: "fragua:telemetry:report",
  MODEL_SMOKE: "fragua:model:smoke",
  DIFF_PACKAGE: "fragua:diff:package",
  TASKS_RUN: "fragua:tasks:run",
  TASKS_PUBLISH: "fragua:tasks:publish",
  BENCHMARK_RUN: "fragua:benchmark:run",
  DIALOG_PICK_DIRECTORY: "fragua:dialog:pickDirectory",
  SETTINGS_GET: "fragua:settings:get",
  SETTINGS_UPDATE: "fragua:settings:update",
});

const ALLOWED = new Set(Object.values(CHANNELS));

function invokeAllowlisted(channel, ...args) {
  if (!ALLOWED.has(channel)) {
    return Promise.reject(new Error(`Blocked non-allowlisted IPC channel: ${channel}`));
  }
  return ipcRenderer.invoke(channel, ...args);
}

const fraguaApi = Object.freeze({
  getSidecarStatus: () => invokeAllowlisted(CHANNELS.SIDECAR_STATUS),
  getDoctor: () => invokeAllowlisted(CHANNELS.DOCTOR_GET),
  listProjects: () => invokeAllowlisted(CHANNELS.PROJECTS_LIST),
  listTasks: (projectID) => invokeAllowlisted(CHANNELS.TASKS_LIST, projectID),
  getTask: (projectID, taskID) => invokeAllowlisted(CHANNELS.TASKS_GET, projectID, taskID),
  createTask: (input) => invokeAllowlisted(CHANNELS.TASKS_CREATE, input),
  recordPlan: (input) => invokeAllowlisted(CHANNELS.PLANS_RECORD, input),
  getApprovalStatus: (projectID, taskID) =>
    invokeAllowlisted(CHANNELS.APPROVALS_STATUS, projectID, taskID),
  approvePlan: (input) => invokeAllowlisted(CHANNELS.APPROVALS_PLAN, input),
  approvePublish: (input) => invokeAllowlisted(CHANNELS.APPROVALS_PUBLISH, input),
  listEvents: (projectID) => invokeAllowlisted(CHANNELS.EVENTS_LIST, projectID),
  reconcileProject: (input) => invokeAllowlisted(CHANNELS.RECONCILE_PROJECT, input),
  stopTask: (input) => invokeAllowlisted(CHANNELS.STOP_TASK, input),
  getTelemetryReport: () => invokeAllowlisted(CHANNELS.TELEMETRY_REPORT),
  runModelSmoke: (input) => invokeAllowlisted(CHANNELS.MODEL_SMOKE, input),
  packageDiff: (input) => invokeAllowlisted(CHANNELS.DIFF_PACKAGE, input),
  runTask: (input) => invokeAllowlisted(CHANNELS.TASKS_RUN, input),
  publishTask: (input) => invokeAllowlisted(CHANNELS.TASKS_PUBLISH, input),
  runBenchmark: (input) => invokeAllowlisted(CHANNELS.BENCHMARK_RUN, input),
  pickDirectory: (input) => invokeAllowlisted(CHANNELS.DIALOG_PICK_DIRECTORY, input),
  getSettings: () => invokeAllowlisted(CHANNELS.SETTINGS_GET),
  updateSettings: (input) => invokeAllowlisted(CHANNELS.SETTINGS_UPDATE, input),
});

contextBridge.exposeInMainWorld("fragua", fraguaApi);
