# Fragua Studio Desktop (`apps/desktop`)

Hardened Electron + TypeScript desktop shell and ephemeral local `fragua serve` sidecar manager for Fragua Studio.

## Security Architecture & Trust Boundaries

Fragua Studio enforces strict process isolation across three trust boundaries:

1. **Main Process (`src/main/`) — Privileged Coordinator**
   - Builds and validates fail-closed `BrowserWindow` security flags (`contextIsolation: true`, `nodeIntegration: false`, `nodeIntegrationInWorker: false`, `nodeIntegrationInSubFrames: false`, `sandbox: true`, `webSecurity: true`, `allowRunningInsecureContent: false`, `webviewTag: false`, absolute `.js`/`.cjs` preload).
   - Injects a strict Content Security Policy via `session.defaultSession.webRequest.onHeadersReceived`:
     `default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'none'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'`.
   - Blocks all external navigations, redirects, webviews, and popup windows (`setWindowOpenHandler` unconditionally returns `{ action: "deny" }`).
   - Owns the ephemeral loopback-only `fragua serve` sidecar (`127.0.0.1:<ephemeral-port>`), generating a 32-byte (64-hex) session Bearer token passed exclusively via `env.FRAGUA_API_TOKEN` (never in CLI args, never written to disk, never returned in `SidecarStatus`, and redacted from all logs and error objects).
   - Registers only the 14 allowlisted IPC channels (`ALLOWED_IPC_CHANNELS`), validating all identifiers against `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$` (rejecting path traversal `..` and `/`) and enforcing human-only `actor_type: "human"` on approval mutations.

2. **Preload Bridge (`src/preload/index.ts`) — Narrow Typed Boundary**
   - Uses `contextBridge.exposeInMainWorld("fragua", ...)` to expose only a frozen object of 14 typed methods.
   - Never exposes raw `ipcRenderer`, `process`, `fs`, `child_process`, or the sidecar Bearer token.

3. **Renderer Process (`src/renderer/`) — Untrusted UI Sandbox**
   - Runs sandboxed with `connect-src 'none'` (zero direct HTTP or internet access), zero inline scripts, zero inline event handlers, zero external CDN resources, and zero `innerHTML` sinks.
   - Communicates exclusively through `window.fragua.*`.

## Offline Tests & Lint (Zero Dependencies)

Tests and static security linting run 100% offline on Node.js 24 native TypeScript without `npm install`:

```bash
cd apps/desktop
npm test
npm run lint
```

## Building & Launching Against Local `fragua`

1. Build the local Go `fragua` binary from the repository root:

```bash
go build -o ./bin/fragua ./cmd/fragua
```

2. Install Electron and TypeScript locally, compile `apps/desktop`, and launch:

```bash
cd apps/desktop
npm install
npm run build
FRAGUA_BIN=../../bin/fragua FRAGUA_STATE_DIR=../../.fragua/state npm start
```

### Supported Environment Variables

- `FRAGUA_BIN`: Path to the `fragua` CLI binary (default: `fragua` from `PATH`).
- `FRAGUA_STATE_DIR`: Durable local state directory (default: `~/.fragua/state`).
- `FRAGUA_MANIFEST`: Optional path to `infra/lima/factory.yaml`.
- `FRAGUA_FACTORYCTL`: Optional path to `infra/lima/factoryctl`.
- `FRAGUA_LEDGER`: Optional path to persisted telemetry ledger JSON snapshot.
