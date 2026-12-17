import { describe, expect, it } from "vitest";
import { isRootFilePath } from "./types";

describe("isRootFilePath（P1-06 根目录判定）", () => {
  it("Unix 根与空路径视为根，普通路径不是根", () => {
    expect(isRootFilePath("/")).toBe(true);
    expect(isRootFilePath("")).toBe(true);
    expect(isRootFilePath("/etc")).toBe(false);
    expect(isRootFilePath("/etc/passwd")).toBe(false);
    expect(isRootFilePath("/var/log")).toBe(false);
  });

  it("Windows 盘符/卷根视为根", () => {
    expect(isRootFilePath("\\")).toBe(true);
    expect(isRootFilePath("C:\\")).toBe(true);
    expect(isRootFilePath("c:")).toBe(true);
    expect(isRootFilePath("\\\\?\\C:\\")).toBe(true);
    expect(isRootFilePath("\\\\.\\D:\\")).toBe(true);
    expect(isRootFilePath("C:\\Users")).toBe(false);
    expect(isRootFilePath("D:\\data\\x.txt")).toBe(false);
  });
});