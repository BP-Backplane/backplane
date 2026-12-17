package agent

import (
	"context"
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
	registerPkgManager(&brewPkgBackend{})
}

type brewPkgBackend struct{}

func (b *brewPkgBackend) ID() string        { return "brew" }
func (b *brewPkgBackend) Label() string     { return "Homebrew (macOS / Linuxbrew)" }
func (b *brewPkgBackend) UpdateCmd() string { return "brew update" }

type brewEnv struct {
	brewBin     string
	brewPrefix  string
	brewEnvFile string
	goos        string
	goarch      string
	macProduct  string
	macVersion  string
	runUpdateFn func(context.Context, brewEnv) (string, int64, error)
}

var (
	validBrewEnvKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	brewManagedKeys = []string{
		"HOMEBREW_API_DOMAIN",
		"HOMEBREW_BOTTLE_DOMAIN",
		"HOMEBREW_BREW_GIT_REMOTE",
		"HOMEBREW_CORE_GIT_REMOTE",
	}
)

func findBrewBinaryAndPrefix() (binPath, prefix string) {
	if envPrefix := strings.TrimSpace(os.Getenv("HOMEBREW_PREFIX")); envPrefix != "" {
		cand := filepath.Join(envPrefix, "bin", "brew")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, envPrefix
		}
	}
	if p, err := exec.LookPath("brew"); err == nil {
		return p, filepath.Dir(filepath.Dir(p))
	}
	// LaunchDaemons run with minimal PATH (/usr/bin:/bin:/usr/sbin:/sbin), missing Homebrew paths.
	candidates := []struct {
		bin    string
		prefix string
	}{
		{"/opt/homebrew/bin/brew", "/opt/homebrew"},
		{"/usr/local/bin/brew", "/usr/local"},
		{"/home/linuxbrew/.linuxbrew/bin/brew", "/home/linuxbrew/.linuxbrew"},
	}
	for _, c := range candidates {
		if st, err := os.Stat(c.bin); err == nil && !st.IsDir() {
			return c.bin, c.prefix
		}
	}
	return "", ""
}

func defaultBrewEnv() brewEnv {
	binPath, prefix := findBrewBinaryAndPrefix()
	env := brewEnv{
		brewBin:    binPath,
		brewPrefix: prefix,
		goos:       runtime.GOOS,
		goarch:     runtime.GOARCH,
		runUpdateFn: func(ctx context.Context, e brewEnv) (string, int64, error) {
			return runBrewUpdatePlatform(ctx, e)
		},
	}
	if prefix != "" {
		env.brewEnvFile = filepath.Join(prefix, "etc", "homebrew", "brew.env")
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("sw_vers", "-productName").Output(); err == nil {
			env.macProduct = strings.TrimSpace(string(out))
		}
		if out, err := exec.Command("sw_vers", "-productVersion").Output(); err == nil {
			env.macVersion = strings.TrimSpace(string(out))
		}
	}
	return env
}

func (b *brewPkgBackend) Detect(_ context.Context) bool {
	return detectBrewWithEnv(defaultBrewEnv())
}

func detectBrewWithEnv(env brewEnv) bool {
	return (env.goos == "darwin" || env.goos == "linux") && env.brewBin != "" && env.brewPrefix != ""
}

func (b *brewPkgBackend) RunUpdate(ctx context.Context) (string, int64, error) {
	env := defaultBrewEnv()
	return env.runUpdateFn(ctx, env)
}

func (b *brewPkgBackend) CollectSnapshot(ctx context.Context) PkgSourcesSnapshot {
	return b.collectSnapshotWithEnv(ctx, defaultBrewEnv())
}

func (b *brewPkgBackend) PreviewMirror(ctx context.Context, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	return b.previewMirrorWithEnv(ctx, defaultBrewEnv(), req)
}

