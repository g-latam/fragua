import { spawn } from "node:child_process";
import { randomBytes } from "node:crypto";
import { createServer } from "node:net";
import type { EventEmitter } from "node:events";
import type { HealthResponse, SidecarState, SidecarStatus, WorkspaceDefaults } from "../shared/ipc.ts";

export const MIN_BEARER_TOKEN_LENGTH = 24;
export const SESSION_TOKEN_BYTES = 32;
export const TOKEN_ENV_VAR = "FRAGUA_API_TOKEN";
export const ACTOR_HEADER = "X-Fragua-Actor";
export const ACTOR_TYPE_HEADER = "X-Fragua-Actor-Type";

const DEFAULT_STARTUP_TIMEOUT_MS = 10_000;
const DEFAULT_POLL_INTERVAL_MS = 100;
const DEFAULT_REQUEST_TIMEOUT_MS = 10_000;
const DEFAULT_STOP_GRACE_MS = 2_000;
const DEFAULT_KILL_WAIT_MS = 500;
const DEFAULT_ACTOR = "desktop-operator";
const PORT_PATTERN = /^[1-9][0-9]{0,4}$/;

export type HttpMethod = "GET" | "POST" | "PUT" | "PATCH" | "DELETE";

export interface SidecarLogger {
  info(message: string): void;
  warn(message: string): void;
  error(message: string): void;
}

export interface StreamLike extends EventEmitter {
  on(event: "data", listener: (chunk: Buffer | string) => void): this;
}

export interface ChildProcessLike extends EventEmitter {
  readonly pid?: number | undefined;
  readonly stdout: StreamLike | null;
  readonly stderr: StreamLike | null;
  readonly exitCode: number | null;
  readonly signalCode: NodeJS.Signals | string | null;
  kill(signal?: NodeJS.Signals | number): boolean;
}

export interface SpawnOptionsLike {
  readonly env?: Record<string, string | undefined>;
  readonly stdio?: readonly ["ignore", "pipe", "pipe"];
}

export interface SpawnCall {
  readonly command: string;
  readonly args: readonly string[];
  readonly options: SpawnOptionsLike;
}

export type SpawnFn = (
  command: string,
  args: readonly string[],
  options: SpawnOptionsLike,
) => ChildProcessLike;

export interface FetchInitLike {
  readonly method?: string;
  readonly headers?: Record<string, string>;
  readonly body?: string;
  readonly signal?: AbortSignal;
}

export interface FetchResponseLike {
  readonly ok: boolean;
  readonly status: number;
  text(): Promise<string>;
}

export type FetchFn = (url: string, init?: FetchInitLike) => Promise<FetchResponseLike>;

export interface SidecarRequestOptions {
  readonly actor?: string;
  readonly actorType?: "human";
  readonly timeoutMs?: number;
}

export interface SidecarManagerOptions {
  readonly fraguaBin?: string;
  readonly stateDir: string;
  readonly manifestPath?: string;
  readonly factoryctlPath?: string;
  readonly ledgerPath?: string;
  readonly tasksDir?: string;
  readonly repoDir?: string;
  readonly workspaceDefaults?: WorkspaceDefaults;
  readonly host?: "127.0.0.1" | "[::1]";
  readonly port?: number;
  readonly defaultActor?: string;
  readonly startupTimeoutMs?: number;
  readonly pollIntervalMs?: number;
  readonly requestTimeoutMs?: number;
  readonly stopGraceMs?: number;
  readonly spawnFn?: SpawnFn;
  readonly fetchFn?: FetchFn;
  readonly findFreePortFn?: () => Promise<number>;
  readonly sleepFn?: (ms: number) => Promise<void>;
  readonly tokenGeneratorFn?: () => string;
  readonly logger?: SidecarLogger;
  readonly baseEnv?: Record<string, string | undefined>;
}

export class SidecarError extends Error {
  readonly code: string;

  constructor(code: string, message: string) {
    super(message);
    this.name = "SidecarError";
    this.code = code;
  }
}

