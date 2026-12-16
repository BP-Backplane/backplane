/**
 * Pure formatting helpers for the PkgSources view.
 */

export function formatManagerBadge(manager: string): string {
  switch (manager.toLowerCase()) {
    case "apt":
      return "APT";
    case "dnf":
    case "yum":
      return "DNF / YUM";
    case "pacman":
      return "Pacman";
    case "apk":
      return "APK";
    case "zypper":
      return "Zypper";
    case "brew":
      return "Homebrew";
    default:
      return manager ? manager.toUpperCase() : "PKG";
  }
}

export function formatBadgeInfo(format: string): { label: string; className: string } {
  switch (format.toLowerCase()) {
    case "sources":
    case "deb822":
      return { label: "DEB822", className: "bg-violet-500/15 text-violet-300" };
    case "list":
      return { label: "LIST", className: "bg-zinc-800 text-zinc-400" };
    case "repo":
    case "ini":
      return { label: "INI/.repo", className: "bg-cyan-500/15 text-cyan-300" };
    case "mirrorlist":
      return { label: "MIRRORLIST", className: "bg-indigo-500/15 text-indigo-300" };
    case "apk":
    case "repositories":
      return { label: "APK", className: "bg-emerald-500/15 text-emerald-300" };
    case "env":
      return { label: "BREW.ENV", className: "bg-amber-500/15 text-amber-300" };
    default:
      return {
        label: format ? format.toUpperCase() : "TEXT",
        className: "bg-zinc-800 text-zinc-400",
      };
  }
}

export function mirrorSwitcherHint(manager: string): string {
  switch (manager.toLowerCase()) {
    case "apt":
      return "自动识别 DEB822 (.sources) 与传统 .list 格式，保留第三方软件源不被误改";
    case "dnf":
    case "yum":
      return "智能替换 .repo 仓库镜像地址，保留第三方与独立 GPG 配置";
    case "pacman":
      return "更新 /etc/pacman.d/mirrorlist 镜像优先级，保留自定义仓库配置";
    case "apk":
      return "更新 /etc/apk/repositories 主仓库镜像源地址";
    case "zypper":
      return "更新 /etc/zypp/repos.d/*.repo 仓库镜像地址";
    case "brew":
      return "更新 Homebrew brew.env 中的 API / Bottle / Git 镜像变量，保留其他自定义环境变量";
    default:
      return "自动识别仓库配置格式并替换主镜像源，保留第三方源不被误改";
  }
}