import { describe, expect, it } from "vitest";
import {
  lintSystemdUnit,
  parseSystemdUnitText,
  removeDirectiveAtLine,
  upsertDirective,
} from "./systemdSchema";

describe("systemdSchema", () => {
  it("parses and upserts single and multi-value directives cleanly", () => {
    const src = `[Unit]
Description=Demo

[Service]
ExecStart=/usr/bin/app
Restart=no
`;
    const parsed = parseSystemdUnitText(src);
    expect(parsed).toHaveLength(3);
    expect(parsed[1].section).toBe("Service");
    expect(parsed[1].key).toBe("ExecStart");

    const updated = upsertDirective(src, "Service", "Restart", "always", false);
    expect(updated.text).toContain("Restart=always");
    expect(updated.text).not.toContain("Restart=no");

    const addedSection = upsertDirective(updated.text, "Install", "WantedBy", "multi-user.target", false);
    expect(addedSection.text).toContain("[Install]\nWantedBy=multi-user.target");

    const envAdded = upsertDirective(addedSection.text, "Service", "Environment", "FOO=bar", true);
    expect(envAdded.text).toContain("Environment=FOO=bar");

    const removed = removeDirectiveAtLine(envAdded.text, envAdded.line);
    expect(removed).not.toContain("Environment=FOO=bar");
  });

  it("detects syntax, section mismatch, invalid enum, and relative path errors", () => {
    const bad = `[Unit]
Restart=invalid_mode

[Service]
ExecStart=relative/bin
PrivateTmp=maybe
`;
    const diags = lintSystemdUnit(bad, "direct");
    const msgs = diags.map((d) => d.message).join("\n");
    expect(msgs).toContain("属于 [Service] 区块");
    expect(msgs).toContain("不是有效选项");
    expect(msgs).toContain("绝对路径");
    expect(msgs).toContain("布尔值");
  });

  it("keeps schema hints non-blocking for valid-but-uncommon configs", () => {
    const src = `[Service]
Type=notify-reload
KillSignal=SIGUSR2
WorkingDirectory=~
ExecStart=myapp --serve
`;
    const diags = lintSystemdUnit(src, "direct");
    expect(diags.filter((d) => d.severity === "error")).toHaveLength(0);

    const oneshotStopOnly = `[Service]
Type=oneshot
RemainAfterExit=yes
ExecStop=/usr/bin/cleanup
`;
    expect(lintSystemdUnit(oneshotStopOnly, "direct").filter((d) => d.severity === "error")).toHaveLength(0);

    const broken = `ExecStart=/bin/x
[Service
`;
    expect(lintSystemdUnit(broken, "direct").filter((d) => d.severity === "error").length).toBeGreaterThan(0);
  });
});
