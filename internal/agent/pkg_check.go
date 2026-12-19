package agent

// pkg_check.go — S3 任务中心：pkg_check_updates 只读可升级包检查。
//
// 固定白名单命令（绝不 shell 拼接、绝不安装/改仓库/自动刷新元数据）：
//
//	apt     apt list --upgradable（使用现有元数据）
//	dnf/yum dnf -C check-update（仅缓存；退出码 100 = 有更新）
//	pacman  pacman -Qu
//	apk     apk version -l '<'
//	zypper  zypper --non-interactive --no-refresh list-updates
//	brew    brew outdated --json=v2（HOMEBREW_NO_AUTO_UPDATE=1）
//
// 老 Agent 不识别动作时 Master 记 per-node unsupported；本文件内部失败同样
// 返回结构化 unsupported（Supported=false + UnavailableReason），绝不 panic。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// pkgCheckMaxOutput 是单个命令 stdout/stderr 的读取上限（超出记 truncated）。
const pkgCheckMaxOutput = 256 * 1024

// pkgCheckMaxPackages 是保留的软件包列表上限（超出记 truncated）。
const pkgCheckMaxPackages = 200

// pkgCheckTimeout 是单条只读检查命令的执行上限。
const pkgCheckTimeout = 60 * time.Second

// pkgCheckRunner 执行一条白名单命令并返回 stdout（合并 stderr）、退出码与耗时。
// 测试可替换；默认实现走 exec.CommandContext + 有界缓冲 + 确定性 locale。
var pkgCheckRunner = func(ctx context.Context, name string, args []string, extraEnv ...string) (string, int, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, pkgCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(basePkgCheckEnv(), extraEnv...)
	var stdout, stderr boundedBuffer = boundedBuffer{max: pkgCheckMaxOutput}, boundedBuffer{max: pkgCheckMaxOutput / 4}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	err := cmd.Run()
	durationMs := time.Since(start).Milliseconds()
	out := stdout.String()
	if s := strings.TrimSpace(stderr.String()); s != "" {
		if out != "" {
			out += "\n"
		}
		out += s
	}
	exit := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exit = exitErr.ExitCode()
		err = nil
	} else if err != nil {
		return out, -1, durationMs, err
	}
	return out, exit, durationMs, nil
}

// boundedBuffer 是有上限的 io.Writer（超出部分丢弃，配合 truncated 语义由调用方判断）。
type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	room := b.max - b.buf.Len()
	if room <= 0 {
		return len(p), nil
	}
	if len(p) > room {
		p = p[:room]
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) String() string { return b.buf.String() }

func basePkgCheckEnv() []string {
	return []string{"LC_ALL=C", "LANG=C", "DEBIAN_FRONTEND=noninteractive"}
}

func handlePkgCheckUpdates(ctx context.Context, req protocol.CommandRequest, _ *CommandContext) protocol.CommandResponse {
	manager, _ := req.Params["manager"].(string)
	b, _, err := ResolvePkgManager(ctx, strings.TrimSpace(manager))
	if err != nil {
		return unsupportedPkgCheck(manager, err.Error())
	}
	if b == nil {
		return unsupportedPkgCheck(manager, "未检测到受支持的包管理器（apt/dnf/pacman/apk/zypper/brew）")
	}
	res, runErr := runPkgUpdateCheck(ctx, b.ID())
	if runErr != nil {
		return unsupportedPkgCheck(b.ID(), runErr.Error())
	}
	res = withCount(res)
	res.Manager = b.ID()
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("%s 可升级包检查完成：%d 个可升级", b.Label(), res.AvailableCount),
		Data:   map[string]any{"pkg_check": res},
	}
}

func unsupportedPkgCheck(manager, reason string) protocol.CommandResponse {
	res := protocol.PackageUpdateCheck{
		Manager:           strings.TrimSpace(manager),
		Supported:         false,
		CheckedAtUnix:     time.Now().Unix(),
		UnavailableReason: reason,
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: "包升级检查不可用：" + reason,
		Data:   map[string]any{"pkg_check": res},
	}
}

