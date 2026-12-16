import type { PkgMirrorPlan, PkgSourcesSnapshot } from "../../types/backplane";

/**
 * Detect which mirror preset and protocol is currently active in the snapshot.
 */
export function detectActiveMirrorBaseline(snap: PkgSourcesSnapshot): {
  presetId: string;
  protocol: "https" | "http";
} {
  const presets = snap.presets ?? [];
  const activeHosts = (snap.active_mirrors ?? [])
    .map((raw) => raw.trim().split(/\s+/)[0]?.toLowerCase() ?? "")
    .filter(Boolean);

  let matchedId = "";
  if (activeHosts.length > 0) {
    const uniqueHosts = Array.from(new Set(activeHosts));
    // Match preset when active hosts align cleanly with one curated preset host.
    for (const p of presets) {
      const pHost = p.host.toLowerCase();
      if (uniqueHosts.every((h) => h === pHost)) {
        matchedId = p.id;
        break;
      }
    }
    if (!matchedId) {
      const hit = presets.find((p) => uniqueHosts.includes(p.host.toLowerCase()));
      if (hit && uniqueHosts.length <= 2) {
        matchedId = hit.id;
      }
    }
  }

  let hasHTTP = false;
  let hasHTTPS = false;
  for (const f of snap.files ?? []) {
    for (const e of f.entries ?? []) {
      if (!e.enabled) continue;
      for (const u of e.uris ?? []) {
        const low = u.trim().toLowerCase();
        if (low.startsWith("http://")) hasHTTP = true;
        if (low.startsWith("https://")) hasHTTPS = true;
      }
    }
  }
  const protocol: "https" | "http" = hasHTTP && !hasHTTPS ? "http" : "https";
  return { presetId: matchedId, protocol };
}

/**
 * Determine whether any pending mirror change exists that would require
 * showing the apply buttons.
 */
export function computeHasPendingMirrorChange(params: {
  selectedPreset: string;
  baselinePreset: string;
  customBaseUrl: string;
  protocol: "https" | "http";
  baselineProtocol: "https" | "http";
  supportsProtocol: boolean;
  supportsSecurityOpt: boolean;
  includeSecurity: boolean;
  baselineIncludeSecurity: boolean;
  supportsDebSrc: boolean;
  includeDebSrc: boolean;
  baselineIncludeDebSrc: boolean;
  supportsEnterprise: boolean;
  disableEnterprise: boolean;
  baselineDisableEnterprise: boolean;
  supportsTemplate: boolean;
  switchMode: "rewrite" | "template";
  previewPlan: PkgMirrorPlan | null;
}): boolean {
  if (params.previewPlan) {
    return (params.previewPlan.changes ?? []).some((c) => c.changed);
  }
  if (!params.selectedPreset) {
    return false;
  }
  if (params.selectedPreset === "custom") {
    return params.customBaseUrl.trim().length > 0;
  }
  return (
    params.selectedPreset !== params.baselinePreset ||
    (params.supportsProtocol && params.protocol !== params.baselineProtocol) ||
    (params.supportsSecurityOpt && params.includeSecurity !== params.baselineIncludeSecurity) ||
    (params.supportsDebSrc && params.includeDebSrc !== params.baselineIncludeDebSrc) ||
    (params.supportsEnterprise && params.disableEnterprise !== params.baselineDisableEnterprise) ||
    (params.supportsTemplate && params.switchMode !== "rewrite")
  );
}