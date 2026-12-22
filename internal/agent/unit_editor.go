package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// unitEditTxnTimeout bounds the recovery/rollback systemctl commands (daemon-reload,
// restart) so a timed-out or expired command context does not prevent the rollback
// from reloading and restarting the restored unit.
const unitEditTxnTimeout = 30 * time.Second

// UnitDiagnostic represents a single line-level error or warning from systemd unit verification.
type UnitDiagnostic struct {
	Line     int    `json:"line,omitempty"`
	Severity string `json:"severity"` // "error" or "warning"
	Message  string `json:"message"`
}

// UnitFileInfo carries editable unit content, target path, drop-in mode, and read-only base unit when in drop-in mode.
type UnitFileInfo struct {
	Unit        string   `json:"unit"`
	Mode        string   `json:"mode"` // "direct" or "dropin"
	TargetPath  string   `json:"target_path"`
	Content     string   `json:"content"`
	BasePath    string   `json:"base_path,omitempty"`
	BaseContent string   `json:"base_content,omitempty"`
	DropInPaths []string `json:"dropin_paths,omitempty"`
	Exists      bool     `json:"exists"`
	// Sha256 is the hex SHA-256 of Content as read from disk, used as an
	// optimistic-concurrency baseline for service_unit_save.
	Sha256 string `json:"sha256,omitempty"`
}

func resolveUnitPaths(ctx context.Context, unit string) (fragmentPath string, dropIns []string) {
	out, _ := exec.CommandContext(
		ctx,
		"systemctl",
		"show",
		unit,
		"--property=FragmentPath,DropInPaths",
		"--no-pager",
	).Output()
	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "FragmentPath":
			fragmentPath = v
		case "DropInPaths":
			if v != "" {
				for _, p := range strings.Fields(v) {
					if strings.HasSuffix(p, ".conf") {
						dropIns = append(dropIns, p)
					}
				}
			}
		}
	}
	return fragmentPath, dropIns
}

// DetermineUnitEditTarget decides whether editing targets /etc/systemd/system/<unit> directly or a Drop-in override.conf.
func DetermineUnitEditTarget(unit, fragmentPath string) (mode, targetPath string) {
	if strings.HasPrefix(fragmentPath, "/etc/systemd/system/") {
		return "direct", fragmentPath
	}
	if fragmentPath == "" {
		cand := filepath.Join("/etc/systemd/system", unit)
		if _, err := os.Stat(cand); err == nil {
			return "direct", cand
		}
	}
	return "dropin", filepath.Join("/etc/systemd/system", unit+".d", "override.conf")
}

func readServiceUnitFile(ctx context.Context, unit string) (*UnitFileInfo, error) {
	fragmentPath, dropIns := resolveUnitPaths(ctx, unit)
	mode, targetPath := DetermineUnitEditTarget(unit, fragmentPath)

	info := &UnitFileInfo{
		Unit:        unit,
		Mode:        mode,
		TargetPath:  targetPath,
		DropInPaths: dropIns,
	}

	if mode == "direct" {
		raw, err := os.ReadFile(targetPath)
		if err != nil {
			return nil, fmt.Errorf("读取 %s 失败: %w", targetPath, err)
		}
		info.Exists = true
		info.Content = string(raw)
		info.Sha256 = fmt.Sprintf("%x", sha256.Sum256(raw))
		return info, nil
	}

	if fragmentPath != "" {
		info.BasePath = fragmentPath
		if baseRaw, err := os.ReadFile(fragmentPath); err == nil {
			info.BaseContent = string(baseRaw)
		}
	}

	if raw, err := os.ReadFile(targetPath); err == nil {
		info.Exists = true
		info.Content = string(raw)
	} else {
		info.Exists = false
		info.Content = fmt.Sprintf("# Drop-in override for %s\n[Service]\n", unit)
	}
	info.Sha256 = fmt.Sprintf("%x", sha256.Sum256([]byte(info.Content)))
	return info, nil
}

// isCoreBackplaneUnit reports whether unit hosts Backplane itself: the well-known unit names plus
// whatever service unit the running agent process actually lives in (read from /proc/self/cgroup),
// so renamed installs (e.g. bp-agent-prod.service) are protected too.
func isCoreBackplaneUnit(unit string) bool {
	if unit == "bp-agent.service" || unit == "backplaned.service" {
		return true
	}
	if self := selfServiceUnit(); self != "" && self == unit {
		return true
	}
	return false
}

var (
	selfUnitOnce sync.Once
	selfUnitName string
)

func selfServiceUnit() string {
	selfUnitOnce.Do(func() {
		selfUnitName = lookupProcessCgroupUnit(os.Getpid())
	})
	return selfUnitName
}