func runPkgUpdateCheck(ctx context.Context, managerID string) (protocol.PackageUpdateCheck, error) {
	now := time.Now().Unix()
	switch managerID {
	case "apt":
		out, _, _, err := pkgCheckRunner(ctx, "apt", []string{"list", "--upgradable"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parseAptUpgradable(out)}, nil
	case "dnf":
		out, exit, _, err := pkgCheckRunner(ctx, "dnf", []string{"-C", "check-update"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		// dnf check-update：退出码 100 = 有可用更新（正常），0 = 无更新，其他 = 错误。
		if exit != 0 && exit != 100 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("dnf check-update 退出码 %d", exit)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parseDnfCheckUpdate(out)}, nil
	case "pacman":
		out, exit, _, err := pkgCheckRunner(ctx, "pacman", []string{"-Qu"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		if exit != 0 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("pacman -Qu 退出码 %d", exit)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parsePacmanQu(out)}, nil
	case "apk":
		out, exit, _, err := pkgCheckRunner(ctx, "apk", []string{"version", "-l", "<"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		if exit != 0 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("apk version 退出码 %d", exit)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parseApkOlder(out)}, nil
	case "zypper":
		out, exit, _, err := pkgCheckRunner(ctx, "zypper", []string{"--non-interactive", "--no-refresh", "list-updates"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		if exit != 0 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("zypper list-updates 退出码 %d", exit)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parseZypperListUpdates(out)}, nil
	case "brew":
		out, exit, _, err := pkgCheckRunner(ctx, "brew", []string{"outdated", "--json=v2"}, "HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_INSTALL_UPGRADE=1")
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		if exit != 0 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("brew outdated 退出码 %d", exit)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parseBrewOutdated(out)}, nil
	default:
		return protocol.PackageUpdateCheck{}, fmt.Errorf("不支持的包管理器: %s", managerID)
	}
}

// finishPkgCheckList 统一截断软件包列表并回填 AvailableCount/Truncated。
func finishPkgCheckList(items []protocol.PackageUpdateItem) []protocol.PackageUpdateItem {
	if len(items) > pkgCheckMaxPackages {
		items = items[:pkgCheckMaxPackages]
	}
	return items
}

func withCount(res protocol.PackageUpdateCheck) protocol.PackageUpdateCheck {
	res.Packages = finishPkgCheckList(res.Packages)
	res.AvailableCount = len(res.Packages)
	if len(res.Packages) == pkgCheckMaxPackages {
		res.Truncated = true
	}
	return res
}

// parseAptUpgradable 解析 `apt list --upgradable` 输出：
//
//	listing...
//	linux-libc-dev/noble-updates 6.8.0-25.30 [upgradable from: 6.8.0-25.29]
func parseAptUpgradable(out string) []protocol.PackageUpdateItem {
	var items []protocol.PackageUpdateItem
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Listing") || strings.HasPrefix(line, "listing") {
			continue
		}
		idx := strings.Index(line, " [upgradable from: ")
		if idx < 0 {
			continue
		}
		head := strings.Fields(line[:idx])
		newVer := strings.TrimSuffix(strings.TrimSpace(line[idx+len(" [upgradable from: "):]), "]")
		if len(head) == 0 {
			continue
		}
		nameVer := head[0]
		if len(head) > 1 {
			newVer = head[len(head)-1]
		}
		name, version := splitPkgNameVersion(nameVer)
		items = append(items, protocol.PackageUpdateItem{Name: name, Version: version, New: newVer})
	}
	return items
}

// parseDnfCheckUpdate 解析 `dnf -C check-update` 输出（表头之后的
// `name.arch  version  repo` 行；arch 可能带 i686/x86_64/noarch 等）。
func parseDnfCheckUpdate(out string) []protocol.PackageUpdateItem {
	var items []protocol.PackageUpdateItem
	seenHeader := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			seenHeader = true
			continue
		}
		if !seenHeader && (strings.HasPrefix(line, "Last metadata") || strings.HasPrefix(line, "Obsoleting") || strings.HasPrefix(line, "=")) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name, _ := splitPkgNameVersion(fields[0])
		items = append(items, protocol.PackageUpdateItem{Name: name, New: fields[1]})
	}
	return items
}

