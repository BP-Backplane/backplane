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
	"strings"
)

func init() {
	registerPkgManager(&apkPkgBackend{})
}

type apkPkgBackend struct{}

func (a *apkPkgBackend) ID() string        { return "apk" }
func (a *apkPkgBackend) Label() string     { return "APK (Alpine Linux)" }
func (a *apkPkgBackend) UpdateCmd() string { return "apk update" }

type apkEnv struct {
	reposPath     string
	osReleasePath string
	hasApk        bool
	goos          string
	goarch        string
	runUpdateFn   func(context.Context) (string, int64, error)
}

func defaultApkEnv() apkEnv {
	_, lookErr := exec.LookPath("apk")
	return apkEnv{
		reposPath:     "/etc/apk/repositories",
		osReleasePath: "/etc/os-release",
		hasApk:        lookErr == nil,
		goos:          runtime.GOOS,
		goarch:        runtime.GOARCH,
		runUpdateFn:   runApkUpdate,
	}
}

func runApkUpdate(ctx context.Context) (string, int64, error) {
	return runPkgCmd(ctx, "apk", "update")
}

func (a *apkPkgBackend) Detect(_ context.Context) bool {
	return detectApkWithEnv(defaultApkEnv())
}

func detectApkWithEnv(env apkEnv) bool {
	if env.goos != "linux" || !env.hasApk {
		return false
	}
	st, err := os.Stat(env.reposPath)
	return err == nil && !st.IsDir()
}

func (a *apkPkgBackend) RunUpdate(ctx context.Context) (string, int64, error) {
	return runApkUpdate(ctx)
}

func (a *apkPkgBackend) CollectSnapshot(ctx context.Context) PkgSourcesSnapshot {
	return a.collectSnapshotWithEnv(ctx, defaultApkEnv())
}

func (a *apkPkgBackend) PreviewMirror(ctx context.Context, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	return a.previewMirrorWithEnv(ctx, defaultApkEnv(), req)
}

func (a *apkPkgBackend) ApplyMirror(ctx context.Context, req PkgMirrorRequest) (map[string]any, error) {
	res, err := a.applyMirrorWithEnv(ctx, defaultApkEnv(), req)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

func (a *apkPkgBackend) SaveFile(ctx context.Context, path, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	res, err := a.saveFileWithEnv(ctx, defaultApkEnv(), path, content, runUpdate, rollbackOnError)
	if res != nil {
		if snap, ok := res["snapshot"].(PkgSourcesSnapshot); ok {
			snap.AvailableManagers = detectAvailablePkgManagers(ctx)
			res["snapshot"] = snap
		}
	}
	return res, err
}

func (a *apkPkgBackend) DeleteFile(ctx context.Context, path string) (map[string]any, error) {
	return a.deleteFileWithEnv(ctx, defaultApkEnv(), path)
}

var validApkTag = regexp.MustCompile(`^@[A-Za-z0-9._-]+$`)

func builtinApkMirrorPresets() []PkgMirrorPreset {
	return []PkgMirrorPreset{
		{
			ID:          "tuna",
			Name:        "清华大学 TUNA",
			Host:        "mirrors.tuna.tsinghua.edu.cn",
			Description: "教育网与公网高速镜像，支持 Alpine Linux",
			SupportsTLS: true,
		},
		{
			ID:          "ustc",
			Name:        "中科大 USTC",
			Host:        "mirrors.ustc.edu.cn",
			Description: "中国科学技术大学开源镜像站，支持 Alpine Linux",
			SupportsTLS: true,
		},
		{
			ID:          "aliyun",
			Name:        "阿里云镜像",
			Host:        "mirrors.aliyun.com",
			Description: "阿里云 BGP 多线 CDN 加速，支持 Alpine Linux",
			SupportsTLS: true,
		},
		{
			ID:          "huaweicloud",
			Name:        "华为云镜像",
			Host:        "repo.huaweicloud.com",
			Description: "华为云官方开源镜像站，支持 Alpine Linux",
			SupportsTLS: true,
		},
		{
			ID:          "tencent",
			Name:        "腾讯云镜像",
			Host:        "mirrors.cloud.tencent.com",
			Description: "腾讯云高速软件源镜像，支持 Alpine Linux",
			SupportsTLS: true,
		},
		{
			ID:          "official",
			Name:        "官方默认源",
			Host:        "dl-cdn.alpinelinux.org",
			Description: "Alpine Linux 官方全球 CDN 软件源",
			SupportsTLS: true,
		},
	}
}

func mapGoArchToApkArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "arm":
		return "armv7"
	case "386":
		return "x86"
	case "ppc64le":
		return "ppc64le"
	case "s390x":
		return "s390x"
	case "riscv64":
		return "riscv64"
	default:
		return goarch
	}
}

