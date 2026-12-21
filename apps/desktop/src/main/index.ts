import { existsSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { registerIpcHandlers, type DirectoryPickerFn, type IpcMainLike } from "./ipc-handlers.ts";
import type { WorkspaceDefaults } from "../shared/ipc.ts";
import {
  DEFAULT_CSP,
  applyCspResponseHeaders,
  attachWindowNavigationGuards,
  buildHardenedWebPreferences,
  validateWindowSecurity,
  type HardenedWebPreferences,
  type WebContentsLike,
} from "./security.ts";
import { SidecarManager, type SidecarLogger, type SidecarManagerOptions } from "./sidecar.ts";

export interface BrowserWindowLike {
  readonly webContents: WebContentsLike;
  loadFile(filePath: string): Promise<void>;
  on(event: "closed", listener: () => void): void;
}

export interface BrowserWindowConstructorLike {
  new (options: {
    readonly width: number;
    readonly height: number;
    readonly minWidth: number;
    readonly minHeight: number;
    readonly title: string;
    readonly backgroundColor: string;
    readonly webPreferences: HardenedWebPreferences;
  }): BrowserWindowLike;
  getAllWindows(): readonly BrowserWindowLike[];
}

export interface SessionLike {
  readonly webRequest: {
    onHeadersReceived(
      listener: (
        details: { readonly responseHeaders?: Record<string, string[] | string> },
        callback: (response: { readonly responseHeaders: Record<string, string[] | string> }) => void,
      ) => void,
    ): void;
  };
}

export interface ElectronAppLike {
  whenReady(): Promise<void>;
  on(event: string, listener: (...args: unknown[]) => void): void;
  quit(): void;
}

export interface ElectronDialogLike {
  showOpenDialog(
    browserWindow: BrowserWindowLike | undefined,
    options: {
      readonly title?: string;
      readonly defaultPath?: string;
      readonly properties: readonly string[];
    },
  ): Promise<{ readonly canceled: boolean; readonly filePaths: readonly string[] }>;
}

export interface ElectronMainRuntime {
  readonly app: ElectronAppLike;
  readonly BrowserWindow: BrowserWindowConstructorLike;
  readonly ipcMain: IpcMainLike;
  readonly session: { readonly defaultSession: SessionLike };
  readonly dialog?: ElectronDialogLike;
}

export interface DesktopBootstrapConfig {
  readonly fraguaBin: string;
  readonly stateDir: string;
  readonly manifestPath?: string;
  readonly factoryctlPath?: string;
  readonly ledgerPath?: string;
  readonly tasksDir?: string;
  readonly repoDir?: string;
  readonly workspaceDefaults?: WorkspaceDefaults;
  readonly preloadPath: string;
  readonly rendererDir: string;
  readonly logger?: SidecarLogger;
  readonly sidecarOverrides?: Partial<SidecarManagerOptions>;
}

function resolveDesktopPaths(): { readonly preloadPath: string; readonly rendererDir: string } {
  const currentDir = dirname(fileURLToPath(import.meta.url));
  const desktopRoot = resolve(currentDir, "..", "..");

  const distPreload = join(desktopRoot, "dist", "preload", "index.js");
  const distPreloadCjs = join(desktopRoot, "dist", "preload", "index.cjs");
  const preloadPath = existsSync(distPreloadCjs) ? distPreloadCjs : distPreload;

  const distRenderer = join(desktopRoot, "dist", "renderer");
  const srcRenderer = join(desktopRoot, "src", "renderer");
  const rendererDir = existsSync(join(distRenderer, "index.html")) ? distRenderer : srcRenderer;

  return { preloadPath, rendererDir };
}

export function resolveBootstrapConfigFromEnv(
  env: Record<string, string | undefined> = process.env,
): DesktopBootstrapConfig {
  const { preloadPath, rendererDir } = resolveDesktopPaths();
  const fraguaBin = env.FRAGUA_BIN?.trim() || "fragua";
  const stateDir = env.FRAGUA_STATE_DIR?.trim() || join(homedir(), ".fragua", "state");
  const manifestPath = env.FRAGUA_MANIFEST?.trim() || undefined;
  const factoryctlPath = env.FRAGUA_FACTORYCTL?.trim() || undefined;
  const ledgerPath = env.FRAGUA_LEDGER?.trim() || undefined;
  const tasksDir = env.FRAGUA_TASKS_DIR?.trim() || undefined;
  const repoDir = env.FRAGUA_REPO_DIR?.trim() || undefined;
  const workspaceDir = env.FRAGUA_DEFAULT_WORKSPACE?.trim() || undefined;
  const diffBaseDir = env.FRAGUA_DIFF_BASE?.trim() || undefined;
  const diffHeadDir = env.FRAGUA_DIFF_HEAD?.trim() || undefined;

  const hasDefaults =
    workspaceDir !== undefined ||
    diffBaseDir !== undefined ||
    diffHeadDir !== undefined ||
    tasksDir !== undefined ||
    repoDir !== undefined;
  const workspaceDefaults: WorkspaceDefaults | undefined = hasDefaults
    ? Object.freeze({
        ...(workspaceDir !== undefined ? { workspaceDir } : {}),
        ...(diffBaseDir !== undefined ? { diffBaseDir } : {}),
        ...(diffHeadDir !== undefined ? { diffHeadDir } : {}),
        ...(tasksDir !== undefined ? { tasksDir } : {}),
        ...(repoDir !== undefined ? { repoDir } : {}),
      })
    : undefined;

  return {
    fraguaBin,
    stateDir,
    ...(manifestPath !== undefined ? { manifestPath } : {}),
    ...(factoryctlPath !== undefined ? { factoryctlPath } : {}),
    ...(ledgerPath !== undefined ? { ledgerPath } : {}),
    ...(tasksDir !== undefined ? { tasksDir } : {}),
    ...(repoDir !== undefined ? { repoDir } : {}),
    ...(workspaceDefaults !== undefined ? { workspaceDefaults } : {}),
    preloadPath,
    rendererDir,
  };
}

function createStderrLogger(): SidecarLogger {
  const write = (level: string, message: string): void => {
    process.stderr.write(`[fragua-desktop:${level}] ${message}\n`);
  };
  return {
    info: (msg) => write("info", msg),
    warn: (msg) => write("warn", msg),
    error: (msg) => write("error", msg),
  };
}

export async function bootstrapDesktopApp(
  electron: ElectronMainRuntime,
  config: DesktopBootstrapConfig = resolveBootstrapConfigFromEnv(),
): Promise<{ readonly sidecar: SidecarManager; readonly shutdown: () => Promise<void> }> {
  const logger = config.logger ?? createStderrLogger();
  const webPreferences = validateWindowSecurity(buildHardenedWebPreferences(config.preloadPath));

  const sidecar = new SidecarManager({
    fraguaBin: config.fraguaBin,
    stateDir: config.stateDir,
    ...(config.manifestPath !== undefined ? { manifestPath: config.manifestPath } : {}),
    ...(config.factoryctlPath !== undefined ? { factoryctlPath: config.factoryctlPath } : {}),
    ...(config.ledgerPath !== undefined ? { ledgerPath: config.ledgerPath } : {}),
    ...(config.tasksDir !== undefined ? { tasksDir: config.tasksDir } : {}),
    ...(config.repoDir !== undefined ? { repoDir: config.repoDir } : {}),
    ...(config.workspaceDefaults !== undefined ? { workspaceDefaults: config.workspaceDefaults } : {}),
    logger,
    ...config.sidecarOverrides,
  });

  let mainWindow: BrowserWindowLike | null = null;
  let shuttingDown = false;

  const pickDirectory: DirectoryPickerFn | undefined = electron.dialog
    ? async (input) => {
        const result = await electron.dialog!.showOpenDialog(mainWindow ?? undefined, {
          ...(input.title !== undefined ? { title: input.title } : { title: "Select Directory" }),
          ...(input.defaultPath !== undefined ? { defaultPath: input.defaultPath } : {}),
          properties: ["openDirectory", "createDirectory"],
        });
        const chosen = !result.canceled && result.filePaths.length > 0 ? result.filePaths[0] ?? null : null;
        return { canceled: result.canceled || chosen === null, path: chosen };
      }
    : undefined;

  registerIpcHandlers(electron.ipcMain, sidecar, pickDirectory);

  const handleSignal = (): void => {
    void shutdown().finally(() => {
      electron.app.quit();
    });
  };

  const shutdown = async (): Promise<void> => {
    if (shuttingDown) {
      return;
    }
    shuttingDown = true;
    process.off("SIGINT", handleSignal);
    process.off("SIGTERM", handleSignal);
    await sidecar.stop();
  };

  const openMainWindow = async (): Promise<BrowserWindowLike> => {
    const win = new electron.BrowserWindow({
      width: 1440,
      height: 900,
      minWidth: 1024,
      minHeight: 680,
      title: "Fragua Studio — Self-Hosted AI Factory",
      backgroundColor: "#f4ebe0",
      webPreferences,
    });
    attachWindowNavigationGuards(win.webContents, config.rendererDir);
    win.on("closed", () => {
      if (mainWindow === win) {
        mainWindow = null;
      }
    });
    await win.loadFile(join(config.rendererDir, "index.html"));
    mainWindow = win;
    return win;
  };

  await electron.app.whenReady();

  electron.session.defaultSession.webRequest.onHeadersReceived((details, callback) => {
    callback({
      responseHeaders: applyCspResponseHeaders(details.responseHeaders, DEFAULT_CSP),
    });
  });

  try {
    await sidecar.start();
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    logger.warn(`Initial sidecar startup failed (UI will show offline status): ${detail}`);
  }

  await openMainWindow();

  electron.app.on("activate", () => {
    if (electron.BrowserWindow.getAllWindows().length === 0) {
      void openMainWindow();
    }
  });

  electron.app.on("before-quit", () => {
    void shutdown();
  });

  electron.app.on("window-all-closed", () => {
    if (process.platform !== "darwin") {
      void shutdown().finally(() => {
        electron.app.quit();
      });
    }
  });

  process.once("SIGINT", handleSignal);
  process.once("SIGTERM", handleSignal);

  return { sidecar, shutdown };
}

function isElectronMainRuntime(): boolean {
  const proc = process as typeof process & { readonly type?: unknown };
  return (
    typeof proc !== "undefined" &&
    typeof proc.versions === "object" &&
    proc.versions !== null &&
    typeof proc.versions.electron === "string" &&
    proc.type === "browser"
  );
}

async function runIfElectronMain(): Promise<void> {
  if (!isElectronMainRuntime()) {
    return;
  }
  const electronModuleName = "electron";
  const electron = (await import(electronModuleName)) as ElectronMainRuntime;
  await bootstrapDesktopApp(electron);
}

void runIfElectronMain();
