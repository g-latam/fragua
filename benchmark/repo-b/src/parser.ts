export const REPO_B_ISOLATION_SENTINEL = "SYNTHETIC_REPO_B_SENTINEL";

export interface ManifestDocument {
  readonly sections: Record<string, Record<string, string>>;
}

const SECTION_HEADER_PATTERN = /^\[([a-zA-Z0-9._-]+)\]$/;
const KEY_PATTERN = /^[a-zA-Z0-9._-]+$/;

export function parseManifest(input: string): ManifestDocument {
  const sections: Record<string, Record<string, string>> = {};
  let currentSection = "default";

  const lines = input.replace(/\r\n/g, "\n").split("\n");
  for (let i = 0; i < lines.length; i += 1) {
    const rawLine = lines[i] ?? "";
    const trimmed = rawLine.trim();
    if (trimmed.length === 0 || trimmed.startsWith("#") || trimmed.startsWith(";")) {
      continue;
    }

    const sectionMatch = SECTION_HEADER_PATTERN.exec(trimmed);
    if (sectionMatch) {
      const sectionName = sectionMatch[1];
      if (!sectionName) {
        throw new Error(`Invalid section header on line ${i + 1}`);
      }
      currentSection = sectionName;
      if (!sections[currentSection]) {
        sections[currentSection] = {};
      }
      continue;
    }

    const eqIndex = trimmed.indexOf("=");
    if (eqIndex <= 0) {
      throw new Error(`Malformed manifest line ${i + 1}: ${trimmed}`);
    }

    const key = trimmed.slice(0, eqIndex).trim();
    const value = trimmed.slice(eqIndex + 1).trim();

    if (!KEY_PATTERN.test(key)) {
      throw new Error(`Invalid manifest key on line ${i + 1}: ${key}`);
    }

    let target = sections[currentSection];
    if (!target) {
      target = {};
      sections[currentSection] = target;
    }

    if (Object.hasOwn(target, key)) {
      throw new Error(
        `Duplicate key "${key}" in section "[${currentSection}]" on line ${i + 1}`,
      );
    }

    target[key] = value;
  }

  return { sections };
}

export function serializeManifest(doc: ManifestDocument): string {
  const sectionNames = Object.keys(doc.sections).sort();
  const blocks: string[] = [];

  for (const sectionName of sectionNames) {
    const entries = doc.sections[sectionName] ?? {};
    const keys = Object.keys(entries).sort();
    const lines = [`[${sectionName}]`];
    for (const key of keys) {
      lines.push(`${key} = ${entries[key] ?? ""}`);
    }
    blocks.push(lines.join("\n"));
  }

  return blocks.length > 0 ? `${blocks.join("\n\n")}\n` : "";
}
