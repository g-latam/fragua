import { extname, isAbsolute, join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";

export const DEFAULT_CSP =
  "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'none'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'";

export interface HardenedWebPreferences {
  readonly preload: string;
  readonly contextIsolation: boolean;
  readonly nodeIntegration: boolean;
  readonly nodeIntegrationInWorker: boolean;
  readonly nodeIntegrationInSubFrames: boolean;
  readonly sandbox: boolean;
  readonly webSecurity: boolean;
  readonly allowRunningInsecureContent: boolean;
  readonly webviewTag: boolean;
  readonly spellcheck?: boolean;
  readonly devTools?: boolean;
}

export interface WindowSecurityOptions {
  readonly devTools?: boolean;
}

export interface NavigationEventLike {
  preventDefault(): void;
}

export interface WebContentsLike {
  on(eventName: string, listener: (event: NavigationEventLike, url?: string) => void): void;
  setWindowOpenHandler(handler: () => { readonly action: "deny" }): void;
}

export class SecurityConfigError extends Error {
  readonly code: string;
  readonly violations: readonly string[];

  constructor(code: string, message: string, violations: readonly string[] = []) {
    super(message);
    this.name = "SecurityConfigError";
    this.code = code;
    this.violations = Object.freeze([...violations]);
  }
}

function hasControlChars(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) {
      return true;
    }
  }
  return false;
}

function validatePreloadPath(preload: unknown): string | null {
  if (typeof preload !== "string" || preload.trim() === "") {
    return "preload must be a non-empty absolute path to a .js or .cjs script";
  }
  if (preload !== preload.trim() || hasControlChars(preload)) {
    return "preload path must not contain control characters or surrounding whitespace";
  }
  if (!isAbsolute(preload)) {
    return "preload path must be absolute";
  }
  const segments = preload.split(/[\\/]+/);
  if (segments.includes("..")) {
    return "preload path must not contain parent-directory traversal segments";
  }
  const ext = extname(preload).toLowerCase();
  if (ext !== ".js" && ext !== ".cjs") {
    return "preload path must have a .js or .cjs extension";
  }
  return null;
}

export function validateWindowSecurity(
  prefs: Partial<HardenedWebPreferences> | null | undefined,
): HardenedWebPreferences {
  if (!prefs || typeof prefs !== "object") {
    throw new SecurityConfigError(
      "INVALID_WEB_PREFERENCES",
      "BrowserWindow webPreferences must be an explicit hardened configuration object",
      ["webPreferences missing"],
    );
  }

  const violations: string[] = [];

  if (prefs.contextIsolation !== true) {
    violations.push("contextIsolation must be true");
  }
  if (prefs.nodeIntegration !== false) {
    violations.push("nodeIntegration must be false");
  }
  if (prefs.nodeIntegrationInWorker !== false) {
    violations.push("nodeIntegrationInWorker must be false");
  }
  if (prefs.nodeIntegrationInSubFrames !== false) {
    violations.push("nodeIntegrationInSubFrames must be false");
  }
  if (prefs.sandbox !== true) {
    violations.push("sandbox must be true");
  }
  if (prefs.webSecurity !== true) {
    violations.push("webSecurity must be true");
  }
  if (prefs.allowRunningInsecureContent !== false) {
    violations.push("allowRunningInsecureContent must be false");
  }
  if (prefs.webviewTag !== false) {
    violations.push("webviewTag must be false");
  }

  const preloadErr = validatePreloadPath(prefs.preload);
  if (preloadErr !== null) {
    violations.push(preloadErr);
  }

  if (violations.length > 0) {
    throw new SecurityConfigError(
      "WINDOW_SECURITY_VIOLATION",
      `Refusing to create BrowserWindow with insecure webPreferences: ${violations.join("; ")}`,
      violations,
    );
  }

  return prefs as HardenedWebPreferences;
}