func checkUnitSaveContentPolicy(unit, mode, content string) error {
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("服务文件内容不能为空")
	}
	if !isCoreBackplaneUnit(unit) {
		return nil
	}
	if mode == "dropin" {
		// A drop-in may legally leave ExecStart alone, but it must not reset it (ExecStart=) without
		// providing a replacement, nor mask the service via ExecStart=/bin/false style tricks.
		reset := false
		hasReplacement := false
		for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok || strings.TrimSpace(k) != "ExecStart" {
				continue
			}
			v = strings.TrimSpace(v)
			if v == "" {
				reset = true
				hasReplacement = false
				continue
			}
			bin := strings.TrimLeft(strings.Fields(v)[0], "-@:+!")
			if bin == "/bin/false" || bin == "/usr/bin/false" || bin == "/bin/true" || bin == "/usr/bin/true" {
				return fmt.Errorf("禁止通过 Drop-in 将 Backplane 核心服务 (%s) 的 ExecStart 替换为 %s", unit, bin)
			}
			hasReplacement = true
		}
		if reset && !hasReplacement {
			return fmt.Errorf("禁止通过 Drop-in 清空 Backplane 核心服务 (%s) 的 ExecStart=", unit)
		}
		return nil
	}
	// direct mode: the complete unit must keep [Service] and a real ExecStart=.
	{
		hasService := false
		hasExecStart := false
		for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			if line == "[Service]" {
				hasService = true
			}
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "ExecStart" && strings.TrimSpace(v) != "" {
				hasExecStart = true
			}
		}
		if !hasService || !hasExecStart {
			return fmt.Errorf("禁止移除 Backplane 核心服务 (%s) 的 [Service] 或 ExecStart= 配置", unit)
		}
	}
	return nil
}

func verifyServiceUnitDraft(unit, content string) ([]UnitDiagnostic, string, error) {
	fragmentPath, _ := resolveUnitPaths(context.Background(), unit)
	mode, _ := DetermineUnitEditTarget(unit, fragmentPath)

	tmpDir, err := os.MkdirTemp("", "bp-verify-*")
	if err != nil {
		return nil, "", fmt.Errorf("创建临时校验目录失败: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var verifyTarget string
	var targetFile string
	if mode == "direct" {
		targetFile = filepath.Join(tmpDir, unit)
		if err := os.WriteFile(targetFile, []byte(content), 0o644); err != nil {
			return nil, "", err
		}
		verifyTarget = targetFile
	} else {
		baseCopy := filepath.Join(tmpDir, unit)
		if fragmentPath != "" {
			if rawBase, err := os.ReadFile(fragmentPath); err == nil {
				_ = os.WriteFile(baseCopy, rawBase, 0o644)
			}
		} else {
			_ = os.WriteFile(baseCopy, []byte("[Unit]\nDescription=Placeholder\n[Service]\nExecStart=/bin/true\n"), 0o644)
		}
		dropDir := filepath.Join(tmpDir, unit+".d")
		if err := os.MkdirAll(dropDir, 0o755); err != nil {
			return nil, "", err
		}
		targetFile = filepath.Join(dropDir, "override.conf")
		if err := os.WriteFile(targetFile, []byte(content), 0o644); err != nil {
			return nil, "", err
		}
		verifyTarget = baseCopy
	}

	if _, lookErr := exec.LookPath("systemd-analyze"); lookErr != nil {
		return []UnitDiagnostic{{
			Severity: "error",
			Message:  "目标主机未找到 systemd-analyze，无法完成远端校验",
		}}, "", nil
	}

	verifyCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(verifyCtx, "systemd-analyze", "verify", "--man=no", verifyTarget).CombinedOutput()
	outStr := string(out)
	if err != nil && (strings.Contains(outStr, "unrecognized option") || strings.Contains(outStr, "unknown option")) {
		out, err = exec.CommandContext(verifyCtx, "systemd-analyze", "verify", verifyTarget).CombinedOutput()
		outStr = string(out)
	}
	if verifyCtx.Err() != nil {
		return []UnitDiagnostic{{
			Severity: "error",
			Message:  "systemd-analyze verify 执行超时，未能确认配置有效",
		}}, outStr, nil
	}

	diags := ParseSystemdAnalyzeOutput(outStr, targetFile)
	diags = append(diags, ParseSystemdAnalyzeUnitLevel(outStr, unit, []string{targetFile, verifyTarget})...)

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		diags = append(diags, UnitDiagnostic{
			Severity: "error",
			Message:  fmt.Sprintf("无法运行 systemd-analyze verify: %v", err),
		})
	} else if exitErr != nil && len(diags) == 0 {
		// Non-zero exit with nothing attributable to this unit: usually caused by other broken units on
		// the host. Surface it instead of reporting a clean pass, but don't block the save on it.
		diags = append(diags, UnitDiagnostic{
			Severity: "warning",
			Message:  fmt.Sprintf("systemd-analyze verify 以退出码 %d 结束，但未定位到本单元的具体问题: %s", exitErr.ExitCode(), lastNonEmptyLine(outStr)),
		})
	}
	return diags, outStr, nil
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return "(无输出)"
}

// ParseSystemdAnalyzeUnitLevel extracts unit-level (no line number) diagnostics such as
// "foo.service: Service lacks both ExecStart= and ExecStop= setting. Refusing.".
func ParseSystemdAnalyzeUnitLevel(output, unit string, paths []string) []UnitDiagnostic {
	prefixes := []string{unit + ": "}
	for _, p := range paths {
		if p != "" {
			prefixes = append(prefixes, filepath.Clean(p)+": ")
		}
	}
	var diags []UnitDiagnostic
	seen := make(map[string]struct{})
	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || analyzeLinePattern.MatchString(line) {
			continue
		}
		var msg string
		for _, p := range prefixes {
			if strings.HasPrefix(line, p) {
				msg = strings.TrimSpace(line[len(p):])
				break
			}
		}
		if msg == "" {
			continue
		}
		low := strings.ToLower(msg)
		if strings.Contains(low, "command 'man ") || strings.Contains(low, "command man ") {
			continue // documentation lookups are irrelevant to unit validity
		}
		if _, dup := seen[msg]; dup {
			continue
		}
		seen[msg] = struct{}{}
		severity := "error"
		if strings.Contains(low, "obsolete") || strings.Contains(low, "proceeding anyway") {
			severity = "warning"
		}
		diags = append(diags, UnitDiagnostic{Severity: severity, Message: msg})
	}
	return diags
}