func (b *brewPkgBackend) ApplyMirror(ctx context.Context, req PkgMirrorRequest) (map[string]any, error) {
	res, err := b.applyMirrorWithEnv(ctx, defaultBrewEnv(), req)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

func (b *brewPkgBackend) SaveFile(ctx context.Context, path, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	res, err := b.saveFileWithEnv(ctx, defaultBrewEnv(), path, content, runUpdate, rollbackOnError)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

func (b *brewPkgBackend) DeleteFile(_ context.Context, _ string) (map[string]any, error) {
	return nil, fmt.Errorf("当前 Homebrew 模式不支持删除 brew.env 配置文件")
}

func builtinBrewMirrorPresets() []PkgMirrorPreset {
	return []PkgMirrorPreset{
		{
			ID:          "tuna",
			Name:        "清华大学 TUNA",
			Host:        "mirrors.tuna.tsinghua.edu.cn",
			Description: "教育网与公网高速镜像，提供 Homebrew API / Bottles / Git 完整加速",
			SupportsTLS: true,
		},
		{
			ID:          "ustc",
			Name:        "中科大 USTC",
			Host:        "mirrors.ustc.edu.cn",
			Description: "中国科学技术大学开源镜像站，提供 Homebrew API / Bottles / Git 加速",
			SupportsTLS: true,
		},
		{
			ID:          "aliyun",
			Name:        "阿里云镜像",
			Host:        "mirrors.aliyun.com",
			Description: "阿里云 BGP 多线 CDN 加速，适合公网 macOS / Linuxbrew",
			SupportsTLS: true,
		},
		{
			ID:          "tencent",
			Name:        "腾讯云镜像",
			Host:        "mirrors.cloud.tencent.com",
			Description: "腾讯云开源镜像站，提供 Homebrew API / Bottles / Git 加速",
			SupportsTLS: true,
		},
		{
			ID:          "official",
			Name:        "官方默认源",
			Host:        "formulae.brew.sh",
			Description: "恢复 Homebrew 上游官方 API 与 GitHub Bottles 默认源",
			SupportsTLS: true,
		},
	}
}

func detectBrewOS(env brewEnv) PkgOSInfo {
	if env.goos == "darwin" {
		name := env.macProduct
		if name == "" {
			name = "macOS"
		}
		pretty := strings.TrimSpace(name + " " + env.macVersion)
		return PkgOSInfo{
			ID:         "macos",
			VersionID:  env.macVersion,
			PrettyName: pretty,
			Arch:       env.goarch,
		}
	}
	info := readGenericOSRelease("/etc/os-release")
	if info.Arch == "" {
		info.Arch = env.goarch
	}
	return info
}

func (b *brewPkgBackend) collectSnapshotWithEnv(_ context.Context, env brewEnv) PkgSourcesSnapshot {
	snap := PkgSourcesSnapshot{
		Manager:       b.ID(),
		ManagerLabel:  b.Label(),
		UpdateCmd:     b.UpdateCmd(),
		OS:            detectBrewOS(env),
		Files:         []PkgSourceFile{},
		ActiveMirrors: []string{},
		Presets:       builtinBrewMirrorPresets(),
		Capabilities: PkgCapabilities{
			CanCreateFile:    false,
			CanDeleteFile:    false,
			SupportsProtocol: true,
			SupportsTemplate: false,
		},
	}

	if env.goos != "darwin" && env.goos != "linux" {
		snap.Supported = false
		snap.UnsupportedMsg = fmt.Sprintf("当前节点操作系统为 %s，Homebrew 软件源管理仅支持 macOS 与 Linux", env.goos)
		return snap
	}
	if env.brewBin == "" || env.brewPrefix == "" {
		snap.Supported = false
		snap.UnsupportedMsg = "未检测到 brew 命令，请先安装 Homebrew 后再管理软件源"
		return snap
	}

	snap.Supported = true
	var content string
	exists := false
	if raw, err := os.ReadFile(env.brewEnvFile); err == nil {
		content = string(raw)
		exists = true
	}

	snap.Files = append(snap.Files, PkgSourceFile{
		Path:      env.brewEnvFile,
		Name:      "brew.env",
		Format:    "env",
		IsMain:    true,
		Exists:    exists,
		CanDelete: false,
		Content:   content,
		Entries:   ParseBrewEnvContent(content),
	})

	snap.ActiveMirrors = CollectUniqueMirrorHosts(snap.Files)
	if len(snap.ActiveMirrors) == 0 {
		snap.ActiveMirrors = []string{"formulae.brew.sh (官方默认)"}
	}
	return snap
}

func parseBrewEnvLine(line string) (key, val string, hasExport, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", "", false, false
	}
	if strings.HasPrefix(trimmed, "export ") {
		hasExport = true
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "export "))
	}
	k, v, hasEq := strings.Cut(trimmed, "=")
	if !hasEq {
		return "", "", hasExport, false
	}
	key = strings.TrimSpace(k)
	val = strings.TrimSpace(v)
	// Strip surrounding single or double quotes for parsed inspection.
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		val = val[1 : len(val)-1]
	}
	return key, val, hasExport, key != ""
}

