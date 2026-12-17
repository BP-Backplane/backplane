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
 * Resolve the full destination path for a new drop-in file: trims the name,
 * appends the chosen extension when the name does not already end with one of
 * the allowed formats, and joins it with the drop-in directory.
 * Returns an empty string when the trimmed name is empty.
 */
export function resolveNewDropInPath(
  manager: string,
  files: PkgSourceFile[],
  rawName: string,
  format: string,
  allowedFormats: string[]
): string {
  const name = rawName.trim();
  if (!name) return "";
  const hasKnownExt = allowedFormats.some((fmt) => name.endsWith(`.${fmt}`));
  return `${resolveDropInDir(manager, files)}/${hasKnownExt ? name : `${name}.${format}`}`;
}

/** Normalize a path for collision comparison: collapse repeated slashes and drop trailing ones. */
function normalizePathForCompare(path: string): string {
  const collapsed = path.replace(/\/{2,}/g, "/");
  return collapsed.length > 1 ? collapsed.replace(/\/+$/, "") : collapsed;
}

/**
 * Find the existing source file that a new drop-in at targetPath would
 * silently overwrite, or null when the destination path is free. Comparison
 * tolerates repeated/trailing slashes so path spelling differences do not
 * hide a real collision.
 */
export function findDropInCollision(
  targetPath: string,
  files: PkgSourceFile[]
): PkgSourceFile | null {
  const target = normalizePathForCompare(targetPath);
  return files.find((f) => normalizePathForCompare(f.path) === target) ?? null;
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