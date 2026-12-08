import { describe, expect, it } from "vitest";
import type { ServiceUnit, ServicesSnapshot } from "../types/backplane";
import {
  availableControlOps,
  friendlyControlErrorMessage,
  isBackplaneCoreUnit,
  isPlatformUnsupported,
  isProtectedCoreUnit,
  isStartEnabled,
  launchdProtectionNotice,
  loadingHintText,
  logLevelBadgeTone,
  logSourceHint,
  matchesLogLevel,
  normalizeEventLogLevel,
  resolveCapabilities,
  resolveServiceManager,
  rowControlAccess,
  serviceDisplayTitle,
  serviceMatchesSearch,
  SERVICE_MANAGER_LABELS,
  startModeLabel,
  unsupportedBannerMessage,
} from "./serviceManager";

function unit(partial: Partial<ServiceUnit>): ServiceUnit {
  return {
    name: "demo.service",
    load_state: "loaded",
    active_state: "active",
    sub_state: "running",
    ...partial,
  };
}

function snap(partial: Partial<ServicesSnapshot>): ServicesSnapshot {
  return {
    services: [],
    processes: [],
    ports: [],
    interfaces: [],
    disks: [],
    ...partial,
  };
}

describe("resolveServiceManager", () => {
  it("falls back to systemd when service_manager is missing (old Linux agents)", () => {
    expect(resolveServiceManager(snap({}))).toBe("systemd");
    expect(resolveServiceManager(snap({ service_manager: undefined }))).toBe("systemd");
  });

  it("falls back to systemd for unknown manager strings", () => {
    expect(resolveServiceManager(snap({ service_manager: "runit" }))).toBe("systemd");
  });

  it("passes through the four known managers and unsupported", () => {
    for (const m of ["systemd", "openrc", "launchd", "scm", "unsupported"] as const) {
      expect(resolveServiceManager(snap({ service_manager: m }))).toBe(m);
    }
  });

  it("infers scm/launchd from hostOS before snapshot arrives", () => {
    expect(resolveServiceManager(null, "windows")).toBe("scm");
    expect(resolveServiceManager(null, "darwin")).toBe("launchd");
    expect(resolveServiceManager(null, "linux")).toBe("systemd");
    expect(resolveServiceManager(snap({}), "windows")).toBe("scm");
    expect(resolveServiceManager(snap({ service_manager: "openrc" }), "windows")).toBe("openrc");
  });

  it("exposes manager-specific tabTitle and serviceDisplayTitle", () => {
    expect(SERVICE_MANAGER_LABELS.scm.tabTitle).toBe("Windows 服务");
    expect(SERVICE_MANAGER_LABELS.launchd.tabTitle).toBe("macOS launchd 服务");
    expect(SERVICE_MANAGER_LABELS.openrc.tabTitle).toBe("OpenRC 服务");
    expect(SERVICE_MANAGER_LABELS.systemd.tabTitle).toBe("Systemd 服务");

    expect(serviceDisplayTitle("scm", { name: "wuauserv", display_name: "Windows Update" })).toEqual({
      primary: "Windows Update",
      secondary: "wuauserv",
    });
    expect(serviceDisplayTitle("systemd", { name: "nginx.service", display_name: "A high performance web server" })).toEqual({
      primary: "nginx.service",
      secondary: "A high performance web server",
    });
  });
});

describe("resolveCapabilities", () => {
  it("uses per-manager defaults when capabilities are absent", () => {
    expect(resolveCapabilities(snap({}))).toEqual({
      unitEditor: true,
      startMode: true,
      restart: true,
      enableDisable: true,
      logs: true,
    });
    expect(resolveCapabilities(snap({ service_manager: "openrc" })).unitEditor).toBe(false);
    expect(resolveCapabilities(snap({ service_manager: "openrc" })).logs).toBe(false);
    expect(resolveCapabilities(snap({ service_manager: "launchd" })).unitEditor).toBe(false);
    expect(resolveCapabilities(snap({ service_manager: "launchd" })).logs).toBe(true);
    expect(resolveCapabilities(snap({ service_manager: "scm" })).unitEditor).toBe(false);
    expect(resolveCapabilities(snap({ service_manager: "scm" })).logs).toBe(true);
    expect(resolveCapabilities(snap({ service_manager: "unsupported" })).restart).toBe(false);
  });

  it("lets explicit backend capability flags override defaults", () => {
    const caps = resolveCapabilities(
      snap({ capabilities: { unit_editor: false, logs: false } })
    );
    expect(caps.unitEditor).toBe(false);
    expect(caps.logs).toBe(false);
    expect(caps.restart).toBe(true);

    const caps2 = resolveCapabilities(
      snap({ service_manager: "openrc", capabilities: { logs: true } })
    );
    expect(caps2.logs).toBe(true);
    expect(caps2.unitEditor).toBe(false);
  });
});

