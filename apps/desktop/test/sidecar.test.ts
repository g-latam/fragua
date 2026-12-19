import { EventEmitter } from "node:events";
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  MIN_BEARER_TOKEN_LENGTH,
  SidecarApiError,
  SidecarError,
  SidecarManager,
  TOKEN_ENV_VAR,
  generateSessionToken,
  redactSecrets,
  validateLoopbackAddr,
  type ChildProcessLike,
  type FetchResponseLike,
  type SidecarLogger,
  type SpawnCall,
} from "../src/main/sidecar.ts";

class FakeChildProcess extends EventEmitter implements ChildProcessLike {
  readonly pid: number;
  readonly stdout = new EventEmitter();
  readonly stderr = new EventEmitter();
  readonly signals: string[] = [];
  killed = false;
  exitCode: number | null = null;
  signalCode: string | null = null;
  autoExitOnSigterm: boolean;
  autoExitOnSigkill: boolean;

  constructor(pid = 4242, options: { autoExitOnSigterm?: boolean; autoExitOnSigkill?: boolean } = {}) {
    super();
    this.pid = pid;
    this.autoExitOnSigterm = options.autoExitOnSigterm ?? true;
    this.autoExitOnSigkill = options.autoExitOnSigkill ?? true;
  }

  kill(signal: NodeJS.Signals | number = "SIGTERM"): boolean {
    const sig = String(signal);
    this.signals.push(sig);
    if (sig === "SIGTERM" && this.autoExitOnSigterm && this.exitCode === null && this.signalCode === null) {
      this.killed = true;
      this.signalCode = "SIGTERM";
      queueMicrotask(() => {
        this.emit("exit", null, "SIGTERM");
      });
    }
    if (sig === "SIGKILL" && this.autoExitOnSigkill && this.exitCode === null && this.signalCode === null) {
      this.killed = true;
      this.signalCode = "SIGKILL";
      queueMicrotask(() => {
        this.emit("exit", null, "SIGKILL");
      });
    }
    return true;
  }
}

function createFakeResponse(status: number, body: unknown): FetchResponseLike {
  const textBody = typeof body === "string" ? body : JSON.stringify(body);
  return {
    ok: status >= 200 && status < 300,
    status,
    async text() {
      return textBody;
    },
  };
}

function createRecordingLogger(): { logger: SidecarLogger; entries: string[] } {
  const entries: string[] = [];
  const record = (level: string, message: string) => {
    entries.push(`[${level}] ${message}`);
  };
  return {
    entries,
    logger: {
      info: (msg) => record("info", msg),
      warn: (msg) => record("warn", msg),
      error: (msg) => record("error", msg),
    },
  };
}

describe("session token and loopback validation", () => {
  it("generates unique 64-character hex session tokens >= MinBearerTokenLength", () => {
    const t1 = generateSessionToken();
    const t2 = generateSessionToken();
    assert.equal(t1.length, 64);
    assert.ok(t1.length >= MIN_BEARER_TOKEN_LENGTH);
    assert.match(t1, /^[0-9a-f]{64}$/);
    assert.notEqual(t1, t2);
  });

  it("validates strictly loopback addresses (127.0.0.1 and [::1]) with ports 1..65535", () => {
    assert.deepEqual(validateLoopbackAddr("127.0.0.1:8787"), { host: "127.0.0.1", port: 8787 });
    assert.deepEqual(validateLoopbackAddr("127.0.0.1:1"), { host: "127.0.0.1", port: 1 });
    assert.deepEqual(validateLoopbackAddr("127.0.0.1:65535"), { host: "127.0.0.1", port: 65535 });
    assert.deepEqual(validateLoopbackAddr("[::1]:8787"), { host: "[::1]", port: 8787 });
  });

  it("rejects non-loopback hosts, wildcards, hostnames, and invalid ports", () => {
    const invalidAddrs = [
      "",
      " 127.0.0.1:8787",
      "0.0.0.0:8787",
      "[::]:8787",
      "192.168.1.10:8787",
      "10.0.0.5:8787",
      "example.com:8787",
      "localhost:8787",
      "127.0.0.2:8787",
      "[::ffff:127.0.0.1]:8787",
      "127.0.0.1:0",
      "127.0.0.1:-1",
      "127.0.0.1:65536",
      "127.0.0.1:abc",
      "127.0.0.1:08787",
      ":8787",
      "http://127.0.0.1:8787",
      "127.0.0.1",
    ];

    for (const addr of invalidAddrs) {
      assert.throws(() => validateLoopbackAddr(addr), SidecarError, `expected reject for ${addr}`);
    }
  });

  it("redacts secrets from log and error text", () => {
    const token = "a".repeat(64);
    const cleaned = redactSecrets(`Authorization: Bearer ${token} failed on ${token}`, [token]);
    assert.equal(cleaned.includes(token), false);
    assert.match(cleaned, /\[REDACTED\]/);
  });
});

