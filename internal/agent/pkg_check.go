package agent

// pkg_check.go — S3 任务中心：pkg_check_updates 只读可升级包检查。
//
// 固定白名单命令（绝不 shell 拼接、绝不安装/改仓库/自动刷新元数据）：
//
//	apt     apt list --upgradable（使用现有元数据）
//	dnf/yum dnf -C check-update（dnf 缺失回退 yum -C check-update；仅缓存；退出码 100 = 有更新）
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

// pkgCheckLookPath 是命令存在性探测注入缝（P1-15：yum-only 主机回退测试用）。
var pkgCheckLookPath = exec.LookPath

// pkgCheckRunner 执行一条白名单命令并分别返回 stdout 与 stderr、退出码、耗时
// 与 stdout 溢出标志（P1-15：stderr 诊断/信息输出绝不混入包记录解析；溢出时
// 保留列表不完整，计数仅是下界）。测试可替换；默认实现走 exec.CommandContext
// + 有界缓冲 + 确定性 locale。
var pkgCheckRunner = func(ctx context.Context, name string, args []string, extraEnv ...string) (string, string, int, int64, bool, error) {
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
	errText := strings.TrimSpace(stderr.String())
	exit := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exit = exitErr.ExitCode()
		err = nil
	} else if err != nil {
		return out, errText, -1, durationMs, stdout.overflowed, err
	}
	return out, errText, exit, durationMs, stdout.overflowed, nil
}

