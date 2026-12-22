package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
)

func init() {
	registerPkgManager(&dnfPkgBackend{})
}

type dnfEnv struct {
	reposDir      string
	osReleasePath string
	hasDnf        bool
	hasYum        bool
	goos          string
	goarch        string
	runUpdateFn   func(context.Context) (string, int64, error)
}

func defaultDnfEnv() dnfEnv {
	_, dnfErr := exec.LookPath("dnf")
	_, yumErr := exec.LookPath("yum")
	return dnfEnv{
		reposDir:      "/etc/yum.repos.d",
		osReleasePath: "/etc/os-release",
		hasDnf:        dnfErr == nil,
		hasYum:        yumErr == nil,
		goos:          runtime.GOOS,
		goarch:        runtime.GOARCH,
		runUpdateFn:   RunDnfUpdate,
	}
}

func (e dnfEnv) updateCmd() string {
	if e.hasDnf {
		return "dnf makecache"
	}
	if e.hasYum {
		return "yum makecache"
	}
	return "dnf makecache"
}

func (e dnfEnv) updateFn() func(context.Context) (string, int64, error) {
	if e.runUpdateFn != nil {
		return e.runUpdateFn
	}
	return RunDnfUpdate
}

type dnfPkgBackend struct{}

func (d *dnfPkgBackend) ID() string    { return "dnf" }
func (d *dnfPkgBackend) Label() string { return "DNF / YUM (RHEL 系)" }

func (d *dnfPkgBackend) UpdateCmd() string {
	return defaultDnfEnv().updateCmd()
}

func (d *dnfPkgBackend) Detect(_ context.Context) bool {
	return detectDnfWithEnv(defaultDnfEnv())
}

func detectDnfWithEnv(env dnfEnv) bool {
	if env.goos != "linux" {
		return false
	}
	st, err := os.Stat(env.reposDir)
	if err != nil || !st.IsDir() {
		return false
	}
	return env.hasDnf || env.hasYum
}

func (d *dnfPkgBackend) CollectSnapshot(ctx context.Context) PkgSourcesSnapshot {
	return collectDnfSnapshotWithEnv(ctx, defaultDnfEnv())
}

func (d *dnfPkgBackend) PreviewMirror(ctx context.Context, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	return previewDnfMirrorWithEnv(ctx, defaultDnfEnv(), req)
}

func (d *dnfPkgBackend) ApplyMirror(ctx context.Context, req PkgMirrorRequest) (map[string]any, error) {
	return applyDnfMirrorWithEnv(ctx, defaultDnfEnv(), req)
}

func (d *dnfPkgBackend) SaveFile(ctx context.Context, path, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	return saveDnfRepoFileWithEnv(ctx, defaultDnfEnv(), path, content, runUpdate, rollbackOnError)
}

func (d *dnfPkgBackend) DeleteFile(ctx context.Context, path string) (map[string]any, error) {
	return deleteDnfRepoFileWithEnv(ctx, defaultDnfEnv(), path)
}

func (d *dnfPkgBackend) RunUpdate(ctx context.Context) (string, int64, error) {
	return RunDnfUpdate(ctx)
}

// RunDnfUpdate executes `dnf makecache` (or `yum makecache` if dnf is absent) non-interactively.
func RunDnfUpdate(ctx context.Context) (string, int64, error) {
	if _, err := exec.LookPath("dnf"); err == nil {
		return runPkgCmd(ctx, "dnf", "makecache")
	}
	if _, err := exec.LookPath("yum"); err == nil {
		return runPkgCmd(ctx, "yum", "makecache")
	}
	return runPkgCmd(ctx, "dnf", "makecache")
}

