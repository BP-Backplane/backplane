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

// ValidateDnfRepoContent validates .repo INI syntax and returns line-level diagnostics.
func ValidateDnfRepoContent(content string) []PkgDiagnostic {
	var diags []PkgDiagnostic
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	inSection := false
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

	for idx, raw := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			flushPendingBaseurl()
			lastKey = ""
			continue
		}
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}

		if strings.HasPrefix(trimmed, "[") {
			flushPendingBaseurl()
			lastKey = ""
			closeIdx := strings.IndexByte(trimmed, ']')
			if closeIdx < 0 {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "section 头缺少闭合括号 ']'",
				})
				continue
			}
			secName := strings.TrimSpace(trimmed[1:closeIdx])
			if secName == "" {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "section 名称不能为空",
				})
				continue
			}
			trailing := strings.TrimSpace(trimmed[closeIdx+1:])
			if trailing != "" && !strings.HasPrefix(trailing, "#") && !strings.HasPrefix(trailing, ";") {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "section 头 ']' 后存在无效字符",
				})
				continue
			}
			inSection = true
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

type dnfRepoClass int

const (
	dnfRepoOther dnfRepoClass = iota
	dnfRepoRocky
	dnfRepoAlma
	dnfRepoCentOSStream
	dnfRepoCentOS
	dnfRepoCentOSVault
	dnfRepoFedora
	dnfRepoEPEL
	dnfRepoOpenEuler
	dnfRepoAnolis
)

var thirdPartyDnfHosts = map[string]bool{
	"download.docker.com":        true,
	"pkgs.k8s.io":                true,
	"packages.cloud.google.com":  true,
	"packages.microsoft.com":     true,
	"nvidia.github.io":           true,
	"rpm.nodesource.com":         true,
	"copr.fedorainfracloud.org":  true,
	"mirrors.rpmfusion.org":      true,
	"download1.rpmfusion.org":    true,
	"repo.mysql.com":             true,
	"yum.postgresql.org":         true,
	"dl.google.com":              true,
	"pkg.jenkins.io":             true,
	"repos.influxdata.com":       true,
	"artifacts.elastic.co":       true,
	"packages.grafana.com":       true,
	"rpm.releases.hashicorp.com": true,
	"codecs.fedoraproject.org":   true,
	"ciscobinary.openh264.org":   true,
	"download.opensuse.org":      true,
	"packages.gitlab.com":        true,
	"repo.zabbix.com":            true,
	"nginx.org":                  true,
	"mariadb.org":                true,
	"mirrors.mariadb.org":        true,
}

