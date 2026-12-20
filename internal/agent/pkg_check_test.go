package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

func TestParseAptUpgradable(t *testing.T) {
	// 真实 APT 输出：name/suite 之后的字段是新版本；已装版本取自方括号；
	// 仓库套件（noble-updates）绝非已装版本（P1-15）。
	out := "Listing...\nlinux-libc-dev/noble-updates 6.8.0-25.30 [upgradable from: 6.8.0-25.29]\ncurl/stable 8.5.0 [upgradable from: 8.4.0]\n"
	items := parseAptUpgradable(out)
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d: %+v", len(items), items)
	}
	if items[0].Name != "linux-libc-dev" || items[0].Version != "6.8.0-25.29" || items[0].New != "6.8.0-25.30" {
		t.Fatalf("bad item: %+v", items[0])
	}
	if items[1].Name != "curl" || items[1].Version != "8.4.0" || items[1].New != "8.5.0" {
		t.Fatalf("bad item: %+v", items[1])
	}
}

func TestParseAptUpgradableArchColumn(t *testing.T) {
	// 带架构列的标准 APT 输出：架构列不得污染 new_version（P1-15）。
	out := "curl/noble-updates 8.5.0-1ubuntu2 amd64 [upgradable from: 8.4.0-1ubuntu1]\n"
	items := parseAptUpgradable(out)
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %+v", items)
	}
	if items[0].Name != "curl" || items[0].New != "8.5.0-1ubuntu2" || items[0].Version != "8.4.0-1ubuntu1" {
		t.Fatalf("bad item with arch column: %+v", items[0])
	}
}

func TestWithCountPreservesFullCount(t *testing.T) {
	// 计数基于截断前的完整列表；恰 200 条不标 truncated（P1-15）。
	mk := func(n int) protocol.PackageUpdateCheck {
		items := make([]protocol.PackageUpdateItem, 0, n)
		for i := range n {
			items = append(items, protocol.PackageUpdateItem{Name: "p" + itoaAgent(i)})
		}
		return protocol.PackageUpdateCheck{Supported: true, Packages: items}
	}
	res := withCount(mk(200))
	if res.AvailableCount != 200 || res.Truncated || len(res.Packages) != 200 {
		t.Fatalf("exactly 200 must not truncate: %+v count=%d", res.Truncated, res.AvailableCount)
	}
	res = withCount(mk(201))
	if res.AvailableCount != 201 || !res.ListTruncated || res.Truncated || len(res.Packages) != pkgCheckMaxPackages {
		t.Fatalf("201 must keep full count and truncate list only: count=%d list_truncated=%v truncated=%v kept=%d", res.AvailableCount, res.ListTruncated, res.Truncated, len(res.Packages))
	}
}

func TestRunPkgUpdateCheckAptExitFailure(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, name string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		if name != "apt" {
			t.Fatalf("unexpected command %q", name)
		}
		return "", "", 100, 5, false, nil
	}
	if _, err := runPkgUpdateCheck(context.Background(), "apt"); err == nil {
		t.Fatal("expected error for apt exit 100")
	}
}

// TestJobPkgYumFallback 验证 P1-15：DNF 后端在 dnf 缺失的 YUM-only 主机回退
// yum -C check-update（检测到的后端必须有真实执行路径）。
func TestJobPkgYumFallback(t *testing.T) {
	origRunner := pkgCheckRunner
	origLook := pkgCheckLookPath
	t.Cleanup(func() { pkgCheckRunner = origRunner; pkgCheckLookPath = origLook })
	var gotName string
	pkgCheckRunner = func(_ context.Context, name string, args []string, _ ...string) (string, string, int, int64, bool, error) {
		gotName = name
		if len(args) != 2 || args[0] != "-C" || args[1] != "check-update" {
			t.Fatalf("unexpected args %v", args)
		}
		return "Last metadata expiration check: 0:01:00 ago.\n\nfirewall 1.2-1 fedora\n", "", 100, 5, false, nil
	}
	pkgCheckLookPath = func(name string) (string, error) {
		if name == "yum" {
			return "/usr/bin/yum", nil
		}
		return "", fmt.Errorf("exec: %q not found", name)
	}
	res, err := runPkgUpdateCheck(context.Background(), "dnf")
	if err != nil {
		t.Fatal(err)
	}
	if gotName != "yum" {
		t.Fatalf("yum-only host must fall back to yum, got %q", gotName)
	}
	if !res.Supported || len(res.Packages) != 1 || res.Packages[0].Name != "firewall" {
		t.Fatalf("bad yum check result: %+v", res)
	}
	// dnf 存在时仍用 dnf。
	pkgCheckLookPath = func(string) (string, error) { return "/usr/bin/x", nil }
	gotName = ""
	if _, err := runPkgUpdateCheck(context.Background(), "dnf"); err != nil {
		t.Fatal(err)
	}
	if gotName != "dnf" {
		t.Fatalf("dnf host must use dnf, got %q", gotName)
	}
}