// BuiltinDnfMirrorPresets returns the curated list of DNF / YUM mirror providers.
func BuiltinDnfMirrorPresets() []PkgMirrorPreset {
	return []PkgMirrorPreset{
		{
			ID:          "tuna",
			Name:        "清华大学 TUNA",
			Host:        "mirrors.tuna.tsinghua.edu.cn",
			Description: "教育网与公网高速镜像，支持 Rocky / Alma / CentOS / Fedora / EPEL / openEuler",
			SupportsTLS: true,
		},
		{
			ID:          "ustc",
			Name:        "中科大 USTC",
			Host:        "mirrors.ustc.edu.cn",
			Description: "中国科学技术大学开源镜像站，支持 Rocky / Alma / CentOS / Fedora / EPEL / openEuler",
			SupportsTLS: true,
		},
		{
			ID:          "aliyun",
			Name:        "阿里云镜像",
			Host:        "mirrors.aliyun.com",
			Description: "阿里云 BGP 多线 CDN 加速，支持 Rocky / Alma / CentOS / Fedora / EPEL / Anolis",
			SupportsTLS: true,
		},
		{
			ID:          "huaweicloud",
			Name:        "华为云镜像",
			Host:        "repo.huaweicloud.com",
			Description: "华为云官方开源镜像站，支持 Rocky / Alma / CentOS / Fedora / EPEL / openEuler",
			SupportsTLS: true,
		},
		{
			ID:          "tencent",
			Name:        "腾讯云镜像",
			Host:        "mirrors.cloud.tencent.com",
			Description: "腾讯云高速软件源镜像，支持 Rocky / Alma / CentOS / Fedora / EPEL",
			SupportsTLS: true,
		},
		{
			ID:          "163",
			Name:        "网易 163 镜像",
			Host:        "mirrors.163.com",
			Description: "网易开源镜像站，支持 Rocky / Alma / CentOS / Fedora / EPEL",
			SupportsTLS: true,
		},
		{
			ID:          "official",
			Name:        "官方默认源",
			Host:        "dl.rockylinux.org / mirror.stream.centos.org / mirrors.fedoraproject.org",
			Description: "恢复发行版上游官方软件源或 mirrorlist / metalink",
			SupportsTLS: true,
		},
	}
}

var validDnfRepoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.repo$`)
var dnfVarPattern = regexp.MustCompile(`\$\{[A-Za-z0-9_]+\}|\$[A-Za-z0-9_]+`)

// ValidateDnfRepoPath verifies that rawPath targets <reposDir>/<safe-name>.repo without symlinks or traversal.
func ValidateDnfRepoPath(reposDir, rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("请指定 .repo 软件源文件路径")
	}
	cleanDir := filepath.Clean(reposDir)
	cleanPath := filepath.Clean(trimmed)
	if filepath.Dir(cleanPath) != cleanDir {
		return "", fmt.Errorf("仅允许操作 %s 目录下的 .repo 文件", cleanDir)
	}
	base := filepath.Base(cleanPath)
	if !validDnfRepoName.MatchString(base) {
		return "", fmt.Errorf("文件名 %q 无效，仅允许字母、数字、点、下划线和连字符，且必须以 .repo 结尾", base)
	}
	if st, err := os.Lstat(cleanPath); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%s 是符号链接，拒绝操作", cleanPath)
		}
		if !st.Mode().IsRegular() {
			return "", fmt.Errorf("%s 不是普通文件，拒绝操作", cleanPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("检查文件 %s 失败: %w", cleanPath, err)
	}
	return cleanPath, nil
}

func dnfCapabilities() PkgCapabilities {
	return PkgCapabilities{
		CanCreateFile:    true,
		CanDeleteFile:    true,
		NewFileFormats:   []string{"repo"},
		SupportsProtocol: true,
		SupportsTemplate: false,
	}
}

func collectDnfSnapshotWithEnv(_ context.Context, env dnfEnv) PkgSourcesSnapshot {
	osInfo := readGenericOSRelease(env.osReleasePath)
	if env.goarch != "" {
		osInfo.Arch = env.goarch
	} else if osInfo.Arch == "" {
		osInfo.Arch = runtime.GOARCH
	}

	snap := PkgSourcesSnapshot{
		Manager:       "dnf",
		ManagerLabel:  "DNF / YUM (RHEL 系)",
		UpdateCmd:     env.updateCmd(),
		OS:            osInfo,
		Files:         []PkgSourceFile{},
		ActiveMirrors: []string{},
		Presets:       BuiltinDnfMirrorPresets(),
		Capabilities:  dnfCapabilities(),
	}

	if env.goos != "linux" {
		snap.Supported = false
		snap.UnsupportedMsg = fmt.Sprintf("当前节点操作系统为 %s，仅 Linux RHEL 系发行版支持 DNF / YUM 软件源管理", env.goos)
		return snap
	}

	dirSt, dirErr := os.Stat(env.reposDir)
	if dirErr != nil || !dirSt.IsDir() {
		snap.Supported = false
		snap.UnsupportedMsg = fmt.Sprintf("未检测到 %s 目录，当前系统可能不是 RHEL / Rocky / Alma / CentOS / Fedora 系发行版", env.reposDir)
		return snap
	}

	if !env.hasDnf && !env.hasYum {
		snap.Supported = false
		snap.UnsupportedMsg = "系统未安装 dnf 或 yum 命令，无法管理软件源"
		return snap
	}

	snap.Supported = true

	dirEntries, err := os.ReadDir(env.reposDir)
	if err == nil {
		var names []string
		for _, de := range dirEntries {
			if de.IsDir() {
				continue
			}
			name := de.Name()
			if strings.HasSuffix(name, ".repo") {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			fullPath := filepath.Join(env.reposDir, name)
			raw, rErr := os.ReadFile(fullPath)
			if rErr != nil {
				continue
			}
			content := string(raw)
			snap.Files = append(snap.Files, PkgSourceFile{
				Path:      fullPath,
				Name:      name,
				Format:    "ini",
				IsMain:    false,
				Exists:    true,
				CanDelete: true,
				Content:   content,
				Entries:   ParseDnfRepoContent(content),
			})
		}
	}

	snap.ActiveMirrors = CollectUniqueMirrorHosts(snap.Files)
	return snap
}

type dnfSection struct {
	Name      string
	StartLine int
	Lines     []string
}

func splitDnfSections(content string) (preamble []string, sections []dnfSection) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var cur *dnfSection
	for idx, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if secName, ok := parseDnfSectionHeader(trimmed); ok {
			if cur != nil {
				sections = append(sections, *cur)
			}
			cur = &dnfSection{
				Name:      secName,
				StartLine: idx + 1,
				Lines:     []string{raw},
			}
			continue
		}
		if cur == nil {
			preamble = append(preamble, raw)
		} else {
			cur.Lines = append(cur.Lines, raw)
		}
	}
	if cur != nil {
		sections = append(sections, *cur)
	}
	return preamble, sections
}

func parseDnfSectionHeader(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	closeIdx := strings.IndexByte(trimmed, ']')
	if closeIdx <= 1 {
		return "", false
	}
	trailing := strings.TrimSpace(trimmed[closeIdx+1:])
	if trailing != "" && !strings.HasPrefix(trailing, "#") && !strings.HasPrefix(trailing, ";") {
		return "", false
	}
	name := strings.TrimSpace(trimmed[1:closeIdx])
	if name == "" {
		return "", false
	}
	return name, true
}

var commaURLSep = regexp.MustCompile(`,+(?:https?://|ftp://|file:/)`)

func splitDnfListValues(val string) []string {
	var out []string
	for _, field := range strings.Fields(val) {
		field = strings.Trim(field, ",")
		if field == "" {
			continue
		}
		locs := commaURLSep.FindAllStringIndex(field, -1)
		if len(locs) == 0 {
			out = append(out, field)
			continue
		}
		start := 0
		for _, loc := range locs {
			part := strings.TrimRight(field[start:loc[0]], ",")
			if part != "" {
				out = append(out, part)
			}
			// Advance past leading commas to the scheme start.
			schemeStart := loc[0]
			for schemeStart < loc[1] && field[schemeStart] == ',' {
				schemeStart++
			}
			start = schemeStart
		}
		if tail := strings.TrimRight(field[start:], ","); tail != "" {
			out = append(out, tail)
		}
	}
	return out
}

func parseDnfEnabledValue(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func trimSectionRawLines(lines []string) string {
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return strings.Join(lines[:end], "\n")
}

// ParseDnfRepoContent parses DNF/YUM .repo INI sections into structured PkgSourceEntry items.
func ParseDnfRepoContent(content string) []PkgSourceEntry {
	_, sections := splitDnfSections(content)
	entries := make([]PkgSourceEntry, 0, len(sections))

	for _, sec := range sections {
		entry := PkgSourceEntry{
			Line:    sec.StartLine,
			Format:  "ini",
			Enabled: true,
			Section: sec.Name,
			Types:   []string{"rpm"},
			URIs:    []string{},
			Suites:  []string{},
			Raw:     trimSectionRawLines(sec.Lines),
		}

		var baseurls, mirrorlists, metalinks, gpgkeys []string
		lastKey := ""
		for _, raw := range sec.Lines[1:] {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				lastKey = ""
				continue
			}
			if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
				continue
			}
			if (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")) && lastKey != "" {
				switch lastKey {
				case "baseurl":
					baseurls = append(baseurls, splitDnfListValues(trimmed)...)
				case "mirrorlist":
					mirrorlists = append(mirrorlists, splitDnfListValues(trimmed)...)
				case "metalink":
					metalinks = append(metalinks, splitDnfListValues(trimmed)...)
				case "gpgkey":
					gpgkeys = append(gpgkeys, splitDnfListValues(trimmed)...)
				case "name":
					if entry.Name != "" {
						entry.Name += " " + trimmed
					} else {
						entry.Name = trimmed
					}
				}
				continue
			}

			k, v, ok := strings.Cut(trimmed, "=")
			if !ok {
				lastKey = ""
				continue
			}
			key := strings.ToLower(strings.TrimSpace(k))
			val := strings.TrimSpace(v)
			lastKey = key

			switch key {
			case "name":
				entry.Name = val
			case "enabled":
				entry.Enabled = parseDnfEnabledValue(val)
			case "baseurl":
				baseurls = append(baseurls, splitDnfListValues(val)...)
			case "mirrorlist":
				mirrorlists = append(mirrorlists, splitDnfListValues(val)...)
			case "metalink":
				metalinks = append(metalinks, splitDnfListValues(val)...)
			case "gpgkey":
				gpgkeys = append(gpgkeys, splitDnfListValues(val)...)
			}
		}

		entry.URIs = append(entry.URIs, baseurls...)
		entry.URIs = append(entry.URIs, mirrorlists...)
		entry.URIs = append(entry.URIs, metalinks...)
		if len(gpgkeys) > 0 {
			entry.SignedBy = strings.Join(gpgkeys, " ")
		}
		entries = append(entries, entry)
	}
	return entries
}