// ParseBrewEnvContent parses Homebrew brew.env lines into structured PkgSourceEntry items.
func ParseBrewEnvContent(content string) []PkgSourceEntry {
	entries := []PkgSourceEntry{}
	for idx, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		key, val, _, ok := parseBrewEnvLine(rawLine)
		if !ok {
			continue
		}
		uris := []string{}
		if u, err := url.Parse(val); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			uris = []string{val}
		}
		entries = append(entries, PkgSourceEntry{
			Line:    idx + 1,
			Format:  "env",
			Enabled: true,
			Name:    key,
			Types:   []string{"env"},
			URIs:    uris,
			Suites:  []string{val},
			Raw:     strings.TrimSpace(rawLine),
		})
	}
	return entries
}

// ValidateBrewEnvContent checks brew.env syntax and validates URL-shaped Homebrew mirror values.
func ValidateBrewEnvContent(content string) []PkgDiagnostic {
	diags := []PkgDiagnostic{}
	seen := make(map[string]int)
	for idx, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		lineNo := idx + 1
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, val, _, ok := parseBrewEnvLine(rawLine)
		if !ok {
			diags = append(diags, PkgDiagnostic{
				Line:     lineNo,
				Severity: "error",
				Message:  "期望 KEY=VALUE 格式的环境变量赋值",
			})
			continue
		}
		if !validBrewEnvKey.MatchString(key) {
			diags = append(diags, PkgDiagnostic{
				Line:     lineNo,
				Severity: "error",
				Message:  fmt.Sprintf("非法变量名 %q", key),
			})
			continue
		}
		if prevLine, dup := seen[key]; dup {
			diags = append(diags, PkgDiagnostic{
				Line:     lineNo,
				Severity: "warning",
				Message:  fmt.Sprintf("变量 %s 与第 %d 行重复（后者将覆盖前者）", key, prevLine),
			})
		}
		seen[key] = lineNo

		if strings.HasSuffix(key, "_DOMAIN") || strings.HasSuffix(key, "_REMOTE") || strings.HasSuffix(key, "_URL") {
			u, err := url.Parse(val)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNo,
					Severity: "error",
					Message:  fmt.Sprintf("%s 必须为有效的 http/https URL", key),
				})
			}
		}
	}
	return diags
}