describe("SidecarManager lifecycle and security invariants", () => {
  it("spawns fragua serve with token ONLY in env, polls /healthz, and never exposes token in status or logs", async () => {
    const fixedToken = "9f".repeat(32);
    const spawnCalls: SpawnCall[] = [];
    const child = new FakeChildProcess(7711);
    const { logger, entries } = createRecordingLogger();

    let healthChecks = 0;
    const seenHeaders: Array<Record<string, string>> = [];

    const manager = new SidecarManager({
      fraguaBin: "/usr/local/bin/fragua",
      stateDir: "/tmp/fragua-state",
      manifestPath: "/tmp/factory.yaml",
      factoryctlPath: "/tmp/factoryctl",
      ledgerPath: "/tmp/ledger.json",
      findFreePortFn: async () => 43123,
      tokenGeneratorFn: () => fixedToken,
      sleepFn: async () => {},
      logger,
      spawnFn: (command, args, options) => {
        spawnCalls.push({ command, args: [...args], options });
        return child;
      },
      fetchFn: async (url, init) => {
        const headers = init?.headers ?? {};
        seenHeaders.push(headers);
        assert.equal(url, "http://127.0.0.1:43123/healthz");
        assert.equal(headers.Authorization, `Bearer ${fixedToken}`);
        healthChecks += 1;
        if (healthChecks < 2) {
          return createFakeResponse(503, { error: "starting" });
        }
        return createFakeResponse(200, { status: "ok" });
      },
    });

    const status = await manager.start();
    assert.equal(status.state, "running");
    assert.equal(status.addr, "127.0.0.1:43123");
    assert.equal(status.pid, 7711);
    assert.equal(status.loopbackOnly, true);
    assert.equal(status.tokenExposed, false);
    assert.equal(healthChecks, 2);

    // Token must NOT appear in CLI args, status, or serialized manager object.
    assert.equal(spawnCalls.length, 1);
    const call = spawnCalls[0]!;
    assert.equal(call.command, "/usr/local/bin/fragua");
    assert.deepEqual(call.args, [
      "serve",
      "--addr",
      "127.0.0.1:43123",
      "--state-dir",
      "/tmp/fragua-state",
      "--manifest",
      "/tmp/factory.yaml",
      "--factoryctl",
      "/tmp/factoryctl",
      "--ledger",
      "/tmp/ledger.json",
    ]);
    assert.equal(call.args.join(" ").includes(fixedToken), false);
    assert.equal(call.options.env?.[TOKEN_ENV_VAR], fixedToken);
    assert.equal(JSON.stringify(status).includes(fixedToken), false);
    assert.equal(JSON.stringify(manager).includes(fixedToken), false);

    // Child stdout/stderr containing the token MUST be redacted before reaching logger.
    child.stdout.emit("data", Buffer.from(`leaked token ${fixedToken}\n`));
    child.stderr.emit("data", Buffer.from(`Authorization: Bearer ${fixedToken}\n`));
    assert.ok(entries.some((line) => line.includes("[REDACTED]")));
    for (const line of entries) {
      assert.equal(line.includes(fixedToken), false, `token leaked in log line: ${line}`);
    }

    await manager.stop();
    assert.deepEqual(child.signals, ["SIGTERM"]);
    assert.equal(manager.getStatus().state, "stopped");
  });

  it("cleans up child process on startup timeout", async () => {
    const child = new FakeChildProcess(8822);
    const manager = new SidecarManager({
      fraguaBin: "fragua",
      stateDir: "/tmp/fragua-state",
      startupTimeoutMs: 40,
      pollIntervalMs: 5,
      findFreePortFn: async () => 44111,
      sleepFn: async (ms) => {
        await new Promise((r) => setTimeout(r, Math.min(ms, 5)));
      },
      spawnFn: () => child,
      fetchFn: async () => {
        throw new Error("connection refused");
      },
    });

    await assert.rejects(() => manager.start(), SidecarError);
    assert.ok(child.signals.includes("SIGTERM"));
    assert.equal(manager.getStatus().state, "error");
  });

  it("enforces path allowlist on request(), sends Bearer + actor headers, and redacts token from errors", async () => {
    const fixedToken = "ab".repeat(32);
    const child = new FakeChildProcess(9933);
    const calls: Array<{ url: string; method: string; headers: Record<string, string>; body?: string }> = [];

    const manager = new SidecarManager({
      fraguaBin: "fragua",
      stateDir: "/tmp/fragua-state",
      defaultActor: "alice",
      findFreePortFn: async () => 45123,
      tokenGeneratorFn: () => fixedToken,
      sleepFn: async () => {},
      spawnFn: () => child,
      fetchFn: async (url, init) => {
        const method = init?.method ?? "GET";
        const headers = init?.headers ?? {};
        calls.push({ url, method, headers, ...(init?.body !== undefined ? { body: init.body } : {}) });
        if (url.endsWith("/healthz")) {
          return createFakeResponse(200, { status: "ok" });
        }
        if (url.endsWith("/api/v1/projects")) {
          return createFakeResponse(200, { projects: ["demo"] });
        }
        if (url.endsWith("/api/v1/projects/demo/tasks")) {
          return createFakeResponse(201, { id: "t-1", project_id: "demo", title: "Ship" });
        }
        if (url.endsWith("/api/v1/doctor")) {
          return createFakeResponse(500, {
            error: "internal_error",
            message: `unexpected echo of ${fixedToken}`,
          });
        }
        throw new Error(`network failure mentioning Bearer ${fixedToken}`);
      },
    });

    await manager.start();

    const projects = await manager.request<{ projects: string[] }>("GET", "/api/v1/projects");
    assert.deepEqual(projects, { projects: ["demo"] });

    const created = await manager.request<{ id: string }>(
      "POST",
      "/api/v1/projects/demo/tasks",
      { id: "t-1", title: "Ship" },
      { actor: "operator-1", actorType: "human" },
    );
    assert.equal(created.id, "t-1");

    const postCall = calls.find((c) => c.method === "POST");
    assert.ok(postCall);
    assert.equal(postCall.headers.Authorization, `Bearer ${fixedToken}`);
    assert.equal(postCall.headers["Content-Type"], "application/json");
    assert.equal(postCall.headers["X-Fragua-Actor"], "operator-1");
    assert.equal(postCall.headers["X-Fragua-Actor-Type"], "human");

    // Non-allowlisted paths MUST be rejected before fetch is called.
    const rejectedPaths = [
      "/metrics",
      "/etc/passwd",
      "/api/v2/projects",
      "/api/v1/../healthz",
      "http://evil.example/api/v1/projects",
      "//127.0.0.1/api/v1/projects",
      "/api/v1/projects\r\nX-Injected: 1",
    ];
    for (const badPath of rejectedPaths) {
      await assert.rejects(() => manager.request("GET", badPath), SidecarError, `expected reject for ${badPath}`);
    }

    // API error message MUST redact token.
    await assert.rejects(
      () => manager.request("GET", "/api/v1/doctor"),
      (err: unknown) => {
        assert.ok(err instanceof SidecarApiError);
        assert.equal(err.status, 500);
        assert.equal(err.message.includes(fixedToken), false);
        assert.equal(JSON.stringify(err).includes(fixedToken), false);
        return true;
      },
    );

    // Network error message MUST redact token.
    await assert.rejects(
      () => manager.request("GET", "/api/v1/telemetry/report"),
      (err: unknown) => {
        assert.ok(err instanceof SidecarError);
        assert.equal(err.message.includes(fixedToken), false);
        assert.equal(JSON.stringify(err).includes(fixedToken), false);
        return true;
      },
    );

    await manager.stop();
  });

  it("escalates from SIGTERM to SIGKILL when child does not exit within grace period and stop() is idempotent", async () => {
    const child = new FakeChildProcess(5566, {
      autoExitOnSigterm: false,
      autoExitOnSigkill: true,
    });

    const manager = new SidecarManager({
      fraguaBin: "fragua",
      stateDir: "/tmp/fragua-state",
      stopGraceMs: 15,
      findFreePortFn: async () => 46123,
      sleepFn: async () => {},
      spawnFn: () => child,
      fetchFn: async () => createFakeResponse(200, { status: "ok" }),
    });

    await manager.start();
    await Promise.all([manager.stop(), manager.stop()]);
    assert.deepEqual(child.signals, ["SIGTERM", "SIGKILL"]);
    assert.equal(manager.getStatus().state, "stopped");

    // Calling stop() again after already stopped is a no-op.
    await manager.stop();
    assert.deepEqual(child.signals, ["SIGTERM", "SIGKILL"]);
  });
});
