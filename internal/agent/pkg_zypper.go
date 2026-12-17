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
	registerPkgManager(&zypperPkgBackend{})
}

type zypperPkgBackend struct{}

func (z *zypperPkgBackend) ID() string        { return "zypper" }
func (z *zypperPkgBackend) Label() string     { return "Zypper (openSUSE / SLES)" }
func (z *zypperPkgBackend) UpdateCmd() string { return "zypper --non-interactive refresh" }

func (z *zypperPkgBackend) Detect(_ context.Context) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	st, err := os.Stat("/etc/zypp/repos.d")
	if err != nil || !st.IsDir() {
		return false
	}
	_, lookErr := exec.LookPath("zypper")
	return lookErr == nil
}

func (z *zypperPkgBackend) CollectSnapshot(ctx context.Context) PkgSourcesSnapshot {
	return collectZypperSnapshotWithEnv(ctx, defaultZypperEnv())
}

func (z *zypperPkgBackend) PreviewMirror(ctx context.Context, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	env := defaultZypperEnv()
	snap := collectZypperSnapshotWithEnv(ctx, env)
	return buildZypperMirrorPlan(snap, req)
}

func (z *zypperPkgBackend) ApplyMirror(ctx context.Context, req PkgMirrorRequest) (map[string]any, error) {
	res, err := applyZypperMirrorPlan(ctx, defaultZypperEnv(), req)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

func (z *zypperPkgBackend) SaveFile(ctx context.Context, path, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	res, err := saveZypperRepoFile(ctx, defaultZypperEnv(), path, content, runUpdate, rollbackOnError)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

func (z *zypperPkgBackend) DeleteFile(ctx context.Context, path string) (map[string]any, error) {
	res, err := deleteZypperRepoFile(ctx, defaultZypperEnv(), path)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

func (z *zypperPkgBackend) RunUpdate(ctx context.Context) (string, int64, error) {
	return runPkgCmd(ctx, "zypper", "--non-interactive", "refresh")
}

type zypperEnv struct {
	reposDir      string
	osReleasePath string
	hasZypper     bool
	goos          string
	goarch        string
	runUpdateFn   func(context.Context) (string, int64, error)
}

func defaultZypperEnv() zypperEnv {
	_, lookErr := exec.LookPath("zypper")
	return zypperEnv{
		reposDir:      "/etc/zypp/repos.d",
		osReleasePath: "/etc/os-release",
		hasZypper:     lookErr == nil,
		goos:          runtime.GOOS,
		goarch:        runtime.GOARCH,
		runUpdateFn: func(ctx context.Context) (string, int64, error) {
			return runPkgCmd(ctx, "zypper", "--non-interactive", "refresh")
		},
	}
}

var validZypperRepoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.repo$`)

// BuiltinZypperMirrorPresets returns the curated list of Zypper mirror providers for openSUSE.
func BuiltinZypperMirrorPresets() []PkgMirrorPreset {
	return []PkgMirrorPreset{
		{
			ID:          "tuna",
			Name:        "清华大学 TUNA",
			Host:        "mirrors.tuna.tsinghua.edu.cn",
			Description: "教育网与公网高速镜像，支持 openSUSE Leap / Tumbleweed",
			SupportsTLS: true,
		},
		{
			ID:          "ustc",
			Name:        "中科大 USTC",
			Host:        "mirrors.ustc.edu.cn",
			Description: "中国科学技术大学开源镜像站，支持 openSUSE Leap / Tumbleweed",
			SupportsTLS: true,
		},
		{
			ID:          "aliyun",
			Name:        "阿里云镜像",
			Host:        "mirrors.aliyun.com",
			Description: "阿里云 BGP 多线 CDN 加速，支持 openSUSE Leap / Tumbleweed",
			SupportsTLS: true,
		},
		{
			ID:          "huaweicloud",
			Name:        "华为云镜像",
			Host:        "repo.huaweicloud.com",
			Description: "华为云官方开源镜像站，支持 openSUSE Leap / Tumbleweed",
			SupportsTLS: true,
		},
		{
			ID:          "tencent",
			Name:        "腾讯云镜像",
			Host:        "mirrors.cloud.tencent.com",
			Description: "腾讯云高速软件源镜像，支持 openSUSE Leap / Tumbleweed",
			SupportsTLS: true,
		},
		{
			ID:          "official",
			Name:        "官方默认源",
			Host:        "download.opensuse.org",
			Description: "恢复 openSUSE 上游官方软件源",
			SupportsTLS: true,
		},
	}
}

func zypperCapabilities() PkgCapabilities {
	return PkgCapabilities{
		CanCreateFile:    true,
		CanDeleteFile:    true,
		NewFileFormats:   []string{"repo"},
		SupportsProtocol: true,
		SupportsTemplate: false,
	}
}

func collectZypperSnapshotWithEnv(_ context.Context, env zypperEnv) PkgSourcesSnapshot {
	osInfo := readGenericOSRelease(env.osReleasePath)
	if osInfo.Arch == "" {
		osInfo.Arch = env.goarch
	}

	snap := PkgSourcesSnapshot{
		Manager:       "zypper",
		ManagerLabel:  "Zypper (openSUSE / SLES)",
		UpdateCmd:     "zypper --non-interactive refresh",
		OS:            osInfo,
		Files:         []PkgSourceFile{},
		ActiveMirrors: []string{},
		Presets:       BuiltinZypperMirrorPresets(),
		Capabilities:  zypperCapabilities(),
	}

	if env.goos != "linux" {
		snap.Supported = false
		snap.UnsupportedMsg = fmt.Sprintf("当前节点操作系统为 %s，仅 Linux openSUSE / SLES 发行版支持 Zypper 软件源管理", env.goos)
		return snap
	}

	st, err := os.Stat(env.reposDir)
	if err != nil || !st.IsDir() {
		snap.Supported = false
		snap.UnsupportedMsg = "未检测到 /etc/zypp/repos.d 目录，当前系统可能不是 openSUSE / SLES 发行版"
		return snap
	}

	if !env.hasZypper {
		snap.Supported = false
		snap.UnsupportedMsg = "系统未安装 zypper 命令，无法管理 Zypper 软件源"
		return snap
	}

	snap.Supported = true

	if dirEntries, err := os.ReadDir(env.reposDir); err == nil {
		var names []string
		for _, de := range dirEntries {
			if de.IsDir() {
				continue
			}
			name := de.Name()
			if validZypperRepoName.MatchString(name) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		for _, name := range names {
			fullPath := filepath.Join(env.reposDir, name)
			lst, lErr := os.Lstat(fullPath)
			if lErr != nil || lst.Mode()&os.ModeSymlink != 0 || !lst.Mode().IsRegular() {
				continue
			}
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
				Entries:   ParseZypperRepoContent(content),
			})
		}
	}

	hosts := CollectUniqueMirrorHosts(snap.Files)
	if hosts != nil {
		snap.ActiveMirrors = hosts
	}

	return snap
}

// ParseZypperRepoContent parses Zypper .repo INI content into structured PkgSourceEntry items.
func ParseZypperRepoContent(content string) []PkgSourceEntry {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var entries []PkgSourceEntry
	var cur *PkgSourceEntry
	var curRaw []string

	flush := func() {
		if cur == nil {
			return
		}
		cur.Raw = strings.TrimRight(strings.Join(curRaw, "\n"), "\n")
		entries = append(entries, *cur)
		cur = nil
		curRaw = nil
	}

	for idx, raw := range lines {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			if cur != nil && trimmed != "" {
				curRaw = append(curRaw, raw)
			}
			continue
		}

		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			sec := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if sec != "" {
				flush()
				cur = &PkgSourceEntry{
					Line:    lineNum,
					Format:  "ini",
					Enabled: true,
					Section: sec,
					Types:   []string{"rpm-md"},
					URIs:    []string{},
				}
				curRaw = append(curRaw, raw)
				continue
			}
		}

		if cur == nil {
			continue
		}
		curRaw = append(curRaw, raw)

		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		switch key {
		case "name":
			cur.Name = val
		case "enabled":
			switch strings.ToLower(val) {
			case "0", "false", "no":
				cur.Enabled = false
			case "1", "true", "yes":
				cur.Enabled = true
			}
		case "type":
			if val != "" {
				cur.Types = []string{val}
			}
		case "baseurl":
			cur.URIs = append(cur.URIs, strings.Fields(val)...)
		case "gpgkey":
			cur.SignedBy = val
		}
	}
	flush()
	return entries
}

// ValidateZypperRepoPath ensures rawPath points strictly to a safe regular .repo file inside reposDir without symlinks or traversal.
func ValidateZypperRepoPath(reposDir, rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("请指定 Zypper 源文件路径")
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", fmt.Errorf("文件路径包含非法字符")
	}

	cleanDir := filepath.Clean(reposDir)
	if st, err := os.Lstat(cleanDir); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("仓库目录 %s 是符号链接，拒绝操作", cleanDir)
	}

	cleanPath := filepath.Clean(trimmed)
	if cleanPath == "." || cleanPath == cleanDir || filepath.Dir(cleanPath) != cleanDir {
		return "", fmt.Errorf("仅允许操作 %s 目录下的 .repo 文件", cleanDir)
	}

	base := filepath.Base(cleanPath)
	if !validZypperRepoName.MatchString(base) {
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

// ValidateZypperRepoContent checks syntax of Zypper .repo INI content and returns line-level diagnostics.
func ValidateZypperRepoContent(content string) []PkgDiagnostic {
	var diags []PkgDiagnostic
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	inSection := false

	for idx, raw := range strings.Split(normalized, "\n") {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}

		if strings.HasPrefix(trimmed, "[") {
			if !strings.HasSuffix(trimmed, "]") {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "INI 节头方括号 [...] 未正确闭合",
				})
				continue
			}
			sec := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if sec == "" || strings.ContainsAny(sec, "[]") {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "INI 节头 [alias] 不能为空或包含方括号",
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
				Message:  "配置项必须位于 [alias] 节头之后",
			})
			continue
		}

		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			diags = append(diags, PkgDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  "无效的 INI 配置行，必须为 key=value 格式",
			})
			continue
		}

		key := strings.TrimSpace(k)
		if key == "" || strings.ContainsAny(key, " \t") {
			diags = append(diags, PkgDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  fmt.Sprintf("无效的配置键名 %q", key),
			})
			continue
		}

		val := strings.TrimSpace(v)
		switch strings.ToLower(key) {
		case "baseurl":
			urls := strings.Fields(val)
			if len(urls) == 0 {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "baseurl 不能为空",
				})
				continue
			}
			for _, u := range urls {
				if !isValidZypperURI(u) {
					diags = append(diags, PkgDiagnostic{
						Line:     lineNum,
						Severity: "error",
						Message:  fmt.Sprintf("无效的 baseurl 地址: %s", u),
					})
				}
			}
		case "gpgkey":
			if val != "" {
				for _, u := range strings.Fields(val) {
					if !isValidZypperURI(u) {
						diags = append(diags, PkgDiagnostic{
							Line:     lineNum,
							Severity: "error",
							Message:  fmt.Sprintf("无效的 gpgkey 地址: %s", u),
						})
					}
				}
			}
		case "enabled":
			switch strings.ToLower(val) {
			case "1", "0", "true", "false", "yes", "no":
			default:
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  fmt.Sprintf("无效的 enabled 值 %q（仅支持 1/0/true/false/yes/no）", val),
				})
			}
		}
	}

	return diags
}

func isValidZypperURI(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "ftp", "smb", "cifs", "nfs":
		return u.Host != ""
	case "file", "dir", "iso", "cd", "dvd", "hd":
		return strings.HasPrefix(strings.ToLower(raw), scheme+":/")
	default:
		return false
	}
}

type zypperMirrorTarget struct {
	baseURL string // e.g. "https://mirrors.tuna.tsinghua.edu.cn/opensuse" or "https://download.opensuse.org"
}

func resolveZypperMirrorTarget(req PkgMirrorRequest) (zypperMirrorTarget, error) {
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto != "http" {
		proto = "https"
	}

	presetID := strings.ToLower(strings.TrimSpace(req.PresetID))
	if presetID == "" {
		return zypperMirrorTarget{}, fmt.Errorf("请选择镜像源预设")
	}

	if presetID == "custom" {
		base, err := validateCustomBaseURL(req.CustomBaseURL)
		if err != nil {
			return zypperMirrorTarget{}, err
		}
		if strings.HasSuffix(strings.ToLower(base), "/opensuse") {
			return zypperMirrorTarget{baseURL: base}, nil
		}
		return zypperMirrorTarget{baseURL: base + "/opensuse"}, nil
	}

	if presetID == "official" {
		return zypperMirrorTarget{baseURL: proto + "://download.opensuse.org"}, nil
	}

	for _, p := range BuiltinZypperMirrorPresets() {
		if p.ID == presetID {
			return zypperMirrorTarget{baseURL: fmt.Sprintf("%s://%s/opensuse", proto, p.Host)}, nil
		}
	}
	return zypperMirrorTarget{}, fmt.Errorf("未知的镜像源预设: %s", presetID)
}

var openSUSEDistroSubpathPrefixes = []string{
	"distribution/",
	"tumbleweed/",
	"update/",
	"source/",
	"debug/",
	"ports/",
	"slowroll/",
	"history/",
}

func isKnownZypperMirrorHost(host string) bool {
	if knownMirrorHosts[host] {
		return true
	}
	for _, p := range BuiltinZypperMirrorPresets() {
		if p.ID != "official" && strings.EqualFold(p.Host, host) {
			return true
		}
	}
	return false
}

func hasOpenSUSEDistroSubpath(subpath string) bool {
	low := strings.ToLower(strings.TrimLeft(subpath, "/"))
	for _, prefix := range openSUSEDistroSubpathPrefixes {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

// extractOpenSUSESubpath extracts the openSUSE repository subpath (e.g. "distribution/leap/$releasever/repo/oss/")
// if rawURI belongs to download.opensuse.org (non-OBS) or an existing mirror's */opensuse/... path.
// Third-party repos (Microsoft, Docker, NVIDIA, Packman, OBS /repositories/...) return ("", false).
func extractOpenSUSESubpath(rawURI string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())

	if host == "download.opensuse.org" {
		subpath := strings.TrimLeft(u.Path, "/")
		if subpath == "" || strings.HasPrefix(strings.ToLower(subpath), "repositories/") {
			return "", false
		}
		if u.RawQuery != "" {
			subpath += "?" + u.RawQuery
		}
		return subpath, true
	}

	lowPath := strings.ToLower(u.Path)
	idx := strings.Index(lowPath, "/opensuse/")
	if idx < 0 {
		return "", false
	}
	subpath := u.Path[idx+len("/opensuse/"):]
	if subpath == "" {
		return "", false
	}

	if isKnownZypperMirrorHost(host) || hasOpenSUSEDistroSubpath(subpath) {
		if u.RawQuery != "" {
			subpath += "?" + u.RawQuery
		}
		return subpath, true
	}

	return "", false
}

func rewriteZypperRepoFile(content string, target zypperMirrorTarget) (after string, changed bool, matched int) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	out := make([]string, len(lines))

	basePrefix := strings.TrimRight(target.baseURL, "/")
	for i, raw := range lines {
		out[i] = raw
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "[") {
			continue
		}
		eqIdx := strings.IndexByte(raw, '=')
		if eqIdx <= 0 {
			continue
		}
		key := strings.TrimSpace(raw[:eqIdx])
		if !strings.EqualFold(key, "baseurl") {
			continue
		}

		rhs := raw[eqIdx+1:]
		leadWS := rhs[:len(rhs)-len(strings.TrimLeft(rhs, " \t"))]
		tokens := strings.Fields(rhs)
		if len(tokens) == 0 {
			continue
		}

		lineChanged := false
		newTokens := make([]string, len(tokens))
		for ti, tok := range tokens {
			subpath, ok := extractOpenSUSESubpath(tok)
			if !ok {
				newTokens[ti] = tok
				continue
			}
			matched++
			newURL := basePrefix + "/" + strings.TrimLeft(subpath, "/")
			if newURL != tok {
				lineChanged = true
			}
			newTokens[ti] = newURL
		}

		if lineChanged {
			out[i] = raw[:eqIdx+1] + leadWS + strings.Join(newTokens, " ")
			changed = true
		}
	}

	return strings.Join(out, "\n"), changed, matched
}

func buildZypperMirrorPlan(snap PkgSourcesSnapshot, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	if !snap.Supported {
		return nil, fmt.Errorf("%s", snap.UnsupportedMsg)
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "" && mode != "rewrite" {
		return nil, fmt.Errorf("Zypper 仅支持智能替换模式，不支持 %s 模式", req.Mode) //nolint:staticcheck // ST1005: 以专有名词 Zypper 开头
	}

	target, err := resolveZypperMirrorTarget(req)
	if err != nil {
		return nil, err
	}

	plan := &PkgMirrorPlan{
		Changes: []PkgPlannedFileChange{},
	}

	matchedTotal := 0
	for _, f := range snap.Files {
		if !f.Exists {
			continue
		}
		after, changed, matched := rewriteZypperRepoFile(f.Content, target)
		matchedTotal += matched
		if changed {
			plan.Changes = append(plan.Changes, PkgPlannedFileChange{
				Path:          f.Path,
				Action:        "update",
				BeforeContent: f.Content,
				AfterContent:  after,
				Changed:       true,
				Summary:       fmt.Sprintf("更新 %s 中的 openSUSE 镜像地址", f.Name),
			})
		}
	}

	if matchedTotal == 0 {
		plan.Warnings = append(plan.Warnings, "未在 /etc/zypp/repos.d 中检测到可替换的 openSUSE 官方或已知镜像源，第三方仓库保持不变")
	}

	return plan, nil
}

func applyZypperMirrorPlan(ctx context.Context, env zypperEnv, req PkgMirrorRequest) (map[string]any, error) {
	updateFn := env.runUpdateFn
	if updateFn == nil {
		updateFn = func(c context.Context) (string, int64, error) {
			return runPkgCmd(c, "zypper", "--non-interactive", "refresh")
		}
	}

	return ApplyPkgPlanWithRollback(
		ctx,
		func(c context.Context) (*PkgMirrorPlan, error) {
			snap := collectZypperSnapshotWithEnv(c, env)
			return buildZypperMirrorPlan(snap, req)
		},
		func(path, content string) ([]PkgDiagnostic, error) {
			if _, pErr := ValidateZypperRepoPath(env.reposDir, path); pErr != nil {
				return nil, pErr
			}
			return ValidateZypperRepoContent(content), nil
		},
		req.RunUpdate,
		req.RollbackOnError,
		updateFn,
		func(c context.Context) PkgSourcesSnapshot {
			return collectZypperSnapshotWithEnv(c, env)
		},
	)
}

func saveZypperRepoFile(ctx context.Context, env zypperEnv, rawPath, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	cleanPath, err := ValidateZypperRepoPath(env.reposDir, rawPath)
	if err != nil {
		return nil, err
	}

	updateFn := env.runUpdateFn
	if updateFn == nil {
		updateFn = func(c context.Context) (string, int64, error) {
			return runPkgCmd(c, "zypper", "--non-interactive", "refresh")
		}
	}

	return SavePkgFileWithRollback(
		ctx,
		cleanPath,
		content,
		ValidateZypperRepoContent,
		runUpdate,
		rollbackOnError,
		updateFn,
		func(c context.Context) PkgSourcesSnapshot {
			return collectZypperSnapshotWithEnv(c, env)
		},
	)
}

func deleteZypperRepoFile(ctx context.Context, env zypperEnv, rawPath string) (map[string]any, error) {
	cleanPath, err := ValidateZypperRepoPath(env.reposDir, rawPath)
	if err != nil {
		return nil, err
	}
	return DeleteRegularPkgFile(ctx, cleanPath, func(c context.Context) PkgSourcesSnapshot {
		return collectZypperSnapshotWithEnv(c, env)
	})
}