func isThirdPartyDnfHost(host string) bool {
	if thirdPartyDnfHosts[host] {
		return true
	}
	for suffix := range thirdPartyDnfHosts {
		if strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func stripMirrorRootPrefixes(path string) string {
	for _, pfx := range []string{"/pub/", "/mirrors/", "/mirror/"} {
		if len(path) >= len(pfx) && strings.EqualFold(path[:len(pfx)], pfx) {
			return path[len(pfx)-1:] // keep leading '/'
		}
	}
	return path
}

func extractSubpathAfterPrefix(rawPath string, prefixes ...string) (string, bool) {
	p := rawPath
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	candidates := []string{p}
	if stripped := stripMirrorRootPrefixes(p); stripped != p {
		candidates = append(candidates, stripped)
	}
	for _, cand := range candidates {
		low := strings.ToLower(cand)
		for _, pfx := range prefixes {
			if strings.HasPrefix(low, pfx) {
				sub := strings.TrimLeft(cand[len(pfx):], "/")
				return sub, true
			}
		}
	}
	return "", false
}

func classifyDnfURL(rawURL string) (dnfRepoClass, string) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return dnfRepoOther, ""
	}
	sanitized := dnfVarPattern.ReplaceAllString(trimmed, "DNFVAR")
	u, err := url.Parse(sanitized)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return dnfRepoOther, ""
	}
	host := strings.ToLower(u.Hostname())
	if isThirdPartyDnfHost(host) {
		return dnfRepoOther, ""
	}

	// Recover original path & query from rawURL after scheme://host[:port].
	origPath, origQuery := splitRawPathAndQuery(trimmed)
	lowPath := strings.ToLower(origPath)
	lowQuery := strings.ToLower(origQuery)

	//nolint:staticcheck // QF1002: case 含 || 复合条件，tagged switch 需重复分支体，保持可读性
	switch {
	case host == "dl.rockylinux.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/rocky/", "/rocky/", "/$contentdir/"); ok && sub != "" {
			return dnfRepoRocky, sub
		}
		return dnfRepoRocky, strings.TrimLeft(origPath, "/")
	case host == "mirrors.rockylinux.org":
		return dnfRepoRocky, ""

	case host == "repo.almalinux.org" || host == "vault.almalinux.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/almalinux/"); ok && sub != "" {
			return dnfRepoAlma, sub
		}
		return dnfRepoAlma, strings.TrimLeft(origPath, "/")
	case host == "mirrors.almalinux.org":
		return dnfRepoAlma, ""

	case host == "mirror.stream.centos.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/centos-stream/"); ok && sub != "" {
			return dnfRepoCentOSStream, sub
		}
		return dnfRepoCentOSStream, strings.TrimLeft(origPath, "/")

	case host == "mirror.centos.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/centos/"); ok && sub != "" {
			return dnfRepoCentOS, sub
		}
		return dnfRepoCentOS, strings.TrimLeft(origPath, "/")

	case host == "vault.centos.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/centos-vault/", "/centos/"); ok && sub != "" {
			return dnfRepoCentOSVault, sub
		}
		return dnfRepoCentOSVault, strings.TrimLeft(origPath, "/")

	case host == "mirrorlist.centos.org":
		return dnfRepoCentOS, ""

	case host == "mirrors.centos.org":
		if strings.Contains(lowQuery, "stream") || strings.Contains(lowPath, "centos-stream") {
			return dnfRepoCentOSStream, ""
		}
		return dnfRepoCentOS, ""

	case host == "download.fedoraproject.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/epel/", "/epel/"); ok {
			return dnfRepoEPEL, sub
		}
		if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/fedora/linux/", "/pub/fedora/", "/fedora/linux/", "/fedora/"); ok {
			return dnfRepoFedora, sub
		}
		return dnfRepoOther, ""

	case host == "mirrors.fedoraproject.org":
		if strings.Contains(lowQuery, "repo=epel") || strings.Contains(lowPath, "epel") {
			return dnfRepoEPEL, ""
		}
		return dnfRepoFedora, ""

	case host == "repo.openeuler.org":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/openeuler/"); ok && sub != "" {
			return dnfRepoOpenEuler, sub
		}
		return dnfRepoOpenEuler, strings.TrimLeft(origPath, "/")

	case host == "mirrors.openanolis.cn":
		if sub, ok := extractSubpathAfterPrefix(origPath, "/anolis/"); ok && sub != "" {
			return dnfRepoAnolis, sub
		}
		return dnfRepoAnolis, strings.TrimLeft(origPath, "/")
	}

	// Match mirror-hosted or custom-hosted distro paths (only at top-level or under /pub/, /mirrors/, /mirror/).
	if sub, ok := extractSubpathAfterPrefix(origPath, "/rocky/"); ok {
		return dnfRepoRocky, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/almalinux/"); ok {
		return dnfRepoAlma, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/centos-stream/"); ok {
		return dnfRepoCentOSStream, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/centos-vault/"); ok {
		return dnfRepoCentOSVault, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/centos/"); ok {
		return dnfRepoCentOS, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/epel/"); ok {
		return dnfRepoEPEL, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/fedora/linux/", "/fedora/"); ok {
		return dnfRepoFedora, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/openeuler/"); ok {
		return dnfRepoOpenEuler, sub
	}
	if sub, ok := extractSubpathAfterPrefix(origPath, "/anolis/"); ok {
		return dnfRepoAnolis, sub
	}

	return dnfRepoOther, ""
}

func splitRawPathAndQuery(rawURL string) (string, string) {
	idx := strings.Index(rawURL, "://")
	if idx < 0 {
		return rawURL, ""
	}
	rest := rawURL[idx+3:]
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		if q := strings.IndexByte(rest, '?'); q >= 0 {
			return "/", rest[q+1:]
		}
		return "/", ""
	}
	pq := rest[slash:]
	if q := strings.IndexByte(pq, '?'); q >= 0 {
		return pq[:q], pq[q+1:]
	}
	return pq, ""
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