// boundedBuffer 是有上限的 io.Writer：超出上限的部分丢弃并记录溢出状态
// （P1-15：绝不静默丢弃而无溢出记录）。
type boundedBuffer struct {
	buf        bytes.Buffer
	max        int
	overflowed bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	// 始终消费全部输入（返回原始长度），超出上限的部分丢弃并记溢出；短写会让
	// os/exec 以 io.ErrShortWrite 终止命令。
	n := len(p)
	kept := n
	room := b.max - b.buf.Len()
	if room > 0 {
		if n > room {
			kept = room
			p = p[:room]
		}
		_, _ = b.buf.Write(p)
	} else {
		kept = 0
	}
	if kept < n {
		b.overflowed = true
	}
	return n, nil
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
		// P1-15：执行/解析失败与「后端不可用」显式区分（Code 供 Master 判别）。
		return protocol.CommandResponse{
			OK:     false,
			Output: "包升级检查执行失败：" + runErr.Error(),
			Error:  runErr.Error(),
			Code:   "pkg_check_failed",
		}
	}
	res = withCount(res)
	res.Manager = b.ID()
	countText := fmt.Sprintf("%d 个可升级", res.AvailableCount)
	if res.Truncated {
		// P1-15：命令输出溢出时计数仅是下界，绝不当作精确总数。
		countText = "至少 " + countText
	}
	return protocol.CommandResponse{
		OK:     true,
		Output: fmt.Sprintf("%s 可升级包检查完成：%s", b.Label(), countText),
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
	// overflow 为 true 时命令输出被上限截断：保留列表不完整，AvailableCount
	// 仅是下界（Truncated 显式标记，P1-15）。
	switch managerID {
	case "apt":
		out, _, exit, _, overflow, err := pkgCheckRunner(ctx, "apt", []string{"list", "--upgradable"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		if exit != 0 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("apt list --upgradable 退出码 %d", exit)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parseAptUpgradable(out), Truncated: overflow}, nil
	case "dnf":
		// P1-15：DNF 后端同时覆盖 YUM-only 主机（pkg_dnf Detect 接受 hasYum）；
		// dnf 缺失时回退 yum -C check-update（退出码 100 同样表示有更新）。
		binary := "dnf"
		if _, err := pkgCheckLookPath("dnf"); err != nil {
			if _, yErr := pkgCheckLookPath("yum"); yErr == nil {
				binary = "yum"
			}
		}
		// P1-15：仅 stdout 参与包记录解析；stderr 诊断（Loaded plugins 等
		// 信息输出常走 stderr，也绝不混入计数）。
		out, _, exit, _, overflow, err := pkgCheckRunner(ctx, binary, []string{"-C", "check-update"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		// dnf/yum check-update：退出码 100 = 有可用更新（正常），0 = 无更新，其他 = 错误。
		if exit != 0 && exit != 100 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("%s check-update 退出码 %d", binary, exit)
		}
		pkgs, incomplete := parseDnfCheckUpdate(out)
		// P1-15：退出码 100（有更新）与解析结果零记录矛盾——输出形态未知，
		// 计数只是下界，绝不发布无依据的精确零。
		truncated := overflow
		if exit == 100 && len(pkgs) == 0 {
			truncated = true
		}
		// P1-15：存在无法解析的包形态残行（畸形记录与有效记录混杂）时总数
		// 不完整——Truncated（计数下界）与 ListTruncated（列表裁剪、总数精确）
		// 同时置位：混杂残行时可用总数只是下界。
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: pkgs, Truncated: truncated || incomplete, ListTruncated: incomplete}, nil
	case "pacman":
		out, _, exit, _, overflow, err := pkgCheckRunner(ctx, "pacman", []string{"-Qu"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		if exit != 0 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("pacman -Qu 退出码 %d", exit)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parsePacmanQu(out), Truncated: overflow}, nil
	case "apk":
		out, _, exit, _, overflow, err := pkgCheckRunner(ctx, "apk", []string{"version", "-l", "<"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		if exit != 0 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("apk version 退出码 %d", exit)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parseApkOlder(out), Truncated: overflow}, nil
	case "zypper":
		out, _, exit, _, overflow, err := pkgCheckRunner(ctx, "zypper", []string{"--non-interactive", "--no-refresh", "list-updates"})
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		if exit != 0 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("zypper list-updates 退出码 %d", exit)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: parseZypperListUpdates(out), Truncated: overflow}, nil
	case "brew":
		out, _, exit, _, overflow, err := pkgCheckRunner(ctx, "brew", []string{"outdated", "--json=v2"}, "HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_INSTALL_UPGRADE=1")
		if err != nil {
			return protocol.PackageUpdateCheck{}, err
		}
		if exit != 0 {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("brew outdated 退出码 %d", exit)
		}
		// P1-15：截断/畸形 JSON 显式报错，绝不当作零个可升级。
		items, pErr := parseBrewOutdated(out)
		if pErr != nil {
			return protocol.PackageUpdateCheck{}, fmt.Errorf("brew outdated 输出解析失败: %w", pErr)
		}
		return protocol.PackageUpdateCheck{Supported: true, CheckedAtUnix: now, Packages: items, Truncated: overflow}, nil
	default:
		return protocol.PackageUpdateCheck{}, fmt.Errorf("不支持的包管理器: %s", managerID)
	}
}

// withCount 统一回填 AvailableCount/ListTruncated：计数基于完整可用列表（裁剪
// 前），仅在确实丢弃记录时标记 ListTruncated（P1-15：列表裁剪与计数不完整是
// 两种不同条件；Truncated 仅由命令输出溢出置位）。
func withCount(res protocol.PackageUpdateCheck) protocol.PackageUpdateCheck {
	total := len(res.Packages)
	if total > pkgCheckMaxPackages {
		res.Packages = res.Packages[:pkgCheckMaxPackages]
		res.ListTruncated = true
	}
	res.AvailableCount = total
	return res
}

// pkgCheckArchTokens 是包记录架构列/后缀的取值全集（APT 与 RPM 形态，P1-15：
// 用于跳过 APT 版本列与校验 DNF/YUM 的 .arch 后缀）。
var pkgCheckArchTokens = map[string]bool{
	"amd64": true, "i386": true, "arm64": true, "armhf": true, "armel": true,
	"all": true, "riscv64": true, "s390x": true, "ppc64el": true, "powerpc": true,
	"mips": true, "mipsel": true, "loong64": true, "x86_64": true,
	// RPM 架构后缀（P1-15：tzdata.noarch 等标准 RPM 记录必须接受）。
	"noarch": true, "aarch64": true, "i686": true, "ppc64le": true, "armv7hl": true,
}

// dnfProseNames 是可能占据 DNF/YUM 输出首列的信息散文词（P1-15：
// "Notice 1.2 packages" 之类散文行绝不接受为包记录）。注意 "extras" 不在
// 其中：`Extras 2.0-1 updates` 是满足三列包记录形态的歧义信息前缀行，按包
// 记录计入（P1-15/R9）。
var dnfProseNames = map[string]bool{
	"notice": true, "last": true, "loaded": true, "obsoleting": true,
	"loading": true, "dependencies": true, "resolved": true,
	"summary": true, "total": true, "nothing": true, "to": true, "do": true,
	"updated": true, "package": true, "packages": true, "available": true,
	"updates": true, "upgrade": true, "check": true, "update": true, "installing": true,
}

// parseAptUpgradable 解析 `apt list --upgradable` 输出：
//
//	listing...
//	linux-libc-dev/noble-updates 6.8.0-25.30 [upgradable from: 6.8.0-25.29]
//	curl/stable 8.5.0-1ubuntu2 amd64 [upgradable from: 8.4.0-1ubuntu1]
//
// 语义：已装版本取自 [upgradable from: ...]（仓库套件名绝非版本）；新版本取
// name/source 之后第一个非架构列字段；架构列存在时不影响版本判定（P1-15）。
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
		if len(head) == 0 {
			continue
		}
		installed := strings.TrimSuffix(strings.TrimSpace(line[idx+len(" [upgradable from: "):]), "]")
		name, _ := splitPkgNameVersion(head[0])
		newVer := ""
		for _, field := range head[1:] {
			if pkgCheckArchTokens[strings.ToLower(field)] {
				continue
			}
			newVer = field
			break
		}
		if newVer == "" {
			newVer = installed
		}
		items = append(items, protocol.PackageUpdateItem{Name: name, Version: installed, New: newVer})
	}
	return items
}

