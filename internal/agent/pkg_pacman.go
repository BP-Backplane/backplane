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
	registerPkgManager(&pacmanPkgBackend{})
}

type pacmanPkgBackend struct{}

func (p *pacmanPkgBackend) ID() string        { return "pacman" }
func (p *pacmanPkgBackend) Label() string     { return "Pacman (Arch Linux)" }
func (p *pacmanPkgBackend) UpdateCmd() string { return "pacman -Syy --noconfirm" }

type pacmanEnv struct {
	pacmanConfPath string
	pacmanDir      string
	osReleasePath  string
	hasPacman      bool
	unameArch      string
	goos           string
	goarch         string
	runUpdateFn    func(context.Context) (string, int64, error)
}

func defaultPacmanEnv() pacmanEnv {
	_, lookErr := exec.LookPath("pacman")
	unameArch := ""
	if out, err := exec.Command("uname", "-m").Output(); err == nil {
		unameArch = strings.TrimSpace(string(out))
	}
	return pacmanEnv{
		pacmanConfPath: "/etc/pacman.conf",
		pacmanDir:      "/etc/pacman.d",
		osReleasePath:  "/etc/os-release",
		hasPacman:      lookErr == nil,
		unameArch:      unameArch,
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		runUpdateFn:    runPacmanUpdate,
	}
}

func runPacmanUpdate(ctx context.Context) (string, int64, error) {
	return runPkgCmd(ctx, "pacman", "-Syy", "--noconfirm")
}

func (p *pacmanPkgBackend) Detect(_ context.Context) bool {
	return detectPacmanWithEnv(defaultPacmanEnv())
}

func detectPacmanWithEnv(env pacmanEnv) bool {
	if env.goos != "linux" || !env.hasPacman {
		return false
	}
	if _, err := os.Stat(env.pacmanDir); err == nil {
		return true
	}
	if _, err := os.Stat(env.pacmanConfPath); err == nil {
		return true
	}
	return false
}

func (p *pacmanPkgBackend) RunUpdate(ctx context.Context) (string, int64, error) {
	return runPacmanUpdate(ctx)
}

func (p *pacmanPkgBackend) CollectSnapshot(ctx context.Context) PkgSourcesSnapshot {
	return p.collectSnapshotWithEnv(ctx, defaultPacmanEnv())
}

func (p *pacmanPkgBackend) PreviewMirror(ctx context.Context, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	return p.previewMirrorWithEnv(ctx, defaultPacmanEnv(), req)
}

