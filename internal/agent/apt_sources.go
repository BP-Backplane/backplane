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
	"time"
)

// AptOSInfo describes the detected Linux distribution and APT target architecture.
type AptOSInfo struct {
	ID             string `json:"id"`
	IDLike         string `json:"id_like,omitempty"`
	VersionID      string `json:"version_id,omitempty"`
	Codename       string `json:"codename,omitempty"`
	PrettyName     string `json:"pretty_name,omitempty"`
	Arch           string `json:"arch"`
	IsPVE          bool   `json:"is_pve,omitempty"`
	HasUbuntuPorts bool   `json:"has_ubuntu_ports,omitempty"`
}

// AptSourceEntry represents a single parsed APT repository entry from a .list or .sources file.
type AptSourceEntry struct {
	Line       int      `json:"line"`
	Format     string   `json:"format"`
	Enabled    bool     `json:"enabled"`
	Types      []string `json:"types"`
	Options    string   `json:"options,omitempty"`
	URIs       []string `json:"uris"`
	Suites     []string `json:"suites"`
	Components []string `json:"components,omitempty"`
	SignedBy   string   `json:"signed_by,omitempty"`
	Raw        string   `json:"raw,omitempty"`
}

// AptSourceFile represents a single APT configuration file under /etc/apt.
type AptSourceFile struct {
	Path    string           `json:"path"`
	Name    string           `json:"name"`
	Format  string           `json:"format"` // "list" or "sources"
	IsMain  bool             `json:"is_main"`
	Exists  bool             `json:"exists"`
	Content string           `json:"content"`
	Entries []AptSourceEntry `json:"entries"`
}

// AptMirrorPreset describes a built-in mirror provider option.
type AptMirrorPreset struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Host            string `json:"host"`
	Description     string `json:"description"`
	SupportsTLS     bool   `json:"supports_tls"`
	SupportsProxmox bool   `json:"supports_proxmox"`
}

// AptDiagnostic represents a syntax error or warning found during local validation.
type AptDiagnostic struct {
	Line     int    `json:"line,omitempty"`
	Severity string `json:"severity"` // "error" or "warning"
	Message  string `json:"message"`
}

// AptSourcesSnapshot captures the complete APT configuration state of a node.
type AptSourcesSnapshot struct {
	Supported      bool              `json:"supported"`
	UnsupportedMsg string            `json:"unsupported_msg,omitempty"`
	OS             AptOSInfo         `json:"os"`
	Files          []AptSourceFile   `json:"files"`
	ActiveMirrors  []string          `json:"active_mirrors"`
	Presets        []AptMirrorPreset `json:"presets"`
}

// AptMirrorRequest configures a mirror switch preview or apply operation.
type AptMirrorRequest struct {
	PresetID          string `json:"preset_id"`
	CustomBaseURL     string `json:"custom_base_url,omitempty"`
	Protocol          string `json:"protocol,omitempty"` // "https" or "http"
	IncludeSecurity   bool   `json:"include_security"`
	IncludeDebSrc     bool   `json:"include_deb_src"`
	DisableEnterprise bool   `json:"disable_enterprise,omitempty"`
	Mode              string `json:"mode,omitempty"` // "rewrite" or "template"
	RunUpdate         bool   `json:"run_update,omitempty"`
	RollbackOnError   bool   `json:"rollback_on_error,omitempty"`
}

// AptPlannedFileChange describes a proposed modification to one APT source file.
type AptPlannedFileChange struct {
	Path          string `json:"path"`
	Action        string `json:"action"` // "update", "create", "unchanged"
	BeforeContent string `json:"before_content"`
	AfterContent  string `json:"after_content"`
	Changed       bool   `json:"changed"`
	Summary       string `json:"summary,omitempty"`
}

// AptMirrorPlan contains all proposed file edits and non-fatal warnings for a mirror switch.
type AptMirrorPlan struct {
	Changes  []AptPlannedFileChange `json:"changes"`
	Warnings []string               `json:"warnings,omitempty"`
}

type aptEnv struct {
	aptDir        string
	osReleasePath string
	debianVerPath string
	pveMarkerPath string
	pveBinPath    string
	hasAptGet     bool
	dpkgArch      string
	goos          string
	goarch        string
	runUpdateFn   func(context.Context) (string, int64, error)
}

func defaultAptEnv() aptEnv {
	_, lookErr := exec.LookPath("apt-get")
	arch := ""
	if out, err := exec.Command("dpkg", "--print-architecture").Output(); err == nil {
		arch = strings.TrimSpace(string(out))
	}
	return aptEnv{
		aptDir:        "/etc/apt",
		osReleasePath: "/etc/os-release",
		debianVerPath: "/etc/debian_version",
		pveMarkerPath: "/etc/pve",
		pveBinPath:    "/usr/bin/pveversion",
		hasAptGet:     lookErr == nil,
		dpkgArch:      arch,
		goos:          runtime.GOOS,
		goarch:        runtime.GOARCH,
		runUpdateFn:   RunAptUpdate,
	}
}

