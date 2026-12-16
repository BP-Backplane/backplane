import { describe, expect, it } from "vitest";
import { formatBadgeInfo, formatManagerBadge, mirrorSwitcherHint } from "./formatters";

describe("formatManagerBadge", () => {
  it("maps known managers to display badges case-insensitively", () => {
    expect(formatManagerBadge("apt")).toBe("APT");
    expect(formatManagerBadge("DNF")).toBe("DNF / YUM");
    expect(formatManagerBadge("yum")).toBe("DNF / YUM");
    expect(formatManagerBadge("pacman")).toBe("Pacman");
    expect(formatManagerBadge("apk")).toBe("APK");
    expect(formatManagerBadge("zypper")).toBe("Zypper");
    expect(formatManagerBadge("brew")).toBe("Homebrew");
  });

  it("falls back to uppercased input or PKG", () => {
    expect(formatManagerBadge("swupd")).toBe("SWUPD");
    expect(formatManagerBadge("")).toBe("PKG");
  });
});

describe("formatBadgeInfo", () => {
  it("labels deb822 sources and list formats", () => {
    expect(formatBadgeInfo("sources").label).toBe("DEB822");
    expect(formatBadgeInfo("deb822").label).toBe("DEB822");
    expect(formatBadgeInfo("list").label).toBe("LIST");
  });

  it("labels repo/ini, mirrorlist, apk and env formats", () => {
    expect(formatBadgeInfo("repo").label).toBe("INI/.repo");
    expect(formatBadgeInfo("ini").label).toBe("INI/.repo");
    expect(formatBadgeInfo("mirrorlist").label).toBe("MIRRORLIST");
    expect(formatBadgeInfo("apk").label).toBe("APK");
    expect(formatBadgeInfo("repositories").label).toBe("APK");
    expect(formatBadgeInfo("env").label).toBe("BREW.ENV");
  });

  it("falls back to uppercased format or TEXT", () => {
    expect(formatBadgeInfo("confmod").label).toBe("CONFMOD");
    expect(formatBadgeInfo("").label).toBe("TEXT");
    expect(formatBadgeInfo("").className).toBe("bg-zinc-800 text-zinc-400");
  });
});

describe("mirrorSwitcherHint", () => {
  it("returns a per-manager hint mentioning the concrete config path", () => {
    expect(mirrorSwitcherHint("apt")).toContain("DEB822");
    expect(mirrorSwitcherHint("dnf")).toContain(".repo");
    expect(mirrorSwitcherHint("pacman")).toContain("/etc/pacman.d/mirrorlist");
    expect(mirrorSwitcherHint("apk")).toContain("/etc/apk/repositories");
    expect(mirrorSwitcherHint("zypper")).toContain("/etc/zypp/repos.d");
    expect(mirrorSwitcherHint("brew")).toContain("brew.env");
  });

  it("returns the generic hint for unknown managers", () => {
    expect(mirrorSwitcherHint("portage")).toContain("自动识别仓库配置格式");
  });
});