func resolveBrewPresetVars(req PkgMirrorRequest) (map[string]string, error) {
	scheme := "https"
	if strings.EqualFold(strings.TrimSpace(req.Protocol), "http") {
		scheme = "http"
	}
	presetID := strings.ToLower(strings.TrimSpace(req.PresetID))
	switch presetID {
	case "official":
		return map[string]string{}, nil
	case "tuna":
		base := scheme + "://mirrors.tuna.tsinghua.edu.cn"
		return map[string]string{
			"HOMEBREW_API_DOMAIN":      base + "/homebrew-bottles/api",
			"HOMEBREW_BOTTLE_DOMAIN":   base + "/homebrew-bottles",
			"HOMEBREW_BREW_GIT_REMOTE": base + "/git/homebrew/brew.git",
			"HOMEBREW_CORE_GIT_REMOTE": base + "/git/homebrew/homebrew-core.git",
		}, nil
	case "ustc":
		base := scheme + "://mirrors.ustc.edu.cn"
		return map[string]string{
			"HOMEBREW_API_DOMAIN":      base + "/homebrew-bottles/api",
			"HOMEBREW_BOTTLE_DOMAIN":   base + "/homebrew-bottles",
			"HOMEBREW_BREW_GIT_REMOTE": base + "/brew.git",
			"HOMEBREW_CORE_GIT_REMOTE": base + "/homebrew-core.git",
		}, nil
	case "aliyun":
		base := scheme + "://mirrors.aliyun.com/homebrew"
		return map[string]string{
			"HOMEBREW_API_DOMAIN":      base + "/homebrew-bottles/api",
			"HOMEBREW_BOTTLE_DOMAIN":   base + "/homebrew-bottles",
			"HOMEBREW_BREW_GIT_REMOTE": base + "/brew.git",
			"HOMEBREW_CORE_GIT_REMOTE": base + "/homebrew-core.git",
		}, nil
	case "tencent":
		base := scheme + "://mirrors.cloud.tencent.com/homebrew-bottles"
		gitBase := scheme + "://mirrors.cloud.tencent.com/homebrew"
		return map[string]string{
			"HOMEBREW_API_DOMAIN":      base + "/api",
			"HOMEBREW_BOTTLE_DOMAIN":   base,
			"HOMEBREW_BREW_GIT_REMOTE": gitBase + "/brew.git",
			"HOMEBREW_CORE_GIT_REMOTE": gitBase + "/homebrew-core.git",
		}, nil
	case "custom":
		custom := strings.TrimRight(strings.TrimSpace(req.CustomBaseURL), "/")
		u, err := url.Parse(custom)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("自定义镜像地址必须为完整的 http/https URL")
		}
		if strings.HasSuffix(custom, "/homebrew-bottles") {
			root := strings.TrimSuffix(custom, "/homebrew-bottles")
			return map[string]string{
				"HOMEBREW_API_DOMAIN":      custom + "/api",
				"HOMEBREW_BOTTLE_DOMAIN":   custom,
				"HOMEBREW_BREW_GIT_REMOTE": root + "/homebrew/brew.git",
				"HOMEBREW_CORE_GIT_REMOTE": root + "/homebrew/homebrew-core.git",
			}, nil
		}
		return map[string]string{
			"HOMEBREW_API_DOMAIN":      custom + "/homebrew-bottles/api",
			"HOMEBREW_BOTTLE_DOMAIN":   custom + "/homebrew-bottles",
			"HOMEBREW_BREW_GIT_REMOTE": custom + "/homebrew/brew.git",
			"HOMEBREW_CORE_GIT_REMOTE": custom + "/homebrew/homebrew-core.git",
		}, nil
	default:
		return nil, fmt.Errorf("未知 Homebrew 镜像预设: %s", req.PresetID)
	}
}

// RewriteBrewEnvContent updates Homebrew mirror variables in brew.env while preserving unrelated custom settings.
func RewriteBrewEnvContent(before string, desired map[string]string) string {
	managedSet := make(map[string]bool, len(brewManagedKeys))
	for _, k := range brewManagedKeys {
		managedSet[k] = true
	}

	normalized := strings.ReplaceAll(before, "\r\n", "\n")
	rawLines := strings.Split(normalized, "\n")
	if len(rawLines) == 1 && rawLines[0] == "" {
		rawLines = nil
	}

	var out []string
	written := make(map[string]bool)
	for _, line := range rawLines {
		key, _, _, ok := parseBrewEnvLine(line)
		if !ok || !managedSet[key] {
			out = append(out, line)
			continue
		}
		if val, keep := desired[key]; keep && val != "" {
			if !written[key] {
				out = append(out, fmt.Sprintf("%s=%s", key, val))
				written[key] = true
			}
		}
		// When switching to official defaults (empty desired map), drop old mirror overrides cleanly.
	}

	// Append missing managed keys in deterministic order.
	var missing []string
	for _, k := range brewManagedKeys {
		if val := desired[k]; val != "" && !written[k] {
			missing = append(missing, fmt.Sprintf("%s=%s", k, val))
			written[k] = true
		}
	}
	if len(missing) > 0 {
		for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
			out = out[:len(out)-1]
		}
		if len(out) == 0 {
			out = append(out, "# Managed by Backplane")
		}
		out = append(out, missing...)
	}

	result := strings.Join(out, "\n")
	if result != "" && !strings.HasSuffix(result, "\n") {
		result += "\n"
	}
	return result
}