func itoaAgent(i int) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	pos := len(b)
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(b[pos:])
}

func TestParseDnfCheckUpdate(t *testing.T) {
	// dnf check-update 输出：元数据行 + 空行 + 包行（name version repo）。
	out := "Last metadata expiration check: 1:23:45 ago.\n\nfirewall 1.2-1 fedora\nkernel 6.8.0 updates\n"
	items, incomplete := parseDnfCheckUpdate(out)
	if incomplete {
		t.Fatalf("clean output must not be incomplete: %+v", items)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d: %+v", len(items), items)
	}
	if items[0].Name != "firewall" || items[0].New != "1.2-1" || items[1].Name != "kernel" {
		t.Fatalf("bad items: %+v", items)
	}
}

// TestParseDnfCheckUpdateYumInformationalLines 验证 P1-15：YUM/DNF 信息输出
// （Loaded plugins、Loading mirror speeds 等多字段信息行）绝不混入包计数；
// 包记录必须满足 name[.arch] version repo 的记录形态（版本列含数字）。
func TestParseDnfCheckUpdateYumInformationalLines(t *testing.T) {
	out := "Loaded plugins: fastestmirror\n" +
		"Loading mirror speeds from cached hostfile\n" +
		"Last metadata expiration check: 0:00:01 ago.\n" +
		"Obsoleting Packages\n" +
		"Notice: 12 packages excluded\n" +
		strings.Repeat("-", 40) + "\n" +
		"nginx    1.24.0-1    base\n"
	items, incomplete := parseDnfCheckUpdate(out)
	if incomplete {
		t.Fatalf("informational lines must not mark output incomplete: %+v", items)
	}
	if len(items) != 1 || items[0].Name != "nginx" || items[0].New != "1.24.0-1" {
		t.Fatalf("informational lines must not count as packages: %+v", items)
	}
}

// TestParseDnfCheckUpdateMixedMalformed 验证 P1-15（R6）：有效记录与畸形包形态
// 残行混杂时返回 incomplete（计数绝不发布为精确值）；版本状信息散文行
// （"Notice 1.2 packages excluded"）同样计为畸形残行。
func TestParseDnfCheckUpdateMixedMalformed(t *testing.T) {
	// 反例 1：两字段残行与完整记录混杂。
	items, incomplete := parseDnfCheckUpdate("kernel.x86_64 6.8.0 updates\nexample.x86_64 2.0-1\n")
	if !incomplete || len(items) != 1 || items[0].Name != "kernel" {
		t.Fatalf("mixed malformed records must be incomplete: %+v %v", items, incomplete)
	}
	// 反例 2：版本状散文行。
	items, incomplete = parseDnfCheckUpdate("Notice 1.2 packages excluded\n")
	if !incomplete || len(items) != 0 {
		t.Fatalf("version-like prose line must be malformed: %+v %v", items, incomplete)
	}
	// 完整三字段记录 + 信息行：complete。
	items, incomplete = parseDnfCheckUpdate("Loading mirror speeds from cached hostfile\nkernel.x86_64 6.8.0 updates\n")
	if incomplete || len(items) != 1 {
		t.Fatalf("clean records with info lines must be complete: %+v %v", items, incomplete)
	}
}