func targetDnfURL(cls dnfRepoClass, subpath, mirrorRoot string, isOfficial bool, proto string) (string, bool) {
	sub := strings.TrimLeft(subpath, "/")
	if sub == "" {
		return "", false
	}
	if isOfficial {
		switch cls {
		case dnfRepoRocky:
			return fmt.Sprintf("%s://dl.rockylinux.org/pub/rocky/%s", proto, sub), true
		case dnfRepoAlma:
			return fmt.Sprintf("%s://repo.almalinux.org/almalinux/%s", proto, sub), true
		case dnfRepoCentOSStream:
			return fmt.Sprintf("%s://mirror.stream.centos.org/%s", proto, sub), true
		case dnfRepoCentOS:
			return fmt.Sprintf("%s://mirror.centos.org/centos/%s", proto, sub), true
		case dnfRepoCentOSVault:
			return fmt.Sprintf("%s://vault.centos.org/%s", proto, sub), true
		case dnfRepoFedora:
			return fmt.Sprintf("%s://download.fedoraproject.org/pub/fedora/linux/%s", proto, sub), true
		case dnfRepoEPEL:
			return fmt.Sprintf("%s://download.fedoraproject.org/pub/epel/%s", proto, sub), true
		case dnfRepoOpenEuler:
			return fmt.Sprintf("%s://repo.openeuler.org/%s", proto, sub), true
		case dnfRepoAnolis:
			return fmt.Sprintf("%s://mirrors.openanolis.cn/anolis/%s", proto, sub), true
		}
		return "", false
	}

	switch cls {
	case dnfRepoRocky:
		return mirrorRoot + "/rocky/" + sub, true
	case dnfRepoAlma:
		return mirrorRoot + "/almalinux/" + sub, true
	case dnfRepoCentOSStream:
		return mirrorRoot + "/centos-stream/" + sub, true
	case dnfRepoCentOS:
		return mirrorRoot + "/centos/" + sub, true
	case dnfRepoCentOSVault:
		return mirrorRoot + "/centos-vault/" + sub, true
	case dnfRepoFedora:
		return mirrorRoot + "/fedora/" + sub, true
	case dnfRepoEPEL:
		return mirrorRoot + "/epel/" + sub, true
	case dnfRepoOpenEuler:
		return mirrorRoot + "/openeuler/" + sub, true
	case dnfRepoAnolis:
		return mirrorRoot + "/anolis/" + sub, true
	}
	return "", false
}