func (p *pacmanPkgBackend) ApplyMirror(ctx context.Context, req PkgMirrorRequest) (map[string]any, error) {
	res, err := p.applyMirrorWithEnv(ctx, defaultPacmanEnv(), req)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

func (p *pacmanPkgBackend) SaveFile(ctx context.Context, path, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	res, err := p.saveFileWithEnv(ctx, defaultPacmanEnv(), path, content, runUpdate, rollbackOnError)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

func (p *pacmanPkgBackend) DeleteFile(ctx context.Context, path string) (map[string]any, error) {
	res, err := p.deleteFileWithEnv(ctx, defaultPacmanEnv(), path)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

var (
	validPacmanMirrorlistName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	validPacmanSectionName    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	validPacmanINIKey         = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

func builtinPacmanMirrorPresets() []PkgMirrorPreset {
	return []PkgMirrorPreset{
		{
			ID:          "tuna",
			Name:        "清华大学 TUNA",
			Host:        "mirrors.tuna.tsinghua.edu.cn",
			Description: "教育网与公网高速镜像，支持 Arch Linux / ARM / Manjaro / ArchLinuxCN",
			SupportsTLS: true,
		},
		{
			ID:          "ustc",
			Name:        "中科大 USTC",
			Host:        "mirrors.ustc.edu.cn",
			Description: "中国科学技术大学开源镜像站，支持 Arch Linux / ARM / Manjaro / ArchLinuxCN",
			SupportsTLS: true,
		},
		{
			ID:          "aliyun",
			Name:        "阿里云镜像",
			Host:        "mirrors.aliyun.com",
			Description: "阿里云 BGP 多线 CDN 加速，支持 Arch Linux / ARM / Manjaro / ArchLinuxCN",
			SupportsTLS: true,
		},
		{
			ID:          "huaweicloud",
			Name:        "华为云镜像",
			Host:        "repo.huaweicloud.com",
			Description: "华为云官方开源镜像站，支持 Arch Linux / ARM / Manjaro",
			SupportsTLS: true,
		},
		{
			ID:          "tencent",
			Name:        "腾讯云镜像",
			Host:        "mirrors.cloud.tencent.com",
			Description: "腾讯云高速软件源镜像，支持 Arch Linux / ARM / Manjaro",
			SupportsTLS: true,
		},
		{
			ID:          "163",
			Name:        "网易 163 镜像",
			Host:        "mirrors.163.com",
			Description: "网易开源镜像站，支持 Arch Linux / ARM / Manjaro",
			SupportsTLS: true,
		},
		{
			ID:          "official",
			Name:        "官方默认源",
			Host:        "geo.mirror.pkgbuild.com",
			Description: "Arch Linux 官方全球 GeoDNS 镜像源",
			SupportsTLS: true,
		},
	}
}

func mapGoArchToPacmanArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "arm":
		return "armv7h"
	case "386":
		return "i686"
	default:
		return goarch
	}
}

func detectPacmanOS(env pacmanEnv) PkgOSInfo {
	info := readGenericOSRelease(env.osReleasePath)
	if env.unameArch != "" {
		info.Arch = env.unameArch
	} else {
		info.Arch = mapGoArchToPacmanArch(env.goarch)
	}
	return info
}

func isPacmanAdditionalMirrorlistName(name string) bool {
	if name == "mirrorlist" {
		return false
	}
	if !validPacmanMirrorlistName.MatchString(name) {
		return false
	}
	if !strings.Contains(name, "mirrorlist") {
		return false
	}
	if strings.HasSuffix(name, ".pacnew") || strings.HasSuffix(name, ".pacsave") {
		return false
	}
	return true
}

func (p *pacmanPkgBackend) collectSnapshotWithEnv(_ context.Context, env pacmanEnv) PkgSourcesSnapshot {
	osInfo := detectPacmanOS(env)
	snap := PkgSourcesSnapshot{
		Manager:       p.ID(),
		ManagerLabel:  p.Label(),
		UpdateCmd:     p.UpdateCmd(),
		OS:            osInfo,
		Files:         []PkgSourceFile{},
		ActiveMirrors: []string{},
		Presets:       builtinPacmanMirrorPresets(),
		Capabilities: PkgCapabilities{
			CanCreateFile:    false,
			CanDeleteFile:    false,
			SupportsProtocol: true,
			SupportsTemplate: true,
		},
	}

	if env.goos != "linux" {
		snap.Supported = false
		snap.UnsupportedMsg = fmt.Sprintf("当前节点操作系统为 %s，仅 Linux 发行版支持 Pacman 软件源管理", env.goos)
		return snap
	}

	_, dirErr := os.Stat(env.pacmanDir)
	_, confErr := os.Stat(env.pacmanConfPath)
	if dirErr != nil && confErr != nil {
		snap.Supported = false
		snap.UnsupportedMsg = "未检测到 /etc/pacman.d 或 /etc/pacman.conf，当前系统可能不是 Arch Linux / Manjaro 系发行版"
		return snap
	}

	if !env.hasPacman {
		snap.Supported = false
		snap.UnsupportedMsg = "系统未安装 pacman 命令，无法管理 Pacman 软件源"
		return snap
	}

	snap.Supported = true

	// 1. Main mirrorlist: /etc/pacman.d/mirrorlist
	mainMirrorPath := filepath.Join(env.pacmanDir, "mirrorlist")
	if raw, err := os.ReadFile(mainMirrorPath); err == nil {
		content := string(raw)
		snap.Files = append(snap.Files, PkgSourceFile{
			Path:      mainMirrorPath,
			Name:      "mirrorlist",
			Format:    "mirrorlist",
			IsMain:    true,
			Exists:    true,
			CanDelete: false,
			Content:   content,
			Entries:   parsePacmanMirrorlist(content),
		})
	} else if errors.Is(err, os.ErrNotExist) {
		snap.Files = append(snap.Files, PkgSourceFile{
			Path:      mainMirrorPath,
			Name:      "mirrorlist",
			Format:    "mirrorlist",
			IsMain:    true,
			Exists:    false,
			CanDelete: false,
			Content:   "",
			Entries:   []PkgSourceEntry{},
		})
	}

	// 2. Main configuration: /etc/pacman.conf
	if raw, err := os.ReadFile(env.pacmanConfPath); err == nil {
		content := string(raw)
		snap.Files = append(snap.Files, PkgSourceFile{
			Path:      env.pacmanConfPath,
			Name:      filepath.Base(env.pacmanConfPath),
			Format:    "ini",
			IsMain:    false,
			Exists:    true,
			CanDelete: false,
			Content:   content,
			Entries:   parsePacmanConf(content),
		})
	}

	// 3. Additional /etc/pacman.d/*mirrorlist* files
	if dirEntries, err := os.ReadDir(env.pacmanDir); err == nil {
		var extraNames []string
		for _, de := range dirEntries {
			if de.IsDir() {
				continue
			}
			name := de.Name()
			if isPacmanAdditionalMirrorlistName(name) {
				extraNames = append(extraNames, name)
			}
		}
		sort.Strings(extraNames)
		for _, name := range extraNames {
			fullPath := filepath.Join(env.pacmanDir, name)
			raw, rErr := os.ReadFile(fullPath)
			if rErr != nil {
				continue
			}
			content := string(raw)
			snap.Files = append(snap.Files, PkgSourceFile{
				Path:      fullPath,
				Name:      name,
				Format:    "mirrorlist",
				IsMain:    false,
				Exists:    true,
				CanDelete: true,
				Content:   content,
				Entries:   parsePacmanMirrorlist(content),
			})
		}
	}

	hosts := CollectUniqueMirrorHosts(snap.Files)
	if hosts != nil {
		snap.ActiveMirrors = hosts
	}

	return snap
}

func stripPacmanInlineComment(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func parsePacmanServerLine(body string) (string, bool) {
	k, v, ok := strings.Cut(body, "=")
	if !ok || !strings.EqualFold(strings.TrimSpace(k), "Server") {
		return "", false
	}
	val := stripPacmanInlineComment(strings.TrimSpace(v))
	if val == "" {
		return "", false
	}
	return val, true
}

func parsePacmanMirrorlist(content string) []PkgSourceEntry {
	entries := []PkgSourceEntry{}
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
			val, ok := parsePacmanServerLine(candidate)
			if !ok || !strings.Contains(val, "://") {
				continue
			}
			enabled = false
			entries = append(entries, PkgSourceEntry{
				Line:    lineNum,
				Format:  "mirrorlist",
				Enabled: enabled,
				Types:   []string{"Server"},
				URIs:    []string{val},
				Raw:     raw,
			})
			continue
		}
		val, ok := parsePacmanServerLine(body)
		if !ok {
			continue
		}
		entries = append(entries, PkgSourceEntry{
			Line:    lineNum,
			Format:  "mirrorlist",
			Enabled: enabled,
			Types:   []string{"Server"},
			URIs:    []string{val},
			Raw:     raw,
		})
	}
	return entries
}

type pacmanINISection struct {
	name      string
	startLine int
	enabled   bool
	uris      []string
	includes  []string
	rawLines  []string
}

func parsePacmanSectionHeader(line string) (name string, enabled bool, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", false, false
	}
	enabled = true
	body := trimmed
	if strings.HasPrefix(body, "#") {
		enabled = false
		body = strings.TrimSpace(strings.TrimLeft(body, "#"))
	}
	if !strings.HasPrefix(body, "[") || !strings.HasSuffix(body, "]") || len(body) < 3 {
		return "", false, false
	}
	inner := strings.TrimSpace(body[1 : len(body)-1])
	if !validPacmanSectionName.MatchString(inner) {
		return "", false, false
	}
	return inner, enabled, true
}