export class SidecarApiError extends SidecarError {
  readonly status: number;
  readonly apiCode: string;

  constructor(status: number, apiCode: string, message: string) {
    super("SIDECAR_API_ERROR", message);
    this.name = "SidecarApiError";
    this.status = status;
    this.apiCode = apiCode;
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

export function generateSessionToken(): string {
  return randomBytes(SESSION_TOKEN_BYTES).toString("hex");
}

export function validateSessionToken(token: string): string {
  if (typeof token !== "string" || token.length < MIN_BEARER_TOKEN_LENGTH) {
    throw new SidecarError(
      "INVALID_TOKEN",
      `Session bearer token must be at least ${MIN_BEARER_TOKEN_LENGTH} characters`,
    );
  }
  for (let i = 0; i < token.length; i += 1) {
    const code = token.charCodeAt(i);
    if (code <= 0x20 || code === 0x7f) {
      throw new SidecarError(
        "INVALID_TOKEN",
        "Session bearer token must not contain whitespace or control characters",
      );
    }
  }
  return token;
}

export function validateLoopbackAddr(addr: string): { readonly host: "127.0.0.1" | "[::1]"; readonly port: number } {
  if (typeof addr !== "string" || addr.trim() === "" || addr !== addr.trim() || hasControlChars(addr)) {
    throw new SidecarError("INVALID_LOOPBACK_ADDR", "Sidecar bind address must be a trimmed loopback host:port");
  }
  if (addr.includes("://")) {
    throw new SidecarError("INVALID_LOOPBACK_ADDR", "Sidecar bind address must not include a URL scheme");
  }

  let host: "127.0.0.1" | "[::1]";
  let portStr: string;

  if (addr.startsWith("127.0.0.1:")) {
    host = "127.0.0.1";
    portStr = addr.slice("127.0.0.1:".length);
  } else if (addr.startsWith("[::1]:")) {
    host = "[::1]";
    portStr = addr.slice("[::1]:".length);
  } else {
    throw new SidecarError(
      "NON_LOOPBACK_ADDR",
      "Sidecar bind host is restricted strictly to 127.0.0.1 or [::1]",
    );
  }

  if (!PORT_PATTERN.test(portStr)) {
    throw new SidecarError("INVALID_LOOPBACK_PORT", `Invalid loopback port in address: ${portStr}`);
  }
  const port = Number.parseInt(portStr, 10);
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    throw new SidecarError("INVALID_LOOPBACK_PORT", `Loopback port must be between 1 and 65535`);
  }

  return { host, port };
}

export function redactSecrets(text: string, secrets: readonly (string | null | undefined)[]): string {
  let output = text;
  for (const secret of secrets) {
    if (!secret) {
      continue;
    }
    output = output.split(secret).join("[REDACTED]");
    const encoded = encodeURIComponent(secret);
    if (encoded !== secret) {
      output = output.split(encoded).join("[REDACTED]");
    }
  }
  return output;
}

function validateRequestPath(path: string): string {
  if (typeof path !== "string" || path.trim() === "" || path !== path.trim() || hasControlChars(path)) {
    throw new SidecarError("INVALID_REQUEST_PATH", "Sidecar request path must be a non-empty clean API path");
  }
  if (path.includes("://") || path.startsWith("//") || path.includes("\\") || path.includes("..")) {
    throw new SidecarError("INVALID_REQUEST_PATH", "Sidecar request path contains forbidden sequence");
  }
  if (path !== "/healthz" && !path.startsWith("/api/v1/")) {
    throw new SidecarError(
      "FORBIDDEN_REQUEST_PATH",
      "Sidecar HTTP client only permits /healthz and /api/v1/* paths",
    );
  }
  return path;
}

function isMutatingMethod(method: HttpMethod): boolean {
  return method === "POST" || method === "PUT" || method === "PATCH" || method === "DELETE";
}

function defaultFindFreePort(host: "127.0.0.1" | "[::1]" = "127.0.0.1"): Promise<number> {
  const bindHost = host === "[::1]" ? "::1" : "127.0.0.1";
  return new Promise<number>((resolvePort, rejectPort) => {
    const server = createServer();
    server.unref();
    server.once("error", (err) => {
      rejectPort(new SidecarError("PORT_ALLOC_FAILED", `Failed to allocate loopback port: ${err.message}`));
    });
    server.listen(0, bindHost, () => {
      const address = server.address();
      if (!address || typeof address === "string") {
        server.close();
        rejectPort(new SidecarError("PORT_ALLOC_FAILED", "Could not resolve ephemeral loopback port"));
        return;
      }
      const allocatedPort = address.port;
      server.close((closeErr) => {
        if (closeErr) {
          rejectPort(new SidecarError("PORT_ALLOC_FAILED", `Failed to release probe socket: ${closeErr.message}`));
          return;
        }
        resolvePort(allocatedPort);
      });
    });
  });
}

function defaultSleep(ms: number): Promise<void> {
  return new Promise((resolveSleep) => {
    setTimeout(resolveSleep, ms);
  });
}

function defaultSpawn(
  command: string,
  args: readonly string[],
  options: SpawnOptionsLike,
): ChildProcessLike {
  return spawn(command, [...args], {
    env: options.env,
    stdio: ["ignore", "pipe", "pipe"],
  }) as unknown as ChildProcessLike;
}

async function defaultFetch(url: string, init?: FetchInitLike): Promise<FetchResponseLike> {
  const res = await fetch(url, {
    ...(init?.method !== undefined ? { method: init.method } : {}),
    ...(init?.headers !== undefined ? { headers: init.headers } : {}),
    ...(init?.body !== undefined ? { body: init.body } : {}),
    ...(init?.signal !== undefined ? { signal: init.signal } : {}),
  });
  return {
    ok: res.ok,
    status: res.status,
    text: () => res.text(),
  };
}

const NOOP_LOGGER: SidecarLogger = {
  info: () => {},
  warn: () => {},
  error: () => {},
};

export class SidecarManager {
  readonly #fraguaBin: string;
  readonly #stateDir: string;
  readonly #manifestPath: string | undefined;
  readonly #factoryctlPath: string | undefined;
  readonly #ledgerPath: string | undefined;
  readonly #tasksDir: string | undefined;
  readonly #repoDir: string | undefined;
  readonly #workspaceDefaults: WorkspaceDefaults | undefined;
  readonly #host: "127.0.0.1" | "[::1]";
  readonly #fixedPort: number | undefined;
  readonly #defaultActor: string;
  readonly #startupTimeoutMs: number;
  readonly #pollIntervalMs: number;
  readonly #requestTimeoutMs: number;
  readonly #stopGraceMs: number;
  readonly #spawnFn: SpawnFn;
  readonly #fetchFn: FetchFn;
  readonly #findFreePortFn: () => Promise<number>;
  readonly #sleepFn: (ms: number) => Promise<void>;
  readonly #tokenGeneratorFn: () => string;
  readonly #rawLogger: SidecarLogger;
  readonly #baseEnv: Record<string, string | undefined>;