// dnfInfoExactHeaders 是精确全形态匹配的 DNF/YUM 信息头行（P1-15/R9）：仅
// 整行精确匹配才静默跳过（dnf check-update 的 "Extras" 分节头即此形态）。
var dnfInfoExactHeaders = []string{"Extras"}

// dnfInfoPrefixHeaders 是前缀全形态匹配的 DNF/YUM 信息头行（P1-15/R9）：只
// 有完整信息头形态才静默跳过。歧义单词前缀（Extras/Obsoleting/Notice/
// Loading/Loaded/Last/Dependencies 等）绝不单独静默跳过——不匹配完整信息头
// 时先走包记录结构校验，校验失败标记 incomplete（计数只是下界），包形态记录
// （如 "Extras 2.0-1 updates"）照常计入精确计数。
var dnfInfoPrefixHeaders = []string{
	"Last metadata expiration check:", "Obsoleting Packages", "Loaded plugins:",
	"Loading mirror speeds", "Notice:", "Dependencies resolved.", "Nothing to do.",
	"Skipping packages", "Installed:", "Available:", "Security:",
}

// isDnfInfoHeader 报告是否为完整形态的 DNF/YUM 信息头/装饰行（P1-15/R9）。
// 前缀信息头要求关键词之后是词边界（空白/行尾），绝不把包记录吞掉。
func isDnfInfoHeader(line string) bool {
	if strings.HasPrefix(line, "=") {
		return true
	}
	// 纯分隔线（如 "----..." 表头装饰）。
	if strings.Trim(line, "-= ") == "" {
		return true
	}
	for _, h := range dnfInfoExactHeaders {
		if line == h {
			return true
		}
	}
	for _, h := range dnfInfoPrefixHeaders {
		if !strings.HasPrefix(line, h) {
			continue
		}
		rest := line[len(h):]
		if rest == "" || rest[0] == ' ' || rest[0] == '\t' {
			return true
		}
	}
	return false
}