// TestParseDnfCheckUpdateRecordShape 验证 P1-15：记录形态校验——带 arch 的
// 完整记录接受；字母开头的版本（v2.0-1）接受；无仓库列的两字段残行拒绝并
// 标记 incomplete（R6：混杂残行时计数不精确）。
func TestParseDnfCheckUpdateRecordShape(t *testing.T) {
	out := "kernel.x86_64 6.8.0 updates\n" +
		"example.x86_64 v2.0-1 updates\n" +
		"kernel.x86_64 6.8.0\n"
	items, incomplete := parseDnfCheckUpdate(out)
	if !incomplete {
		t.Fatal("two-field残行 must mark output incomplete")
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d: %+v", len(items), items)
	}
	if items[0].Name != "kernel" || items[0].New != "6.8.0" {
		t.Fatalf("bad item 0: %+v", items[0])
	}
	if items[1].Name != "example" || items[1].New != "v2.0-1" {
		t.Fatalf("bad item 1: %+v", items[1])
	}
}

// TestRunPkgUpdateCheckDnfExit100NoRecords 验证 P1-15：退出码 100（有更新）
// 与零解析记录矛盾时计数标记为不完整（Truncated），绝不发布精确零。
func TestRunPkgUpdateCheckDnfExit100NoRecords(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return "weird dnf5 output nobody parsed\n", "", 100, 3, false, nil
	}
	res, err := runPkgUpdateCheck(context.Background(), "dnf")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Packages) != 0 || !res.Truncated {
		t.Fatalf("exit 100 with zero records must mark count inexact: %+v", res)
	}
}

// TestRunPkgUpdateCheckStderrNotMerged 验证 P1-15：stderr 诊断（Loaded plugins
// 等）经 runner 独立通道返回，绝不与 stdout 包记录混合解析。
// TestRunPkgUpdateCheckDnfMixedMalformedListTruncated 验证 P1-15（R6/R7）：有效
// 记录与畸形包形态残行混杂时总数不完整——Truncated（计数下界）与
// ListTruncated（列表裁剪、总数精确）同时置位。
func TestRunPkgUpdateCheckDnfMixedMalformedListTruncated(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return "kernel.x86_64 6.8.0 updates\nexample.x86_64 2.0-1\n", "", 100, 3, false, nil
	}
	res, err := runPkgUpdateCheck(context.Background(), "dnf")
	if err != nil {
		t.Fatal(err)
	}
	res = withCount(res)
	if len(res.Packages) != 1 || res.Packages[0].Name != "kernel" {
		t.Fatalf("bad packages: %+v", res.Packages)
	}
	if !res.Truncated || !res.ListTruncated {
		t.Fatalf("mixed malformed records must mark count incomplete (Truncated) and list clipped: %+v", res)
	}
	if res.AvailableCount != 1 {
		t.Fatalf("count must reflect parsed records: %+v", res)
	}
}

// TestRunPkgUpdateCheckDnfRpmArchitectures 验证 P1-15（R7）：标准 RPM 架构
// 后缀（noarch/aarch64/i686/ppc64le 等）全部接受，tzdata.noarch 不再被当作
// 畸形残行。
func TestRunPkgUpdateCheckDnfRpmArchitectures(t *testing.T) {
	out := "tzdata.noarch 2026a-1 updates\nkernel.aarch64 6.8.0 updates\n" +
		"oldpkg.i686 1.0-1 updates\nppcbin.ppc64le 2.0-1 updates\nfirmware.s390x 3.0-1 updates\n"
	items, incomplete := parseDnfCheckUpdate(out)
	if incomplete {
		t.Fatalf("standard RPM architectures must be accepted: %+v", items)
	}
	if len(items) != 5 || items[0].Name != "tzdata" || items[0].New != "2026a-1" {
		t.Fatalf("bad items: %+v", items)
	}
}

// TestParseDnfCheckUpdateProseRejected 验证 P1-15（R7）：散文行（Notice 1.2
// packages）绝不接受为包记录，标记 incomplete。
func TestParseDnfCheckUpdateProseRejected(t *testing.T) {
	items, incomplete := parseDnfCheckUpdate("Notice 1.2 packages\nkernel.x86_64 6.8.0 updates\n")
	if !incomplete {
		t.Fatal("prose line must mark output incomplete")
	}
	if len(items) != 1 || items[0].Name != "kernel" {
		t.Fatalf("bad items: %+v", items)
	}
	// 无点号散文词同样拒绝。
	items, incomplete = parseDnfCheckUpdate("Dependencies resolved\nfoo 1.0-1 updates\n")
	if !incomplete || len(items) != 1 || items[0].Name != "foo" {
		t.Fatalf("prose without dot must be rejected: %+v %v", items, incomplete)
	}
}

