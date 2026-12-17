package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// PkgOSInfo describes the detected Linux distribution and architecture for package source management.
type PkgOSInfo struct {
	ID             string `json:"id"`
	IDLike         string `json:"id_like,omitempty"`
	VersionID      string `json:"version_id,omitempty"`
	Codename       string `json:"codename,omitempty"`
	PrettyName     string `json:"pretty_name,omitempty"`
	Arch           string `json:"arch"`
	IsPVE          bool   `json:"is_pve,omitempty"`
	HasUbuntuPorts bool   `json:"has_ubuntu_ports,omitempty"`
}

// PkgSourceEntry represents a single parsed repository entry across APT, DNF/YUM, Pacman, APK, or Zypper.
type PkgSourceEntry struct {
	Line       int      `json:"line"`
	Format     string   `json:"format"`
	Enabled    bool     `json:"enabled"`
	Section    string   `json:"section,omitempty"`
	Name       string   `json:"name,omitempty"`
	Types      []string `json:"types"`
	Options    string   `json:"options,omitempty"`
	URIs       []string `json:"uris"`
	Suites     []string `json:"suites"`
	Components []string `json:"components,omitempty"`
	SignedBy   string   `json:"signed_by,omitempty"`
	Raw        string   `json:"raw,omitempty"`
}

// PkgSourceFile represents a single package manager repository configuration file.
type PkgSourceFile struct {
	Path      string           `json:"path"`
	Name      string           `json:"name"`
	Format    string           `json:"format"`
	IsMain    bool             `json:"is_main"`
	Exists    bool             `json:"exists"`
	CanDelete bool             `json:"can_delete"`
	Content   string           `json:"content"`
	Entries   []PkgSourceEntry `json:"entries"`
}

// PkgMirrorPreset describes a curated mirror provider option for a package manager.
type PkgMirrorPreset struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Host            string `json:"host"`
	Description     string `json:"description"`
	SupportsTLS     bool   `json:"supports_tls"`
	SupportsProxmox bool   `json:"supports_proxmox,omitempty"`
}

// PkgDiagnostic represents a line-level validation error or warning for a repository file.
type PkgDiagnostic struct {
	Line     int    `json:"line,omitempty"`
	Severity string `json:"severity"` // "error" or "warning"
	Message  string `json:"message"`
}

// PkgCapabilities declares which UI options and file operations apply to the active manager.
type PkgCapabilities struct {
	CanCreateFile       bool     `json:"can_create_file"`
	CanDeleteFile       bool     `json:"can_delete_file"`
	NewFileFormats      []string `json:"new_file_formats,omitempty"`
	SupportsSecurityOpt bool     `json:"supports_security_opt"`
	SupportsDebSrc      bool     `json:"supports_deb_src"`
	SupportsEnterprise  bool     `json:"supports_enterprise"`
	SupportsTemplate    bool     `json:"supports_template"`
	SupportsProtocol    bool     `json:"supports_protocol"`
}

// PkgSourcesSnapshot captures the complete repository source configuration state for a node.
type PkgSourcesSnapshot struct {
	Manager           string            `json:"manager"`
	ManagerLabel      string            `json:"manager_label"`
	UpdateCmd         string            `json:"update_cmd"`
	AvailableManagers []string          `json:"available_managers"`
	Supported         bool              `json:"supported"`
	UnsupportedMsg    string            `json:"unsupported_msg,omitempty"`
	OS                PkgOSInfo         `json:"os"`
	Files             []PkgSourceFile   `json:"files"`
	ActiveMirrors     []string          `json:"active_mirrors"`
	Presets           []PkgMirrorPreset `json:"presets"`
	Capabilities      PkgCapabilities   `json:"capabilities"`
}