describe("isPlatformUnsupported / unsupportedBannerMessage", () => {
  it("triggers only for platform_supported=false + unsupported", () => {
    expect(isPlatformUnsupported(snap({ service_manager: "unsupported", platform_supported: false }))).toBe(true);
    expect(isPlatformUnsupported(snap({ platform_supported: false }))).toBe(false);
    expect(isPlatformUnsupported(snap({ service_manager: "unsupported" }))).toBe(false);
    expect(isPlatformUnsupported(snap({ service_manager: "systemd", platform_supported: true }))).toBe(false);
    expect(isPlatformUnsupported(snap({}))).toBe(false);
  });

  it("banner message only exists for unsupported manager", () => {
    expect(unsupportedBannerMessage("unsupported")).toContain("暂无受支持的服务管理器");
    expect(unsupportedBannerMessage("systemd")).toBeNull();
    expect(unsupportedBannerMessage("scm")).toBeNull();
  });
});

describe("availableControlOps", () => {
  it("systemd keeps reload and full ops", () => {
    const caps = resolveCapabilities(snap({}));
    expect(availableControlOps("systemd", caps)).toEqual(["start", "stop", "restart", "reload", "enable", "disable"]);
  });

  it("openrc hides reload (unit editor is capability-gated)", () => {
    const caps = resolveCapabilities(snap({ service_manager: "openrc" }));
    expect(availableControlOps("openrc", caps)).toEqual(["start", "stop", "restart", "enable", "disable"]);
    expect(caps.unitEditor).toBe(false);
  });

  it("launchd/scm hide reload but keep start/stop/restart/enable/disable", () => {
    for (const m of ["launchd", "scm"] as const) {
      const caps = resolveCapabilities(snap({ service_manager: m }));
      expect(availableControlOps(m, caps)).toEqual(["start", "stop", "restart", "enable", "disable"]);
    }
  });

  it("respects backend flags (restart disabled)", () => {
    const caps = resolveCapabilities(snap({ capabilities: { restart: false } }));
    expect(availableControlOps("systemd", caps)).toEqual(["start", "stop", "reload", "enable", "disable"]);
  });
});

describe("loadingHintText / logSourceHint", () => {
  it("per-manager loading hints", () => {
    expect(loadingHintText("systemd")).toContain("systemd");
    expect(loadingHintText("openrc")).toContain("OpenRC");
    expect(loadingHintText("launchd")).toContain("launchd");
    expect(loadingHintText("scm")).toContain("Windows");
    expect(loadingHintText("unsupported")).toContain("不支持");
  });

  it("per-manager log source hints", () => {
    expect(logSourceHint("systemd")).toContain("journalctl");
    expect(logSourceHint("openrc")).toContain("运行信息");
    expect(logSourceHint("launchd")).toContain("log show");
    expect(logSourceHint("scm")).toContain("EventLog");
  });
});

describe("startModeLabel", () => {
  it("scm maps Win32 start modes to friendly labels", () => {
    expect(startModeLabel("scm", { start_mode: "auto" })).toEqual({ label: "Auto (自动)", known: true });
    expect(startModeLabel("scm", { start_mode: "manual" })).toEqual({ label: "Manual (手动)", known: true });
    expect(startModeLabel("scm", { start_mode: "disabled" })).toEqual({ label: "Disabled (禁用)", known: true });
    expect(startModeLabel("scm", { start_mode: "weird" })).toEqual({ label: "weird", known: false });
    expect(startModeLabel("scm", {})).toEqual({ label: "-", known: false });
  });

  it("launchd maps plist Disabled key state", () => {
    expect(startModeLabel("launchd", { start_mode: "enabled" }).known).toBe(true);
    expect(startModeLabel("launchd", { start_mode: "enabled" }).label).toContain("Disabled=false");
    expect(startModeLabel("launchd", { start_mode: "disabled" }).label).toContain("Disabled=true");
  });

  it("systemd/openrc map enabled/disabled/static", () => {
    expect(startModeLabel("systemd", { unit_file_state: "enabled" }).label).toBe("已开启");
    expect(startModeLabel("systemd", { start_mode: "static" }).label).toContain("static");
    expect(startModeLabel("openrc", { unit_file_state: "disabled" }).label).toBe("未开启");
  });
});