export function buildHardenedWebPreferences(
  preloadPath: string,
  options: WindowSecurityOptions = {},
): HardenedWebPreferences {
  const base: HardenedWebPreferences = {
    preload: preloadPath,
    contextIsolation: true,
    nodeIntegration: false,
    nodeIntegrationInWorker: false,
    nodeIntegrationInSubFrames: false,
    sandbox: true,
    webSecurity: true,
    allowRunningInsecureContent: false,
    webviewTag: false,
    spellcheck: false,
    ...(options.devTools !== undefined ? { devTools: options.devTools } : {}),
  };

  const validated = validateWindowSecurity(base);
  return Object.freeze(validated);
}

export function validateCsp(csp: string): void {
  const violations: string[] = [];
  if (typeof csp !== "string" || csp.trim() === "") {
    violations.push("CSP must be a non-empty string");
  } else {
    if (/(?:unsafe-(?:eval|inline))/i.test(csp)) {
      violations.push("CSP must not permit unsafe eval or inline execution");
    }
    if (!/(?:^|;\s*)connect-src\s+'none'(?:\s*;|\s*$)/.test(csp)) {
      violations.push("CSP must enforce connect-src 'none'");
    }
    if (!/(?:^|;\s*)default-src\s+'self'(?:\s*;|\s*$)/.test(csp)) {
      violations.push("CSP must enforce default-src 'self'");
    }
    if (!/(?:^|;\s*)object-src\s+'none'(?:\s*;|\s*$)/.test(csp)) {
      violations.push("CSP must enforce object-src 'none'");
    }
  }

  if (violations.length > 0) {
    throw new SecurityConfigError(
      "INVALID_CSP",
      `Refusing insecure Content-Security-Policy: ${violations.join("; ")}`,
      violations,
    );
  }
}

export function BUILD_CSP(): string {
  validateCsp(DEFAULT_CSP);
  return DEFAULT_CSP;
}

export function applyCspResponseHeaders(
  responseHeaders: Record<string, string[] | string> | undefined,
  csp: string = DEFAULT_CSP,
): Record<string, string[] | string> {
  validateCsp(csp);
  const next: Record<string, string[] | string> = {};
  if (responseHeaders) {
    for (const [key, value] of Object.entries(responseHeaders)) {
      if (key.toLowerCase() === "content-security-policy") {
        continue;
      }
      next[key] = value;
    }
  }
  next["Content-Security-Policy"] = [csp];
  return next;
}

export function isNavigationAllowed(rawUrl: string, allowedRootDir: string): boolean {
  if (
    typeof rawUrl !== "string" ||
    rawUrl.trim() === "" ||
    rawUrl !== rawUrl.trim() ||
    hasControlChars(rawUrl)
  ) {
    return false;
  }
  if (typeof allowedRootDir !== "string" || allowedRootDir.trim() === "" || !isAbsolute(allowedRootDir)) {
    return false;
  }

  let parsed: URL;
  try {
    parsed = new URL(rawUrl);
  } catch {
    return false;
  }

  if (parsed.protocol !== "file:") {
    return false;
  }
  if (parsed.hostname !== "") {
    return false;
  }

  let targetPath: string;
  try {
    targetPath = resolve(fileURLToPath(parsed));
  } catch {
    return false;
  }

  const normalizedRoot = resolve(allowedRootDir);
  const rel = relative(normalizedRoot, targetPath);
  if (rel === "" || rel.startsWith("..") || isAbsolute(rel)) {
    return false;
  }

  const allowedEntry = join(normalizedRoot, "index.html");
  return targetPath === allowedEntry;
}

export function windowOpenHandler(): { readonly action: "deny" } {
  return { action: "deny" };
}

export function attachWindowNavigationGuards(
  webContents: WebContentsLike,
  allowedRootDir: string,
): void {
  webContents.setWindowOpenHandler(windowOpenHandler);

  webContents.on("will-navigate", (event, url) => {
    if (!isNavigationAllowed(url ?? "", allowedRootDir)) {
      event.preventDefault();
    }
  });

  webContents.on("will-redirect", (event, url) => {
    if (!isNavigationAllowed(url ?? "", allowedRootDir)) {
      event.preventDefault();
    }
  });

  webContents.on("will-attach-webview", (event) => {
    event.preventDefault();
  });
}