var validAptDropInName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.(list|sources)$`)

// BuiltinMirrorPresets returns the curated list of APT mirror providers.
func BuiltinMirrorPresets() []AptMirrorPreset {
	return []AptMirrorPreset{
		{
			ID:              "tuna",
			Name:            "清华大学 TUNA",
			Host:            "mirrors.tuna.tsinghua.edu.cn",
			Description:     "教育网与公网高速镜像，支持 Debian / Ubuntu / Proxmox VE",
			SupportsTLS:     true,
			SupportsProxmox: true,
		},
		{
			ID:              "ustc",
			Name:            "中科大 USTC",
			Host:            "mirrors.ustc.edu.cn",
			Description:     "中国科学技术大学开源镜像站，支持 Debian / Ubuntu / Proxmox VE",
			SupportsTLS:     true,
			SupportsProxmox: true,
		},
		{
			ID:          "aliyun",
			Name:        "阿里云镜像",
			Host:        "mirrors.aliyun.com",
			Description: "阿里云 BGP 多线 CDN 加速，支持 Debian / Ubuntu",
			SupportsTLS: true,
		},
		{
			ID:          "huaweicloud",
			Name:        "华为云镜像",
			Host:        "repo.huaweicloud.com",
			Description: "华为云官方开源镜像站，支持 Debian / Ubuntu",
			SupportsTLS: true,
		},
		{
			ID:          "tencent",
			Name:        "腾讯云镜像",
			Host:        "mirrors.cloud.tencent.com",
			Description: "腾讯云高速软件源镜像，支持 Debian / Ubuntu",
			SupportsTLS: true,
		},
		{
			ID:          "163",
			Name:        "网易 163 镜像",
			Host:        "mirrors.163.com",
			Description: "网易开源镜像站，支持 Debian / Ubuntu",
			SupportsTLS: true,
		},
		{
			ID:              "official",
			Name:            "官方默认源",
			Host:            "deb.debian.org / archive.ubuntu.com",
			Description:     "恢复发行版上游官方软件源",
			SupportsTLS:     true,
			SupportsProxmox: true,
		},
	}
}

var knownMirrorHosts = map[string]bool{
	"mirrors.tuna.tsinghua.edu.cn": true,
	"mirrors.ustc.edu.cn":          true,
	"mirrors.aliyun.com":           true,
	"repo.huaweicloud.com":         true,
	"mirrors.cloud.tencent.com":    true,
	"mirrors.163.com":              true,
	"mirrors.bfsu.edu.cn":          true,
	"mirrors.nju.edu.cn":           true,
	"mirrors.sjtu.edu.cn":          true,
	"mirrors.zju.edu.cn":           true,
	"mirrors.hit.edu.cn":           true,
	"mirrors.pku.edu.cn":           true,
	"mirror.iscas.ac.cn":           true,
	"mirrors.cernet.edu.cn":        true,
	"mirrors.huaweicloud.com":      true,
	"mirrors.sohu.com":             true,
}

func debianVersionToCodename(ver string) string {
	v := strings.TrimSpace(ver)
	switch {
	case strings.HasPrefix(v, "13"):
		return "trixie"
	case strings.HasPrefix(v, "12"):
		return "bookworm"
	case strings.HasPrefix(v, "11"):
		return "bullseye"
	case strings.HasPrefix(v, "10"):
		return "buster"
	case strings.Contains(v, "/sid"):
		return strings.TrimSuffix(v, "/sid")
	default:
		return ""
	}
}

func mapGoArchToDebArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "amd64"
	case "arm64":
		return "arm64"
	case "386":
		return "i386"
	case "arm":
		return "armhf"
	case "riscv64":
		return "riscv64"
	case "ppc64le":
		return "ppc64el"
	case "s390x":
		return "s390x"
	default:
		return goarch
	}
}

func detectAptOS(env aptEnv) AptOSInfo {
	arch := env.dpkgArch
	if arch == "" {
		arch = mapGoArchToDebArch(env.goarch)
	}
	info := AptOSInfo{
		Arch: arch,
	}
	if b, err := os.ReadFile(env.osReleasePath); err == nil {
		parsed := ParseOSReleaseForApt(string(b))
		info.ID = parsed.ID
		info.IDLike = parsed.IDLike
		info.VersionID = parsed.VersionID
		info.Codename = parsed.Codename
		info.PrettyName = parsed.PrettyName
	}
	if info.Codename == "" && env.debianVerPath != "" {
		if b, err := os.ReadFile(env.debianVerPath); err == nil {
			info.Codename = debianVersionToCodename(string(b))
		}
	}
	if env.pveMarkerPath != "" {
		if _, err := os.Stat(env.pveMarkerPath); err == nil {
			info.IsPVE = true
		}
	}
	if !info.IsPVE && env.pveBinPath != "" {
		if _, err := os.Stat(env.pveBinPath); err == nil {
			info.IsPVE = true
		}
	}
	if !info.IsPVE {
		for _, pveFile := range []string{"pve-enterprise.list", "pve-enterprise.sources", "pve-no-subscription.list", "pve-no-subscription.sources"} {
			if _, err := os.Stat(filepath.Join(env.aptDir, "sources.list.d", pveFile)); err == nil {
				info.IsPVE = true
				break
			}
		}
	}
	if isUbuntuOS(info) && info.Arch != "amd64" && info.Arch != "i386" {
		info.HasUbuntuPorts = true
	}
	return info
}

// ParseOSReleaseForApt extracts distro identity and codename fields from /etc/os-release.
func ParseOSReleaseForApt(content string) AptOSInfo {
	var info AptOSInfo
	var ubuntuCodename string
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "ID":
			info.ID = strings.ToLower(v)
		case "ID_LIKE":
			info.IDLike = strings.ToLower(v)
		case "VERSION_ID":
			info.VersionID = v
		case "VERSION_CODENAME":
			info.Codename = strings.ToLower(v)
		case "UBUNTU_CODENAME":
			ubuntuCodename = strings.ToLower(v)
		case "PRETTY_NAME":
			info.PrettyName = v
		}
	}
	if info.Codename == "" && ubuntuCodename != "" {
		info.Codename = ubuntuCodename
	}
	return info
}

func isUbuntuOS(osInfo AptOSInfo) bool {
	if osInfo.ID == "ubuntu" {
		return true
	}
	for _, token := range strings.Fields(osInfo.IDLike) {
		if token == "ubuntu" {
			return true
		}
	}
	return false
}

// isDebianOS reports whether the target OS is Debian or a Debian derivative
// (raspbian, ID-LIKE=debian, Proxmox VE) but not Ubuntu. Used by template
// generation to select Debian-style mirror layout.
func isDebianOS(osInfo AptOSInfo) bool {
	if osInfo.ID == "debian" || osInfo.ID == "raspbian" {
		return true
	}
	if isUbuntuOS(osInfo) {
		return false
	}
	for _, token := range strings.Fields(osInfo.IDLike) {
		if token == "debian" {
			return true
		}
	}
	return osInfo.IsPVE
}

// CollectAptSourcesSnapshot reads /etc/apt/sources.list and /etc/apt/sources.list.d/*.{list,sources}.
func CollectAptSourcesSnapshot(ctx context.Context) AptSourcesSnapshot {
	return collectAptSourcesSnapshotWithEnv(ctx, defaultAptEnv())
}

func collectAptSourcesSnapshotWithEnv(_ context.Context, env aptEnv) AptSourcesSnapshot {
	osInfo := detectAptOS(env)
	snap := AptSourcesSnapshot{
		OS:            osInfo,
		Files:         []AptSourceFile{},
		ActiveMirrors: []string{},
		Presets:       BuiltinMirrorPresets(),
	}

	if env.goos != "linux" {
		snap.Supported = false
		snap.UnsupportedMsg = fmt.Sprintf("当前节点操作系统为 %s，仅 Linux APT 发行版支持软件源设置", env.goos)
		return snap
	}

	aptSt, aptErr := os.Stat(env.aptDir)
	if aptErr != nil || !aptSt.IsDir() {
		snap.Supported = false
		snap.UnsupportedMsg = "未检测到 /etc/apt 目录，当前系统可能不是 Debian/Ubuntu 系发行版"
		return snap
	}

	if !env.hasAptGet {
		snap.Supported = false
		snap.UnsupportedMsg = "系统未安装 apt-get 命令，无法管理 APT 软件源"
		return snap
	}

	snap.Supported = true

	mainPath := filepath.Join(env.aptDir, "sources.list")
	if raw, err := os.ReadFile(mainPath); err == nil {
		content := string(raw)
		snap.Files = append(snap.Files, AptSourceFile{
			Path:    mainPath,
			Name:    "sources.list",
			Format:  "list",
			IsMain:  true,
			Exists:  true,
			Content: content,
			Entries: ParseAptListContent(content),
		})
	} else if errors.Is(err, os.ErrNotExist) {
		snap.Files = append(snap.Files, AptSourceFile{
			Path:    mainPath,
			Name:    "sources.list",
			Format:  "list",
			IsMain:  true,
			Exists:  false,
			Content: "",
			Entries: []AptSourceEntry{},
		})
	}

	dropDir := filepath.Join(env.aptDir, "sources.list.d")
	if dirEntries, err := os.ReadDir(dropDir); err == nil {
		var names []string
		for _, de := range dirEntries {
			if de.IsDir() {
				continue
			}
			name := de.Name()
			if strings.HasSuffix(name, ".list") || strings.HasSuffix(name, ".sources") {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			fullPath := filepath.Join(dropDir, name)
			raw, rErr := os.ReadFile(fullPath)
			if rErr != nil {
				continue
			}
			content := string(raw)
			format := "list"
			var parsed []AptSourceEntry
			if strings.HasSuffix(name, ".sources") {
				format = "sources"
				parsed = ParseDeb822SourcesContent(content)
			} else {
				parsed = ParseAptListContent(content)
			}
			snap.Files = append(snap.Files, AptSourceFile{
				Path:    fullPath,
				Name:    name,
				Format:  format,
				IsMain:  false,
				Exists:  true,
				Content: content,
				Entries: parsed,
			})
		}
	}

	mirrorSeen := make(map[string]struct{})
	for _, f := range snap.Files {
		for _, e := range f.Entries {
			if !e.Enabled {
				continue
			}
			for _, u := range e.URIs {
				if parsed, err := url.Parse(u); err == nil && parsed.Host != "" {
					if _, ok := mirrorSeen[parsed.Host]; !ok {
						mirrorSeen[parsed.Host] = struct{}{}
						snap.ActiveMirrors = append(snap.ActiveMirrors, parsed.Host)
					}
				}
			}
		}
	}
	sort.Strings(snap.ActiveMirrors)

	return snap
}

// ParseAptListContent parses traditional one-line .list entries (including commented-out deb/deb-src lines).
func ParseAptListContent(content string) []AptSourceEntry {
	var entries []AptSourceEntry
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for idx, raw := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		enabled := true
		body := trimmed
		if strings.HasPrefix(body, "#") {
			candidate := strings.TrimSpace(strings.TrimLeft(body, "#"))
			if !startsWithDebKeyword(candidate) {
				continue
			}
			enabled = false
			body = candidate
		}
		entry, ok := parseSingleListLine(body, lineNum, enabled, raw)
		if ok {
			entries = append(entries, entry)
		}
	}
	return entries
}

func startsWithDebKeyword(s string) bool {
	return strings.HasPrefix(s, "deb ") || strings.HasPrefix(s, "deb\t") ||
		strings.HasPrefix(s, "deb-src ") || strings.HasPrefix(s, "deb-src\t")
}

func parseSingleListLine(body string, lineNum int, enabled bool, raw string) (AptSourceEntry, bool) {
	// Strip inline trailing comment outside brackets.
	clean := stripInlineComment(body)
	if clean == "" {
		return AptSourceEntry{}, false
	}

	// Tokenize respecting [...] option block.
	typ, rest, ok := cutFirstToken(clean)
	if !ok || (typ != "deb" && typ != "deb-src") {
		return AptSourceEntry{}, false
	}

	var opts string
	if strings.HasPrefix(rest, "[") {
		closeIdx := strings.IndexByte(rest, ']')
		if closeIdx <= 0 {
			return AptSourceEntry{}, false
		}
		opts = strings.TrimSpace(rest[1:closeIdx])
		rest = strings.TrimSpace(rest[closeIdx+1:])
	}

	fields := strings.Fields(rest)
	if len(fields) < 2 {
		return AptSourceEntry{}, false
	}
	uri := fields[0]
	suite := fields[1]
	var comps []string
	if len(fields) > 2 {
		comps = fields[2:]
	}

	signedBy := ""
	if opts != "" {
		for _, opt := range strings.Fields(opts) {
			if k, v, hasEq := strings.Cut(opt, "="); hasEq && strings.EqualFold(k, "signed-by") {
				signedBy = v
			}
		}
	}

	return AptSourceEntry{
		Line:       lineNum,
		Format:     "list",
		Enabled:    enabled,
		Types:      []string{typ},
		Options:    opts,
		URIs:       []string{uri},
		Suites:     []string{suite},
		Components: comps,
		SignedBy:   signedBy,
		Raw:        raw,
	}, true
}

func stripInlineComment(s string) string {
	inBrackets := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			inBrackets = true
		case ']':
			inBrackets = false
		case '#':
			if !inBrackets && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return strings.TrimSpace(s)
}

func cutFirstToken(s string) (token, rest string, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", false
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			return s[:i], strings.TrimSpace(s[i+1:]), true
		}
	}
	return s, "", true
}

type deb822Field struct {
	Key       string
	Value     string
	RawLines  []string
	StartLine int
}

type deb822Stanza struct {
	StartLine int
	EndLine   int
	Lines     []string // original lines in this stanza (without trailing empty separator)
	Fields    []deb822Field
}

func splitDeb822Stanzas(content string) ([]deb822Stanza, [][]string) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var stanzas []deb822Stanza
	var gaps [][]string

	var curLines []string
	curStart := 1
	flush := func(endLine int) {
		if len(curLines) == 0 {
			return
		}
		fields := parseDeb822Fields(curLines, curStart)
		stanzas = append(stanzas, deb822Stanza{
			StartLine: curStart,
			EndLine:   endLine,
			Lines:     curLines,
			Fields:    fields,
		})
		curLines = nil
	}

	var curGap []string
	for i, line := range lines {
		lineNum := i + 1
		if strings.TrimSpace(line) == "" {
			if len(curLines) > 0 {
				flush(lineNum - 1)
				curGap = []string{line}
			} else {
				curGap = append(curGap, line)
			}
			continue
		}
		if len(curLines) == 0 {
			gaps = append(gaps, curGap)
			curGap = nil
			curStart = lineNum
		}
		curLines = append(curLines, line)
	}
	if len(curLines) > 0 {
		flush(len(lines))
	}
	gaps = append(gaps, curGap)
	return stanzas, gaps
}

func parseDeb822Fields(lines []string, startLine int) []deb822Field {
	var fields []deb822Field
	for idx, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")) && len(fields) > 0 {
			last := &fields[len(fields)-1]
			last.RawLines = append(last.RawLines, raw)
			if last.Value != "" {
				last.Value += " " + trimmed
			} else {
				last.Value = trimmed
			}
			continue
		}
		if k, v, ok := strings.Cut(raw, ":"); ok {
			fields = append(fields, deb822Field{
				Key:       strings.TrimSpace(k),
				Value:     strings.TrimSpace(v),
				RawLines:  []string{raw},
				StartLine: startLine + idx,
			})
		}
	}
	return fields
}

// ParseDeb822SourcesContent parses DEB822 .sources stanzas into structured AptSourceEntry items.
func ParseDeb822SourcesContent(content string) []AptSourceEntry {
	stanzas, _ := splitDeb822Stanzas(content)
	var entries []AptSourceEntry
	for _, st := range stanzas {
		if len(st.Fields) == 0 {
			continue
		}
		entry := AptSourceEntry{
			Line:    st.StartLine,
			Format:  "sources",
			Enabled: true,
			Raw:     strings.Join(st.Lines, "\n"),
		}
		for _, f := range st.Fields {
			switch strings.ToLower(f.Key) {
			case "types":
				entry.Types = strings.Fields(f.Value)
			case "uris":
				entry.URIs = strings.Fields(f.Value)
			case "suites":
				entry.Suites = strings.Fields(f.Value)
			case "components":
				entry.Components = strings.Fields(f.Value)
			case "signed-by":
				entry.SignedBy = f.Value
			case "enabled":
				low := strings.ToLower(strings.TrimSpace(f.Value))
				if low == "no" || low == "false" || low == "0" {
					entry.Enabled = false
				}
			}
		}
		if len(entry.Types) > 0 || len(entry.URIs) > 0 {
			entries = append(entries, entry)
		}
	}
	return entries
}

// ValidateAptSourcePath verifies that rawPath targets /etc/apt/sources.list or /etc/apt/sources.list.d/*.{list,sources}.
func ValidateAptSourcePath(aptDir, rawPath string, allowMain bool) (cleanPath, format string, err error) {
	p := filepath.Clean(strings.TrimSpace(rawPath))
	if p == "" || p == "." {
		return "", "", fmt.Errorf("请指定 APT 源文件路径")
	}
	mainPath := filepath.Clean(filepath.Join(aptDir, "sources.list"))
	if p == mainPath {
		if !allowMain {
			return "", "", fmt.Errorf("不允许删除主源文件 %s", mainPath)
		}
		return p, "list", nil
	}

	dropDir := filepath.Clean(filepath.Join(aptDir, "sources.list.d"))
	if filepath.Dir(p) != dropDir {
		return "", "", fmt.Errorf("仅允许操作 %s 或 %s 目录下的 .list / .sources 文件", mainPath, dropDir)
	}
	base := filepath.Base(p)
	if !validAptDropInName.MatchString(base) {
		return "", "", fmt.Errorf("文件名 %q 无效，仅允许字母、数字、点、下划线和连字符，且必须以 .list 或 .sources 结尾", base)
	}
	if strings.HasSuffix(base, ".sources") {
		return p, "sources", nil
	}
	return p, "list", nil
}

// ValidateAptSourceContent checks syntax of .list or .sources file contents and returns line-level diagnostics.
func ValidateAptSourceContent(format, content string) []AptDiagnostic {
	var diags []AptDiagnostic
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	if format == "sources" {
		stanzas, _ := splitDeb822Stanzas(normalized)
		for _, st := range stanzas {
			if len(st.Fields) == 0 {
				// Pure comment stanza is fine, check if any non-comment lines lack ':'.
				for idx, raw := range st.Lines {
					t := strings.TrimSpace(raw)
					if t != "" && !strings.HasPrefix(t, "#") {
						diags = append(diags, AptDiagnostic{
							Line:     st.StartLine + idx,
							Severity: "error",
							Message:  "DEB822 配置行缺少冒号分隔符 (Key: Value)",
						})
					}
				}
				continue
			}
			// Check every non-comment, non-continuation line in stanza has ':'
			for idx, raw := range st.Lines {
				t := strings.TrimSpace(raw)
				if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t") {
					continue
				}
				if !strings.Contains(raw, ":") {
					diags = append(diags, AptDiagnostic{
						Line:     st.StartLine + idx,
						Severity: "error",
						Message:  "DEB822 配置行缺少冒号分隔符 (Key: Value)",
					})
				}
			}
			var hasTypes, hasURIs, hasSuites bool
			for _, f := range st.Fields {
				switch strings.ToLower(f.Key) {
				case "types":
					types := strings.Fields(f.Value)
					if len(types) == 0 {
						diags = append(diags, AptDiagnostic{Line: f.StartLine, Severity: "error", Message: "Types 字段不能为空"})
					}
					for _, tp := range types {
						if tp != "deb" && tp != "deb-src" {
							diags = append(diags, AptDiagnostic{Line: f.StartLine, Severity: "error", Message: fmt.Sprintf("不支持的包类型 %q（仅支持 deb / deb-src）", tp)})
						}
					}
					hasTypes = true
				case "uris":
					uris := strings.Fields(f.Value)
					if len(uris) == 0 {
						diags = append(diags, AptDiagnostic{Line: f.StartLine, Severity: "error", Message: "URIs 字段不能为空"})
					}
					for _, u := range uris {
						if !isValidAptURI(u) {
							diags = append(diags, AptDiagnostic{Line: f.StartLine, Severity: "error", Message: fmt.Sprintf("无效的源地址 URI: %s", u)})
						}
					}
					hasURIs = true
				case "suites":
					if len(strings.Fields(f.Value)) == 0 {
						diags = append(diags, AptDiagnostic{Line: f.StartLine, Severity: "error", Message: "Suites 字段不能为空"})
					}
					hasSuites = true
				}
			}
			if !hasTypes {
				diags = append(diags, AptDiagnostic{Line: st.StartLine, Severity: "error", Message: "DEB822 段落缺少 Types 字段"})
			}
			if !hasURIs {
				diags = append(diags, AptDiagnostic{Line: st.StartLine, Severity: "error", Message: "DEB822 段落缺少 URIs 字段"})
			}
			if !hasSuites {
				diags = append(diags, AptDiagnostic{Line: st.StartLine, Severity: "error", Message: "DEB822 段落缺少 Suites 字段"})
			}
		}
		return diags
	}

	// .list validation
	for idx, raw := range strings.Split(normalized, "\n") {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		clean := stripInlineComment(trimmed)
		if clean == "" {
			continue
		}
		typ, rest, ok := cutFirstToken(clean)
		if !ok || (typ != "deb" && typ != "deb-src") {
			diags = append(diags, AptDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  "每行有效配置必须以 deb 或 deb-src 开头",
			})
			continue
		}
		if strings.HasPrefix(rest, "[") {
			closeIdx := strings.IndexByte(rest, ']')
			if closeIdx <= 0 {
				diags = append(diags, AptDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "选项方括号 [...] 未正确闭合",
				})
				continue
			}
			rest = strings.TrimSpace(rest[closeIdx+1:])
		}
		fields := strings.Fields(rest)
		if len(fields) < 2 {
			diags = append(diags, AptDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  "配置行格式不完整，至少需要 URI 和 Suite（例如 deb https://... bookworm main）",
			})
			continue
		}
		if !isValidAptURI(fields[0]) {
			diags = append(diags, AptDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  fmt.Sprintf("无效的源地址 URI: %s", fields[0]),
			})
		}
	}
	return diags
}

func isValidAptURI(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	if strings.HasPrefix(raw, "cdrom:") || strings.HasPrefix(raw, "file:/") || strings.HasPrefix(raw, "copy:/") {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme == "" {
		return false
	}
	switch u.Scheme {
	case "http", "https", "ftp":
		return u.Host != ""
	default:
		// Allow mirror+http / tor+https etc.
		return strings.Contains(u.Scheme, "+") && u.Host != ""
	}
}

func validateCustomBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("请输入自定义镜像地址")
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return "", fmt.Errorf("自定义镜像地址不能包含空白字符")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("自定义镜像地址必须是有效的 http:// 或 https:// URL")
	}
	return strings.TrimRight(trimmed, "/"), nil
}

type mirrorTargets struct {
	debianMain     string
	debianSecurity string
	ubuntuMain     string
	ubuntuSecurity string
	pveNoSub       string
	cephNoSub      string
	supportsPVE    bool
}

func resolveMirrorTargets(osInfo AptOSInfo, req AptMirrorRequest) (mirrorTargets, error) {
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto != "http" {
		proto = "https"
	}

	presetID := strings.ToLower(strings.TrimSpace(req.PresetID))
	if presetID == "" {
		return mirrorTargets{}, fmt.Errorf("请选择镜像源预设")
	}

	if presetID == "custom" {
		base, err := validateCustomBaseURL(req.CustomBaseURL)
		if err != nil {
			return mirrorTargets{}, err
		}
		debMain := base + "/debian"
		debSec := base + "/debian-security"
		ubuPath := "/ubuntu"
		if osInfo.HasUbuntuPorts {
			ubuPath = "/ubuntu-ports"
		}
		ubuMain := base + ubuPath
		// If user pasted a direct repo path like https://mirror.example.com/ubuntu or /debian, honor it directly.
		lowBase := strings.ToLower(base)
		switch {
		case strings.HasSuffix(lowBase, "/debian"):
			debMain = base
			debSec = strings.TrimSuffix(base, "/debian") + "/debian-security"
		case strings.HasSuffix(lowBase, "/ubuntu-ports"):
			ubuMain = base
		case strings.HasSuffix(lowBase, "/ubuntu"):
			ubuMain = base
		}
		ubuSec := ubuMain
		if !req.IncludeSecurity {
			debSec = proto + "://security.debian.org/debian-security"
			if osInfo.HasUbuntuPorts {
				ubuSec = "http://ports.ubuntu.com/ubuntu-ports"
			} else {
				ubuSec = proto + "://security.ubuntu.com/ubuntu"
			}
		}
		return mirrorTargets{
			debianMain:     debMain,
			debianSecurity: debSec,
			ubuntuMain:     ubuMain,
			ubuntuSecurity: ubuSec,
		}, nil
	}

	if presetID == "official" {
		debMain := proto + "://deb.debian.org/debian"
		debSec := proto + "://security.debian.org/debian-security"
		ubuMain := "http://archive.ubuntu.com/ubuntu"
		ubuSec := "http://security.ubuntu.com/ubuntu"
		if proto == "https" {
			// Ubuntu official archive/security supports HTTPS too, though ports.ubuntu.com prefers http/https.
			ubuMain = "https://archive.ubuntu.com/ubuntu"
			ubuSec = "https://security.ubuntu.com/ubuntu"
		}
		if osInfo.HasUbuntuPorts {
			ubuMain = proto + "://ports.ubuntu.com/ubuntu-ports"
			ubuSec = proto + "://ports.ubuntu.com/ubuntu-ports"
		}
		return mirrorTargets{
			debianMain:     debMain,
			debianSecurity: debSec,
			ubuntuMain:     ubuMain,
			ubuntuSecurity: ubuSec,
			pveNoSub:       "http://download.proxmox.com/debian/pve",
			cephNoSub:      "http://download.proxmox.com/debian/ceph-quincy",
			supportsPVE:    true,
		}, nil
	}

	var host string
	var supportsPVE bool
	for _, p := range BuiltinMirrorPresets() {
		if p.ID == presetID {
			host = p.Host
			supportsPVE = p.SupportsProxmox
			break
		}
	}
	if host == "" {
		return mirrorTargets{}, fmt.Errorf("未知的镜像源预设: %s", presetID)
	}

	debMain := fmt.Sprintf("%s://%s/debian", proto, host)
	debSec := fmt.Sprintf("%s://%s/debian-security", proto, host)
	ubuPath := "/ubuntu"
	if osInfo.HasUbuntuPorts {
		ubuPath = "/ubuntu-ports"
	}
	ubuMain := fmt.Sprintf("%s://%s%s", proto, host, ubuPath)
	ubuSec := ubuMain

	if !req.IncludeSecurity {
		debSec = proto + "://security.debian.org/debian-security"
		if osInfo.HasUbuntuPorts {
			ubuSec = proto + "://ports.ubuntu.com/ubuntu-ports"
		} else {
			ubuSec = proto + "://security.ubuntu.com/ubuntu"
		}
	}

	var pveNoSub string
	if supportsPVE {
		pveNoSub = fmt.Sprintf("%s://%s/proxmox/debian/pve", proto, host)
	}

	return mirrorTargets{
		debianMain:     debMain,
		debianSecurity: debSec,
		ubuntuMain:     ubuMain,
		ubuntuSecurity: ubuSec,
		pveNoSub:       pveNoSub,
		supportsPVE:    supportsPVE,
	}, nil
}

type repoClass int

const (
	repoOther repoClass = iota
	repoDebianMain
	repoDebianSecurity
	repoUbuntuMain
	repoUbuntuSecurity
	repoPVENoSub
	repoPVEEnterprise
)

func classifyDistroURI(rawURI string, suites []string, filePath string) repoClass {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return repoOther
	}
	host := strings.ToLower(u.Hostname())
	cleanPath := strings.TrimRight(strings.ToLower(u.Path), "/")

	if host == "enterprise.proxmox.com" {
		return repoPVEEnterprise
	}
	if host == "download.proxmox.com" && strings.HasPrefix(cleanPath, "/debian/pve") {
		return repoPVENoSub
	}
	if strings.Contains(cleanPath, "/proxmox/debian/pve") {
		return repoPVENoSub
	}

	isSecuritySuite := false
	for _, s := range suites {
		sl := strings.ToLower(s)
		if strings.HasSuffix(sl, "-security") || strings.HasSuffix(sl, "/updates") {
			isSecuritySuite = true
			break
		}
	}

	if host == "security.debian.org" || (strings.HasSuffix(host, ".debian.org") && strings.Contains(cleanPath, "debian-security")) {
		return repoDebianSecurity
	}
	if host == "deb.debian.org" || (strings.HasPrefix(host, "ftp.") && strings.HasSuffix(host, ".debian.org")) || host == "archive.debian.org" {
		if strings.Contains(cleanPath, "debian-security") || isSecuritySuite {
			return repoDebianSecurity
		}
		return repoDebianMain
	}

	if host == "security.ubuntu.com" {
		return repoUbuntuSecurity
	}
	if host == "archive.ubuntu.com" || strings.HasSuffix(host, ".archive.ubuntu.com") || host == "ports.ubuntu.com" || host == "old-releases.ubuntu.com" {
		if isSecuritySuite {
			return repoUbuntuSecurity
		}
		return repoUbuntuMain
	}

	isMainOrStdFile := strings.HasSuffix(filePath, "/sources.list") ||
		strings.HasSuffix(filePath, "/ubuntu.sources") ||
		strings.HasSuffix(filePath, "/debian.sources") ||
		knownMirrorHosts[host]

	if isMainOrStdFile {
		switch {
		case strings.HasSuffix(cleanPath, "/debian-security"):
			return repoDebianSecurity
		case strings.HasSuffix(cleanPath, "/debian"):
			if isSecuritySuite {
				return repoDebianSecurity
			}
			return repoDebianMain
		case strings.HasSuffix(cleanPath, "/ubuntu-ports") || strings.HasSuffix(cleanPath, "/ubuntu"):
			if isSecuritySuite {
				return repoUbuntuSecurity
			}
			return repoUbuntuMain
		}
	}

	return repoOther
}

func targetURIForClass(cls repoClass, targets mirrorTargets, origURI string) (string, bool) {
	hadSlash := strings.HasSuffix(strings.TrimSpace(origURI), "/")
	formatOut := func(base string) string {
		if hadSlash && !strings.HasSuffix(base, "/") {
			return base + "/"
		}
		return base
	}
	switch cls {
	case repoDebianMain:
		if targets.debianMain != "" {
			return formatOut(targets.debianMain), true
		}
	case repoDebianSecurity:
		if targets.debianSecurity != "" {
			return formatOut(targets.debianSecurity), true
		}
	case repoUbuntuMain:
		if targets.ubuntuMain != "" {
			return formatOut(targets.ubuntuMain), true
		}
	case repoUbuntuSecurity:
		if targets.ubuntuSecurity != "" {
			return formatOut(targets.ubuntuSecurity), true
		}
	case repoPVENoSub:
		if targets.supportsPVE && targets.pveNoSub != "" {
			return formatOut(targets.pveNoSub), true
		}
	}
	return origURI, false
}

// BuildMirrorPlan computes the exact set of file updates for a mirror switch request without writing disk.
func BuildMirrorPlan(snap AptSourcesSnapshot, req AptMirrorRequest, aptDir string) (*AptMirrorPlan, error) {
	if !snap.Supported {
		return nil, fmt.Errorf("%s", snap.UnsupportedMsg)
	}
	targets, err := resolveMirrorTargets(snap.OS, req)
	if err != nil {
		return nil, err
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "rewrite"
	}
	if mode != "rewrite" && mode != "template" {
		return nil, fmt.Errorf("不支持的换源模式: %s", mode)
	}

	plan := &AptMirrorPlan{
		Changes: []AptPlannedFileChange{},
	}

	if snap.OS.IsPVE && !targets.supportsPVE && strings.ToLower(req.PresetID) != "custom" {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("所选镜像源 (%s) 暂不提供 Proxmox VE 仓库镜像，PVE 专属源将保持不变", req.PresetID))
	}

	if mode == "template" {
		return buildTemplateMirrorPlan(snap, req, targets, aptDir, plan)
	}

	matchedDistroRepos := 0
	for _, f := range snap.Files {
		if !f.Exists {
			continue
		}
		var after string
		var changed bool
		var matched int
		if f.Format == "sources" {
			after, changed, matched = rewriteDeb822File(f.Content, f.Path, targets, req)
		} else {
			after, changed, matched = rewriteListFile(f.Content, f.Path, targets, req)
		}
		matchedDistroRepos += matched
		if changed {
			plan.Changes = append(plan.Changes, AptPlannedFileChange{
				Path:          f.Path,
				Action:        "update",
				BeforeContent: f.Content,
				AfterContent:  after,
				Changed:       true,
				Summary:       fmt.Sprintf("更新 %s 中的软件源配置", f.Name),
			})
		}
	}

	if matchedDistroRepos == 0 {
		// Host had no active/recognized main OS repos (e.g. empty sources.list); generate canonical template.
		return buildTemplateMirrorPlan(snap, req, targets, aptDir, plan)
	}

	return plan, nil
}

func buildTemplateMirrorPlan(snap AptSourcesSnapshot, req AptMirrorRequest, targets mirrorTargets, aptDir string, plan *AptMirrorPlan) (*AptMirrorPlan, error) {
	codename := snap.OS.Codename
	if codename == "" {
		return nil, fmt.Errorf("无法识别系统发行版代号 (VERSION_CODENAME)，请改用手动编辑或智能替换模式")
	}

	// Prefer DEB822 if ubuntu.sources or debian.sources already exists on the node.
	var targetFile *AptSourceFile
	useDeb822 := false
	for i := range snap.Files {
		f := &snap.Files[i]
		if f.Exists && (f.Name == "ubuntu.sources" || f.Name == "debian.sources") {
			targetFile = f
			useDeb822 = true
			break
		}
	}

	var targetPath, beforeContent, afterContent string
	if useDeb822 && targetFile != nil {
		targetPath = targetFile.Path
		beforeContent = targetFile.Content
		afterContent = generateTemplateDeb822(snap.OS, targets, req)
	} else {
		targetPath = filepath.Join(aptDir, "sources.list")
		for _, f := range snap.Files {
			if f.Path == targetPath {
				beforeContent = f.Content
				break
			}
		}
		afterContent = generateTemplateList(snap.OS, targets, req)
	}

	action := "update"
	if beforeContent == "" {
		action = "create"
	}
	changed := strings.ReplaceAll(beforeContent, "\r\n", "\n") != strings.ReplaceAll(afterContent, "\r\n", "\n")
	plan.Changes = append(plan.Changes, AptPlannedFileChange{
		Path:          targetPath,
		Action:        action,
		BeforeContent: beforeContent,
		AfterContent:  afterContent,
		Changed:       changed,
		Summary:       fmt.Sprintf("按 %s (%s) 标准模板生成软件源", snap.OS.ID, codename),
	})

	if req.DisableEnterprise {
		for _, f := range snap.Files {
			if !f.Exists {
				continue
			}
			var after string
			var entChanged bool
			if f.Format == "sources" {
				after, entChanged, _ = rewriteDeb822File(f.Content, f.Path, targets, req)
			} else {
				after, entChanged, _ = rewriteListFile(f.Content, f.Path, targets, req)
			}
			if entChanged && f.Path != targetPath {
				plan.Changes = append(plan.Changes, AptPlannedFileChange{
					Path:          f.Path,
					Action:        "update",
					BeforeContent: f.Content,
					AfterContent:  after,
					Changed:       true,
					Summary:       fmt.Sprintf("禁用 %s 中的企业订阅源", f.Name),
				})
			}
		}
	}

	return plan, nil
}

func generateTemplateList(osInfo AptOSInfo, targets mirrorTargets, req AptMirrorRequest) string {
	codename := osInfo.Codename
	var b strings.Builder
	b.WriteString("# Generated by Backplane\n")
	if isUbuntuOS(osInfo) {
		comps := "main restricted universe multiverse"
		suites := []string{codename, codename + "-updates", codename + "-backports"}
		for _, s := range suites {
			fmt.Fprintf(&b, "deb %s/ %s %s\n", targets.ubuntuMain, s, comps)
			if req.IncludeDebSrc {
				fmt.Fprintf(&b, "deb-src %s/ %s %s\n", targets.ubuntuMain, s, comps)
			} else {
				fmt.Fprintf(&b, "# deb-src %s/ %s %s\n", targets.ubuntuMain, s, comps)
			}
		}
		fmt.Fprintf(&b, "deb %s/ %s-security %s\n", targets.ubuntuSecurity, codename, comps)
		if req.IncludeDebSrc {
			fmt.Fprintf(&b, "deb-src %s/ %s-security %s\n", targets.ubuntuSecurity, codename, comps)
		} else {
			fmt.Fprintf(&b, "# deb-src %s/ %s-security %s\n", targets.ubuntuSecurity, codename, comps)
		}
		return b.String()
	}

	// Debian
	comps := "main contrib non-free"
	if codename == "bookworm" || codename == "trixie" || codename == "forky" || codename == "sid" {
		comps = "main contrib non-free non-free-firmware"
	}
	suites := []string{codename, codename + "-updates", codename + "-backports"}
	for _, s := range suites {
		fmt.Fprintf(&b, "deb %s/ %s %s\n", targets.debianMain, s, comps)
		if req.IncludeDebSrc {
			fmt.Fprintf(&b, "deb-src %s/ %s %s\n", targets.debianMain, s, comps)
		} else {
			fmt.Fprintf(&b, "# deb-src %s/ %s %s\n", targets.debianMain, s, comps)
		}
	}
	secSuite := codename + "-security"
	if codename == "buster" {
		secSuite = "buster/updates"
	}
	fmt.Fprintf(&b, "deb %s/ %s %s\n", targets.debianSecurity, secSuite, comps)
	if req.IncludeDebSrc {
		fmt.Fprintf(&b, "deb-src %s/ %s %s\n", targets.debianSecurity, secSuite, comps)
	} else {
		fmt.Fprintf(&b, "# deb-src %s/ %s %s\n", targets.debianSecurity, secSuite, comps)
	}
	return b.String()
}

func generateTemplateDeb822(osInfo AptOSInfo, targets mirrorTargets, req AptMirrorRequest) string {
	codename := osInfo.Codename
	types := "deb"
	if req.IncludeDebSrc {
		types = "deb deb-src"
	}
	var b strings.Builder
	b.WriteString("# Generated by Backplane\n")
	if isUbuntuOS(osInfo) {
		fmt.Fprintf(&b, "Types: %s\n", types)
		fmt.Fprintf(&b, "URIs: %s/\n", targets.ubuntuMain)
		fmt.Fprintf(&b, "Suites: %s %s-updates %s-backports\n", codename, codename, codename)
		b.WriteString("Components: main restricted universe multiverse\n")
		b.WriteString("Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n\n")

		fmt.Fprintf(&b, "Types: %s\n", types)
		fmt.Fprintf(&b, "URIs: %s/\n", targets.ubuntuSecurity)
		fmt.Fprintf(&b, "Suites: %s-security\n", codename)
		b.WriteString("Components: main restricted universe multiverse\n")
		b.WriteString("Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n")
		return b.String()
	}

	comps := "main contrib non-free"
	if codename == "bookworm" || codename == "trixie" || codename == "forky" || codename == "sid" {
		comps = "main contrib non-free non-free-firmware"
	}
	secSuite := codename + "-security"
	if codename == "buster" {
		secSuite = "buster/updates"
	}
	fmt.Fprintf(&b, "Types: %s\n", types)
	fmt.Fprintf(&b, "URIs: %s/\n", targets.debianMain)
	fmt.Fprintf(&b, "Suites: %s %s-updates %s-backports\n", codename, codename, codename)
	fmt.Fprintf(&b, "Components: %s\n", comps)
	b.WriteString("Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg\n\n")

	fmt.Fprintf(&b, "Types: %s\n", types)
	fmt.Fprintf(&b, "URIs: %s/\n", targets.debianSecurity)
	fmt.Fprintf(&b, "Suites: %s\n", secSuite)
	fmt.Fprintf(&b, "Components: %s\n", comps)
	b.WriteString("Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg\n")
	return b.String()
}

func rewriteListFile(content, filePath string, targets mirrorTargets, req AptMirrorRequest) (after string, changed bool, matchedDistro int) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	out := make([]string, len(lines))
	for i, raw := range lines {
		out[i] = raw
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		commented := false
		body := trimmed
		if strings.HasPrefix(body, "#") {
			candidate := strings.TrimSpace(strings.TrimLeft(body, "#"))
			if !startsWithDebKeyword(candidate) {
				continue
			}
			commented = true
			body = candidate
		}
		entry, ok := parseSingleListLine(body, i+1, !commented, raw)
		if !ok || len(entry.URIs) == 0 {
			continue
		}
		cls := classifyDistroURI(entry.URIs[0], entry.Suites, filePath)
		if cls == repoOther {
			continue
		}
		if cls == repoPVEEnterprise {
			if req.DisableEnterprise && !commented {
				out[i] = "# " + strings.TrimSpace(raw)
				changed = true
			}
			continue
		}
		if cls != repoPVENoSub {
			matchedDistro++
		}

		newURI, replaced := targetURIForClass(cls, targets, entry.URIs[0])
		isDebSrc := len(entry.Types) > 0 && entry.Types[0] == "deb-src"

		// Determine desired comment state for deb-src lines when active or commented deb-src matches distro.
		wantCommented := commented
		if isDebSrc && (!commented || req.IncludeDebSrc) {
			wantCommented = !req.IncludeDebSrc
		}
		// Never uncomment a commented `deb ` line automatically unless it's deb-src with IncludeDebSrc.
		if !isDebSrc && commented {
			continue
		}

		rebuilt := body
		if replaced && newURI != entry.URIs[0] {
			rebuilt = replaceFirstTokenOccurrence(body, entry.URIs[0], newURI)
		}
		if wantCommented {
			rebuilt = "# " + rebuilt
		}
		if rebuilt != raw {
			out[i] = rebuilt
			changed = true
		}
	}
	res := strings.Join(out, "\n")
	return res, changed, matchedDistro
}

func replaceFirstTokenOccurrence(line, oldVal, newVal string) string {
	idx := strings.Index(line, oldVal)
	if idx < 0 {
		return line
	}
	return line[:idx] + newVal + line[idx+len(oldVal):]
}

func rewriteDeb822File(content, filePath string, targets mirrorTargets, req AptMirrorRequest) (after string, changed bool, matchedDistro int) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	stanzas, gaps := splitDeb822Stanzas(normalized)
	if len(stanzas) == 0 {
		return content, false, 0
	}

	var b strings.Builder
	for i, st := range stanzas {
		if i < len(gaps) && len(gaps[i]) > 0 {
			b.WriteString(strings.Join(gaps[i], "\n"))
			b.WriteByte('\n')
		}

		var uris, suites, types []string
		enabled := true
		for _, f := range st.Fields {
			switch strings.ToLower(f.Key) {
			case "uris":
				uris = strings.Fields(f.Value)
			case "suites":
				suites = strings.Fields(f.Value)
			case "types":
				types = strings.Fields(f.Value)
			case "enabled":
				low := strings.ToLower(strings.TrimSpace(f.Value))
				if low == "no" || low == "false" || low == "0" {
					enabled = false
				}
			}
		}

		if len(uris) == 0 {
			b.WriteString(strings.Join(st.Lines, "\n"))
			if i < len(stanzas)-1 {
				b.WriteByte('\n')
			}
			continue
		}

		cls := repoOther
		for _, u := range uris {
			if c := classifyDistroURI(u, suites, filePath); c != repoOther {
				cls = c
				break
			}
		}

		if cls == repoOther {
			b.WriteString(strings.Join(st.Lines, "\n"))
			if i < len(stanzas)-1 {
				b.WriteByte('\n')
			}
			continue
		}

		if cls == repoPVEEnterprise {
			if req.DisableEnterprise && enabled {
				stLines := setDeb822Field(st.Lines, "Enabled", "no")
				b.WriteString(strings.Join(stLines, "\n"))
				changed = true
			} else {
				b.WriteString(strings.Join(st.Lines, "\n"))
			}
			if i < len(stanzas)-1 {
				b.WriteByte('\n')
			}
			continue
		}

		if enabled && cls != repoPVENoSub {
			matchedDistro++
		}

		stLines := append([]string(nil), st.Lines...)
		var newURIs []string
		uriChanged := false
		for _, u := range uris {
			c := classifyDistroURI(u, suites, filePath)
			if c == repoOther {
				c = cls
			}
			nu, rep := targetURIForClass(c, targets, u)
			if rep && nu != u {
				uriChanged = true
			}
			newURIs = append(newURIs, nu)
		}
		if uriChanged {
			stLines = setDeb822Field(stLines, "URIs", strings.Join(newURIs, " "))
			changed = true
		}

		// Update Types for deb / deb-src only on active OS distro stanzas (not PVE).
		if enabled && cls != repoPVENoSub && len(types) > 0 {
			wantTypes := "deb"
			if req.IncludeDebSrc {
				wantTypes = "deb deb-src"
			}
			curTypes := strings.Join(types, " ")
			if curTypes != wantTypes {
				stLines = setDeb822Field(stLines, "Types", wantTypes)
				changed = true
			}
		}

		b.WriteString(strings.Join(stLines, "\n"))
		if i < len(stanzas)-1 {
			b.WriteByte('\n')
		}
	}

	if len(stanzas) < len(gaps) && len(gaps[len(stanzas)]) > 0 {
		b.WriteByte('\n')
		b.WriteString(strings.Join(gaps[len(stanzas)], "\n"))
	}

	res := b.String()
	if strings.HasSuffix(normalized, "\n") && !strings.HasSuffix(res, "\n") {
		res += "\n"
	}
	return res, changed, matchedDistro
}

func setDeb822Field(lines []string, key, newVal string) []string {
	var out []string
	replaced := false
	skippingContinuation := false
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if skippingContinuation {
			if strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t") {
				continue
			}
			skippingContinuation = false
		}
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(raw, " ") && !strings.HasPrefix(raw, "\t") {
			if k, _, ok := strings.Cut(raw, ":"); ok && strings.EqualFold(strings.TrimSpace(k), key) {
				out = append(out, fmt.Sprintf("%s: %s", strings.TrimSpace(k), newVal))
				replaced = true
				skippingContinuation = true
				continue
			}
		}
		out = append(out, raw)
	}
	if !replaced {
		out = append(out, fmt.Sprintf("%s: %s", key, newVal))
	}
	return out
}

type fileBackup struct {
	path    string
	existed bool
	orig    []byte
	perm    os.FileMode
}

func applyFileWriteWithBackup(path, content string) (*fileBackup, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建目录失败: %w", err)
	}
	fb := &fileBackup{path: path, perm: 0o644}
	if st, err := os.Lstat(path); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s 是符号链接，拒绝覆盖", path)
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s 不是普通文件，拒绝覆盖", path)
		}
		fb.perm = st.Mode().Perm()
		orig, rErr := os.ReadFile(path)
		if rErr != nil {
			return nil, fmt.Errorf("读取原文件 %s 失败: %w", path, rErr)
		}
		fb.existed = true
		fb.orig = orig
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("检查文件 %s 失败: %w", path, err)
	}

	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	if normalized != "" && !strings.HasSuffix(normalized, "\n") {
		normalized += "\n"
	}
	if err := writeFileAtomicPerm(path, []byte(normalized), fb.perm); err != nil {
		return nil, err
	}
	return fb, nil
}

func rollbackFileBackups(backups []*fileBackup) error {
	var errs []string
	for i := len(backups) - 1; i >= 0; i-- {
		fb := backups[i]
		if fb.existed {
			if err := writeFileAtomicPerm(fb.path, fb.orig, fb.perm); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", fb.path, err))
			}
		} else {
			if err := os.Remove(fb.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Sprintf("%s: %v", fb.path, err))
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// SaveAptSourceFile validates and atomically writes an APT source file, optionally running apt-get update.
func SaveAptSourceFile(ctx context.Context, env aptEnv, rawPath, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	// Serialize the entire backup -> write -> update -> rollback transaction.
	beginConfigTxn()
	defer configTxnMu.Unlock()

	cleanPath, format, err := ValidateAptSourcePath(env.aptDir, rawPath, true)
	if err != nil {
		return nil, err
	}
	diags := ValidateAptSourceContent(format, content)
	for _, d := range diags {
		if d.Severity == "error" {
			return map[string]any{"diagnostics": diags}, fmt.Errorf("第 %d 行语法校验未通过: %s", d.Line, d.Message)
		}
	}

	fb, err := applyFileWriteWithBackup(cleanPath, content)
	if err != nil {
		return nil, err
	}

	var updateOut string
	var updateMs int64
	if runUpdate {
		updateFn := env.runUpdateFn
		if updateFn == nil {
			updateFn = RunAptUpdate
		}
		var uErr error
		updateOut, updateMs, uErr = updateFn(ctx)
		if uErr != nil {
			if rollbackOnError {
				rbErr := rollbackFileBackups([]*fileBackup{fb})
				if rbErr != nil {
					return map[string]any{
						"command_output": updateOut,
						"duration_ms":    updateMs,
					}, fmt.Errorf("apt-get update 失败 (%v)，且回滚原文件失败: %v", uErr, rbErr)
				}
				return map[string]any{
					"command_output": updateOut,
					"duration_ms":    updateMs,
					"rolled_back":    true,
				}, fmt.Errorf("apt-get update 失败，已自动回滚到修改前的源文件: %v", uErr)
			}
			return map[string]any{
				"command_output": updateOut,
				"duration_ms":    updateMs,
			}, fmt.Errorf("文件已保存，但 apt-get update 失败: %v", uErr)
		}
	}

	snap := collectAptSourcesSnapshotWithEnv(ctx, env)
	return map[string]any{
		"saved_path":     cleanPath,
		"diagnostics":    diags,
		"command_output": updateOut,
		"duration_ms":    updateMs,
		"snapshot":       snap,
	}, nil
}

// DeleteAptSourceFile removes an APT drop-in file under /etc/apt/sources.list.d/.
func DeleteAptSourceFile(ctx context.Context, env aptEnv, rawPath string) (map[string]any, error) {
	cleanPath, _, err := ValidateAptSourcePath(env.aptDir, rawPath, false)
	if err != nil {
		return nil, err
	}
	st, err := os.Lstat(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("文件 %s 不存在", cleanPath)
		}
		return nil, fmt.Errorf("检查文件失败: %w", err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 不是普通文件，拒绝删除", cleanPath)
	}
	if err := os.Remove(cleanPath); err != nil {
		return nil, fmt.Errorf("删除文件失败: %w", err)
	}
	snap := collectAptSourcesSnapshotWithEnv(ctx, env)
	return map[string]any{
		"deleted_path": cleanPath,
		"snapshot":     snap,
	}, nil
}

// ApplyMirrorPlan applies a mirror preset or custom mirror across APT source files with optional apt-get update and rollback.
func ApplyMirrorPlan(ctx context.Context, env aptEnv, req AptMirrorRequest) (map[string]any, error) {
	// Serialize the entire backup -> write -> update -> rollback transaction.
	beginConfigTxn()
	defer configTxnMu.Unlock()

	snap := collectAptSourcesSnapshotWithEnv(ctx, env)
	plan, err := BuildMirrorPlan(snap, req, env.aptDir)
	if err != nil {
		return nil, err
	}

	// Validate all planned file contents before writing anything.
	for _, ch := range plan.Changes {
		if !ch.Changed {
			continue
		}
		_, format, pErr := ValidateAptSourcePath(env.aptDir, ch.Path, true)
		if pErr != nil {
			return nil, pErr
		}
		diags := ValidateAptSourceContent(format, ch.AfterContent)
		for _, d := range diags {
			if d.Severity == "error" {
				return map[string]any{"diagnostics": diags}, fmt.Errorf("生成配置 %s 第 %d 行校验失败: %s", ch.Path, d.Line, d.Message)
			}
		}
	}

	var backups []*fileBackup
	var appliedPaths []string
	for _, ch := range plan.Changes {
		if !ch.Changed {
			continue
		}
		fb, wErr := applyFileWriteWithBackup(ch.Path, ch.AfterContent)
		if wErr != nil {
			_ = rollbackFileBackups(backups)
			return nil, wErr
		}
		backups = append(backups, fb)
		appliedPaths = append(appliedPaths, ch.Path)
	}

	var updateOut string
	var updateMs int64
	if req.RunUpdate {
		updateFn := env.runUpdateFn
		if updateFn == nil {
			updateFn = RunAptUpdate
		}
		var uErr error
		updateOut, updateMs, uErr = updateFn(ctx)
		if uErr != nil {
			if req.RollbackOnError && len(backups) > 0 {
				rbErr := rollbackFileBackups(backups)
				if rbErr != nil {
					return map[string]any{
						"command_output": updateOut,
						"duration_ms":    updateMs,
					}, fmt.Errorf("apt-get update 失败 (%v)，且回滚原配置失败: %v", uErr, rbErr)
				}
				return map[string]any{
					"command_output": updateOut,
					"duration_ms":    updateMs,
					"rolled_back":    true,
				}, fmt.Errorf("apt-get update 失败，已自动回滚到修改前的软件源: %v", uErr)
			}
			return map[string]any{
				"command_output": updateOut,
				"duration_ms":    updateMs,
				"applied_paths":  appliedPaths,
			}, fmt.Errorf("软件源已写入，但 apt-get update 失败: %v", uErr)
		}
	}

	nextSnap := collectAptSourcesSnapshotWithEnv(ctx, env)
	return map[string]any{
		"applied_paths":  appliedPaths,
		"warnings":       plan.Warnings,
		"command_output": updateOut,
		"duration_ms":    updateMs,
		"snapshot":       nextSnap,
	}, nil
}

// RunAptUpdate executes `apt-get update` non-interactively and returns combined output and duration.
func RunAptUpdate(ctx context.Context) (string, int64, error) {
	if _, err := exec.LookPath("apt-get"); err != nil {
		return "", 0, fmt.Errorf("系统未安装 apt-get，无法刷新软件源索引")
	}
	started := time.Now()
	cmd := exec.CommandContext(ctx, "apt-get", "update")
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	durationMs := time.Since(started).Milliseconds()
	outStr := strings.TrimSpace(string(out))
	if err != nil {
		return outStr, durationMs, fmt.Errorf("apt-get update 执行失败: %v", err)
	}
	return outStr, durationMs, nil
}
