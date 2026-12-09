import { describe, expect, it } from "vitest";
import { detectLanguageFromPath } from "./fileLanguage";

describe("detectLanguageFromPath", () => {
  it("detects common config and Linux ops files", () => {
    expect(detectLanguageFromPath("/etc/systemd/system/backplaned.service")).toBe("ini");
    expect(detectLanguageFromPath("/etc/apt/sources.list.d/debian.sources")).toBe("ini");
    expect(detectLanguageFromPath("/etc/nginx/sites-enabled/default")).toBe("nginx");
    expect(detectLanguageFromPath("/app/docker-compose.yml")).toBe("yaml");
    expect(detectLanguageFromPath("/var/lib/backplane/master/state.json")).toBe("json");
    expect(detectLanguageFromPath("/data/Cargo.toml")).toBe("toml");
    expect(detectLanguageFromPath("/app/Dockerfile")).toBe("dockerfile");
  });

  it("detects code and shebang scripts", () => {
    expect(detectLanguageFromPath("/data/train_lora.py")).toBe("python");
    expect(detectLanguageFromPath("/src/main.go")).toBe("go");
    expect(detectLanguageFromPath("/web/App.tsx")).toBe("typescript");
    expect(detectLanguageFromPath("/scripts/run", "#!/usr/bin/env bash\necho ok")).toBe("shell");
    expect(detectLanguageFromPath("/usr/local/bin/check", "#!/usr/bin/env python3\nprint(1)")).toBe("python");
    expect(detectLanguageFromPath("/etc/pve/lxc/105.conf", "arch: amd64\n")).toBe("ini");
  });
});