func detectApkOS(env apkEnv) PkgOSInfo {
	info := readGenericOSRelease(env.osReleasePath)
	info.Arch = mapGoArchToApkArch(env.goarch)
	return info
}

func (a *apkPkgBackend) collectSnapshotWithEnv(_ context.Context, env apkEnv) PkgSourcesSnapshot {
	osInfo := detectApkOS(env)
	snap := PkgSourcesSnapshot{
		Manager:       a.ID(),
		ManagerLabel:  a.Label(),
		UpdateCmd:     a.UpdateCmd(),
		OS:            osInfo,
		Files:         []PkgSourceFile{},
		ActiveMirrors: []string{},
		Presets:       builtinApkMirrorPresets(),
		Capabilities: PkgCapabilities{
			CanCreateFile:    false,
			CanDeleteFile:    false,
			SupportsProtocol: true,
			SupportsTemplate: true,
		},
	}

	if env.goos != "linux" {
		snap.Supported = false
		snap.UnsupportedMsg = fmt.Sprintf("当前节点操作系统为 %s，仅 Linux 发行版支持 APK 软件源管理", env.goos)
		return snap
	}

	if _, err := os.Stat(env.reposPath); err != nil {
		snap.Supported = false
		snap.UnsupportedMsg = fmt.Sprintf("未检测到 %s，当前系统可能不是 Alpine Linux 发行版", env.reposPath)
		return snap
	}

	if !env.hasApk {
		snap.Supported = false
		snap.UnsupportedMsg = "系统未安装 apk 命令，无法管理 APK 软件源"
		return snap
	}

	snap.Supported = true

	if raw, err := os.ReadFile(env.reposPath); err == nil {
		content := string(raw)
		snap.Files = append(snap.Files, PkgSourceFile{
			Path:      env.reposPath,
			Name:      filepath.Base(env.reposPath),
			Format:    "apk",
			IsMain:    true,
			Exists:    true,
			CanDelete: false,
			Content:   content,
			Entries:   parseApkRepositories(content),
		})
	} else if errors.Is(err, os.ErrNotExist) {
		snap.Files = append(snap.Files, PkgSourceFile{
			Path:      env.reposPath,
			Name:      filepath.Base(env.reposPath),
			Format:    "apk",
			IsMain:    true,
			Exists:    false,
			CanDelete: false,
			Content:   "",
			Entries:   []PkgSourceEntry{},
		})
	}

	if hosts := CollectUniqueMirrorHosts(snap.Files); hosts != nil {
		snap.ActiveMirrors = hosts
	}

	return snap
}

