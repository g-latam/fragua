import { copyFileSync, cpSync, mkdirSync } from "node:fs";
import { join, resolve } from "node:path";

const ROOT = resolve(import.meta.dirname, "..");

mkdirSync(join(ROOT, "dist", "preload"), { recursive: true });
copyFileSync(
  join(ROOT, "src", "preload", "preload.cjs"),
  join(ROOT, "dist", "preload", "index.cjs"),
);

mkdirSync(join(ROOT, "dist", "renderer"), { recursive: true });
cpSync(join(ROOT, "src", "renderer"), join(ROOT, "dist", "renderer"), {
  recursive: true,
});