func validateBrewTargetPath(env brewEnv, targetPath string) (string, error) {
	if env.brewEnvFile == "" {
		return "", fmt.Errorf("未检测到 Homebrew 安装路径")
	}
	cleanTarget := filepath.Clean(strings.TrimSpace(targetPath))
	if cleanTarget != filepath.Clean(env.brewEnvFile) {
		return "", fmt.Errorf("仅允许编辑 %s", env.brewEnvFile)
	}
	return cleanTarget, nil
}

func (b *brewPkgBackend) previewMirrorWithEnv(ctx context.Context, env brewEnv, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	snap := b.collectSnapshotWithEnv(ctx, env)
	if !snap.Supported {
		return nil, fmt.Errorf("%s", snap.UnsupportedMsg)
	}
	desired, err := resolveBrewPresetVars(req)
	if err != nil {
		return nil, err
	}

	before := ""
	action := "create"
	if len(snap.Files) > 0 {
		before = snap.Files[0].Content
		if snap.Files[0].Exists {
			action = "update"
		}
	}
	after := RewriteBrewEnvContent(before, desired)
	changed := before != after
	if !changed {
		action = "unchanged"
	}

	summary := fmt.Sprintf("写入 %d 项 Homebrew 镜像环境变量", len(desired))
	if len(desired) == 0 {
		summary = "移除镜像变量以恢复 Homebrew 官方默认源"
	}

	return &PkgMirrorPlan{
		Changes: []PkgPlannedFileChange{{
			Path:          env.brewEnvFile,
			Action:        action,
			BeforeContent: before,
			AfterContent:  after,
			Changed:       changed,
			Summary:       summary,
		}},
	}, nil
}

func (b *brewPkgBackend) applyMirrorWithEnv(ctx context.Context, env brewEnv, req PkgMirrorRequest) (map[string]any, error) {
	return ApplyPkgPlanWithRollback(
		ctx,
		func(c context.Context) (*PkgMirrorPlan, error) {
			return b.previewMirrorWithEnv(c, env, req)
		},
		func(path, content string) ([]PkgDiagnostic, error) {
			if _, vErr := validateBrewTargetPath(env, path); vErr != nil {
				return nil, vErr
			}
			return ValidateBrewEnvContent(content), nil
		},
		req.RunUpdate,
		req.RollbackOnError,
		func(c context.Context) (string, int64, error) {
			return env.runUpdateFn(c, env)
		},
		func(c context.Context) PkgSourcesSnapshot {
			return b.collectSnapshotWithEnv(c, env)
		},
	)
}

func (b *brewPkgBackend) saveFileWithEnv(ctx context.Context, env brewEnv, path, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	snap := b.collectSnapshotWithEnv(ctx, env)
	if !snap.Supported {
		return nil, fmt.Errorf("%s", snap.UnsupportedMsg)
	}
	cleanPath, err := validateBrewTargetPath(env, path)
	if err != nil {
		return nil, err
	}
	return SavePkgFileWithRollback(
		ctx,
		cleanPath,
		content,
		ValidateBrewEnvContent,
		runUpdate,
		rollbackOnError,
		func(c context.Context) (string, int64, error) {
			return env.runUpdateFn(c, env)
		},
		func(c context.Context) PkgSourcesSnapshot {
			return b.collectSnapshotWithEnv(c, env)
		},
	)
}

// Keep unused import check happy if sort is used in future helpers.
var _ = sort.Strings