func inferSubpathFromMirrorlist(cls dnfRepoClass, rawURL, sectionName string) string {
	_, q := splitRawPathAndQuery(rawURL)
	p, _ := splitRawPathAndQuery(rawURL)
	params, _ := url.ParseQuery(dnfVarPattern.ReplaceAllString(q, "DNFVAR"))
	repoParam := ""
	if origRepo := extractRawQueryParam(q, "repo"); origRepo != "" {
		repoParam = origRepo
	} else {
		repoParam = params.Get("repo")
	}
	lowRepo := strings.ToLower(repoParam)
	lowSec := strings.ToLower(sectionName)

	switch cls {
	case dnfRepoRocky:
		comp := rockyComponentFromName(lowRepo)
		if comp == "" {
			comp = rockyComponentFromName(lowSec)
		}
		if comp == "" {
			return ""
		}
		if strings.Contains(lowRepo, "-source") || strings.Contains(lowSec, "-source") {
			return fmt.Sprintf("$releasever/%s/source/tree/", comp)
		}
		if strings.Contains(lowRepo, "-debug") || strings.Contains(lowSec, "-debug") {
			return fmt.Sprintf("$releasever/%s/$basearch/debug/tree/", comp)
		}
		return fmt.Sprintf("$releasever/%s/$basearch/os/", comp)

	case dnfRepoAlma:
		lastSeg := ""
		if parts := strings.Split(strings.TrimRight(p, "/"), "/"); len(parts) > 0 {
			lastSeg = strings.ToLower(parts[len(parts)-1])
		}
		comp := rockyComponentFromName(lastSeg)
		if comp == "" {
			comp = rockyComponentFromName(lowSec)
		}
		if comp == "" {
			return ""
		}
		if strings.Contains(lastSeg, "-source") || strings.Contains(lowSec, "-source") {
			return fmt.Sprintf("$releasever/%s/Source/Packages/", comp)
		}
		if strings.Contains(lastSeg, "-debuginfo") || strings.Contains(lowSec, "-debuginfo") {
			return fmt.Sprintf("$releasever/%s/debug/$basearch/", comp)
		}
		return fmt.Sprintf("$releasever/%s/$basearch/os/", comp)

	case dnfRepoCentOSStream:
		switch {
		case strings.Contains(lowRepo, "extras") || strings.Contains(lowSec, "extras"):
			return "SIGs/$stream/extras/$basearch/extras-common/"
		case strings.Contains(lowRepo, "baseos") || lowSec == "baseos":
			return "$stream/BaseOS/$basearch/os/"
		case strings.Contains(lowRepo, "appstream") || lowSec == "appstream":
			return "$stream/AppStream/$basearch/os/"
		case strings.Contains(lowRepo, "crb") || lowSec == "crb":
			return "$stream/CRB/$basearch/os/"
		case strings.Contains(lowRepo, "highavailability") || lowSec == "highavailability":
			return "$stream/HighAvailability/$basearch/os/"
		case strings.Contains(lowRepo, "resilientstorage") || lowSec == "resilientstorage":
			return "$stream/ResilientStorage/$basearch/os/"
		case strings.Contains(lowRepo, "nfv") || lowSec == "nfv":
			return "$stream/NFV/$basearch/os/"
		case strings.Contains(lowRepo, "rt") || lowSec == "rt":
			return "$stream/RT/$basearch/os/"
		}
		return ""

	case dnfRepoCentOS:
		switch {
		case lowRepo == "os" || lowSec == "base":
			return "$releasever/os/$basearch/"
		case lowRepo == "updates" || lowSec == "updates":
			return "$releasever/updates/$basearch/"
		case lowRepo == "extras" || lowSec == "extras":
			return "$releasever/extras/$basearch/"
		case lowRepo == "centosplus" || lowSec == "centosplus":
			return "$releasever/centosplus/$basearch/"
		case lowRepo == "baseos" || lowSec == "baseos":
			return "$releasever/BaseOS/$basearch/os/"
		case lowRepo == "appstream" || lowSec == "appstream":
			return "$releasever/AppStream/$basearch/os/"
		case lowRepo == "powertools" || lowSec == "powertools":
			return "$releasever/PowerTools/$basearch/os/"
		case lowRepo == "crb" || lowSec == "crb":
			return "$releasever/CRB/$basearch/os/"
		}
		return ""

	case dnfRepoEPEL:
		switch {
		case lowRepo == "epel-7" || strings.Contains(lowSec, "epel-7"):
			return "7/$basearch/"
		case strings.Contains(lowRepo, "epel-next-testing") || strings.Contains(lowSec, "epel-next-testing"):
			return "next/testing/$releasever/Everything/$basearch/"
		case strings.Contains(lowRepo, "epel-next") || strings.Contains(lowSec, "epel-next"):
			return "next/$releasever/Everything/$basearch/"
		case strings.Contains(lowRepo, "epel-testing") || strings.Contains(lowSec, "epel-testing"):
			return "testing/$releasever/Everything/$basearch/"
		default:
			return "$releasever/Everything/$basearch/"
		}

	case dnfRepoFedora:
		switch {
		case strings.Contains(lowRepo, "rawhide") || strings.Contains(lowSec, "rawhide"):
			return "development/rawhide/Everything/$basearch/os/"
		case strings.Contains(lowRepo, "updates-testing-modular"):
			return "updates/testing/$releasever/Modular/$basearch/"
		case strings.Contains(lowRepo, "updates-released-modular"):
			return "updates/$releasever/Modular/$basearch/"
		case strings.Contains(lowRepo, "fedora-modular"):
			return "releases/$releasever/Modular/$basearch/os/"
		case strings.Contains(lowRepo, "updates-testing") || strings.Contains(lowSec, "updates-testing"):
			return "updates/testing/$releasever/Everything/$basearch/"
		case strings.Contains(lowRepo, "updates-released") || lowSec == "updates":
			return "updates/$releasever/Everything/$basearch/"
		default:
			return "releases/$releasever/Everything/$basearch/os/"
		}
	}
	return ""
}