func parsePacmanConf(content string) []PkgSourceEntry {
	entries := []PkgSourceEntry{}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var cur *pacmanINISection

	flush := func() {
		if cur == nil || strings.EqualFold(cur.name, "options") {
			cur = nil
			return
		}
		var types []string
		if len(cur.uris) > 0 {
			types = append(types, "Server")
		}
		if len(cur.includes) > 0 {
			types = append(types, "Include")
		}
		if len(types) == 0 {
			types = []string{"ini"}
		}
		opts := ""
		if len(cur.includes) > 0 {
			opts = "Include=" + strings.Join(cur.includes, ",")
		}
		uris := cur.uris
		if uris == nil {
			uris = []string{}
		}
		entries = append(entries, PkgSourceEntry{
			Line:    cur.startLine,
			Format:  "ini",
			Enabled: cur.enabled,
			Section: cur.name,
			Name:    cur.name,
			Types:   types,
			Options: opts,
			URIs:    uris,
			Suites:  []string{cur.name},
			Raw:     strings.Join(cur.rawLines, "\n"),
		})
		cur = nil
	}

	for idx, raw := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(raw)
		if name, enabled, isSec := parsePacmanSectionHeader(trimmed); isSec {
			flush()
			cur = &pacmanINISection{
				name:      name,
				startLine: lineNum,
				enabled:   enabled,
				rawLines:  []string{raw},
			}
			continue
		}
		if cur == nil {
			continue
		}
		if trimmed == "" {
			continue
		}
		cur.rawLines = append(cur.rawLines, raw)

		if strings.HasPrefix(trimmed, "#") {
			if cur.enabled {
				continue
			}
			candidate := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			if k, v, ok := strings.Cut(candidate, "="); ok {
				key := strings.TrimSpace(k)
				val := stripPacmanInlineComment(strings.TrimSpace(v))
				if strings.EqualFold(key, "Server") && val != "" && strings.Contains(val, "://") {
					cur.uris = append(cur.uris, val)
				} else if strings.EqualFold(key, "Include") && val != "" {
					cur.includes = append(cur.includes, val)
				}
			}
			continue
		}

		if k, v, ok := strings.Cut(trimmed, "="); ok {
			key := strings.TrimSpace(k)
			val := stripPacmanInlineComment(strings.TrimSpace(v))
			if strings.EqualFold(key, "Server") && val != "" {
				cur.uris = append(cur.uris, val)
			} else if strings.EqualFold(key, "Include") && val != "" {
				cur.includes = append(cur.includes, val)
			}
		}
	}
	flush()
	return entries
}

