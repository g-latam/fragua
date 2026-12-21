import { EventEmitter } from "node:events";
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  bootstrapDesktopApp,
  type BrowserWindowLike,
  type ElectronMainRuntime,
} from "../src/main/index.ts";
import type { ChildProcessLike } from "../src/main/sidecar.ts";
import {
  BUILD_CSP,
  DEFAULT_CSP,
  SecurityConfigError,
  applyCspResponseHeaders,
  attachWindowNavigationGuards,
  buildHardenedWebPreferences,
  isNavigationAllowed,
  validateCsp,
  validateWindowSecurity,
  windowOpenHandler,
  type HardenedWebPreferences,
  type WebContentsLike,
} from "../src/main/security.ts";

describe("window security hardening", () => {
  const validPreloadJs = "/opt/fragua/desktop/dist/preload/index.js";
  const validPreloadCjs = "/opt/fragua/desktop/dist/preload/index.cjs";

  it("builds and validates hardened BrowserWindow webPreferences", () => {
    const prefs = buildHardenedWebPreferences(validPreloadJs);
    assert.equal(prefs.contextIsolation, true);
    assert.equal(prefs.nodeIntegration, false);
    assert.equal(prefs.nodeIntegrationInWorker, false);
    assert.equal(prefs.nodeIntegrationInSubFrames, false);
    assert.equal(prefs.sandbox, true);
    assert.equal(prefs.webSecurity, true);
    assert.equal(prefs.allowRunningInsecureContent, false);
    assert.equal(prefs.webviewTag, false);
    assert.equal(prefs.preload, validPreloadJs);
    assert.ok(Object.isFrozen(prefs));

    const cjsPrefs = buildHardenedWebPreferences(validPreloadCjs);
    assert.equal(cjsPrefs.preload, validPreloadCjs);
    assert.deepEqual(validateWindowSecurity(cjsPrefs), cjsPrefs);
  });

  it("fails closed when preferences object is missing", () => {
    assert.throws(() => validateWindowSecurity(null), SecurityConfigError);
    assert.throws(() => validateWindowSecurity(undefined), SecurityConfigError);
  });

  it("fails closed on every violated hardening flag", () => {
    const base: HardenedWebPreferences = buildHardenedWebPreferences(validPreloadJs);

    const insecureCases: Array<[string, Partial<HardenedWebPreferences>]> = [
      ["contextIsolation disabled", { ...base, contextIsolation: false }],
      ["nodeIntegration enabled", { ...base, nodeIntegration: true }],
      ["nodeIntegrationInWorker enabled", { ...base, nodeIntegrationInWorker: true }],
      ["nodeIntegrationInSubFrames enabled", { ...base, nodeIntegrationInSubFrames: true }],
      ["sandbox disabled", { ...base, sandbox: false }],
      ["webSecurity disabled", { ...base, webSecurity: false }],
      ["allowRunningInsecureContent enabled", { ...base, allowRunningInsecureContent: true }],
      ["webviewTag enabled", { ...base, webviewTag: true }],
      ["missing preload", { ...base, preload: "" }],
      ["relative preload", { ...base, preload: "./preload/index.js" }],
      ["traversal preload", { ...base, preload: "/opt/fragua/../evil/preload.js" }],
      ["non-js preload", { ...base, preload: "/opt/fragua/preload/index.ts" }],
      ["html preload", { ...base, preload: "/opt/fragua/preload/index.html" }],
      ["control char preload", { ...base, preload: "/opt/fragua/preload\0.js" }],
    ];

    for (const [label, candidate] of insecureCases) {
      assert.throws(
        () => validateWindowSecurity(candidate),
        (err: unknown) => {
          assert.ok(err instanceof SecurityConfigError, `expected SecurityConfigError for ${label}`);
          assert.ok(err.violations.length >= 1, `expected violation details for ${label}`);
          return true;
        },
        `expected failure for ${label}`,
      );
    }
  });
});

