import { describe, expect, it } from "vitest";
import type { PkgSourceFile } from "../../types/backplane";
import {
  buildDefaultDropInTemplate,
  findDropInCollision,
  resolveDropInDir,
  resolveNewDropInPath,
} from "./dropIn";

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

describe("resolveNewDropInPath", () => {
  it("appends the format extension when the name lacks one", () => {
    expect(resolveNewDropInPath("apt", [], "custom", "repo", ["repo", "list"])).toBe(
      "/etc/apt/sources.list.d/custom.repo"
    );
  });

  it("keeps the name as-is when it already ends with an allowed extension", () => {
    expect(resolveNewDropInPath("apt", [], "custom.list", "repo", ["repo", "list"])).toBe(
      "/etc/apt/sources.list.d/custom.list"
    );
  });

  it("trims whitespace around the name", () => {
    expect(resolveNewDropInPath("apt", [], "  custom  ", "repo", ["repo"])).toBe(
      "/etc/apt/sources.list.d/custom.repo"
    );
  });

  it("returns an empty string for a blank name", () => {
    expect(resolveNewDropInPath("apt", [], "   ", "repo", ["repo"])).toBe("");
  });

  it("places the file in the existing drop-in directory", () => {
    const files = [file("/etc/yum.repos.d/epel.repo", false)];
    expect(resolveNewDropInPath("dnf", files, "custom", "repo", ["repo"])).toBe(
      "/etc/yum.repos.d/custom.repo"
    );
  });
});

describe("findDropInCollision", () => {
  it("detects an exact path collision with an existing file", () => {
    const files = [file("/etc/apt/sources.list.d/custom.list", false)];
    expect(findDropInCollision("/etc/apt/sources.list.d/custom.list", files)?.path).toBe(
      "/etc/apt/sources.list.d/custom.list"
    );
  });

  it("detects collisions on the main source file too", () => {
    const files = [file("/etc/apt/sources.list", true)];
    expect(findDropInCollision("/etc/apt/sources.list", files)?.is_main).toBe(true);
  });

  it("tolerates repeated and trailing slashes when comparing paths", () => {
    const files = [file("/etc/apt/sources.list.d/custom.list", false)];
    expect(findDropInCollision("/etc/apt/sources.list.d//custom.list/", files)).not.toBeNull();
    expect(findDropInCollision("/etc/apt/sources.list.d/custom.list", files)).not.toBeNull();
  });

  it("returns null when the destination path is free", () => {
    const files = [file("/etc/apt/sources.list.d/custom.list", false)];
    expect(findDropInCollision("/etc/apt/sources.list.d/other.list", files)).toBeNull();
    expect(findDropInCollision("/etc/apt/sources.list.d/custom.list", [])).toBeNull();
  });

  it("does not treat same-name files in other directories as collisions", () => {
    const files = [file("/etc/apt/sources.list.d/custom.list", false)];
    expect(findDropInCollision("/etc/yum.repos.d/custom.list", files)).toBeNull();
  });
});