var analyzeLinePattern = regexp.MustCompile(`^(.+?):(\d+):\s*(.+)$`)

// ParseSystemdAnalyzeOutput extracts diagnostics pertaining strictly to targetFile from `systemd-analyze verify`.
func ParseSystemdAnalyzeOutput(output, targetFile string) []UnitDiagnostic {
	var diags []UnitDiagnostic
	cleanTarget := filepath.Clean(targetFile)
	seen := make(map[string]struct{})

	for _, rawLine := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		m := analyzeLinePattern.FindStringSubmatch(line)
		if len(m) != 4 {
			continue
		}
		filePart := filepath.Clean(strings.TrimSpace(m[1]))
		if filePart != cleanTarget {
			continue
		}
		lineNum, _ := strconv.Atoi(m[2])
		msg := strings.TrimSpace(m[3])
		key := fmt.Sprintf("%d|%s", lineNum, msg)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		severity := "error"
		low := strings.ToLower(msg)
		if strings.Contains(low, "obsolete") || strings.Contains(low, "proceeding anyway") {
			severity = "warning"
		}
		diags = append(diags, UnitDiagnostic{
			Line:     lineNum,
			Severity: severity,
			Message:  msg,
		})
	}
	return diags
}

func saveServiceUnitFile(ctx context.Context, unit, content string, restart bool, expectedSha256 string) (map[string]any, error) {
	// Serialize the entire capture-backup -> write -> validate -> reload/restart ->
	// rollback transaction so a failing earlier operation cannot restore a stale
	// backup over a configuration committed by a later operation.
	beginConfigTxn()
	defer configTxnMu.Unlock()

	fragmentPath, _ := resolveUnitPaths(ctx, unit)
	mode, targetPath := DetermineUnitEditTarget(unit, fragmentPath)

	// Optimistic baseline verification: while holding configTxnMu, ensure the
	// on-disk unit file still hashes to the value the editor loaded. A mismatch
	// means an external edit happened since the editor was opened.
	if exp := strings.TrimSpace(strings.ToLower(expectedSha256)); exp != "" {
		var disk []byte
		if st, statErr := os.Lstat(targetPath); statErr == nil && st.Mode().IsRegular() {
			disk, _ = os.ReadFile(targetPath)
		}
		actual := fmt.Sprintf("%x", sha256.Sum256(disk))
		if actual != exp {
			return nil, fmt.Errorf("远端单元文件已被外部修改（期望 sha256=%s，实际 %s），请重新加载编辑器后再保存", exp, actual)
		}
	}

	if err := checkUnitSaveContentPolicy(unit, mode, content); err != nil {
		return nil, err
	}

	diags, _, verifyErr := verifyServiceUnitDraft(unit, content)
	if verifyErr != nil {
		return nil, verifyErr
	}
	for _, d := range diags {
		if d.Severity == "error" {
			if d.Line > 0 {
				return map[string]any{"diagnostics": diags}, fmt.Errorf("systemd-analyze 校验未通过（第 %d 行）: %s", d.Line, d.Message)
			}
			return map[string]any{"diagnostics": diags}, fmt.Errorf("systemd-analyze 校验未通过: %s", d.Message)
		}
	}

	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasSuffix(normalized, "\n") {
		normalized += "\n"
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return nil, fmt.Errorf("创建目标目录失败: %w", err)
	}

	// Never replace a symlink (alias, or a /dev/null mask) with a regular file.
	perm := os.FileMode(0o644)
	var orig []byte
	existed := false
	if st, err := os.Lstat(targetPath); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s 是符号链接（可能是别名或已被 mask），拒绝覆盖", targetPath)
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s 不是普通文件，拒绝覆盖", targetPath)
		}
		perm = st.Mode().Perm()
		if orig, err = os.ReadFile(targetPath); err != nil {
			return nil, fmt.Errorf("读取原单元文件失败: %w", err)
		}
		existed = true
	}

	if err := writeFileAtomicPerm(targetPath, []byte(normalized), perm); err != nil {
		return nil, err
	}

	// Recovery/rollback commands use an independent bounded context derived from
	// context.Background(): if the command context has expired/timed out, the
	// rollback must still reload and restart the restored unit. Recovery failures
	// (file restore, daemon-reload) are surfaced in the returned error.
	rollback := func(reason error) error {
		var rbErr error
		if existed {
			rbErr = writeFileAtomicPerm(targetPath, orig, perm)
		} else {
			rbErr = os.Remove(targetPath)
		}
		rCtx, cancel := context.WithTimeout(context.Background(), unitEditTxnTimeout)
		defer cancel()
		reloadOut, reloadErr := exec.CommandContext(rCtx, "systemctl", "daemon-reload").CombinedOutput()
		if rbErr != nil {
			return fmt.Errorf("%v；回滚原文件也失败: %v", reason, rbErr)
		}
		if reloadErr != nil {
			return fmt.Errorf("%v；已回滚原文件，但回滚后 daemon-reload 失败: %s (%v)", reason, strings.TrimSpace(string(reloadOut)), reloadErr)
		}
		return fmt.Errorf("%v；已自动回滚到修改前的单元文件", reason)
	}

	reloadCtx, cancelReload := context.WithTimeout(ctx, unitEditTxnTimeout)
	defer cancelReload()
	reloadOut, err := exec.CommandContext(reloadCtx, "systemctl", "daemon-reload").CombinedOutput()
	if err != nil {
		return nil, rollback(fmt.Errorf("执行 systemctl daemon-reload 失败: %s (%v)", strings.TrimSpace(string(reloadOut)), err))
	}

	if restart {
		asyncRestart, _ := checkServiceControlPolicy(unit, "restart")
		if asyncRestart {
			restartCtx, cancelRestart := context.WithTimeout(ctx, unitEditTxnTimeout)
			defer cancelRestart()
			if out, err := exec.CommandContext(restartCtx, "systemctl", "--no-block", "restart", unit).CombinedOutput(); err != nil {
				return nil, rollback(fmt.Errorf("执行 systemctl restart %s 失败: %s (%v)", unit, strings.TrimSpace(string(out)), err))
			}
		} else {
			restartCtx, cancelRestart := context.WithTimeout(ctx, unitEditTxnTimeout)
			defer cancelRestart()
			if out, err := exec.CommandContext(restartCtx, "systemctl", "restart", unit).CombinedOutput(); err != nil {
				err = rollback(fmt.Errorf("执行 systemctl restart %s 失败: %s (%v)", unit, strings.TrimSpace(string(out)), err))
				// Best effort: bring the service back up with the restored configuration.
				rCtx, cancel := context.WithTimeout(context.Background(), unitEditTxnTimeout)
				defer cancel()
				_ = exec.CommandContext(rCtx, "systemctl", "restart", unit).Run()
				return nil, err
			}
		}
	}

	return map[string]any{
		"target_path": targetPath,
		"mode":        mode,
		"diagnostics": diags,
		"restarted":   restart,
	}, nil
}

// writeFileAtomicPerm writes data to a temp file in the same directory with the given permissions,
// fsyncs it, and renames it over path.
func writeFileAtomicPerm(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".bp-tmp-*")
	if err != nil {
		return fmt.Errorf("创建临时单元文件失败: %w", err)
	}
	tmpPath := f.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("写入临时单元文件失败: %w", err)
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("设置单元文件权限失败: %w", err)
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		cleanup()
		return fmt.Errorf("写入临时单元文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("替换单元文件失败: %w", err)
	}
	return nil
}