describe("Content Security Policy", () => {
  it("enforces strict connect-src none and forbids unsafe directives", () => {
    const csp = BUILD_CSP();
    assert.equal(csp, DEFAULT_CSP);
    assert.match(csp, /\bdefault-src 'self'/);
    assert.match(csp, /\bscript-src 'self'/);
    assert.match(csp, /\bstyle-src 'self'/);
    assert.match(csp, /\bimg-src 'self' data:/);
    assert.match(csp, /\bfont-src 'self'/);
    assert.match(csp, /\bconnect-src 'none'/);
    assert.match(csp, /\bobject-src 'none'/);
    assert.match(csp, /\bbase-uri 'none'/);
    assert.match(csp, /\bframe-ancestors 'none'/);
    assert.match(csp, /\bform-action 'none'/);
    assert.doesNotMatch(csp, /unsafe-eval/i);
    assert.doesNotMatch(csp, /unsafe-inline/i);
    assert.doesNotThrow(() => validateCsp(csp));
  });

  it("rejects weakened CSP strings fail-closed", () => {
    assert.throws(() => validateCsp("default-src 'self'; script-src 'self' 'unsafe-eval'; connect-src 'none'"), SecurityConfigError);
    assert.throws(() => validateCsp("default-src 'self'; script-src 'self' 'unsafe-inline'; connect-src 'none'"), SecurityConfigError);
    assert.throws(() => validateCsp("default-src 'self'; connect-src http://127.0.0.1:8787"), SecurityConfigError);
  });

  it("injects CSP header while removing duplicate case-variant CSP headers", () => {
    const headers = applyCspResponseHeaders({
      "content-security-policy": ["default-src *"],
      "X-Test": ["1"],
    });
    assert.equal("content-security-policy" in headers, false);
    assert.deepEqual(headers["Content-Security-Policy"], [DEFAULT_CSP]);
    assert.deepEqual(headers["X-Test"], ["1"]);
  });
});

describe("navigation and popup guards", () => {
  const allowedRoot = "/opt/fragua/apps/desktop/src/renderer";

  it("allows only the bundled local renderer entry under allowedRootDir", () => {
    assert.equal(isNavigationAllowed(`file://${allowedRoot}/index.html`, allowedRoot), true);
    assert.equal(isNavigationAllowed(`file://${allowedRoot}/index.html#tasks`, allowedRoot), true);
  });

  it("blocks all external, script, data, and escaping file URLs", () => {
    const blockedUrls = [
      "",
      "http://127.0.0.1:8787/healthz",
      "http://localhost:8787/api/v1/projects",
      "https://example.com/",
      "javascript:alert(1)",
      "data:text/html,<h1>pwn</h1>",
      "blob:null/1234",
      "about:blank",
      "file:///etc/passwd",
      `file://${allowedRoot}/../main/index.js`,
      `file://${allowedRoot}-evil/index.html`,
      `file://evil.example${allowedRoot}/index.html`,
      `file://${allowedRoot}/other.html`,
      "not a valid url",
    ];

    for (const url of blockedUrls) {
      assert.equal(isNavigationAllowed(url, allowedRoot), false, `expected blocked URL: ${url}`);
    }
  });

  it("denies all popup window open requests unconditionally", () => {
    assert.deepEqual(windowOpenHandler(), { action: "deny" });
  });

  it("attaches fail-closed navigation, redirect, webview, and popup guards to webContents", () => {
    const listeners = new Map<string, Array<(event: { preventDefault: () => void }, url?: string) => void>>();
    let openHandler: (() => { readonly action: "deny" }) | undefined;

    const fakeWebContents: WebContentsLike = {
      on(eventName, listener) {
        const list = listeners.get(eventName) ?? [];
        list.push(listener);
        listeners.set(eventName, list);
      },
      setWindowOpenHandler(handler) {
        openHandler = handler;
      },
    };

    attachWindowNavigationGuards(fakeWebContents, allowedRoot);

    assert.ok(openHandler);
    assert.deepEqual(openHandler(), { action: "deny" });

    let blockedExternal = false;
    for (const fn of listeners.get("will-navigate") ?? []) {
      fn({ preventDefault: () => { blockedExternal = true; } }, "https://attacker.example");
    }
    assert.equal(blockedExternal, true);

    let blockedLocal = false;
    for (const fn of listeners.get("will-navigate") ?? []) {
      fn({ preventDefault: () => { blockedLocal = true; } }, `file://${allowedRoot}/index.html`);
    }
    assert.equal(blockedLocal, false);

    let blockedRedirect = false;
    for (const fn of listeners.get("will-redirect") ?? []) {
      fn({ preventDefault: () => { blockedRedirect = true; } }, "http://127.0.0.1:8787/");
    }
    assert.equal(blockedRedirect, true);

    let blockedWebview = false;
    for (const fn of listeners.get("will-attach-webview") ?? []) {
      fn({ preventDefault: () => { blockedWebview = true; } });
    }
    assert.equal(blockedWebview, true);
  });
});