// validateDnfRepoEntry validates the key=value body lines of one .repo section
// (lines[0] is the section header and is skipped, mirroring the original loop) and
// returns line-level diagnostics. It does not emit section-header diagnostics; those
// stay in ValidateDnfRepoContent. The pending-baseurl (empty baseurl) rule and the
// isValidDnfRepoURL gate are preserved exactly, including evaluation order.
func validateDnfRepoEntry(startLine int, lines []string) []PkgDiagnostic {
	var diags []PkgDiagnostic

	lastKey := ""
	pendingBaseurlLine := 0
	pendingBaseurlHasVal := false

	flushPendingBaseurl := func() {
		if pendingBaseurlLine > 0 && !pendingBaseurlHasVal {
			diags = append(diags, PkgDiagnostic{
				Line:     pendingBaseurlLine,
				Severity: "error",
				Message:  "baseurl 不能为空",
			})
		}
		pendingBaseurlLine = 0
		pendingBaseurlHasVal = false
	}

	lineNumAt := func(i int) int { return startLine + 1 + i }

	for i, raw := range lines[1:] {
		lineNum := lineNumAt(i)
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			flushPendingBaseurl()
			lastKey = ""
			continue
		}
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}

		if strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t") {
			if lastKey == "baseurl" || lastKey == "gpgkey" {
				tokens := splitDnfListValues(trimmed)
				if lastKey == "baseurl" {
					for _, tok := range tokens {
						pendingBaseurlHasVal = true
						if !isValidDnfRepoURL(tok) {
							diags = append(diags, PkgDiagnostic{
								Line:     lineNum,
								Severity: "error",
								Message:  fmt.Sprintf("无效的 baseurl 地址: %s", tok),
							})
						}
					}
				}
				continue
			}
			if !strings.Contains(trimmed, "=") {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "配置行缺少 '=' 分隔符 (key=value)",
				})
				continue
			}
		}

		flushPendingBaseurl()

		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			lastKey = ""
			diags = append(diags, PkgDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  "配置行缺少 '=' 分隔符 (key=value)",
			})
			continue
		}

		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		if key == "" {
			lastKey = ""
			diags = append(diags, PkgDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  "配置项键名不能为空",
			})
			continue
		}

		lastKey = key
		switch key {
		case "baseurl":
			pendingBaseurlLine = lineNum
			tokens := splitDnfListValues(val)
			if len(tokens) > 0 {
				pendingBaseurlHasVal = true
				for _, tok := range tokens {
					if !isValidDnfRepoURL(tok) {
						diags = append(diags, PkgDiagnostic{
							Line:     lineNum,
							Severity: "error",
							Message:  fmt.Sprintf("无效的 baseurl 地址: %s", tok),
						})
					}
				}
			}
		case "mirrorlist", "metalink":
			tokens := splitDnfListValues(val)
			if len(tokens) == 0 {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  fmt.Sprintf("%s 地址不能为空", key),
				})
			} else {
				for _, tok := range tokens {
					if !isValidDnfRepoURL(tok) {
						diags = append(diags, PkgDiagnostic{
							Line:     lineNum,
							Severity: "error",
							Message:  fmt.Sprintf("无效的 %s 地址: %s", key, tok),
						})
					}
				}
			}
		}
	}

	flushPendingBaseurl()
	return diags
}

