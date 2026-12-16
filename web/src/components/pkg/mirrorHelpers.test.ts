import { describe, expect, it } from "vitest";
import type { PkgSourcesSnapshot } from "../../types/backplane";
import { computeHasPendingMirrorChange, detectActiveMirrorBaseline } from "./mirrorHelpers";

function snapshot(overrides: Partial<PkgSourcesSnapshot> = {}): PkgSourcesSnapshot {
  return {
    manager: "apt",
    manager_label: "APT",
    update_cmd: "apt update",
    available_managers: ["apt"],
    supported: true,
    os: { id: "debian", arch: "amd64" },
    files: [],
    active_mirrors: [],
    presets: [
      { id: "tuna", name: "TUNA", host: "mirrors.tuna.tsinghua.edu.cn", description: "", supports_tls: true },
      { id: "aliyun", name: "Aliyun", host: "mirrors.aliyun.com", description: "", supports_tls: true },
    ],
    capabilities: {
      can_create_file: true,
      can_delete_file: true,
      supports_security_opt: true,
      supports_deb_src: true,
      supports_enterprise: true,
      supports_template: true,
      supports_protocol: true,
    },
    ...overrides,
  };
}

const baseParams = {
  selectedPreset: "tuna",
  baselinePreset: "tuna",
  customBaseUrl: "",
  protocol: "https" as const,
  baselineProtocol: "https" as const,
  supportsProtocol: true,
  supportsSecurityOpt: true,
  includeSecurity: true,
  baselineIncludeSecurity: true,
  supportsDebSrc: true,
  includeDebSrc: false,
  baselineIncludeDebSrc: false,
  supportsEnterprise: true,
  disableEnterprise: true,
  baselineDisableEnterprise: true,
  supportsTemplate: true,
  switchMode: "rewrite" as const,
  previewPlan: null,
};

describe("detectActiveMirrorBaseline", () => {
  it("returns empty preset and https when nothing matches", () => {
    const baseline = detectActiveMirrorBaseline(snapshot());
    expect(baseline).toEqual({ presetId: "", protocol: "https" });
  });

  it("matches a preset whose host is the only active host, ignoring annotations", () => {
    const baseline = detectActiveMirrorBaseline(
      snapshot({ active_mirrors: ["mirrors.tuna.tsinghua.edu.cn (校园网)"] })
    );
    expect(baseline.presetId).toBe("tuna");
  });

  it("matches when all active hosts belong to one preset", () => {
    const baseline = detectActiveMirrorBaseline(
      snapshot({ active_mirrors: ["mirrors.tuna.tsinghua.edu.cn", "mirrors.tuna.tsinghua.edu.cn"] })
    );
    expect(baseline.presetId).toBe("tuna");
  });

  it("matches a preset among at most two active hosts, else no match", () => {
    const two = detectActiveMirrorBaseline(
      snapshot({ active_mirrors: ["mirrors.tuna.tsinghua.edu.cn", "deb.debian.org"] })
    );
    expect(two.presetId).toBe("tuna");

    const three = detectActiveMirrorBaseline(
      snapshot({
        active_mirrors: ["mirrors.tuna.tsinghua.edu.cn", "deb.debian.org", "security.debian.org"],
      })
    );
    expect(three.presetId).toBe("");
  });

  it("detects http-only protocol from enabled entries", () => {
    const snap = snapshot({
      files: [
        {
          path: "/etc/apt/sources.list",
          name: "sources.list",
          format: "list",
          is_main: true,
          exists: true,
          can_delete: false,
          content: "",
          entries: [
            {
              line: 1,
              format: "list",
              enabled: true,
              types: ["deb"],
              uris: ["http://mirrors.aliyun.com/debian/"],
              suites: ["stable"],
            },
          ],
        },
      ],
    });
    expect(detectActiveMirrorBaseline(snap).protocol).toBe("http");
  });

  it("ignores disabled entries and prefers https when mixed", () => {
    const entry = (enabled: boolean, uri: string) => ({
      line: 1,
      format: "list" as const,
      enabled,
      types: ["deb"],
      uris: [uri],
      suites: ["stable"],
    });
    const snap = snapshot({
      files: [
        {
          path: "/etc/apt/sources.list",
          name: "sources.list",
          format: "list",
          is_main: true,
          exists: true,
          can_delete: false,
          content: "",
          entries: [entry(false, "http://mirrors.aliyun.com/debian/"), entry(true, "https://deb.debian.org")],
        },
      ],
    });
    expect(detectActiveMirrorBaseline(snap).protocol).toBe("https");
  });
});

describe("computeHasPendingMirrorChange", () => {
  it("is false without a selected preset", () => {
    expect(computeHasPendingMirrorChange({ ...baseParams, selectedPreset: "" })).toBe(false);
  });

  it("is true when the selected preset differs from baseline", () => {
    expect(computeHasPendingMirrorChange({ ...baseParams, baselinePreset: "aliyun" })).toBe(true);
  });

  it("respects capability gates for protocol/security/deb-src/enterprise/template", () => {
    expect(
      computeHasPendingMirrorChange({ ...baseParams, protocol: "http", supportsProtocol: false })
    ).toBe(false);
    expect(computeHasPendingMirrorChange({ ...baseParams, protocol: "http" })).toBe(true);
    expect(
      computeHasPendingMirrorChange({ ...baseParams, includeSecurity: false, supportsSecurityOpt: false })
    ).toBe(false);
    expect(computeHasPendingMirrorChange({ ...baseParams, includeSecurity: false })).toBe(true);
    expect(
      computeHasPendingMirrorChange({ ...baseParams, includeDebSrc: true, supportsDebSrc: false })
    ).toBe(false);
    expect(computeHasPendingMirrorChange({ ...baseParams, includeDebSrc: true })).toBe(true);
    expect(
      computeHasPendingMirrorChange({ ...baseParams, disableEnterprise: false, supportsEnterprise: false })
    ).toBe(false);
    expect(computeHasPendingMirrorChange({ ...baseParams, disableEnterprise: false })).toBe(true);
    expect(
      computeHasPendingMirrorChange({ ...baseParams, switchMode: "template", supportsTemplate: false })
    ).toBe(false);
    expect(computeHasPendingMirrorChange({ ...baseParams, switchMode: "template" })).toBe(true);
  });

  it("treats custom preset as pending only when a base URL is entered", () => {
    expect(computeHasPendingMirrorChange({ ...baseParams, selectedPreset: "custom" })).toBe(false);
    expect(
      computeHasPendingMirrorChange({ ...baseParams, selectedPreset: "custom", customBaseUrl: "  " })
    ).toBe(false);
    expect(
      computeHasPendingMirrorChange({ ...baseParams, selectedPreset: "custom", customBaseUrl: "http://10.0.0.1:8081" })
    ).toBe(true);
  });

  it("prefers the preview plan when present", () => {
    expect(
      computeHasPendingMirrorChange({
        ...baseParams,
        selectedPreset: "",
        previewPlan: {
          changes: [{ path: "/x", action: "update", before_content: "a", after_content: "b", changed: true }],
        },
      })
    ).toBe(true);
    expect(
      computeHasPendingMirrorChange({
        ...baseParams,
        previewPlan: {
          changes: [{ path: "/x", action: "unchanged", before_content: "a", after_content: "a", changed: false }],
        },
      })
    ).toBe(false);
  });
});