func validatePacmanPath(env pacmanEnv, rawPath string, allowMain bool) (cleanPath, format string, err error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "." {
		return "", "", fmt.Errorf("请指定 Pacman 源文件路径")
	}
	if strings.Contains(trimmed, "..") {
		return "", "", fmt.Errorf("文件路径 %q 包含非法路径穿越片段", rawPath)
	}
	cleanPath = filepath.Clean(trimmed)
	confPath := filepath.Clean(env.pacmanConfPath)
	mainMirror := filepath.Clean(filepath.Join(env.pacmanDir, "mirrorlist"))
	pacmanDir := filepath.Clean(env.pacmanDir)

	switch {
	case cleanPath == confPath:
		if !allowMain {
			return "", "", fmt.Errorf("不允许删除主配置文件 %s", confPath)
		}
		format = "ini"
	case cleanPath == mainMirror:
		if !allowMain {
			return "", "", fmt.Errorf("不允许删除主镜像列表 %s", mainMirror)
		}
		format = "mirrorlist"
	case filepath.Dir(cleanPath) == pacmanDir:
		base := filepath.Base(cleanPath)
		if !isPacmanAdditionalMirrorlistName(base) {
			return "", "", fmt.Errorf("文件名 %q 无效，仅允许 /etc/pacman.d/ 下包含 mirrorlist 的合法配置文件", base)
		}
		format = "mirrorlist"
	default:
		return "", "", fmt.Errorf("仅允许操作 %s、%s 或 %s 目录下的 mirrorlist 文件", confPath, mainMirror, pacmanDir)
	}

	if st, lErr := os.Lstat(pacmanDir); lErr == nil && st.Mode()&os.ModeSymlink != 0 {
		return "", "", fmt.Errorf("目录 %s 是符号链接，拒绝操作", pacmanDir)
	}
	if st, lErr := os.Lstat(cleanPath); lErr == nil && st.Mode()&os.ModeSymlink != 0 {
		return "", "", fmt.Errorf("文件 %s 是符号链接，拒绝操作", cleanPath)
	}

	return cleanPath, format, nil
}

func isValidPacmanServerURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ftp", "rsync":
		return u.Host != ""
	case "file":
		return u.Path != ""
	default:
		return false
	}
}