func isApkTargetURIOrPath(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	if strings.HasPrefix(s, "/") {
		return !strings.Contains(s, "..")
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return (scheme == "http" || scheme == "https") && u.Host != ""
}

func extractApkSuiteAndComponent(target string) (suites, components []string) {
	pathStr := target
	if u, err := url.Parse(target); err == nil && u.Scheme != "" {
		pathStr = u.Path
	}
	pathStr = strings.TrimRight(pathStr, "/")
	if idx := strings.Index(pathStr, "/alpine/"); idx >= 0 {
		rest := strings.Trim(pathStr[idx+len("/alpine/"):], "/")
		parts := strings.Split(rest, "/")
		if len(parts) >= 2 {
			return []string{parts[0]}, []string{parts[1]}
		}
		if len(parts) == 1 && parts[0] != "" {
			return []string{parts[0]}, nil
		}
		return nil, nil
	}
	// Fallback for custom URLs without /alpine/ prefix, e.g. https://mirror.example.com/v3.20/main
	trimmed := strings.Trim(pathStr, "/")
	if trimmed != "" {
		parts := strings.Split(trimmed, "/")
		if len(parts) >= 2 {
			last := parts[len(parts)-1]
			prev := parts[len(parts)-2]
			if last == "main" || last == "community" || last == "testing" {
				return []string{prev}, []string{last}
			}
		}
	}
	return nil, nil
}

func parseApkLineFields(body string) (tag, target string, ok bool) {
	fields := strings.Fields(body)
	if len(fields) == 0 {
		return "", "", false
	}
	if strings.HasPrefix(fields[0], "@") {
		if len(fields) != 2 || !validApkTag.MatchString(fields[0]) {
			return "", "", false
		}
		if !isApkTargetURIOrPath(fields[1]) {
			return "", "", false
		}
		return fields[0], fields[1], true
	}
	if len(fields) != 1 {
		return "", "", false
	}
	if !isApkTargetURIOrPath(fields[0]) {
		return "", "", false
	}
	return "", fields[0], true
}

func parseApkRepositories(content string) []PkgSourceEntry {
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
			enabled = false
			body = strings.TrimSpace(strings.TrimLeft(body, "#"))
			// For commented lines, only treat as disabled repo entries if they start with @tag or URL/local path.
			if !strings.HasPrefix(body, "@") &&
				!strings.HasPrefix(body, "http://") &&
				!strings.HasPrefix(body, "https://") &&
				!strings.HasPrefix(body, "/") {
				continue
			}
		}
		tag, target, ok := parseApkLineFields(body)
		if !ok {
			continue
		}
		suites, comps := extractApkSuiteAndComponent(target)
		entries = append(entries, PkgSourceEntry{
			Line:       lineNum,
			Format:     "apk",
			Enabled:    enabled,
			Types:      []string{"apk"},
			Options:    tag,
			URIs:       []string{target},
			Suites:     suites,
			Components: comps,
			Raw:        raw,
		})
	}
	return entries
}

func validateApkPath(env apkEnv, rawPath string, allowMain bool) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "." {
		return "", fmt.Errorf("请指定 APK 源文件路径")
	}
	if strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("文件路径 %q 包含非法路径穿越片段", rawPath)
	}
	cleanPath := filepath.Clean(trimmed)
	expected := filepath.Clean(env.reposPath)
	if cleanPath != expected {
		return "", fmt.Errorf("仅允许操作 %s 文件", expected)
	}
	if !allowMain {
		return "", fmt.Errorf("不允许删除主配置文件 %s", expected)
	}
	if st, lErr := os.Lstat(filepath.Dir(cleanPath)); lErr == nil && st.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("目录 %s 是符号链接，拒绝操作", filepath.Dir(cleanPath))
	}
	if st, lErr := os.Lstat(cleanPath); lErr == nil && st.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("文件 %s 是符号链接，拒绝操作", cleanPath)
	}
	return cleanPath, nil
}

func validateApkContent(content string) []PkgDiagnostic {
	var diags []PkgDiagnostic
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	for idx, raw := range strings.Split(normalized, "\n") {
		lineNum := idx + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		var target string
		if strings.HasPrefix(fields[0], "@") {
			if !validApkTag.MatchString(fields[0]) {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  fmt.Sprintf("无效的 @tag 仓库前缀 %q", fields[0]),
				})
				continue
			}
			if len(fields) < 2 {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "@tag 前缀后缺少仓库 URL 或本地路径",
				})
				continue
			}
			if len(fields) > 2 {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "配置行包含多余字段，每行仅允许 [@tag] <URL|/path>",
				})
				continue
			}
			target = fields[1]
		} else {
			if len(fields) > 1 {
				diags = append(diags, PkgDiagnostic{
					Line:     lineNum,
					Severity: "error",
					Message:  "配置行包含多余字段，每行仅允许 [@tag] <URL|/path>",
				})
				continue
			}
			target = fields[0]
		}
		if !isApkTargetURIOrPath(target) {
			diags = append(diags, PkgDiagnostic{
				Line:     lineNum,
				Severity: "error",
				Message:  fmt.Sprintf("无效的 APK 源地址 %q（需为 http://、https:// URL 或绝对本地路径 /...）", target),
			})
		}
	}
	return diags
}

