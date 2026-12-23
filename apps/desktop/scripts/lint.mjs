import { spawnSync } from "node:child_process";
import { readdirSync, readFileSync, statSync } from "node:fs";
import { extname, join, relative, resolve } from "node:path";

const ROOT = resolve(import.meta.dirname, "..");
const CODE_DIRS = ["src", "test"];
const RENDERER_DIR = join(ROOT, "src", "renderer");

const FORBIDDEN_SECRET_PATTERNS = [
  /sk-[A-Za-z0-9]{20,}/,
  /gh[pousr]_[A-Za-z0-9]{20,}/,
  /AKIA[0-9A-Z]{16}/,
  /-----BEGIN [A-Z ]*PRIVATE KEY-----/,
  /lin_api_[A-Za-z0-9]{16,}/,
];

const FORBIDDEN_SECURITY_PATTERNS = [
  { pattern: /\bnodeIntegration\s*:\s*true\b/, reason: "nodeIntegration: true is forbidden" },
  { pattern: /\bcontextIsolation\s*:\s*false\b/, reason: "contextIsolation: false is forbidden" },
  { pattern: /\bsandbox\s*:\s*false\b/, reason: "sandbox: false is forbidden" },
  { pattern: /\bwebSecurity\s*:\s*false\b/, reason: "webSecurity: false is forbidden" },
  {
    pattern: /\ballowRunningInsecureContent\s*:\s*true\b/,
    reason: "allowRunningInsecureContent: true is forbidden",
  },
  { pattern: /\bwebviewTag\s*:\s*true\b/, reason: "webviewTag: true is forbidden" },
  { pattern: /unsafe-eval/i, reason: "unsafe-eval CSP directive is forbidden" },
  {
    pattern: /(?:logger|console|stdout|stderr)\.[a-z]+\([^)]*(?:#token|\bbearerToken\b|\bsessionToken\b|FRAGUA_API_TOKEN|Bearer\s+\$)/i,
    reason: "raw bearer token logging is forbidden",
  },
];

function collectFiles(dir, extensions) {
  const results = [];
  for (const entry of readdirSync(dir)) {
    const fullPath = join(dir, entry);
    const info = statSync(fullPath);
    if (info.isDirectory()) {
      results.push(...collectFiles(fullPath, extensions));
    } else if (extensions.has(extname(fullPath))) {
      results.push(fullPath);
    }
  }
  return results.sort();
}

const errors = [];
let checkedCodeCount = 0;

for (const dirName of CODE_DIRS) {
  const absDir = join(ROOT, dirName);
  for (const filePath of collectFiles(absDir, new Set([".ts", ".js", ".cjs"]))) {
    checkedCodeCount += 1;
    const rel = relative(ROOT, filePath);
    const content = readFileSync(filePath, "utf8");

    if (!content.endsWith("\n")) {
      errors.push(`${rel}: missing trailing newline`);
    }

    const lines = content.split("\n");
    for (let idx = 0; idx < lines.length; idx += 1) {
      const line = lines[idx];
      if (/[ \t]+$/.test(line)) {
        errors.push(`${rel}:${idx + 1}: trailing whitespace`);
      }
      if (dirName === "src" && /\bconsole\.(log|warn|error|debug|info)\b/.test(line)) {
        errors.push(`${rel}:${idx + 1}: avoid console.* in src modules`);
      }
      if (dirName === "src" && extname(filePath) === ".ts" && /:\s*any\b/.test(line)) {
        errors.push(`${rel}:${idx + 1}: explicit 'any' type is forbidden`);
      }
      if (extname(filePath) === ".ts" && /^\s*(export\s+)?(enum|namespace)\s+/.test(line)) {
        errors.push(`${rel}:${idx + 1}: non-erasable TypeScript syntax (enum/namespace) is forbidden`);
      }
      for (const pattern of FORBIDDEN_SECRET_PATTERNS) {
        if (pattern.test(line)) {
          errors.push(`${rel}:${idx + 1}: secret-like token pattern detected`);
        }
      }
      if (dirName === "src") {
        for (const rule of FORBIDDEN_SECURITY_PATTERNS) {
          if (rule.pattern.test(line)) {
            errors.push(`${rel}:${idx + 1}: ${rule.reason}`);
          }
        }
      }
    }

    const check = spawnSync(process.execPath, ["--check", filePath], {
      encoding: "utf8",
    });
    if (check.status !== 0) {
      const detail = (check.stderr || check.stdout || "syntax check failed").trim();
      errors.push(`${rel}: syntax check failed: ${detail}`);
    }
  }
}

// Renderer HTML/CSS/JS CSP compliance checks across all renderer assets (including panels/*).
const htmlPath = join(RENDERER_DIR, "index.html");
const rendererAssets = collectFiles(RENDERER_DIR, new Set([".html", ".css"]));
const rendererJsFiles = collectFiles(RENDERER_DIR, new Set([".js"]));

for (const assetPath of rendererAssets) {
  const rel = relative(ROOT, assetPath);
  const content = readFileSync(assetPath, "utf8");
  if (!content.endsWith("\n")) {
    errors.push(`${rel}: missing trailing newline`);
  }
  const lines = content.split("\n");
  for (let idx = 0; idx < lines.length; idx += 1) {
    if (/[ \t]+$/.test(lines[idx])) {
      errors.push(`${rel}:${idx + 1}: trailing whitespace`);
    }
    if (/https?:\/\//i.test(lines[idx])) {
      errors.push(`${rel}:${idx + 1}: external http(s) URL is forbidden in renderer assets`);
    }
    if (/unsafe-eval/i.test(lines[idx]) || /unsafe-inline/i.test(lines[idx])) {
      errors.push(`${rel}:${idx + 1}: unsafe CSP directive is forbidden`);
    }
  }
}

const htmlContent = readFileSync(htmlPath, "utf8");
if (!/connect-src\s+'none'/.test(htmlContent)) {
  errors.push("src/renderer/index.html: missing connect-src 'none' in CSP meta tag");
}
if (/\son[a-z]+\s*=/i.test(htmlContent)) {
  errors.push("src/renderer/index.html: inline event handlers are forbidden");
}
for (const match of htmlContent.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi)) {
  const attrs = match[1] ?? "";
  const body = (match[2] ?? "").trim();
  if (body !== "") {
    errors.push("src/renderer/index.html: inline <script> body is forbidden");
  }
  if (!/\bsrc="\.\/[^"]+\.js"/.test(attrs)) {
    errors.push("src/renderer/index.html: <script> must reference a local relative .js file");
  }
}

for (const jsFile of rendererJsFiles) {
  const rel = relative(ROOT, jsFile);
  const rendererJs = readFileSync(jsFile, "utf8");
  if (/\.innerHTML\b|\.outerHTML\b|\binsertAdjacentHTML\b/.test(rendererJs)) {
    errors.push(`${rel}: innerHTML/outerHTML/insertAdjacentHTML is forbidden (use DOM APIs + textContent)`);
  }
  if (/\beval\s*\(|\bnew\s+Function\b/.test(rendererJs)) {
    errors.push(`${rel}: dynamic code evaluation is forbidden`);
  }
  if (/https?:\/\//i.test(rendererJs)) {
    errors.push(`${rel}: external http(s) URL is forbidden in renderer JS`);
  }
}

if (errors.length > 0) {
  for (const err of errors) {
    process.stderr.write(`LINT ERROR: ${err}\n`);
  }
  process.exit(1);
}

process.stdout.write(
  `lint ok: checked ${checkedCodeCount} TS/JS files and renderer CSP assets in apps/desktop\n`,
);