  #state: SidecarState = "stopped";
  #addr: string | null = null;
  #pid: number | null = null;
  #startedAt: string | null = null;
  #lastError: string | null = null;
  #child: ChildProcessLike | null = null;
  #token: string | null = null;
  #stopPromise: Promise<void> | null = null;

  constructor(options: SidecarManagerOptions) {
    if (!options || typeof options.stateDir !== "string" || options.stateDir.trim() === "") {
      throw new SidecarError("INVALID_CONFIG", "SidecarManager requires a non-empty stateDir");
    }

    this.#fraguaBin = (options.fraguaBin ?? "fragua").trim();
    if (this.#fraguaBin === "") {
      throw new SidecarError("INVALID_CONFIG", "fraguaBin must not be empty");
    }

    this.#stateDir = options.stateDir.trim();
    this.#manifestPath = options.manifestPath?.trim() || undefined;
    this.#factoryctlPath = options.factoryctlPath?.trim() || undefined;
    this.#ledgerPath = options.ledgerPath?.trim() || undefined;
    this.#tasksDir = options.tasksDir?.trim() || undefined;
    this.#repoDir = options.repoDir?.trim() || undefined;
    this.#workspaceDefaults = options.workspaceDefaults;
    this.#host = options.host ?? "127.0.0.1";
    this.#fixedPort = options.port;
    this.#defaultActor = (options.defaultActor ?? DEFAULT_ACTOR).trim() || DEFAULT_ACTOR;
    this.#startupTimeoutMs = options.startupTimeoutMs ?? DEFAULT_STARTUP_TIMEOUT_MS;
    this.#pollIntervalMs = options.pollIntervalMs ?? DEFAULT_POLL_INTERVAL_MS;
    this.#requestTimeoutMs = options.requestTimeoutMs ?? DEFAULT_REQUEST_TIMEOUT_MS;
    this.#stopGraceMs = options.stopGraceMs ?? DEFAULT_STOP_GRACE_MS;
    this.#spawnFn = options.spawnFn ?? defaultSpawn;
    this.#fetchFn = options.fetchFn ?? defaultFetch;
    this.#findFreePortFn = options.findFreePortFn ?? (() => defaultFindFreePort(this.#host));
    this.#sleepFn = options.sleepFn ?? defaultSleep;
    this.#tokenGeneratorFn = options.tokenGeneratorFn ?? generateSessionToken;
    this.#rawLogger = options.logger ?? NOOP_LOGGER;
    this.#baseEnv = options.baseEnv ?? process.env;
  }