func resolveApkMirrorBase(req PkgMirrorRequest) (alpineBase string, err error) {
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto != "http" {
		proto = "https"
	}
	presetID := strings.ToLower(strings.TrimSpace(req.PresetID))
	if presetID == "" {
		return "", fmt.Errorf("请选择镜像源预设")
	}

	if presetID == "custom" {
		base, cErr := validateCustomBaseURL(req.CustomBaseURL)
		if cErr != nil {
			return "", cErr
		}
		if strings.HasSuffix(strings.ToLower(base), "/alpine") {
			return base, nil
		}
		return base + "/alpine", nil
	}

	for _, p := range builtinApkMirrorPresets() {
		if p.ID == presetID {
			return fmt.Sprintf("%s://%s/alpine", proto, p.Host), nil
		}
	}
	return "", fmt.Errorf("未知的镜像源预设: %s", presetID)
}

func alpineBranchFromVersionID(versionID string) string {
	v := strings.TrimSpace(strings.ToLower(versionID))
	if v == "" || strings.Contains(v, "edge") || strings.Contains(v, "alpha") || strings.Contains(v, "beta") {
		return "edge"
	}
	v = strings.TrimPrefix(v, "v")
	parts := strings.Split(v, ".")
	if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
		return "v" + parts[0] + "." + parts[1]
	}
	if len(parts) == 1 && parts[0] != "" {
		return "v" + parts[0]
	}
	return "edge"
}

func rewriteApkURL(rawURL, alpineBase string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return rawURL, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return rawURL, false
	}
	idx := strings.Index(u.Path, "/alpine/")
	if idx < 0 {
		return rawURL, false
	}
	suffix := u.Path[idx+len("/alpine/"):]
	suffix = strings.TrimLeft(suffix, "/")
	if suffix == "" {
		return rawURL, false
	}
	return alpineBase + "/" + suffix, true
}

func rewriteApkRepositoriesContent(content, alpineBase string) (after string, changed bool, matchedRepos int) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	out := make([]string, len(lines))
	for i, raw := range lines {
		out[i] = raw
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		tag, target, ok := parseApkLineFields(trimmed)
		if !ok {
			continue
		}
		newURL, rewritten := rewriteApkURL(target, alpineBase)
		if !rewritten {
			continue
		}
		matchedRepos++
		rebuilt := newURL
		if tag != "" {
			rebuilt = tag + " " + newURL
		}
		if rebuilt != trimmed {
			out[i] = rebuilt
			changed = true
		}
	}
	return strings.Join(out, "\n"), changed, matchedRepos
}

func generateApkRepositoriesTemplate(osInfo PkgOSInfo, alpineBase string) string {
	branch := alpineBranchFromVersionID(osInfo.VersionID)
	var b strings.Builder
	b.WriteString("# Generated by Backplane\n")
	fmt.Fprintf(&b, "%s/%s/main\n", alpineBase, branch)
	fmt.Fprintf(&b, "%s/%s/community\n", alpineBase, branch)
	return b.String()
}