func validatePacmanContent(format, content string) []PkgDiagnostic {
	var diags []PkgDiagnostic
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	if format == "ini" {
		inSection := false
		for idx, raw := range lines {
			lineNum := idx + 1
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if strings.HasPrefix(trimmed, "[") {
				if !strings.HasSuffix(trimmed, "]") {
					diags = append(diags, PkgDiagnostic{
						Line:     lineNum,
						Severity: "error",
						Message:  "INI 段落头缺少闭合方括号 ']'",
					})
					continue
				}
				secName := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
				if !validPacmanSectionName.MatchString(secName) {
					diags = append(diags, PkgDiagnostic{
						Line:     lineNum,
						Severity: "error",
						Message:  fmt.Sprintf("无效的 INI 段落名称 %q", secName),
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
					Message:  "配置项必须位于 [section] 段落内",
				})
				continue
			}
			clean := stripPacmanInlineComment(trimmed)
			if clean == "" {
				continue
			}
			if k, v, ok := strings.Cut(clean, "="); ok {
				key := strings.TrimSpace(k)
				val := strings.TrimSpace(v)
				if !validPacmanINIKey.MatchString(key) {
					diags = append(diags, PkgDiagnostic{
						Line:     lineNum,
						Severity: "error",
						Message:  fmt.Sprintf("无效的配置键名 %q", key),
					})
					continue
				}
				if strings.EqualFold(key, "Server") && !isValidPacmanServerURL(val) {
					diags = append(diags, PkgDiagnostic{
						Line:     lineNum,
						Severity: "error",
						Message:  fmt.Sprintf("无效的 Server 源地址: %s", val),
					})
				} else if strings.EqualFold(key, "Include") && val == "" {
					diags = append(diags, PkgDiagnostic{
						Line:     lineNum,
						Severity: "error",
						Message:  "Include 路径不能为空",
					})
				}
				continue
			}
			// Boolean flag in [options], e.g. Color, ILoveCandy, CheckSpace
			if !validPacmanINIKey.MatchString(clean) {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "无效的 INI 配置行，应为 Key = Value 或布尔开关名",
				})
			}
		}
		return diags
	}

	// mirrorlist validation
	for idx, raw := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		clean := stripPacmanInlineComment(trimmed)
		if clean == "" {
			continue
		}
		k, v, ok := strings.Cut(clean, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "Server") {
			diags = append(diags, PkgDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  "mirrorlist 有效配置行必须为 Server = <url> 格式",
			})
			continue
		}
		val := strings.TrimSpace(v)
		if !isValidPacmanServerURL(val) {
			diags = append(diags, PkgDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  fmt.Sprintf("无效的镜像源 URL: %s", val),
			})
		}
	}
	return diags
}

type pacmanMirrorTargets struct {
	presetName          string
	mainServerURL       string
	archlinuxCNURL      string
	supportsArchLinuxCN bool
	flavour             string // "arch", "archarm", "manjaro"
}

func isPacmanARMArch(arch string) bool {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "aarch64", "arm64", "armv7h", "armv7l", "arm":
		return true
	default:
		return false
	}
}

func detectPacmanDistroFlavour(osInfo PkgOSInfo, mainMirrorFile *PkgSourceFile) (flavour, manjaroBranch string) {
	isManjaro := osInfo.ID == "manjaro" || osInfo.ID == "manjaro-arm" || strings.Contains(osInfo.IDLike, "manjaro")
	isARM := osInfo.ID == "archarm" || strings.Contains(strings.ToLower(osInfo.PrettyName), "arch linux arm") || isPacmanARMArch(osInfo.Arch)

	if mainMirrorFile != nil {
		for _, e := range mainMirrorFile.Entries {
			for _, u := range e.URIs {
				low := strings.ToLower(u)
				if strings.Contains(low, "/manjaro/") || strings.Contains(low, "manjaro.org") {
					isManjaro = true
					if b := extractManjaroBranch(u); b != "" {
						manjaroBranch = b
					}
				}
				if strings.Contains(low, "archlinuxarm") || strings.Contains(low, "$arch/$repo") {
					isARM = true
				}
			}
		}
	}

	if isManjaro {
		if manjaroBranch == "" {
			if isARM {
				manjaroBranch = "arm-stable"
			} else {
				manjaroBranch = "stable"
			}
		}
		return "manjaro", manjaroBranch
	}
	if isARM {
		return "archarm", ""
	}
	return "arch", ""
}

func extractManjaroBranch(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i, p := range parts {
		if (p == "manjaro" || p == "repo") && i+1 < len(parts) {
			next := parts[i+1]
			if next != "$repo" && next != "$arch" && next != "" {
				return next
			}
		}
	}
	return ""
}

