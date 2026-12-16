import { describe, expect, it } from "vitest";
import type { PkgSourceFile } from "../../types/backplane";
import { buildDefaultDropInTemplate, resolveDropInDir } from "./dropIn";

function file(path: string, isMain: boolean): PkgSourceFile {
  return {
    path,
    name: path.split("/").pop() ?? path,
    format: "list",
    is_main: isMain,
    exists: true,
    can_delete: false,
    content: "",
    entries: [],
  };
}

describe("resolveDropInDir", () => {
  it("prefers the directory of an existing non-main drop-in file", () => {
    const files = [
      file("/etc/apt/sources.list", true),
      file("/etc/apt/sources.list.d/custom.list", false),
    ];
    expect(resolveDropInDir("apt", files)).toBe("/etc/apt/sources.list.d");
  });

  it("falls back to manager-specific defaults", () => {
    expect(resolveDropInDir("apt", [])).toBe("/etc/apt/sources.list.d");
    expect(resolveDropInDir("DNF", [])).toBe("/etc/yum.repos.d");
    expect(resolveDropInDir("yum", [])).toBe("/etc/yum.repos.d");
    expect(resolveDropInDir("zypper", [])).toBe("/etc/zypp/repos.d");
    expect(resolveDropInDir("apk", [])).toBe("/etc/apt/sources.list.d");
  });

  it("ignores main files and paths without a directory segment", () => {
    const files = [file("/etc/apt/sources.list", true), file("weird", false)];
    expect(resolveDropInDir("apt", files)).toBe("/etc/apt/sources.list.d");
  });
});

describe("buildDefaultDropInTemplate", () => {
  it("builds a deb822 template with the given suite", () => {
    const tpl = buildDefaultDropInTemplate("sources", "noble");
    expect(tpl).toContain("Types: deb");
    expect(tpl).toContain("Suites: noble");
    expect(tpl).toContain("Components: main");
  });

  it("aliases deb822 to the sources template", () => {
    expect(buildDefaultDropInTemplate("DEB822", "bookworm")).toBe(
      buildDefaultDropInTemplate("sources", "bookworm")
    );
  });

  it("builds a one-line list template defaulting the suite to stable", () => {
    expect(buildDefaultDropInTemplate("list")).toBe("deb https://example.com/debian/ stable main\n");
  });

  it("builds a repo ini template", () => {
    const tpl = buildDefaultDropInTemplate("repo");
    expect(tpl).toContain("[custom-repo]");
    expect(tpl).toContain("enabled=1");
  });

  it("returns empty string for unknown formats", () => {
    expect(buildDefaultDropInTemplate("env")).toBe("");
  });
});