func buildApkMirrorPlan(snap PkgSourcesSnapshot, req PkgMirrorRequest, env apkEnv) (*PkgMirrorPlan, error) {
	if !snap.Supported {
		return nil, fmt.Errorf("%s", snap.UnsupportedMsg)
	}
	alpineBase, err := resolveApkMirrorBase(req)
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

	reposPath := env.reposPath
	var beforeContent string
	exists := false
	for _, f := range snap.Files {
		if f.IsMain {
			reposPath = f.Path
			beforeContent = f.Content
			exists = f.Exists
			break
		}
	}

	if mode == "template" {
		after := generateApkRepositoriesTemplate(snap.OS, alpineBase)
		action := "update"
		if !exists {
			action = "create"
		}
		changed := strings.ReplaceAll(beforeContent, "\r\n", "\n") != strings.ReplaceAll(after, "\r\n", "\n")
		plan.Changes = append(plan.Changes, PkgPlannedFileChange{
			Path:          reposPath,
			Action:        action,
			BeforeContent: beforeContent,
			AfterContent:  after,
			Changed:       changed,
			Summary:       fmt.Sprintf("按 %s 模板生成 %s", alpineBranchFromVersionID(snap.OS.VersionID), filepath.Base(reposPath)),
		})
		return plan, nil
	}

	var after string
	var changed bool
	var matched int
	if exists {
		after, changed, matched = rewriteApkRepositoriesContent(beforeContent, alpineBase)
	}
	if !exists || matched == 0 {
		after = generateApkRepositoriesTemplate(snap.OS, alpineBase)
		action := "update"
		if !exists {
			action = "create"
		}
		changed = strings.ReplaceAll(beforeContent, "\r\n", "\n") != strings.ReplaceAll(after, "\r\n", "\n")
		plan.Changes = append(plan.Changes, PkgPlannedFileChange{
			Path:          reposPath,
			Action:        action,
			BeforeContent: beforeContent,
			AfterContent:  after,
			Changed:       changed,
			Summary:       "原配置中未检测到可替换的 Alpine 镜像地址，已按系统版本生成标准仓库配置",
		})
		return plan, nil
	}

	if changed {
		plan.Changes = append(plan.Changes, PkgPlannedFileChange{
			Path:          reposPath,
			Action:        "update",
			BeforeContent: beforeContent,
			AfterContent:  after,
			Changed:       true,
			Summary:       fmt.Sprintf("更新 %s 中的 Alpine 镜像源地址", filepath.Base(reposPath)),
		})
	}
	return plan, nil
}

func (a *apkPkgBackend) previewMirrorWithEnv(ctx context.Context, env apkEnv, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	snap := a.collectSnapshotWithEnv(ctx, env)
	return buildApkMirrorPlan(snap, req, env)
}

func (a *apkPkgBackend) applyMirrorWithEnv(ctx context.Context, env apkEnv, req PkgMirrorRequest) (map[string]any, error) {
	snap := a.collectSnapshotWithEnv(ctx, env)
	plan, err := buildApkMirrorPlan(snap, req, env)
	if err != nil {
		return nil, err
	}
	updateFn := env.runUpdateFn
	if updateFn == nil {
		updateFn = a.RunUpdate
	}
	return ApplyPkgPlanWithRollback(
		ctx,
		plan,
		func(path, content string) ([]PkgDiagnostic, error) {
			if _, pErr := validateApkPath(env, path, true); pErr != nil {
				return nil, pErr
			}
			return validateApkContent(content), nil
		},
		req.RunUpdate,
		req.RollbackOnError,
		updateFn,
		func(c context.Context) PkgSourcesSnapshot {
			return a.collectSnapshotWithEnv(c, env)
		},
	)
}

func (a *apkPkgBackend) saveFileWithEnv(ctx context.Context, env apkEnv, rawPath, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	cleanPath, err := validateApkPath(env, rawPath, true)
	if err != nil {
		return nil, err
	}
	updateFn := env.runUpdateFn
	if updateFn == nil {
		updateFn = a.RunUpdate
	}
	return SavePkgFileWithRollback(
		ctx,
		cleanPath,
		content,
		validateApkContent,
		runUpdate,
		rollbackOnError,
		updateFn,
		func(c context.Context) PkgSourcesSnapshot {
			return a.collectSnapshotWithEnv(c, env)
		},
	)
}

func (a *apkPkgBackend) deleteFileWithEnv(ctx context.Context, env apkEnv, rawPath string) (map[string]any, error) {
	cleanPath, err := validateApkPath(env, rawPath, false)
	if err != nil {
		return nil, err
	}
	return DeleteRegularPkgFile(ctx, cleanPath, func(c context.Context) PkgSourcesSnapshot {
		return a.collectSnapshotWithEnv(c, env)
	})
}