describe("isStartEnabled", () => {
  it("normalizes across managers (scm auto / launchd enabled / systemd unit_file_state)", () => {
    expect(isStartEnabled({ start_mode: "auto" })).toBe(true);
    expect(isStartEnabled({ start_mode: "manual" })).toBe(false);
    expect(isStartEnabled({ start_mode: "enabled" })).toBe(true);
    expect(isStartEnabled({ start_mode: "disabled" })).toBe(false);
    expect(isStartEnabled({ unit_file_state: "enabled" })).toBe(true);
    expect(isStartEnabled({ unit_file_state: "static" })).toBe(false);
    expect(isStartEnabled({})).toBe(false);
  });
});

describe("core / launchd protection notices", () => {
  it("recognizes backplane core units across all managers", () => {
    expect(isBackplaneCoreUnit("bp-agent.service")).toBe(true);
    expect(isBackplaneCoreUnit("backplaned.service")).toBe(true);
    expect(isBackplaneCoreUnit("cn.itouc.backplane.bp-agent")).toBe(true);
    expect(isBackplaneCoreUnit("bp-agent")).toBe(true);
    expect(isBackplaneCoreUnit("nginx.service")).toBe(false);
  });

  it("normalizes SCM core-name case and .service suffix (isCoreBackplaneService parity)", () => {
    expect(isBackplaneCoreUnit("Backplane")).toBe(true);
    expect(isBackplaneCoreUnit("BP-AGENT.SERVICE")).toBe(true);
    expect(isBackplaneCoreUnit(" bp-agent-prod ")).toBe(true);
    expect(isBackplaneCoreUnit("BP-Agent-Prod.service")).toBe(true);
    expect(isBackplaneCoreUnit("BACKPLANED")).toBe(true);
    expect(isBackplaneCoreUnit("nginx.service")).toBe(false);
    // 归一仅限核心语义，不会误伤普通名
    expect(isProtectedCoreUnit("BP-Agent-Prod.service")).toBe(true);
  });

  it("keeps systemd protected-unit list intact", () => {
    expect(isProtectedCoreUnit("sshd.service")).toBe(true);
    expect(isProtectedCoreUnit("docker.service")).toBe(true);
    expect(isProtectedCoreUnit("nginx.service")).toBe(false);
  });

  it("launchdProtectionNotice covers core label and /System/ SIP paths", () => {
    expect(launchdProtectionNotice("cn.itouc.backplane.bp-agent")).toContain("仅允许重启");
    expect(launchdProtectionNotice("/System/Library/LaunchDaemons/com.apple.foo.plist")).toContain("SIP");
    expect(launchdProtectionNotice("/Library/LaunchDaemons/org.foo.bar.plist")).toBeNull();
    expect(launchdProtectionNotice("nginx")).toBeNull();
  });

  it("rowControlAccess blocks stop/disable on backplane core, allows restart", () => {
    const caps = resolveCapabilities(snap({ service_manager: "launchd" }));
    const access = rowControlAccess(unit({ name: "cn.itouc.backplane.bp-agent" }), "launchd", caps, true);
    expect(access.canStop).toBe(false);
    expect(access.canRestart).toBe(true);
    expect(access.protectionNotice).toContain("仅允许重启");

    const systemdAccess = rowControlAccess(unit({ name: "bp-agent.service" }), "systemd", resolveCapabilities(snap({})), true);
    expect(systemdAccess.canStop).toBe(false);
    expect(systemdAccess.needsConfirmRestart).toBe(true);
  });

  it("rowControlAccess confirms protected units on stop/disable, keeps systemd start parity", () => {
    const caps = resolveCapabilities(snap({}));
    const access = rowControlAccess(
      unit({ name: "sshd.service", active_state: "active", sub_state: "running" }),
      "systemd",
      caps,
      true
    );
    expect(access.needsConfirmStop).toBe(true);
    expect(access.canStop).toBe(false);

    // 既有 systemd 体验不回归：受保护单元的 start 不禁（stop 才进确认流程）
    const stopped = rowControlAccess(unit({ name: "docker.service", active_state: "inactive", sub_state: "dead" }), "systemd", caps, true);
    expect(stopped.canStart).toBe(true);
    expect(stopped.canRestart).toBe(true);

    // launchd 核心 label 更严格：仅允许重启
    const darwinStopped = rowControlAccess(unit({ name: "cn.itouc.backplane.bp-agent", active_state: "inactive", sub_state: "dead" }), "launchd", resolveCapabilities(snap({ service_manager: "launchd" }), "launchd"), true);
    expect(darwinStopped.canStart).toBe(false);
    expect(darwinStopped.canRestart).toBe(true);
  });

  it("rowControlAccess exposes an explicit isProtected field", () => {
    const caps = resolveCapabilities(snap({}));
    const core = rowControlAccess(unit({ name: "BP-AGENT.SERVICE" }), "systemd", caps, true);
    expect(core.isProtected).toBe(true);

    const infra = rowControlAccess(unit({ name: "sshd.service" }), "systemd", caps, true);
    expect(infra.isProtected).toBe(true);

    const plain = rowControlAccess(unit({ name: "nginx.service" }), "systemd", caps, true);
    expect(plain.isProtected).toBe(false);
  });

  it("rowControlAccess honors capabilities (unit editor / restart / offline node)", () => {
    const caps = resolveCapabilities(snap({ service_manager: "scm" }));
    const access = rowControlAccess(unit({ name: "Spooler" }), "scm", caps, true);
    expect(access.canEditUnit).toBe(false);
    expect(access.canRestart).toBe(true);
    expect(access.canReload).toBe(false);

    const offline = rowControlAccess(unit({}), "systemd", resolveCapabilities(snap({})), false);
    expect(offline.canStart).toBe(false);
    expect(offline.canStop).toBe(false);
    expect(offline.canRestart).toBe(false);

    const noRestart = rowControlAccess(unit({}), "systemd", resolveCapabilities(snap({ capabilities: { restart: false } }), "systemd"), true);
    expect(noRestart.canRestart).toBe(false);
  });
});