  #redact(text: string): string {
    return redactSecrets(text, [this.#token]);
  }

  #log(level: keyof SidecarLogger, message: string): void {
    const safe = this.#redact(message);
    this.#rawLogger[level](safe);
  }

  getStatus(): SidecarStatus {
    return Object.freeze({
      state: this.#state,
      addr: this.#addr,
      pid: this.#pid,
      startedAt: this.#startedAt,
      lastError: this.#lastError === null ? null : this.#redact(this.#lastError),
      loopbackOnly: true,
      tokenExposed: false,
      ...(this.#workspaceDefaults !== undefined ? { workspaceDefaults: this.#workspaceDefaults } : {}),
    });
  }

  async start(): Promise<SidecarStatus> {
    if (this.#state === "running" && this.#child !== null && this.#token !== null) {
      return this.getStatus();
    }
    if (this.#state === "starting") {
      throw new SidecarError("ALREADY_STARTING", "Sidecar is already starting");
    }

    this.#state = "starting";
    this.#lastError = null;
    this.#startedAt = null;
    this.#pid = null;

    const port = this.#fixedPort ?? (await this.#findFreePortFn());
    const candidateAddr = `${this.#host}:${port}`;
    validateLoopbackAddr(candidateAddr);

    const token = validateSessionToken(this.#tokenGeneratorFn());
    this.#token = token;
    this.#addr = candidateAddr;

    const args: string[] = [
      "serve",
      "--addr",
      candidateAddr,
      "--state-dir",
      this.#stateDir,
    ];
    if (this.#manifestPath !== undefined) {
      args.push("--manifest", this.#manifestPath);
    }
    if (this.#factoryctlPath !== undefined) {
      args.push("--factoryctl", this.#factoryctlPath);
    }
    if (this.#ledgerPath !== undefined) {
      args.push("--ledger", this.#ledgerPath);
    }
    if (this.#tasksDir !== undefined) {
      args.push("--tasks-dir", this.#tasksDir);
    }
    if (this.#repoDir !== undefined) {
      args.push("--repo-dir", this.#repoDir);
    }

    const childEnv: Record<string, string | undefined> = { ...this.#baseEnv };
    delete childEnv[TOKEN_ENV_VAR];
    childEnv[TOKEN_ENV_VAR] = token;

    let earlyExitReason: string | null = null;
    let child: ChildProcessLike;
    try {
      child = this.#spawnFn(this.#fraguaBin, args, {
        env: childEnv,
        stdio: ["ignore", "pipe", "pipe"],
      });
    } catch (err) {
      const msg = this.#redact(err instanceof Error ? err.message : String(err));
      this.#token = null;
      this.#addr = null;
      this.#state = "error";
      this.#lastError = `Failed to spawn fragua sidecar: ${msg}`;
      throw new SidecarError("SPAWN_FAILED", this.#lastError);
    }

    this.#child = child;
    this.#pid = child.pid ?? null;

    child.stdout?.on("data", (chunk) => {
      const lines = String(chunk).split(/\r?\n/).filter((l) => l.trim() !== "");
      for (const line of lines) {
        this.#log("info", `[fragua-sidecar] ${line}`);
      }
    });
    child.stderr?.on("data", (chunk) => {
      const lines = String(chunk).split(/\r?\n/).filter((l) => l.trim() !== "");
      for (const line of lines) {
        this.#log("warn", `[fragua-sidecar] ${line}`);
      }
    });

    child.once("error", (err: unknown) => {
      const msg = this.#redact(err instanceof Error ? err.message : String(err));
      earlyExitReason = `process error: ${msg}`;
      this.#log("error", `fragua sidecar process error: ${msg}`);
    });

    child.once("exit", (code: number | null, signal: string | null) => {
      earlyExitReason = `exited prematurely (code=${String(code)}, signal=${String(signal)})`;
      if (this.#state === "running") {
        this.#state = "error";
        this.#lastError = earlyExitReason;
        this.#child = null;
        this.#pid = null;
        this.#token = null;
        this.#log("error", `fragua sidecar ${earlyExitReason}`);
      }
    });

    const deadline = Date.now() + this.#startupTimeoutMs;
    while (Date.now() <= deadline) {
      if (earlyExitReason !== null) {
        break;
      }
      try {
        const health = await this.#performRequest<HealthResponse>("GET", "/healthz", undefined, {
          timeoutMs: Math.min(this.#requestTimeoutMs, Math.max(200, deadline - Date.now())),
        });
        if (health && health.status === "ok") {
          this.#state = "running";
          this.#startedAt = new Date().toISOString();
          this.#log("info", `fragua sidecar ready on loopback ${candidateAddr}`);
          return this.getStatus();
        }
      } catch {
        // Retry until startup deadline expires or process exits.
      }

      if (earlyExitReason !== null || Date.now() >= deadline) {
        break;
      }
      await this.#sleepFn(this.#pollIntervalMs);
    }

    const failureDetail = this.#redact(
      earlyExitReason ?? `timed out waiting for /healthz on ${candidateAddr} after ${this.#startupTimeoutMs}ms`,
    );
    await this.#terminateChild();
    this.#token = null;
    this.#pid = null;
    this.#state = "error";
    this.#lastError = `Sidecar startup failed: ${failureDetail}`;
    this.#log("error", this.#lastError);
    throw new SidecarError("STARTUP_FAILED", this.#lastError);
  }

  async request<T>(
    method: HttpMethod,
    path: string,
    body?: unknown,
    options?: SidecarRequestOptions,
  ): Promise<T> {
    if (this.#state !== "running" || this.#addr === null || this.#token === null) {
      throw new SidecarError("SIDECAR_NOT_RUNNING", "Local fragua sidecar is not running");
    }
    return this.#performRequest<T>(method, path, body, options);
  }

  async #performRequest<T>(
    method: HttpMethod,
    path: string,
    body?: unknown,
    options?: SidecarRequestOptions,
  ): Promise<T> {
    const cleanPath = validateRequestPath(path);
    if (this.#addr === null || this.#token === null) {
      throw new SidecarError("SIDECAR_NOT_READY", "Sidecar loopback address or session token is unavailable");
    }
    validateLoopbackAddr(this.#addr);

    const url = `http://${this.#addr}${cleanPath}`;
    const headers: Record<string, string> = {
      Authorization: `Bearer ${this.#token}`,
      Accept: "application/json",
    };

    let serializedBody: string | undefined;
    if (isMutatingMethod(method)) {
      headers["Content-Type"] = "application/json";
      const actor = (options?.actor ?? this.#defaultActor).trim();
      if (actor === "" || hasControlChars(actor)) {
        throw new SidecarError("INVALID_ACTOR", "Mutating requests require a valid X-Fragua-Actor identity");
      }
      headers[ACTOR_HEADER] = actor;
      if (options?.actorType !== undefined) {
        headers[ACTOR_TYPE_HEADER] = options.actorType;
      }
      serializedBody = JSON.stringify(body ?? {});
    }

    const timeoutMs = options?.timeoutMs ?? this.#requestTimeoutMs;
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), timeoutMs);

    try {
      const response = await this.#fetchFn(url, {
        method,
        headers,
        ...(serializedBody !== undefined ? { body: serializedBody } : {}),
        signal: controller.signal,
      });

      const rawText = await response.text();
      if (!response.ok) {
        let apiCode = `http_${response.status}`;
        let apiMessage = `Sidecar returned HTTP ${response.status}`;
        if (rawText.trim() !== "") {
          try {
            const parsed = JSON.parse(rawText) as { error?: unknown; message?: unknown };
            if (typeof parsed.error === "string" && parsed.error.trim() !== "") {
              apiCode = parsed.error;
            }
            if (typeof parsed.message === "string" && parsed.message.trim() !== "") {
              apiMessage = parsed.message;
            }
          } catch {
            apiMessage = rawText.slice(0, 256);
          }
        }
        throw new SidecarApiError(response.status, apiCode, this.#redact(apiMessage));
      }

      if (rawText.trim() === "") {
        return undefined as T;
      }
      try {
        return JSON.parse(rawText) as T;
      } catch (parseErr) {
        const msg = this.#redact(parseErr instanceof Error ? parseErr.message : String(parseErr));
        throw new SidecarError("INVALID_RESPONSE_JSON", `Failed to parse sidecar JSON response: ${msg}`);
      }
    } catch (err) {
      if (err instanceof SidecarError) {
        throw err;
      }
      const rawMessage = err instanceof Error ? err.message : String(err);
      const safeMessage = this.#redact(rawMessage);
      throw new SidecarError("REQUEST_FAILED", `Loopback request ${method} ${cleanPath} failed: ${safeMessage}`);
    } finally {
      clearTimeout(timer);
    }
  }

  async stop(): Promise<void> {
    if (this.#stopPromise !== null) {
      return this.#stopPromise;
    }
    if (this.#state === "stopped" && this.#child === null) {
      this.#token = null;
      return;
    }

    this.#stopPromise = (async () => {
      this.#state = "stopping";
      await this.#terminateChild();
      this.#token = null;
      this.#addr = null;
      this.#pid = null;
      this.#startedAt = null;
      this.#state = "stopped";
    })();

    try {
      await this.#stopPromise;
    } finally {
      this.#stopPromise = null;
    }
  }

  async #terminateChild(): Promise<void> {
    const child = this.#child;
    this.#child = null;
    if (!child) {
      return;
    }
    if (child.exitCode !== null || child.signalCode !== null) {
      return;
    }

    const waitForExit = (timeoutMs: number): Promise<boolean> =>
      new Promise<boolean>((resolveExit) => {
        if (child.exitCode !== null || child.signalCode !== null) {
          resolveExit(true);
          return;
        }
        const onExit = () => {
          clearTimeout(timer);
          resolveExit(true);
        };
        const timer = setTimeout(() => {
          child.off("exit", onExit);
          resolveExit(false);
        }, timeoutMs);
        child.once("exit", onExit);
      });

    try {
      child.kill("SIGTERM");
    } catch {
      return;
    }

    const exitedGracefully = await waitForExit(this.#stopGraceMs);
    if (!exitedGracefully && child.exitCode === null && child.signalCode === null) {
      this.#log("warn", "fragua sidecar did not exit after SIGTERM; escalating to SIGKILL");
      try {
        child.kill("SIGKILL");
      } catch {
        return;
      }
      await waitForExit(DEFAULT_KILL_WAIT_MS);
    }
  }
}
