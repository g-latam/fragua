import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import {
  REPO_B_ISOLATION_SENTINEL,
  parseManifest,
  serializeManifest,
  type ManifestDocument,
} from "../src/parser.ts";

describe("manifest parser baseline (repo-b)", () => {
  it("parses sections, comments, and key-value pairs", () => {
    const raw = [
      "# SYNTHETIC_FIXTURE_ONLY header comment",
      "[app]",
      "name = fragua-synth-b",
      "mode = offline",
      "",
      "[flags]",
      "strict = true",
    ].join("\n");

    const doc: ManifestDocument = parseManifest(raw);
    assert.deepEqual(doc.sections, {
      app: {
        name: "fragua-synth-b",
        mode: "offline",
      },
      flags: {
        strict: "true",
      },
    });
  });

  it("reads the synthetic fixture manifest containing the isolation sentinel", () => {
    const fixturePath = resolve(import.meta.dirname, "../fixtures/sample.manifest");
    const raw = readFileSync(fixturePath, "utf8");
    const doc = parseManifest(raw);

    assert.equal(doc.sections.service?.environment, "SYNTHETIC_FIXTURE_ONLY");
    assert.equal(
      doc.sections.service?.isolation_sentinel,
      REPO_B_ISOLATION_SENTINEL,
    );
    assert.equal(REPO_B_ISOLATION_SENTINEL, "SYNTHETIC_REPO_B_SENTINEL");
  });

  it("serializes a manifest deterministically with sorted sections and keys", () => {
    const doc: ManifestDocument = {
      sections: {
        zeta: { b: "2", a: "1" },
        alpha: { marker: "SYNTHETIC_FIXTURE_ONLY" },
      },
    };

    const out = serializeManifest(doc);
    assert.equal(
      out,
      "[alpha]\nmarker = SYNTHETIC_FIXTURE_ONLY\n\n[zeta]\na = 1\nb = 2\n",
    );
  });

  it("rejects malformed lines without '=' delimiter", () => {
    assert.throws(
      () => parseManifest("[app]\ninvalid_line_without_equals\n"),
      /Malformed manifest line/,
    );
  });

  it("rejects duplicate keys within the same section", () => {
    assert.throws(
      () => parseManifest("[app]\nkey = one\nkey = two\n"),
      /Duplicate key/,
    );
  });
});