// ValidateDnfRepoContent validates .repo INI syntax and returns line-level diagnostics.
//
// Structure: the outer loop handles section headers (including malformed ones, which
// only splitDnfSections would reject) and pre-section body lines; each valid section's
// key=value body is delegated to validateDnfRepoEntry. Diagnostic order is preserved:
// a section's body diagnostics are flushed (including the trailing empty-baseurl check)
// before the next header's diagnostics are emitted, matching the original single-pass
// loop.
func ValidateDnfRepoContent(content string) []PkgDiagnostic {
	var diags []PkgDiagnostic
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	inSection := false
	curStart := 0
	var curLines []string

	flushSection := func() {
		if curLines != nil {
			diags = append(diags, validateDnfRepoEntry(curStart, curLines)...)
			curLines = nil
		}
	}

	for idx, raw := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			if inSection {
				curLines = append(curLines, raw)
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			if inSection {
				curLines = append(curLines, raw)
			}
			continue
		}

		if strings.HasPrefix(trimmed, "[") {
			wasInSection := inSection
			flushSection()
			closeIdx := strings.IndexByte(trimmed, ']')
			if closeIdx < 0 {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "section 头缺少闭合括号 ']'",
				})
				// Malformed header mid-file: keep consuming body lines (lastKey reset),
				// mirroring the original single-pass loop.
				if wasInSection {
					inSection = true
					curStart = lineNum
					curLines = []string{raw}
				}
				continue
			}
			secName := strings.TrimSpace(trimmed[1:closeIdx])
			if secName == "" {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "section 名称不能为空",
				})
				if wasInSection {
					inSection = true
					curStart = lineNum
					curLines = []string{raw}
				}
				continue
			}
			trailing := strings.TrimSpace(trimmed[closeIdx+1:])
			if trailing != "" && !strings.HasPrefix(trailing, "#") && !strings.HasPrefix(trailing, ";") {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "section 头 ']' 后存在无效字符",
				})
				if wasInSection {
					inSection = true
					curStart = lineNum
					curLines = []string{raw}
				}
				continue
			}
			inSection = true
			curStart = lineNum
			curLines = []string{raw}
			continue
		}

		if !inSection {
			diags = append(diags, PkgDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  "配置项必须位于 [section] 段落之后",
			})
			continue
		}

		curLines = append(curLines, raw)
	}

	flushSection()
	return diags
}

func isValidDnfRepoURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	if strings.HasPrefix(raw, "file:/") {
		return len(raw) > len("file:/")
	}
	sanitized := dnfVarPattern.ReplaceAllString(raw, "var")
	u, err := url.Parse(sanitized)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ftp":
		return u.Host != ""
	default:
		return false
	}
}

func resolveDnfMirrorRoot(req PkgMirrorRequest) (rootURL string, isOfficial bool, err error) {
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto != "http" {
		proto = "https"
	}

	presetID := strings.ToLower(strings.TrimSpace(req.PresetID))
	if presetID == "" {
		return "", false, fmt.Errorf("请选择镜像源预设")
	}
	if presetID == "official" {
		return proto, true, nil
	}
	if presetID == "custom" {
		base, err := validateCustomBaseURL(req.CustomBaseURL)
		if err != nil {
			return "", false, err
		}
		low := strings.ToLower(base)
		for _, suffix := range []string{"/rocky", "/almalinux", "/centos-stream", "/centos-vault", "/centos", "/fedora", "/epel", "/openeuler", "/anolis"} {
			if strings.HasSuffix(low, suffix) {
				base = base[:len(base)-len(suffix)]
				break
			}
		}
		return base, false, nil
	}
	for _, p := range BuiltinDnfMirrorPresets() {
		if p.ID == presetID {
			return fmt.Sprintf("%s://%s", proto, p.Host), false, nil
		}
	}
	return "", false, fmt.Errorf("未知的镜像源预设: %s", presetID)
}

func parseCommentedKeyVal(raw string) (prefixHashes, key, val string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, ";") {
		return "", "", "", false
	}
	stripped := strings.TrimLeft(trimmed, "#; \t")
	k, v, hasEq := strings.Cut(stripped, "=")
	if !hasEq {
		return "", "", "", false
	}
	keyLow := strings.ToLower(strings.TrimSpace(k))
	if keyLow != "baseurl" && keyLow != "mirrorlist" && keyLow != "metalink" {
		return "", "", "", false
	}
	return "#", keyLow, strings.TrimSpace(v), true
}

func rewriteDnfFile(content string, mirrorRoot string, isOfficial bool, proto string) (after string, changed bool, matched int) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	preamble, sections := splitDnfSections(normalized)
	if len(sections) == 0 {
		return content, false, 0
	}

	var outLines []string
	outLines = append(outLines, preamble...)

	for _, sec := range sections {
		newLines, secChanged, secMatched := rewriteDnfSection(sec, mirrorRoot, isOfficial, proto)
		outLines = append(outLines, newLines...)
		if secChanged {
			changed = true
		}
		if secMatched {
			matched++
		}
	}

	res := strings.Join(outLines, "\n")
	if strings.HasSuffix(normalized, "\n") && !strings.HasSuffix(res, "\n") {
		res += "\n"
	}
	return res, changed, matched
}

type dnfSecLine struct {
	raw       string
	commented bool
	key       string // lowercase key if active or commented baseurl/mirrorlist/metalink
	val       string
	isCont    bool
	isHeader  bool
	hasActive bool
}

