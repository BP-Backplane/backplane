import type { PkgSourceFile } from "../../types/backplane";

/**
 * Resolve the drop-in directory for new source files based on manager type
 * and existing file layout.
 */
export function resolveDropInDir(manager: string, files: PkgSourceFile[]): string {
  const dropIn = files.find((f) => !f.is_main && f.path.includes("/"));
  if (dropIn) {
    const idx = dropIn.path.lastIndexOf("/");
    if (idx > 0) return dropIn.path.slice(0, idx);
  }
  switch (manager.toLowerCase()) {
    case "apt":
      return "/etc/apt/sources.list.d";
    case "dnf":
    case "yum":
      return "/etc/yum.repos.d";
    case "zypper":
      return "/etc/zypp/repos.d";
    default:
      return "/etc/apt/sources.list.d";
  }
}

/**
 * Build a default drop-in file content template for a given format.
 */
export function buildDefaultDropInTemplate(format: string, codename?: string): string {
  const suite = codename || "stable";
  switch (format.toLowerCase()) {
    case "sources":
    case "deb822":
      return `Types: deb\nURIs: https://example.com/debian/\nSuites: ${suite}\nComponents: main\n`;
    case "list":
      return `deb https://example.com/debian/ ${suite} main\n`;
    case "repo":
    case "ini":
      return `[custom-repo]\nname=Custom Repository\nbaseurl=https://example.com/repo/$releasever/$basearch/\nenabled=1\ngpgcheck=0\n`;
    default:
      return "";
  }
}