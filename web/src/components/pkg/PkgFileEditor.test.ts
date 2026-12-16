import { describe, expect, it } from "vitest";
import type { PkgSourceFile } from "../../types/backplane";
import { fileHasSectionOrName } from "./PkgFileEditor";

function file(overrides: Partial<PkgSourceFile> = {}): PkgSourceFile {
  return {
    path: "/etc/apt/sources.list",
    name: "sources.list",
    format: "list",
    is_main: true,
    exists: true,
    can_delete: false,
    content: "",
    entries: [],
    ...overrides,
  };
}

describe("fileHasSectionOrName", () => {
  it("is false for a null file", () => {
    expect(fileHasSectionOrName(null)).toBe(false);
  });

  it("is true for repo/ini formats regardless of entries", () => {
    expect(fileHasSectionOrName(file({ format: "repo" }))).toBe(true);
    expect(fileHasSectionOrName(file({ format: "ini" }))).toBe(true);
  });

  it("is true when any entry carries a section or name", () => {
    expect(
      fileHasSectionOrName({
        ...file(),
        entries: [
          { line: 1, format: "list", enabled: true, types: [], uris: [], suites: [] },
          { line: 2, format: "list", enabled: true, types: [], uris: [], suites: [], section: "main" },
        ],
      })
    ).toBe(true);
    expect(
      fileHasSectionOrName({
        ...file(),
        entries: [
          { line: 1, format: "list", enabled: true, types: [], uris: [], suites: [], name: "Official" },
        ],
      })
    ).toBe(true);
  });

  it("is false for plain list entries without section/name", () => {
    expect(
      fileHasSectionOrName({
        ...file(),
        entries: [{ line: 1, format: "list", enabled: true, types: [], uris: [], suites: [] }],
      })
    ).toBe(false);
  });
});