import type { FileEntry } from "../types/backplane";

export type FileSortKey = "name" | "size" | "mode" | "owner" | "mtime";
export type FileSortDir = "asc" | "desc";

export function sortFileEntries(
  entries: FileEntry[],
  sortKey: FileSortKey,
  sortDir: FileSortDir
): FileEntry[] {
  const factor = sortDir === "asc" ? 1 : -1;
  return [...entries].sort((a, b) => {
    let cmp = 0;
    switch (sortKey) {
      case "name":
        if (a.is_dir !== b.is_dir) {
          return a.is_dir ? -1 : 1;
        }
        cmp = a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" });
        return cmp * factor;

      case "size":
        if (a.is_dir !== b.is_dir) {
          return a.is_dir ? -1 : 1;
        }
        cmp = a.size - b.size;
        break;

      case "mode":
        cmp = (a.mode_octal || a.win_attrs || a.mode || "").localeCompare(
          b.mode_octal || b.win_attrs || b.mode || ""
        );
        break;

      case "owner": {
        const oa = `${a.owner || ""}:${a.group || ""}`;
        const ob = `${b.owner || ""}:${b.group || ""}`;
        cmp = oa.localeCompare(ob, undefined, { numeric: true, sensitivity: "base" });
        break;
      }

      case "mtime":
        cmp = (a.mod_time_unix || 0) - (b.mod_time_unix || 0);
        break;
    }

    if (cmp !== 0) {
      return cmp * factor;
    }
    if (a.is_dir !== b.is_dir) {
      return a.is_dir ? -1 : 1;
    }
    return a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" });
  });
}