func parseDnfSectionLines(lines []string) []dnfSecLine {
	parsed := make([]dnfSecLine, 0, len(lines))
	lastActiveKey := ""
	for i, raw := range lines {
		if i == 0 {
			parsed = append(parsed, dnfSecLine{raw: raw, isHeader: true})
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			lastActiveKey = ""
			parsed = append(parsed, dnfSecLine{raw: raw})
			continue
		}
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			if _, ck, cv, ok := parseCommentedKeyVal(raw); ok {
				parsed = append(parsed, dnfSecLine{
					raw:       raw,
					commented: true,
					key:       ck,
					val:       cv,
				})
				continue
			}
			parsed = append(parsed, dnfSecLine{raw: raw, commented: true})
			continue
		}
		if (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")) && lastActiveKey != "" {
			parsed = append(parsed, dnfSecLine{
				raw:       raw,
				key:       lastActiveKey,
				val:       trimmed,
				isCont:    true,
				hasActive: true,
			})
			continue
		}
		if k, v, ok := strings.Cut(trimmed, "="); ok {
			keyLow := strings.ToLower(strings.TrimSpace(k))
			lastActiveKey = keyLow
			parsed = append(parsed, dnfSecLine{
				raw:       raw,
				key:       keyLow,
				val:       strings.TrimSpace(v),
				hasActive: true,
			})
			continue
		}
		lastActiveKey = ""
		parsed = append(parsed, dnfSecLine{raw: raw})
	}
	return parsed
}

func rewriteDnfSection(sec dnfSection, mirrorRoot string, isOfficial bool, proto string) ([]string, bool, bool) {
	items := parseDnfSectionLines(sec.Lines)
	plan := planDnfSectionRewrite(sec, items, mirrorRoot, isOfficial, proto)
	if plan.skip {
		return sec.Lines, false, false
	}

	activeBaseurls := plan.activeBaseurls
	newBaseURL := plan.newBaseURL
	canBuildBaseURL := plan.canBuildBaseURL
	hasAnyMirrorDirective := plan.hasAnyMirrorDirective
	hasBaseurlLine := plan.hasBaseurlLine

	var out []string
	changed := false
	wroteActiveBaseurl := false

	for i := 0; i < len(items); i++ {
		it := items[i]

		if it.isHeader {
			out = append(out, it.raw)
			continue
		}

		// Skip continuation lines of an active baseurl that we already rewrote.
		if it.isCont && it.key == "baseurl" && wroteActiveBaseurl {
			changed = true
			continue
		}

		if isOfficial {
			// Restoring to official upstream:
			if (it.key == "mirrorlist" || it.key == "metalink") && it.commented {
				uncommented := fmt.Sprintf("%s=%s", it.key, it.val)
				out = append(out, uncommented)
				if uncommented != it.raw {
					changed = true
				}
				continue
			}
			if it.key == "baseurl" && it.hasActive && !it.isCont {
				if hasAnyMirrorDirective {
					// Official uses mirrorlist/metalink; comment out baseurl (rewritten to official if known).
					valOut := it.val
					if canBuildBaseURL {
						valOut = newBaseURL
					}
					commented := fmt.Sprintf("# baseurl=%s", valOut)
					out = append(out, commented)
					wroteActiveBaseurl = true
					changed = true
					continue
				}
				if canBuildBaseURL {
					rebuilt := fmt.Sprintf("baseurl=%s", newBaseURL)
					out = append(out, rebuilt)
					wroteActiveBaseurl = true
					if rebuilt != it.raw {
						changed = true
					}
					continue
				}
			}
			out = append(out, it.raw)
			continue
		}

		// Switching to a mirror (non-official):
		if (it.key == "mirrorlist" || it.key == "metalink") && it.hasActive && !it.isCont {
			commented := "# " + strings.TrimSpace(it.raw)
			out = append(out, commented)
			changed = true
			if !hasBaseurlLine && !wroteActiveBaseurl {
				out = append(out, fmt.Sprintf("baseurl=%s", newBaseURL))
				wroteActiveBaseurl = true
			}
			continue
		}

		if it.key == "mirrorlist" || it.key == "metalink" {
			out = append(out, it.raw)
			if it.commented && !hasBaseurlLine && !wroteActiveBaseurl {
				out = append(out, fmt.Sprintf("baseurl=%s", newBaseURL))
				wroteActiveBaseurl = true
				changed = true
			}
			continue
		}

		if it.key == "baseurl" && !it.isCont {
			if it.hasActive || (it.commented && len(activeBaseurls) == 0 && !wroteActiveBaseurl) {
				rebuilt := fmt.Sprintf("baseurl=%s", newBaseURL)
				out = append(out, rebuilt)
				wroteActiveBaseurl = true
				if rebuilt != it.raw {
					changed = true
				}
				continue
			}
		}

		out = append(out, it.raw)
	}

	return out, changed, true
}