// TestParseDnfCheckUpdateExtrasPrefixPackage 验证 P1-15（R8）：以信息关键词
// 开头的包记录（Extras-tools.noarch）绝不被信息行前缀匹配静默丢弃——关键词
// 后无显式分隔符（冒号/空白）即按包记录解析，计数精确。
func TestParseDnfCheckUpdateExtrasPrefixPackage(t *testing.T) {
	items, incomplete := parseDnfCheckUpdate("kernel.x86_64 6.8.0 updates\nExtras-tools.noarch 2.0-1 updates\n")
	if incomplete {
		t.Fatalf("extras-prefix package record must parse cleanly: %+v", items)
	}
	if len(items) != 2 {
		t.Fatalf("extras-prefix package must be counted, got %+v", items)
	}
	if items[1].Name != "Extras-tools" || items[1].New != "2.0-1" {
		t.Fatalf("bad extras-prefix item: %+v", items[1])
	}
	// 端到端：退出码 100 双记录 → 精确计数 2，绝不静默下钻为 1。
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return "kernel.x86_64 6.8.0 updates\nExtras-tools.noarch 2.0-1 updates\n", "", 100, 3, false, nil
	}
	res, err := runPkgUpdateCheck(context.Background(), "dnf")
	if err != nil {
		t.Fatal(err)
	}
	res = withCount(res)
	if len(res.Packages) != 2 || res.AvailableCount != 2 || res.Truncated {
		t.Fatalf("exact count must include extras-prefix record: %+v", res)
	}
}

// TestParseDnfCheckUpdateAmbiguousInfoKeywords 验证 P1-15（R9）：歧义单词信息
// 前缀行绝不静默丢弃——匹配包记录形态的（"Extras 2.0-1 updates"）照常计入
// 精确计数；不匹配完整信息头且形态不合格的（"Obsoleting 2.0-1 updates"）标记
// incomplete（计数只是下界）；完整信息头（"Obsoleting Packages"）仍然跳过。
func TestParseDnfCheckUpdateAmbiguousInfoKeywords(t *testing.T) {
	items, incomplete := parseDnfCheckUpdate("kernel.x86_64 6.8.0 updates\nExtras 2.0-1 updates\n")
	if incomplete {
		t.Fatalf("package-shaped Extras record must parse cleanly: %+v", items)
	}
	if len(items) != 2 || items[1].Name != "Extras" || items[1].New != "2.0-1" {
		t.Fatalf("ambiguous Extras record must be counted: %+v", items)
	}
	// 端到端：退出码 100 双记录 → 精确计数 2，绝不静默下钻为 1。
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return "kernel.x86_64 6.8.0 updates\nExtras 2.0-1 updates\n", "", 100, 3, false, nil
	}
	res, err := runPkgUpdateCheck(context.Background(), "dnf")
	if err != nil {
		t.Fatal(err)
	}
	res = withCount(res)
	if len(res.Packages) != 2 || res.AvailableCount != 2 || res.Truncated {
		t.Fatalf("exact count must include ambiguous Extras record: %+v", res)
	}
	// Obsoleting 歧义前缀不匹配完整信息头：标记 incomplete（计数下界）。
	items, incomplete = parseDnfCheckUpdate("kernel.x86_64 6.8.0 updates\nObsoleting 2.0-1 updates\n")
	if !incomplete {
		t.Fatalf("ambiguous Obsoleting record must mark incomplete: %+v", items)
	}
	// 完整信息头 "Obsoleting Packages" 与 "Extras" 分节头仍然静默跳过。
	items, incomplete = parseDnfCheckUpdate("Extras\nObsoleting Packages\nkernel.x86_64 6.8.0 updates\n")
	if incomplete || len(items) != 1 || items[0].Name != "kernel" {
		t.Fatalf("full info headers must stay skipped: %+v %v", items, incomplete)
	}
}