// parsePacmanQu 解析 `pacman -Qu`：`pkg 1.2.3-1 -> 1.2.4-1`。
func parsePacmanQu(out string) []protocol.PackageUpdateItem {
	var items []protocol.PackageUpdateItem
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "[") || strings.Contains(line, "warning") {
			continue
		}
		name, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		old, new, ok := strings.Cut(rest, " -> ")
		if !ok {
			items = append(items, protocol.PackageUpdateItem{Name: name, Version: rest})
			continue
		}
		items = append(items, protocol.PackageUpdateItem{Name: name, Version: strings.TrimSpace(old), New: strings.TrimSpace(new)})
	}
	return items
}

// parseApkOlder 解析 `apk version -l '<'`：`pkg-1.2.3-r0 < 1.2.4-r0`。
func parseApkOlder(out string) []protocol.PackageUpdateItem {
	var items []protocol.PackageUpdateItem
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, newVer, ok := strings.Cut(line, " < ")
		if !ok {
			continue
		}
		items = append(items, protocol.PackageUpdateItem{Name: strings.TrimSpace(name), New: strings.TrimSpace(newVer)})
	}
	return items
}

// parseZypperListUpdates 解析 `zypper list-updates` 表格行：
//
//	| S | Name | Type | Version | Arch | ...
//	|   | foo  | pack | 1.2.3   | x86_64 | ...（第二列为包名，Version 列为可用版本）
func parseZypperListUpdates(out string) []protocol.PackageUpdateItem {
	var items []protocol.PackageUpdateItem
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 5 {
			continue
		}
		// cells: ["", " S ", " Name ", " Type ", " Version ", " Arch ", ..., ""]
		name := strings.TrimSpace(cells[2])
		if name == "" || name == "Name" || name == "S" {
			continue
		}
		items = append(items, protocol.PackageUpdateItem{Name: name, New: strings.TrimSpace(cells[4])})
	}
	return items
}

// parseBrewOutdated 解析 `brew outdated --json=v2`：
// {"formulae":[{"name":"x","installed_versions":["1.0"],"current_version":"1.1"}],"casks":[...]}
func parseBrewOutdated(out string) []protocol.PackageUpdateItem {
	var payload struct {
		Formulae []struct {
			Name              string   `json:"name"`
			InstalledVersions []string `json:"installed_versions"`
			CurrentVersion    string   `json:"current_version"`
		} `json:"formulae"`
		Casks []struct {
			Name              string   `json:"name"`
			InstalledVersions []string `json:"installed_versions"`
			CurrentVersion    string   `json:"current_version"`
		} `json:"casks"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		return nil
	}
	var items []protocol.PackageUpdateItem
	for _, f := range payload.Formulae {
		version := ""
		if len(f.InstalledVersions) > 0 {
			version = f.InstalledVersions[len(f.InstalledVersions)-1]
		}
		items = append(items, protocol.PackageUpdateItem{Name: f.Name, Version: version, New: f.CurrentVersion})
	}
	for _, c := range payload.Casks {
		version := ""
		if len(c.InstalledVersions) > 0 {
			version = c.InstalledVersions[len(c.InstalledVersions)-1]
		}
		items = append(items, protocol.PackageUpdateItem{Name: c.Name, Version: version, New: c.CurrentVersion})
	}
	return items
}

// splitPkgNameVersion 从 "name/version" 或 "name=1.2" 形态拆出包名与版本。
func splitPkgNameVersion(s string) (string, string) {
	if name, version, ok := strings.Cut(s, "/"); ok {
		return name, version
	}
	if name, version, ok := strings.Cut(s, "="); ok {
		return name, version
	}
	return s, ""
}