// isDnfRepoField 报告字段是否形如仓库名：单 token 字母数字与 ._-+@: 组成。
func isDnfRepoField(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-' || c == '+' || c == '@' || c == ':':
		default:
			return false
		}
	}
	return true
}

// isDnfPkgName 报告字段是否形如 RPM 包名（P1-15）：首字符必须为字母或数字，
// 其余字符限 [a-zA-Z0-9._+-]。标点/散文 token（"@@@"、"Notice"）绝不当作包名。
func isDnfPkgName(s string) bool {
	if s == "" {
		return false
	}
	c := s[0]
	if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-' || c == '+':
		default:
			return false
		}
	}
	return true
}

// parseDnfCheckUpdate 严格解析 `dnf -C check-update` / `yum -C check-update`
// 输出（P1-15）：只接受完整后端记录形态 `name[.arch] version repo`——恰好三个
// 字段，名称列不得以冒号结尾且须为包名形态（带有效 arch 后缀或包名字符集），
// 版本列必须含数字与版本分隔符，仓库列为单 token 仓库名。完整形态的信息输出
// （"Loaded plugins: fastestmirror"、"Notice: 12 packages excluded"、"Loading
// mirror speeds ..."、"Obsoleting Packages" 分节头、表头、分隔线、空行）一律
// 跳过；歧义单词信息前缀（"Extras 2.0-1 updates"、"Obsoleting 2.0-1 updates"）
// 不匹配完整信息头时先走包记录结构校验：满足三列形态的照常计入，其余视为
// 畸形包形态残行返回 incomplete=true（计数绝不发布为精确值），绝不静默丢弃。
func parseDnfCheckUpdate(out string) ([]protocol.PackageUpdateItem, bool) {
	var items []protocol.PackageUpdateItem
	incomplete := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || isDnfInfoHeader(line) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || strings.HasSuffix(fields[0], ":") || !isVersionField(fields[1]) || !isDnfRepoField(fields[2]) {
			incomplete = true
			continue
		}
		// 名称列形态校验（独立于 arch 提取，P1-15）：先拒绝已知散文词
		// （"Notice 1.2 packages" 之类），再校验包名字符集；带点时点号
		// 后缀必须是有效架构。
		name := fields[0]
		if dnfProseNames[strings.ToLower(name)] {
			incomplete = true
			continue
		}
		if dot := strings.LastIndex(name, "."); dot >= 0 {
			if !pkgCheckArchTokens[name[dot+1:]] {
				incomplete = true
				continue
			}
			name = name[:dot]
		}
		// P1-15：包名用专属 RPM 包名语法校验（绝不复用仓库 token 校验——
		// "@@@" 之类标点 token 与散文词一律拒绝）。
		if !isDnfPkgName(name) {
			incomplete = true
			continue
		}
		name, _ = splitPkgNameVersion(name)
		items = append(items, protocol.PackageUpdateItem{Name: name, New: fields[1]})
	}
	return items, incomplete
}

// isVersionField 报告字段是否形如包版本：含数字且含版本分隔符（排除纯词信息行
// 与数字粘连词）。
func isVersionField(s string) bool {
	if !containsDigit(s) {
		return false
	}
	return strings.ContainsAny(s, ".-+~:_")
}

// containsDigit 报告 s 是否包含数字字符。
func containsDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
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
// 截断/畸形 JSON 返回错误（P1-15：绝不当作空列表零更新）。
func parseBrewOutdated(out string) ([]protocol.PackageUpdateItem, error) {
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
		return nil, err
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
	return items, nil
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