// TestParseDnfCheckUpdatePunctuationNameRejected 验证 P1-15（R8）：仓库 token
// 校验绝不当作包名语法——"@@@ 1.2 packages" 之类标点 token 拒绝并标记
// incomplete（计数只是下界）。
func TestParseDnfCheckUpdatePunctuationNameRejected(t *testing.T) {
	items, incomplete := parseDnfCheckUpdate("kernel.x86_64 6.8.0 updates\n@@@ 1.2 packages\n")
	if !incomplete {
		t.Fatal("punctuation-only package name must mark output incomplete")
	}
	if len(items) != 1 || items[0].Name != "kernel" {
		t.Fatalf("bad items: %+v", items)
	}
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return "kernel.x86_64 6.8.0 updates\n@@@ 1.2 packages\n", "", 100, 3, false, nil
	}
	res, err := runPkgUpdateCheck(context.Background(), "dnf")
	if err != nil {
		t.Fatal(err)
	}
	res = withCount(res)
	if len(res.Packages) != 1 || res.AvailableCount != 1 || !res.Truncated {
		t.Fatalf("punctuation name must be rejected with inexact count: %+v", res)
	}
}

func TestRunPkgUpdateCheckStderrNotMerged(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return "kernel 6.8.0 updates\n", "Loaded plugins: fastestmirror\nLast metadata expiration check: now.\n", 100, 7, false, nil
	}
	res, err := runPkgUpdateCheck(context.Background(), "dnf")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Packages) != 1 || res.Packages[0].Name != "kernel" {
		t.Fatalf("stderr must not pollute package records: %+v", res.Packages)
	}
}

func TestParsePacmanQu(t *testing.T) {
	items := parsePacmanQu("[sync] database is up to date\nlinux 6.8.1-1 -> 6.8.2-1\n")
	if len(items) != 1 || items[0].Name != "linux" || items[0].Version != "6.8.1-1" || items[0].New != "6.8.2-1" {
		t.Fatalf("bad items: %+v", items)
	}
}

func TestParseApkOlder(t *testing.T) {
	items := parseApkOlder("musl-1.2.4-r2 < 1.2.5-r0\nopenssl3-3.1.4-r5 < 3.2.0-r0\n")
	if len(items) != 2 || items[0].Name != "musl-1.2.4-r2" || items[1].New != "3.2.0-r0" {
		t.Fatalf("bad items: %+v", items)
	}
}

func TestParseZypperListUpdates(t *testing.T) {
	out := "| S | Name     | Type    | Version | Arch    | Repository |\n" +
		"|   | kernel   | package | 6.8.0   | x86_64  | SLE-Repo   |\n" +
		"|   | zsh      | package | 5.9     | x86_64  | SLE-Repo   |\n"
	items := parseZypperListUpdates(out)
	if len(items) != 2 || items[0].Name != "kernel" || items[0].New != "6.8.0" {
		t.Fatalf("bad items: %+v", items)
	}
}

func TestParseBrewOutdated(t *testing.T) {
	out := `{"formulae":[{"name":"wget","installed_versions":["1.21.3"],"current_version":"1.22.0"}],"casks":[{"name":"firefox","installed_versions":["120.0"],"current_version":"121.0"}]}`
	items, err := parseBrewOutdated(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Name != "wget" || items[0].New != "1.22.0" || items[1].Name != "firefox" {
		t.Fatalf("bad items: %+v", items)
	}
	// P1-15：畸形/截断 JSON 显式报错，绝不当作零更新。
	if _, err := parseBrewOutdated(`{"formulae":[{"name":"wp`); err == nil {
		t.Fatal("malformed brew JSON must error")
	}
}

func TestRunPkgUpdateCheckDnfExit100IsUpdates(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, name string, args []string, _ ...string) (string, string, int, int64, bool, error) {
		if name != "dnf" {
			t.Fatalf("unexpected command %q", name)
		}
		return "Last metadata expiration check: now.\n\nnginx 1.24.0-1 bookworm\n", "", 100, 12, false, nil
	}
	res, err := runPkgUpdateCheck(context.Background(), "dnf")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Supported || len(res.Packages) != 1 || res.Packages[0].Name != "nginx" {
		t.Fatalf("bad result: %+v", res)
	}
}

