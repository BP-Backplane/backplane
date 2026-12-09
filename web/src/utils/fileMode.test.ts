import { describe, expect, it } from "vitest";
import { formatOctalMode, formatSymbolicMode, parseOctalMode } from "./fileMode";

describe("fileMode helpers", () => {
  it("parses and formats standard and special octal permissions", () => {
    const m755 = parseOctalMode("0755");
    expect(formatOctalMode(m755)).toBe("0755");
    expect(formatSymbolicMode(m755, true)).toBe("drwxr-xr-x");

    const m600 = parseOctalMode("600");
    expect(formatOctalMode(m600)).toBe("0600");
    expect(formatSymbolicMode(m600, false)).toBe("-rw-------");

    const mSpecial = parseOctalMode("4755");
    expect(mSpecial.suid).toBe(true);
    expect(formatSymbolicMode(mSpecial, false)).toBe("-rwsr-xr-x");
    mSpecial.sticky = true;
    mSpecial.suid = false;
    expect(formatOctalMode(mSpecial)).toBe("1755");
    expect(formatSymbolicMode(mSpecial, true)).toBe("drwxr-xr-t");
  });
});