func buildDnfMirrorPlan(snap PkgSourcesSnapshot, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	if !snap.Supported {
		return nil, fmt.Errorf("%s", snap.UnsupportedMsg)
	}
	mirrorRoot, isOfficial, err := resolveDnfMirrorRoot(req)
	if err != nil {
		return nil, err
	}
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto != "http" {
		proto = "https"
	}

	plan := &PkgMirrorPlan{
		Changes: []PkgPlannedFileChange{},
	}

	totalMatched := 0
	for _, f := range snap.Files {
		if !f.Exists {
			continue
		}
		after, changed, matched := rewriteDnfFile(f.Content, mirrorRoot, isOfficial, proto)
		totalMatched += matched
		if changed {
			plan.Changes = append(plan.Changes, PkgPlannedFileChange{
				Path:          f.Path,
				Action:        "update",
				BeforeContent: f.Content,
				AfterContent:  after,
				Changed:       true,
				Summary:       fmt.Sprintf("更新 %s 中的软件源配置", f.Name),
			})
		}
	}

	if totalMatched == 0 {
		plan.Warnings = append(plan.Warnings, "未检测到可自动替换的发行版官方或镜像仓库（第三方仓库保持不变）")
	}

	return plan, nil
}

func previewDnfMirrorWithEnv(ctx context.Context, env dnfEnv, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	snap := collectDnfSnapshotWithEnv(ctx, env)
	return buildDnfMirrorPlan(snap, req)
}

func applyDnfMirrorWithEnv(ctx context.Context, env dnfEnv, req PkgMirrorRequest) (map[string]any, error) {
	return ApplyPkgPlanWithRollback(
		ctx,
		func(c context.Context) (*PkgMirrorPlan, error) {
			return previewDnfMirrorWithEnv(c, env, req)
		},
		func(path, content string) ([]PkgDiagnostic, error) {
			if _, err := ValidateDnfRepoPath(env.reposDir, path); err != nil {
				return nil, err
			}
			return ValidateDnfRepoContent(content), nil
		},
		req.RunUpdate,
		req.RollbackOnError,
		env.updateFn(),
		func(c context.Context) PkgSourcesSnapshot {
			s := collectDnfSnapshotWithEnv(c, env)
			s.AvailableManagers = detectAvailablePkgManagers(c)
			return s
		},
	)
}

func saveDnfRepoFileWithEnv(ctx context.Context, env dnfEnv, rawPath, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	cleanPath, err := ValidateDnfRepoPath(env.reposDir, rawPath)
	if err != nil {
		return nil, err
	}
	return SavePkgFileWithRollback(
		ctx,
		cleanPath,
		content,
		ValidateDnfRepoContent,
		runUpdate,
		rollbackOnError,
		env.updateFn(),
		func(c context.Context) PkgSourcesSnapshot {
			s := collectDnfSnapshotWithEnv(c, env)
			s.AvailableManagers = detectAvailablePkgManagers(c)
			return s
		},
	)
}

func deleteDnfRepoFileWithEnv(ctx context.Context, env dnfEnv, rawPath string) (map[string]any, error) {
	cleanPath, err := ValidateDnfRepoPath(env.reposDir, rawPath)
	if err != nil {
		return nil, err
	}
	return DeleteRegularPkgFile(ctx, cleanPath, func(c context.Context) PkgSourcesSnapshot {
		s := collectDnfSnapshotWithEnv(c, env)
		s.AvailableManagers = detectAvailablePkgManagers(c)
		return s
	})
}