func TestRunPkgUpdateCheckDnfOtherExitIsError(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return "boom\n", "", 1, 3, false, nil
	}
	if _, err := runPkgUpdateCheck(context.Background(), "dnf"); err == nil {
		t.Fatal("expected error for dnf exit 1")
	}
}

func TestHandlePkgCheckUpdatesUnsupportedManager(t *testing.T) {
	resp := handlePkgCheckUpdates(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionPkgCheckUpdates,
		Params: map[string]any{"manager": "nosuchmanager"},
	}, nil)
	if !resp.OK {
		t.Fatalf("expected OK unsupported result: %+v", resp)
	}
	raw, ok := resp.Data["pkg_check"].(protocol.PackageUpdateCheck)
	if !ok {
		t.Fatalf("missing pkg_check data: %+v", resp.Data)
	}
	if raw.Supported || !strings.Contains(raw.UnavailableReason, "不支持") {
		t.Fatalf("bad unsupported result: %+v", raw)
	}
}

// TestBoundedBufferOverflowRecorded 验证 P1-15：超出上限的输出显式记录溢出
// 状态，绝不静默丢弃。
func TestBoundedBufferOverflowRecorded(t *testing.T) {
	var b boundedBuffer = boundedBuffer{max: 8}
	if _, err := b.Write([]byte("12345678")); err != nil {
		t.Fatal(err)
	}
	if b.overflowed {
		t.Fatal("exact fit must not overflow")
	}
	if _, err := b.Write([]byte("9")); err != nil {
		t.Fatal(err)
	}
	if !b.overflowed {
		t.Fatal("overflow not recorded")
	}
	if b.String() != "12345678" {
		t.Fatalf("buffer corrupted: %q", b.String())
	}
	// 满缓冲后继续写入同样记溢出。
	var c boundedBuffer = boundedBuffer{max: 4}
	_, _ = c.Write([]byte("abcd"))
	_, _ = c.Write([]byte("efgh"))
	if !c.overflowed {
		t.Fatal("full-buffer overflow not recorded")
	}
}

// TestRunPkgUpdateCheckOverflowMarksTruncated 验证 P1-15：命令输出溢出时
// Truncated 显式置位（计数仅是下界）。
func TestRunPkgUpdateCheckOverflowMarksTruncated(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return strings.Repeat("curl/noble 8.5.0 [upgradable from: 8.4.0]\n", 5000), "", 0, 9, true, nil
	}
	res, err := runPkgUpdateCheck(context.Background(), "apt")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated {
		t.Fatalf("overflow must mark truncated: %+v", res)
	}
}

// TestHandlePkgCheckUpdatesExecFailureDistinct 验证 P1-15/P1-16：执行失败与
// 后端不可用显式区分——执行失败回 OK=false + Code=pkg_check_failed。
func TestHandlePkgCheckUpdatesExecFailureDistinct(t *testing.T) {
	orig := pkgCheckRunner
	t.Cleanup(func() { pkgCheckRunner = orig })
	// apt 可解析（ResolvePkgManager 走 getPkgManager 白名单，不依赖探测）。
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return "", "", -1, 1, false, context.DeadlineExceeded
	}
	resp := handlePkgCheckUpdates(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionPkgCheckUpdates,
		Params: map[string]any{"manager": "apt"},
	}, nil)
	if resp.OK {
		t.Fatalf("exec failure must not be OK: %+v", resp)
	}
	if resp.Code != "pkg_check_failed" {
		t.Fatalf("bad code: %+v", resp)
	}
	// brew 畸形 JSON → 执行失败语义（绝非零更新 unsupported）。
	pkgCheckRunner = func(_ context.Context, _ string, _ []string, _ ...string) (string, string, int, int64, bool, error) {
		return `{"formulae":[{"name":"wp`, "", 0, 2, false, nil
	}
	resp = handlePkgCheckUpdates(context.Background(), protocol.CommandRequest{
		Action: protocol.ActionPkgCheckUpdates,
		Params: map[string]any{"manager": "brew"},
	}, nil)
	if resp.OK || resp.Code != "pkg_check_failed" || !strings.Contains(resp.Error, "解析失败") {
		t.Fatalf("malformed brew must be exec failure: %+v", resp)
	}
}