// PkgMirrorRequest configures a mirror preview or apply operation.
type PkgMirrorRequest struct {
	Manager           string `json:"manager,omitempty"`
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

// PkgPlannedFileChange describes a proposed edit to a single repository file.
type PkgPlannedFileChange struct {
	Path          string `json:"path"`
	Action        string `json:"action"` // "update", "create", "unchanged"
	BeforeContent string `json:"before_content"`
	AfterContent  string `json:"after_content"`
	Changed       bool   `json:"changed"`
	Summary       string `json:"summary,omitempty"`
}

// PkgMirrorPlan contains all proposed file changes and non-fatal warnings for a mirror switch.
type PkgMirrorPlan struct {
	Changes  []PkgPlannedFileChange `json:"changes"`
	Warnings []string               `json:"warnings,omitempty"`
}

// PkgManagerBackend implements repository management for a specific OS package manager.
type PkgManagerBackend interface {
	ID() string
	Label() string
	UpdateCmd() string
	Detect(ctx context.Context) bool
	CollectSnapshot(ctx context.Context) PkgSourcesSnapshot
	PreviewMirror(ctx context.Context, req PkgMirrorRequest) (*PkgMirrorPlan, error)
	ApplyMirror(ctx context.Context, req PkgMirrorRequest) (map[string]any, error)
	SaveFile(ctx context.Context, path, content string, runUpdate, rollbackOnError bool) (map[string]any, error)
	DeleteFile(ctx context.Context, path string) (map[string]any, error)
	RunUpdate(ctx context.Context) (string, int64, error)
}

var (
	pkgManagersMu sync.RWMutex
	pkgManagers   = map[string]PkgManagerBackend{}
	pkgOrder      = []string{"apt", "dnf", "pacman", "apk", "zypper", "brew"}
)

func registerPkgManager(b PkgManagerBackend) {
	pkgManagersMu.Lock()
	defer pkgManagersMu.Unlock()
	pkgManagers[b.ID()] = b
}

func getPkgManager(id string) (PkgManagerBackend, bool) {
	pkgManagersMu.RLock()
	defer pkgManagersMu.RUnlock()
	b, ok := pkgManagers[strings.ToLower(strings.TrimSpace(id))]
	return b, ok
}

func detectAvailablePkgManagers(ctx context.Context) []string {
	pkgManagersMu.RLock()
	defer pkgManagersMu.RUnlock()
	var available []string
	seen := make(map[string]bool)
	for _, id := range pkgOrder {
		if b, ok := pkgManagers[id]; ok && b.Detect(ctx) {
			available = append(available, id)
			seen[id] = true
		}
	}
	var extra []string
	for id, b := range pkgManagers {
		if !seen[id] && b.Detect(ctx) {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	return append(available, extra...)
}

func preferredManagerForOS(osInfo PkgOSInfo, available []string) string {
	if len(available) == 0 {
		return ""
	}
	availSet := make(map[string]bool, len(available))
	for _, id := range available {
		availSet[id] = true
	}
	tokens := strings.Fields(osInfo.ID + " " + osInfo.IDLike)
	for _, tok := range tokens {
		switch tok {
		case "debian", "ubuntu", "raspbian", "kali", "linuxmint", "pop":
			if availSet["apt"] {
				return "apt"
			}
		case "rhel", "centos", "rocky", "almalinux", "fedora", "ol", "openeuler", "anolis":
			if availSet["dnf"] {
				return "dnf"
			}
		case "arch", "manjaro", "endeavouros", "artix":
			if availSet["pacman"] {
				return "pacman"
			}
		case "alpine":
			if availSet["apk"] {
				return "apk"
			}
		case "opensuse", "opensuse-leap", "opensuse-tumbleweed", "suse", "sles":
			if availSet["zypper"] {
				return "zypper"
			}
		case "macos", "darwin":
			if availSet["brew"] {
				return "brew"
			}
		}
	}
	return available[0]
}

// ResolvePkgManager selects the requested backend or auto-detects the host's primary package manager.
func ResolvePkgManager(ctx context.Context, requested string) (PkgManagerBackend, []string, error) {
	available := detectAvailablePkgManagers(ctx)
	req := strings.ToLower(strings.TrimSpace(requested))
	if req != "" {
		b, ok := getPkgManager(req)
		if !ok {
			return nil, available, fmt.Errorf("不支持的包管理器类型: %s", requested)
		}
		return b, available, nil
	}
	if len(available) == 0 {
		return nil, available, nil
	}
	osInfo := readGenericOSRelease("/etc/os-release")
	pick := preferredManagerForOS(osInfo, available)
	b, _ := getPkgManager(pick)
	return b, available, nil
}

// CollectUnifiedPkgSnapshot detects the active (or requested) package manager and collects its repository snapshot.
func CollectUnifiedPkgSnapshot(ctx context.Context, requested string) PkgSourcesSnapshot {
	osInfo := readGenericOSRelease("/etc/os-release")
	if osInfo.Arch == "" {
		osInfo.Arch = runtime.GOARCH
	}

	b, available, err := ResolvePkgManager(ctx, requested)
	if err != nil {
		return PkgSourcesSnapshot{
			AvailableManagers: available,
			Supported:         false,
			UnsupportedMsg:    err.Error(),
			OS:                osInfo,
			Files:             []PkgSourceFile{},
			ActiveMirrors:     []string{},
			Presets:           []PkgMirrorPreset{},
		}
	}
	if b == nil {
		msg := "未检测到受支持的包管理器（当前支持 APT / DNF / YUM / Pacman / APK / Zypper / Homebrew）"
		if runtime.GOOS == "darwin" {
			msg = "当前 macOS 节点未检测到 Homebrew (brew)，安装 Homebrew 后即可在此管理镜像源"
		} else if runtime.GOOS != "linux" {
			msg = fmt.Sprintf("当前节点操作系统为 %s，软件源管理支持 Linux 与 macOS (Homebrew)", runtime.GOOS)
		}
		return PkgSourcesSnapshot{
			AvailableManagers: available,
			Supported:         false,
			UnsupportedMsg:    msg,
			OS:                osInfo,
			Files:             []PkgSourceFile{},
			ActiveMirrors:     []string{},
			Presets:           []PkgMirrorPreset{},
		}
	}

	snap := b.CollectSnapshot(ctx)
	snap.Manager = b.ID()
	snap.ManagerLabel = b.Label()
	snap.UpdateCmd = b.UpdateCmd()
	snap.AvailableManagers = available
	return snap
}

func readGenericOSRelease(path string) PkgOSInfo {
	info := PkgOSInfo{Arch: runtime.GOARCH}
	if b, err := os.ReadFile(path); err == nil {
		parsed := ParseOSReleaseForApt(string(b))
		info.ID = parsed.ID
		info.IDLike = parsed.IDLike
		info.VersionID = parsed.VersionID
		info.Codename = parsed.Codename
		info.PrettyName = parsed.PrettyName
	}
	return info
}

// CollectUniqueMirrorHosts extracts sorted unique HTTP/HTTPS hosts from enabled entries.
func CollectUniqueMirrorHosts(files []PkgSourceFile) []string {
	seen := make(map[string]struct{})
	var hosts []string
	for _, f := range files {
		for _, e := range f.Entries {
			if !e.Enabled {
				continue
			}
			for _, raw := range e.URIs {
				if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u.Host != "" {
					if _, ok := seen[u.Host]; !ok {
						seen[u.Host] = struct{}{}
						hosts = append(hosts, u.Host)
					}
				}
			}
		}
	}
	sort.Strings(hosts)
	return hosts
}

// SavePkgFileWithRollback validates, atomically writes, optionally refreshes cache, and rolls back on error.
func SavePkgFileWithRollback(
	ctx context.Context,
	cleanPath string,
	content string,
	validateFn func(string) []PkgDiagnostic,
	runUpdate bool,
	rollbackOnError bool,
	updateFn func(context.Context) (string, int64, error),
	collectSnapFn func(context.Context) PkgSourcesSnapshot,
) (map[string]any, error) {
	// Serialize the entire backup -> write -> update -> rollback transaction.
	beginConfigTxn()
	defer configTxnMu.Unlock()

	var diags []PkgDiagnostic
	if validateFn != nil {
		diags = validateFn(content)
		for _, d := range diags {
			if d.Severity == "error" {
				if d.Line > 0 {
					return map[string]any{"diagnostics": diags}, fmt.Errorf("第 %d 行语法校验未通过: %s", d.Line, d.Message)
				}
				return map[string]any{"diagnostics": diags}, fmt.Errorf("语法校验未通过: %s", d.Message)
			}
		}
	}

	fb, err := applyFileWriteWithBackup(cleanPath, content)
	if err != nil {
		return nil, err
	}

	var updateOut string
	var updateMs int64
	if runUpdate && updateFn != nil {
		var uErr error
		updateOut, updateMs, uErr = updateFn(ctx)
		if uErr != nil {
			if rollbackOnError {
				if rbErr := rollbackFileBackups([]*fileBackup{fb}); rbErr != nil {
					return map[string]any{
						"command_output": updateOut,
						"duration_ms":    updateMs,
					}, fmt.Errorf("刷新软件源索引失败 (%v)，且回滚原文件失败: %v", uErr, rbErr)
				}
				return map[string]any{
					"command_output": updateOut,
					"duration_ms":    updateMs,
					"rolled_back":    true,
				}, fmt.Errorf("刷新软件源索引失败，已自动回滚到修改前的源文件: %v", uErr)
			}
			return map[string]any{
				"command_output": updateOut,
				"duration_ms":    updateMs,
			}, fmt.Errorf("文件已保存，但刷新软件源索引失败: %v", uErr)
		}
	}

	snap := collectSnapFn(ctx)
	return map[string]any{
		"saved_path":     cleanPath,
		"diagnostics":    diags,
		"command_output": updateOut,
		"duration_ms":    updateMs,
		"snapshot":       snap,
	}, nil
}

// ApplyPkgPlanWithRollback writes all changed files atomically, runs optional cache update, and rolls back on failure.
func ApplyPkgPlanWithRollback(
	ctx context.Context,
	buildPlan func(context.Context) (*PkgMirrorPlan, error),
	validatePathAndContent func(path, content string) ([]PkgDiagnostic, error),
	runUpdate bool,
	rollbackOnError bool,
	updateFn func(context.Context) (string, int64, error),
	collectSnapFn func(context.Context) PkgSourcesSnapshot,
) (map[string]any, error) {
	// Serialize the entire backup -> plan -> write -> update -> rollback transaction.
	beginConfigTxn()
	defer configTxnMu.Unlock()

	plan, err := buildPlan(ctx)
	if err != nil {
		return nil, err
	}

	for _, ch := range plan.Changes {
		if !ch.Changed {
			continue
		}
		if validatePathAndContent != nil {
			diags, err := validatePathAndContent(ch.Path, ch.AfterContent)
			if err != nil {
				return map[string]any{"diagnostics": diags}, err
			}
			for _, d := range diags {
				if d.Severity == "error" {
					return map[string]any{"diagnostics": diags}, fmt.Errorf("生成配置 %s 第 %d 行校验失败: %s", ch.Path, d.Line, d.Message)
				}
			}
		}
		// Baseline conflict check: the file must still match the content captured
		// when the mirror plan was generated. Concurrent saves can land between
		// the backend request and the transaction lock; without this check a stale
		// plan would silently overwrite the newer config with AfterContent.
		if ch.Action != "create" {
			cur, err := os.ReadFile(ch.Path)
			if err != nil {
				return nil, fmt.Errorf("配置基线冲突：无法读取 %s: %w", ch.Path, err)
			}
			if string(cur) != ch.BeforeContent {
				return nil, fmt.Errorf("配置基线冲突：%s 在软件源切换期间已被其他操作修改，请重新预览后再切换", ch.Path)
			}
		}
	}

	var backups []*fileBackup
	var appliedPaths []string
	for _, ch := range plan.Changes {
		if !ch.Changed {
			continue
		}
		fb, err := applyFileWriteWithBackup(ch.Path, ch.AfterContent)
		if err != nil {
			_ = rollbackFileBackups(backups)
			return nil, err
		}
		backups = append(backups, fb)
		appliedPaths = append(appliedPaths, ch.Path)
	}

	var updateOut string
	var updateMs int64
	if runUpdate && updateFn != nil {
		var uErr error
		updateOut, updateMs, uErr = updateFn(ctx)
		if uErr != nil {
			if rollbackOnError && len(backups) > 0 {
				if rbErr := rollbackFileBackups(backups); rbErr != nil {
					return map[string]any{
						"command_output": updateOut,
						"duration_ms":    updateMs,
					}, fmt.Errorf("刷新软件源索引失败 (%v)，且回滚原配置失败: %v", uErr, rbErr)
				}
				return map[string]any{
					"command_output": updateOut,
					"duration_ms":    updateMs,
					"rolled_back":    true,
				}, fmt.Errorf("刷新软件源索引失败，已自动回滚到修改前的软件源: %v", uErr)
			}
			return map[string]any{
				"command_output": updateOut,
				"duration_ms":    updateMs,
				"applied_paths":  appliedPaths,
			}, fmt.Errorf("软件源已写入，但刷新软件源索引失败: %v", uErr)
		}
	}

	snap := collectSnapFn(ctx)
	return map[string]any{
		"applied_paths":  appliedPaths,
		"warnings":       plan.Warnings,
		"command_output": updateOut,
		"duration_ms":    updateMs,
		"snapshot":       snap,
	}, nil
}

// DeleteRegularPkgFile safely deletes a regular non-symlink source file and returns updated snapshot.
func DeleteRegularPkgFile(ctx context.Context, cleanPath string, collectSnapFn func(context.Context) PkgSourcesSnapshot) (map[string]any, error) {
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
	snap := collectSnapFn(ctx)
	return map[string]any{
		"deleted_path": cleanPath,
		"snapshot":     snap,
	}, nil
}

// runPkgCmd executes a package manager refresh command with LC_ALL=C and returns combined output + duration.
func runPkgCmd(ctx context.Context, bin string, args ...string) (string, int64, error) {
	if _, err := exec.LookPath(bin); err != nil {
		return "", 0, fmt.Errorf("系统未安装 %s，无法刷新软件源索引", bin)
	}
	started := time.Now()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	durationMs := time.Since(started).Milliseconds()
	outStr := strings.TrimSpace(string(out))
	if err != nil {
		return outStr, durationMs, fmt.Errorf("%s %s 执行失败: %v", bin, strings.Join(args, " "), err)
	}
	return outStr, durationMs, nil
}

// --- APT Backend Adapter ---

func init() {
	registerPkgManager(&aptPkgBackend{})
}

type aptPkgBackend struct{}

func (a *aptPkgBackend) ID() string        { return "apt" }
func (a *aptPkgBackend) Label() string     { return "APT (Debian / Ubuntu)" }
func (a *aptPkgBackend) UpdateCmd() string { return "apt-get update" }

func (a *aptPkgBackend) Detect(_ context.Context) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	st, err := os.Stat("/etc/apt")
	if err != nil || !st.IsDir() {
		return false
	}
	_, lookErr := exec.LookPath("apt-get")
	return lookErr == nil
}

func (a *aptPkgBackend) CollectSnapshot(ctx context.Context) PkgSourcesSnapshot {
	return convertAptSnapshot(CollectAptSourcesSnapshot(ctx))
}

func convertAptSnapshot(s AptSourcesSnapshot) PkgSourcesSnapshot {
	files := make([]PkgSourceFile, 0, len(s.Files))
	for _, f := range s.Files {
		entries := make([]PkgSourceEntry, 0, len(f.Entries))
		for _, e := range f.Entries {
			entries = append(entries, PkgSourceEntry{
				Line:       e.Line,
				Format:     e.Format,
				Enabled:    e.Enabled,
				Types:      e.Types,
				Options:    e.Options,
				URIs:       e.URIs,
				Suites:     e.Suites,
				Components: e.Components,
				SignedBy:   e.SignedBy,
				Raw:        e.Raw,
			})
		}
		files = append(files, PkgSourceFile{
			Path:      f.Path,
			Name:      f.Name,
			Format:    f.Format,
			IsMain:    f.IsMain,
			Exists:    f.Exists,
			CanDelete: !f.IsMain && f.Exists,
			Content:   f.Content,
			Entries:   entries,
		})
	}
	presets := make([]PkgMirrorPreset, 0, len(s.Presets))
	for _, p := range s.Presets {
		presets = append(presets, PkgMirrorPreset(p))
	}
	return PkgSourcesSnapshot{
		Manager:        "apt",
		ManagerLabel:   "APT (Debian / Ubuntu)",
		UpdateCmd:      "apt-get update",
		Supported:      s.Supported,
		UnsupportedMsg: s.UnsupportedMsg,
		OS: PkgOSInfo{
			ID:             s.OS.ID,
			IDLike:         s.OS.IDLike,
			VersionID:      s.OS.VersionID,
			Codename:       s.OS.Codename,
			PrettyName:     s.OS.PrettyName,
			Arch:           s.OS.Arch,
			IsPVE:          s.OS.IsPVE,
			HasUbuntuPorts: s.OS.HasUbuntuPorts,
		},
		Files:         files,
		ActiveMirrors: s.ActiveMirrors,
		Presets:       presets,
		Capabilities: PkgCapabilities{
			CanCreateFile:       true,
			CanDeleteFile:       true,
			NewFileFormats:      []string{"sources", "list"},
			SupportsSecurityOpt: true,
			SupportsDebSrc:      true,
			SupportsEnterprise:  s.OS.IsPVE,
			SupportsTemplate:    true,
			SupportsProtocol:    true,
		},
	}
}

func toAptMirrorReq(req PkgMirrorRequest) AptMirrorRequest {
	return AptMirrorRequest{
		PresetID:          req.PresetID,
		CustomBaseURL:     req.CustomBaseURL,
		Protocol:          req.Protocol,
		IncludeSecurity:   req.IncludeSecurity,
		IncludeDebSrc:     req.IncludeDebSrc,
		DisableEnterprise: req.DisableEnterprise,
		Mode:              req.Mode,
		RunUpdate:         req.RunUpdate,
		RollbackOnError:   req.RollbackOnError,
	}
}

func (a *aptPkgBackend) PreviewMirror(ctx context.Context, req PkgMirrorRequest) (*PkgMirrorPlan, error) {
	env := defaultAptEnv()
	snap := collectAptSourcesSnapshotWithEnv(ctx, env)
	plan, err := BuildMirrorPlan(snap, toAptMirrorReq(req), env.aptDir)
	if err != nil {
		return nil, err
	}
	changes := make([]PkgPlannedFileChange, 0, len(plan.Changes))
	for _, ch := range plan.Changes {
		changes = append(changes, PkgPlannedFileChange(ch))
	}
	return &PkgMirrorPlan{Changes: changes, Warnings: plan.Warnings}, nil
}

func (a *aptPkgBackend) ApplyMirror(ctx context.Context, req PkgMirrorRequest) (map[string]any, error) {
	res, err := ApplyMirrorPlan(ctx, defaultAptEnv(), toAptMirrorReq(req))
	if res != nil {
		if rawSnap, ok := res["snapshot"].(AptSourcesSnapshot); ok {
			res["snapshot"] = a.withAvailable(ctx, convertAptSnapshot(rawSnap))
		}
	}
	return res, err
}

func (a *aptPkgBackend) SaveFile(ctx context.Context, path, content string, runUpdate, rollbackOnError bool) (map[string]any, error) {
	res, err := SaveAptSourceFile(ctx, defaultAptEnv(), path, content, runUpdate, rollbackOnError)
	if res != nil {
		if rawSnap, ok := res["snapshot"].(AptSourcesSnapshot); ok {
			res["snapshot"] = a.withAvailable(ctx, convertAptSnapshot(rawSnap))
		}
	}
	return res, err
}

func (a *aptPkgBackend) DeleteFile(ctx context.Context, path string) (map[string]any, error) {
	res, err := DeleteAptSourceFile(ctx, defaultAptEnv(), path)
	if res != nil {
		if rawSnap, ok := res["snapshot"].(AptSourcesSnapshot); ok {
			res["snapshot"] = a.withAvailable(ctx, convertAptSnapshot(rawSnap))
		}
	}
	return res, err
}

func (a *aptPkgBackend) RunUpdate(ctx context.Context) (string, int64, error) {
	return RunAptUpdate(ctx)
}

func (a *aptPkgBackend) withAvailable(ctx context.Context, snap PkgSourcesSnapshot) PkgSourcesSnapshot {
	snap.AvailableManagers = detectAvailablePkgManagers(ctx)
	return snap
}

// Unused import guard for filepath in case future shared helpers need it.
var _ = filepath.Clean