func resolvePacmanMirrorTargets(snap PkgSourcesSnapshot, req PkgMirrorRequest) (pacmanMirrorTargets, error) {
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto != "http" {
		proto = "https"
	}
	presetID := strings.ToLower(strings.TrimSpace(req.PresetID))
	if presetID == "" {
		return pacmanMirrorTargets{}, fmt.Errorf("请选择镜像源预设")
	}

	var mainFile *PkgSourceFile
	for i := range snap.Files {
		if snap.Files[i].IsMain {
			mainFile = &snap.Files[i]
			break
		}
	}
	flavour, manjaroBranch := detectPacmanDistroFlavour(snap.OS, mainFile)

	if presetID == "custom" {
		base, err := validateCustomBaseURL(req.CustomBaseURL)
		if err != nil {
			return pacmanMirrorTargets{}, err
		}
		var mainURL string
		var cnURL string
		supportsCN := false
		low := strings.ToLower(base)
		switch {
		case strings.Contains(base, "$repo") || strings.Contains(base, "$arch"):
			mainURL = base
		case flavour == "manjaro":
			if strings.HasSuffix(low, "/manjaro") {
				mainURL = fmt.Sprintf("%s/%s/$repo/$arch", base, manjaroBranch)
			} else {
				mainURL = fmt.Sprintf("%s/manjaro/%s/$repo/$arch", base, manjaroBranch)
			}
		case flavour == "archarm":
			if strings.HasSuffix(low, "/archlinuxarm") {
				mainURL = base + "/$arch/$repo"
			} else {
				mainURL = base + "/archlinuxarm/$arch/$repo"
			}
		default:
			if strings.HasSuffix(low, "/archlinux") {
				mainURL = base + "/$repo/os/$arch"
			} else {
				mainURL = base + "/archlinux/$repo/os/$arch"
			}
		}
		if strings.HasSuffix(low, "/archlinuxcn") {
			cnURL = base + "/$arch"
			supportsCN = true
		}
		return pacmanMirrorTargets{
			presetName:          base,
			mainServerURL:       mainURL,
			archlinuxCNURL:      cnURL,
			supportsArchLinuxCN: supportsCN,
			flavour:             flavour,
		}, nil
	}

	if presetID == "official" {
		var mainURL string
		switch flavour {
		case "manjaro":
			mainURL = fmt.Sprintf("%s://mirrors.manjaro.org/repo/%s/$repo/$arch", proto, manjaroBranch)
		case "archarm":
			mainURL = fmt.Sprintf("%s://mirror.archlinuxarm.org/$arch/$repo", proto)
		default:
			mainURL = fmt.Sprintf("%s://geo.mirror.pkgbuild.com/$repo/os/$arch", proto)
		}
		return pacmanMirrorTargets{
			presetName:          "官方默认源",
			mainServerURL:       mainURL,
			archlinuxCNURL:      fmt.Sprintf("%s://repo.archlinuxcn.org/$arch", proto),
			supportsArchLinuxCN: true,
			flavour:             flavour,
		}, nil
	}

	var preset *PkgMirrorPreset
	for _, p := range builtinPacmanMirrorPresets() {
		if p.ID == presetID {
			cp := p
			preset = &cp
			break
		}
	}
	if preset == nil {
		return pacmanMirrorTargets{}, fmt.Errorf("未知的镜像源预设: %s", presetID)
	}

	var mainURL string
	switch flavour {
	case "manjaro":
		mainURL = fmt.Sprintf("%s://%s/manjaro/%s/$repo/$arch", proto, preset.Host, manjaroBranch)
	case "archarm":
		mainURL = fmt.Sprintf("%s://%s/archlinuxarm/$arch/$repo", proto, preset.Host)
	default:
		mainURL = fmt.Sprintf("%s://%s/archlinux/$repo/os/$arch", proto, preset.Host)
	}

	var cnURL string
	supportsCN := presetID == "tuna" || presetID == "ustc" || presetID == "aliyun"
	if supportsCN {
		cnURL = fmt.Sprintf("%s://%s/archlinuxcn/$arch", proto, preset.Host)
	}

	return pacmanMirrorTargets{
		presetName:          preset.Name,
		mainServerURL:       mainURL,
		archlinuxCNURL:      cnURL,
		supportsArchLinuxCN: supportsCN,
		flavour:             flavour,
	}, nil
}

func isArchLinuxCNFile(f PkgSourceFile) bool {
	if strings.Contains(strings.ToLower(f.Name), "archlinuxcn") {
		return true
	}
	for _, e := range f.Entries {
		for _, u := range e.URIs {
			if strings.Contains(strings.ToLower(u), "archlinuxcn") {
				return true
			}
		}
	}
	return false
}

func rewritePacmanMirrorlistContent(content, targetURL string) (after string, changed bool, activeCount int) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	out := make([]string, len(lines))
	for i, raw := range lines {
		out[i] = raw
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		val, ok := parsePacmanServerLine(trimmed)
		if !ok {
			continue
		}
		activeCount++
		if val != targetURL {
			out[i] = "Server = " + targetURL
			changed = true
		}
	}
	return strings.Join(out, "\n"), changed, activeCount
}

