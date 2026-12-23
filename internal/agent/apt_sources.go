package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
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