describe("Windows EventLog level mapping", () => {
  it("normalizes LevelDisplayName vocabulary onto badge vocabulary", () => {
    expect(normalizeEventLogLevel("Critical")).toBe("crit");
    expect(normalizeEventLogLevel("Error")).toBe("err");
    expect(normalizeEventLogLevel("Warning")).toBe("warn");
    expect(normalizeEventLogLevel("Information")).toBe("info");
    expect(normalizeEventLogLevel("Verbose")).toBe("debug");
  });

  it("filters EventLog levels via matchesLogLevel", () => {
    expect(matchesLogLevel("Critical", "critical")).toBe(true);
    expect(matchesLogLevel("Error", "err")).toBe(true);
    expect(matchesLogLevel("Warning", "warn")).toBe(true);
    expect(matchesLogLevel("Information", "info")).toBe(true);
    expect(matchesLogLevel("Information", "all")).toBe(true);
    expect(matchesLogLevel("Warning", "err")).toBe(false);
    // journald vocabulary still works
    expect(matchesLogLevel("crit", "critical")).toBe(true);
    expect(matchesLogLevel("notice", "notice")).toBe(true);
  });

  it("maps EventLog levels onto existing badge tones", () => {
    expect(logLevelBadgeTone("Critical")).toBe(logLevelBadgeTone("crit"));
    expect(logLevelBadgeTone("Error")).toBe(logLevelBadgeTone("err"));
    expect(logLevelBadgeTone("Warning")).toBe(logLevelBadgeTone("warn"));
    expect(logLevelBadgeTone("Information")).toBe(logLevelBadgeTone("info"));
    expect(logLevelBadgeTone("Verbose")).toBe(logLevelBadgeTone("debug"));
  });
});

describe("friendlyControlErrorMessage (route A toast rewrite)", () => {
  it("rewrites backend core-protection interception into friendly text", () => {
    const msg = friendlyControlErrorMessage(
      "禁止停止或禁用 Backplane 核心服务 (bp-agent.service)，仅允许重启",
      "bp-agent.service"
    );
    expect(msg).toContain("核心服务受保护");
    expect(msg).toContain("仅允许重启");
    expect(msg).toContain("bp-agent.service");
  });

  it("rewrites SIP-protected path interception", () => {
    const msg = friendlyControlErrorMessage("SIP 保护路径禁止改写: /System/Library/LaunchDaemons/x.plist", "x");
    expect(msg).toContain("SIP 只读保护区");
  });

  it("passes through unrelated backend errors unchanged (null = no rewrite)", () => {
    expect(friendlyControlErrorMessage("connection refused", "nginx")).toBeNull();
    expect(friendlyControlErrorMessage("", "nginx")).toBeNull();
  });
});

describe("serviceMatchesSearch", () => {
  it("search covers name, display_name, description, PID", () => {
    const svc = unit({ name: "Spooler", display_name: "Print Spooler", description: "假脱机服务", main_pid: 1234 });
    expect(serviceMatchesSearch(svc, "spooler")).toBe(true);
    expect(serviceMatchesSearch(svc, "假脱机")).toBe(true);
    expect(serviceMatchesSearch(svc, "1234")).toBe(true);
    expect(serviceMatchesSearch(svc, "nope")).toBe(false);
    expect(serviceMatchesSearch(svc, "  ")).toBe(true);
  });
});