func generatePacmanMirrorlistTemplate(beforeContent string, targets pacmanMirrorTargets) string {
	var prevActive []string
	for _, e := range parsePacmanMirrorlist(beforeContent) {
		if e.Enabled && len(e.URIs) > 0 {
			prevActive = append(prevActive, e.URIs[0])
		}
	}
	var b strings.Builder
	b.WriteString("# Generated by Backplane\n")
	fmt.Fprintf(&b, "# Selected mirror: %s\n", targets.presetName)
	fmt.Fprintf(&b, "Server = %s\n", targets.mainServerURL)
	if len(prevActive) > 0 {
		b.WriteString("\n# Previous active mirrors replaced by Backplane:\n")
		for _, u := range prevActive {
			fmt.Fprintf(&b, "# Server = %s\n", u)
		}
	} else {
		b.WriteString("\n# Previous mirrors were commented out or absent; Backplane configured the primary mirror above.\n")
	}
	return b.String()
}

func rewritePacmanConfArchLinuxCN(content, targetURL string) (after string, changed bool, foundActive bool) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	out := make([]string, len(lines))
	inCN := false
	for i, raw := range lines {
		out[i] = raw
		trimmed := strings.TrimSpace(raw)
		if name, enabled, isSec := parsePacmanSectionHeader(trimmed); isSec {
			inCN = enabled && strings.EqualFold(name, "archlinuxcn")
			continue
		}
		if !inCN || trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		val, ok := parsePacmanServerLine(trimmed)
		if !ok {
			continue
		}
		foundActive = true
		if targetURL != "" && val != targetURL {
			out[i] = "Server = " + targetURL
			changed = true
		}
	}
	return strings.Join(out, "\n"), changed, foundActive
}

func buildPacmanMirrorPlan(snap PkgSourcesSnapshot, req PkgMirrorRequest, env pacmanEnv) (*PkgMirrorPlan, error) {
	if !snap.Supported {
		return nil, fmt.Errorf("%s", snap.UnsupportedMsg)
	}
	targets, err := resolvePacmanMirrorTargets(snap, req)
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

	plan := &PkgMirrorPlan{
		Changes: []PkgPlannedFileChange{},
	}

	var mainFile *PkgSourceFile
	for i := range snap.Files {
		if snap.Files[i].IsMain {
			mainFile = &snap.Files[i]
			break
		}
	}
	mainPath := filepath.Join(env.pacmanDir, "mirrorlist")
	var mainBefore string
	mainExists := false
	if mainFile != nil {
		mainPath = mainFile.Path
		mainBefore = mainFile.Content
		mainExists = mainFile.Exists
	}

	if mode == "template" {
		after := generatePacmanMirrorlistTemplate(mainBefore, targets)
		action := "update"
		if !mainExists {
			action = "create"
		}
		changed := strings.ReplaceAll(mainBefore, "\r\n", "\n") != strings.ReplaceAll(after, "\r\n", "\n")
		plan.Changes = append(plan.Changes, PkgPlannedFileChange{
			Path:          mainPath,
			Action:        action,
			BeforeContent: mainBefore,
			AfterContent:  after,
			Changed:       changed,
			Summary:       fmt.Sprintf("按模板生成 %s 镜像列表", targets.presetName),
		})
	} else {
		var after string
		var changed bool
		var activeCount int
		if mainExists {
			after, changed, activeCount = rewritePacmanMirrorlistContent(mainBefore, targets.mainServerURL)
		}
		if !mainExists || activeCount == 0 {
			after = generatePacmanMirrorlistTemplate(mainBefore, targets)
			action := "update"
			if !mainExists {
				action = "create"
			}
			changed = strings.ReplaceAll(mainBefore, "\r\n", "\n") != strings.ReplaceAll(after, "\r\n", "\n")
			plan.Changes = append(plan.Changes, PkgPlannedFileChange{
				Path:          mainPath,
				Action:        action,
				BeforeContent: mainBefore,
				AfterContent:  after,
				Changed:       changed,
				Summary:       "原镜像列表中无激活镜像，已生成 clean mirrorlist",
			})
		} else if changed {
			plan.Changes = append(plan.Changes, PkgPlannedFileChange{
				Path:          mainPath,
				Action:        "update",
				BeforeContent: mainBefore,
				AfterContent:  after,
				Changed:       true,
				Summary:       fmt.Sprintf("更新 %s 中的激活镜像地址", filepath.Base(mainPath)),
			})
		}
	}

	warnedArchLinuxCN := false
	for _, f := range snap.Files {
		if f.IsMain || !f.Exists {
			continue
		}
		if f.Format == "mirrorlist" && isArchLinuxCNFile(f) {
			hasActive := false
			for _, e := range f.Entries {
				if e.Enabled {
					hasActive = true
					break
				}
			}
			if !hasActive {
				continue
			}
			if targets.supportsArchLinuxCN && targets.archlinuxCNURL != "" {
				after, changed, _ := rewritePacmanMirrorlistContent(f.Content, targets.archlinuxCNURL)
				if changed {
					plan.Changes = append(plan.Changes, PkgPlannedFileChange{
						Path:          f.Path,
						Action:        "update",
						BeforeContent: f.Content,
						AfterContent:  after,
						Changed:       true,
						Summary:       fmt.Sprintf("更新 %s 中的 ArchLinuxCN 镜像地址", f.Name),
					})
				}
			} else if !warnedArchLinuxCN {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("所选镜像源 (%s) 暂不提供 ArchLinuxCN 镜像，ArchLinuxCN 源将保持不变", req.PresetID))
				warnedArchLinuxCN = true
			}
			continue
		}
		if f.Format == "ini" {
			after, changed, foundActiveCN := rewritePacmanConfArchLinuxCN(f.Content, targets.archlinuxCNURL)
			if foundActiveCN {
				if targets.supportsArchLinuxCN && targets.archlinuxCNURL != "" {
					if changed {
						plan.Changes = append(plan.Changes, PkgPlannedFileChange{
							Path:          f.Path,
							Action:        "update",
							BeforeContent: f.Content,
							AfterContent:  after,
							Changed:       true,
							Summary:       fmt.Sprintf("更新 %s 中的 [archlinuxcn] Server 地址", f.Name),
						})
					}
				} else if !warnedArchLinuxCN {
					plan.Warnings = append(plan.Warnings, fmt.Sprintf("所选镜像源 (%s) 暂不提供 ArchLinuxCN 镜像，pacman.conf 中的 [archlinuxcn] 将保持不变", req.PresetID))
					warnedArchLinuxCN = true
				}
			}
		}
	}

	return plan, nil
}