func extractRawQueryParam(rawQuery, key string) string {
	for _, part := range strings.Split(rawQuery, "&") {
		k, v, ok := strings.Cut(part, "=")
		if ok && strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

func rockyComponentFromName(name string) string {
	candidates := []struct {
		substr string
		comp   string
	}{
		{"highavailability", "HighAvailability"},
		{"resilientstorage", "ResilientStorage"},
		{"powertools", "PowerTools"},
		{"appstream", "AppStream"},
		{"baseos", "BaseOS"},
		{"extras", "extras"},
		{"saphana", "SAPHANA"},
		{"devel", "devel"},
		{"plus", "plus"},
		{"crb", "CRB"},
		{"nfv", "NFV"},
		{"sap", "SAP"},
		{"rt", "RT"},
	}
	for _, c := range candidates {
		if strings.Contains(name, c.substr) {
			return c.comp
		}
	}
	return ""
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

	var activeBaseurls []string
	var commentedBaseurls []string
	var activeMirrorURLs []string
	var commentedMirrorURLs []string

	for _, it := range items {
		switch it.key {
		case "baseurl":
			if it.commented {
				commentedBaseurls = append(commentedBaseurls, splitDnfListValues(it.val)...)
			} else if it.hasActive {
				activeBaseurls = append(activeBaseurls, splitDnfListValues(it.val)...)
			}
		case "mirrorlist", "metalink":
			if it.commented {
				commentedMirrorURLs = append(commentedMirrorURLs, splitDnfListValues(it.val)...)
			} else if it.hasActive {
				activeMirrorURLs = append(activeMirrorURLs, splitDnfListValues(it.val)...)
			}
		}
	}

	// Determine distro class & subpath from active or commented URLs.
	cls := dnfRepoOther
	subpath := ""
	for _, list := range [][]string{activeBaseurls, commentedBaseurls, activeMirrorURLs, commentedMirrorURLs} {
		for _, u := range list {
			c, sub := classifyDnfURL(u)
			if c != dnfRepoOther {
				if cls == dnfRepoOther {
					cls = c
				}
				if subpath == "" && sub != "" && !strings.Contains(strings.ToLower(u), "download.example") {
					subpath = sub
				} else if subpath == "" && sub != "" {
					subpath = sub
				}
			}
		}
	}
	// Handle Fedora/EPEL download.example placeholder when paired with mirrors.fedoraproject.org.
	if cls == dnfRepoFedora || cls == dnfRepoEPEL {
		for _, list := range [][]string{activeBaseurls, commentedBaseurls} {
			for _, u := range list {
				if strings.Contains(strings.ToLower(u), "download.example") {
					_, qSub := splitRawPathAndQuery(u)
					_ = qSub
					origPath, _ := splitRawPathAndQuery(u)
					if cls == dnfRepoEPEL {
						if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/epel/", "/epel/"); ok && sub != "" {
							subpath = sub
						}
					} else {
						if sub, ok := extractSubpathAfterPrefix(origPath, "/pub/fedora/linux/", "/pub/fedora/", "/fedora/linux/", "/fedora/"); ok && sub != "" {
							subpath = sub
						}
					}
				}
			}
		}
	}

	if cls == dnfRepoOther {
		return sec.Lines, false, false
	}

	if subpath == "" {
		for _, list := range [][]string{activeMirrorURLs, commentedMirrorURLs} {
			for _, u := range list {
				if inf := inferSubpathFromMirrorlist(cls, u, sec.Name); inf != "" {
					subpath = inf
					break
				}
			}
			if subpath != "" {
				break
			}
		}
	}

	hasAnyMirrorDirective := len(activeMirrorURLs) > 0 || len(commentedMirrorURLs) > 0
	newBaseURL, canBuildBaseURL := targetDnfURL(cls, subpath, mirrorRoot, isOfficial, proto)

	if !isOfficial && !canBuildBaseURL {
		// Cannot determine target baseurl for this section; leave untouched.
		return sec.Lines, false, false
	}

	var out []string
	changed := false
	wroteActiveBaseurl := false
	hasBaseurlLine := len(activeBaseurls) > 0 || len(commentedBaseurls) > 0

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
	snap := collectDnfSnapshotWithEnv(ctx, env)
	plan, err := buildDnfMirrorPlan(snap, req)
	if err != nil {
		return nil, err
	}

	return ApplyPkgPlanWithRollback(
		ctx,
		plan,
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
