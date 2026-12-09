import { describe, expect, it } from "vitest";
import type { FileEntry } from "../types/backplane";
import { sortFileEntries } from "./fileSort";

const sampleEntries: FileEntry[] = [
  { name: "b.txt", path: "/b.txt", size: 200, mode: "-rw-r--r--", mode_octal: "0644", mod_time_unix: 100, is_dir: false, owner: "wentao", group: "staff" },
  { name: "dirA", path: "/dirA", size: 4096, mode: "drwxr-xr-x", mode_octal: "0755", mod_time_unix: 300, is_dir: true, owner: "root", group: "root" },
  { name: "a.txt", path: "/a.txt", size: 500, mode: "-rwx------", mode_octal: "0700", mod_time_unix: 200, is_dir: false, owner: "root", group: "root" },
];

describe("sortFileEntries", () => {
  it("keeps directories first when sorting by name and flips order", () => {
    const asc = sortFileEntries(sampleEntries, "name", "asc");
    expect(asc.map((e) => e.name)).toEqual(["dirA", "a.txt", "b.txt"]);

    const desc = sortFileEntries(sampleEntries, "name", "desc");
    expect(desc.map((e) => e.name)).toEqual(["dirA", "b.txt", "a.txt"]);
  });

  it("sorts by size, mode, owner and mtime", () => {
    expect(sortFileEntries(sampleEntries, "size", "desc").map((e) => e.name)).toEqual(["dirA", "a.txt", "b.txt"]);
    expect(sortFileEntries(sampleEntries, "size", "asc").map((e) => e.name)).toEqual(["dirA", "b.txt", "a.txt"]);
    expect(sortFileEntries(sampleEntries, "mtime", "desc").map((e) => e.name)).toEqual(["dirA", "a.txt", "b.txt"]);
    expect(sortFileEntries(sampleEntries, "mtime", "asc").map((e) => e.name)).toEqual(["b.txt", "a.txt", "dirA"]);
    expect(sortFileEntries(sampleEntries, "mode", "desc").map((e) => e.name)).toEqual(["dirA", "a.txt", "b.txt"]);
    expect(sortFileEntries(sampleEntries, "owner", "desc").map((e) => e.name)).toEqual(["b.txt", "dirA", "a.txt"]);
  });
});
