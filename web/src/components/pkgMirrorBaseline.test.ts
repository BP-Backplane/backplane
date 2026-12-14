import { describe, expect, it } from "vitest";
import type { PkgSourcesSnapshot } from "../types/backplane";
import { computeHasPendingMirrorChange, detectActiveMirrorBaseline } from "./NodePkgSourcesView";

function brewSnapshot(activeMirrors: string[]): PkgSourcesSnapshot {
  return {
    manager: "brew",
    manager_label: "Homebrew",
    update_cmd: "brew update",
    available_managers: ["brew"],
    supported: true,
    os: { id: "macos", arch: "arm64", pretty_name: "macOS 26.6.2" },
    files: [
      {
        path: "/opt/homebrew/etc/homebrew/brew.env",
        name: "brew.env",
        format: "env",
        is_main: true,
        exists: true,
        can_delete: false,
        content: "",
        entries: [],
      },
    ],
    active_mirrors: activeMirrors,
    presets: [
      { id: "tuna", name: "清华大学 TUNA", host: "mirrors.tuna.tsinghua.edu.cn", description: "", supports_tls: true },
      { id: "official", name: "官方默认源", host: "formulae.brew.sh", description: "", supports_tls: true },
    ],
    capabilities: {
      can_create_file: false,
      can_delete_file: false,
      supports_security_opt: false,
      supports_deb_src: false,
      supports_enterprise: false,
      supports_template: false,
      supports_protocol: true,
    },
  };
}

describe("NodePkgSourcesView mirror change detection", () => {
  it("matches official baseline when brew.env is absent and hides apply buttons", () => {
    const baseline = detectActiveMirrorBaseline(brewSnapshot(["formulae.brew.sh (官方默认)"]));
    expect(baseline.presetId).toBe("official");
    expect(baseline.protocol).toBe("https");

    expect(
      computeHasPendingMirrorChange({
        selectedPreset: baseline.presetId,
        baselinePreset: baseline.presetId,
        customBaseUrl: "",
        protocol: baseline.protocol,
        baselineProtocol: baseline.protocol,
        supportsProtocol: true,
        supportsSecurityOpt: false,
        includeSecurity: true,
        baselineIncludeSecurity: true,
        supportsDebSrc: false,
        includeDebSrc: false,
        baselineIncludeDebSrc: false,
        supportsEnterprise: false,
        disableEnterprise: true,
        baselineDisableEnterprise: true,
        supportsTemplate: false,
        switchMode: "rewrite",
        previewPlan: null,
      })
    ).toBe(false);
  });

  it("shows apply buttons only when user selects a different preset or preview reports changes", () => {
    expect(
      computeHasPendingMirrorChange({
        selectedPreset: "tuna",
        baselinePreset: "official",
        customBaseUrl: "",
        protocol: "https",
        baselineProtocol: "https",
        supportsProtocol: true,
        supportsSecurityOpt: false,
        includeSecurity: true,
        baselineIncludeSecurity: true,
        supportsDebSrc: false,
        includeDebSrc: false,
        baselineIncludeDebSrc: false,
        supportsEnterprise: false,
        disableEnterprise: true,
        baselineDisableEnterprise: true,
        supportsTemplate: false,
        switchMode: "rewrite",
        previewPlan: null,
      })
    ).toBe(true);

    // If preview confirms no file actually changes, apply buttons stay hidden.
    expect(
      computeHasPendingMirrorChange({
        selectedPreset: "tuna",
        baselinePreset: "official",
        customBaseUrl: "",
        protocol: "https",
        baselineProtocol: "https",
        supportsProtocol: true,
        supportsSecurityOpt: false,
        includeSecurity: true,
        baselineIncludeSecurity: true,
        supportsDebSrc: false,
        includeDebSrc: false,
        baselineIncludeDebSrc: false,
        supportsEnterprise: false,
        disableEnterprise: true,
        baselineDisableEnterprise: true,
        supportsTemplate: false,
        switchMode: "rewrite",
        previewPlan: {
          changes: [{ path: "/opt/homebrew/etc/homebrew/brew.env", action: "unchanged", before_content: "", after_content: "", changed: false }],
        },
      })
    ).toBe(false);
  });
});