func (p *pacmanPkgBackend) previewMirrorWithEnv(ctx context.Context, env pacmanEnv, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	snap := p.collectSnapshotWithEnv(ctx, env)
	return buildPacmanMirrorPlan(snap, req, env)
}

func (p *pacmanPkgBackend) applyMirrorWithEnv(ctx context.Context, env pacmanEnv, req PkgMirrorRequest) (map[string]any, error) {
	snap := p.collectSnapshotWithEnv(ctx, env)
	plan, err := buildPacmanMirrorPlan(snap, req, env)
	if err != nil {
		return nil, err
	}
	updateFn := env.runUpdateFn
	if updateFn == nil {
		updateFn = p.RunUpdate
	}
	return ApplyPkgPlanWithRollback(
		ctx,
		plan,
		func(path, content string) ([]PkgDiagnostic, error) {
			_, format, pErr := validatePacmanPath(env, path, true)
			if pErr != nil {
				return nil, pErr
			}
			return validatePacmanContent(format, content), nil
		},
		req.RunUpdate,
		req.RollbackOnError,
		updateFn,
		func(c context.Context) PkgSourcesSnapshot {
			return p.collectSnapshotWithEnv(c, env)
		},
	)
}

func (p *pacmanPkgBackend) saveFileWithEnv(ctx context.Context, env pacmanEnv, rawPath, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	cleanPath, format, err := validatePacmanPath(env, rawPath, true)
	if err != nil {
		return nil, err
	}
	updateFn := env.runUpdateFn
	if updateFn == nil {
		updateFn = p.RunUpdate
	}
	return SavePkgFileWithRollback(
		ctx,
		cleanPath,
		content,
		func(c string) []PkgDiagnostic {
			return validatePacmanContent(format, c)
		},
		runUpdate,
		rollbackOnError,
		updateFn,
		func(c context.Context) PkgSourcesSnapshot {
			return p.collectSnapshotWithEnv(c, env)
		},
	)
}

func (p *pacmanPkgBackend) deleteFileWithEnv(ctx context.Context, env pacmanEnv, rawPath string) (map[string]any, error) {
	cleanPath, _, err := validatePacmanPath(env, rawPath, false)
	if err != nil {
		return nil, err
	}
	return DeleteRegularPkgFile(ctx, cleanPath, func(c context.Context) PkgSourcesSnapshot {
		return p.collectSnapshotWithEnv(c, env)
	})
}