describe("desktop main bootstrap wiring", () => {
  it("wires hardened webPreferences, CSP headers, navigation guards, IPC, and sidecar shutdown", async () => {
    const ipcChannels: string[] = [];
    const loadedFiles: string[] = [];
    let capturedHeaders: Record<string, string[] | string> | undefined;
    let windowWebPrefs: HardenedWebPreferences | undefined;
    let windowOpenResult: { readonly action: "deny" } | undefined;

    class MockWindow implements BrowserWindowLike {
      readonly webContents: WebContentsLike;

      constructor(options: { readonly webPreferences: HardenedWebPreferences }) {
        windowWebPrefs = options.webPreferences;
        this.webContents = {
          on() {},
          setWindowOpenHandler(handler) {
            windowOpenResult = handler();
          },
        };
      }

      async loadFile(filePath: string): Promise<void> {
        loadedFiles.push(filePath);
      }

      on(): void {}

      static getAllWindows(): readonly BrowserWindowLike[] {
        return [];
      }
    }

    const fakeChild = new EventEmitter() as ChildProcessLike & { killedSignals: string[] };
    Object.assign(fakeChild, {
      pid: 31337,
      stdout: new EventEmitter(),
      stderr: new EventEmitter(),
      exitCode: null,
      signalCode: null,
      killedSignals: [] as string[],
      kill(signal: NodeJS.Signals | number = "SIGTERM") {
        fakeChild.killedSignals.push(String(signal));
        queueMicrotask(() => fakeChild.emit("exit", null, String(signal)));
        return true;
      },
    });

    const electron: ElectronMainRuntime = {
      app: {
        async whenReady() {},
        on() {},
        quit() {},
      },
      BrowserWindow: MockWindow,
      ipcMain: {
        handle(channel) {
          ipcChannels.push(channel);
        },
      },
      session: {
        defaultSession: {
          webRequest: {
            onHeadersReceived(listener) {
              listener({ responseHeaders: {} }, (res) => {
                capturedHeaders = res.responseHeaders;
              });
            },
          },
        },
      },
    };

    const { sidecar, shutdown } = await bootstrapDesktopApp(electron, {
      fraguaBin: "fragua",
      stateDir: "/tmp/fragua-bootstrap-test",
      preloadPath: "/opt/fragua/dist/preload/index.js",
      rendererDir: "/opt/fragua/src/renderer",
      logger: { info() {}, warn() {}, error() {} },
      sidecarOverrides: {
        findFreePortFn: async () => 49111,
        sleepFn: async () => {},
        spawnFn: () => fakeChild,
        fetchFn: async () => ({
          ok: true,
          status: 200,
          async text() {
            return JSON.stringify({ status: "ok" });
          },
        }),
      },
    });

    assert.ok(windowWebPrefs);
    assert.doesNotThrow(() => validateWindowSecurity(windowWebPrefs));
    assert.deepEqual(windowOpenResult, { action: "deny" });
    assert.deepEqual(capturedHeaders?.["Content-Security-Policy"], [DEFAULT_CSP]);
    assert.equal(ipcChannels.length, 22);
    assert.deepEqual(loadedFiles, ["/opt/fragua/src/renderer/index.html"]);
    assert.equal(sidecar.getStatus().state, "running");

    await shutdown();
    assert.equal(sidecar.getStatus().state, "stopped");
    assert.deepEqual(fakeChild.killedSignals, ["SIGTERM"]);
  });
});
