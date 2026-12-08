package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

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
	return info, nil
}

func checkUnitSaveContentPolicy(unit, mode, content string) error {
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("服务文件内容不能为空")
	}
	if mode == "direct" && (unit == "bp-agent.service" || unit == "backplaned.service") {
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

func verifyServiceUnitDraft(ctx context.Context, unit, content string) ([]UnitDiagnostic, string, error) {
	fragmentPath, _ := resolveUnitPaths(ctx, unit)
	mode, _ := DetermineUnitEditTarget(unit, fragmentPath)

	tmpDir, err := os.MkdirTemp("", "bp-verify-*")
	if err != nil {
		return nil, "", fmt.Errorf("创建临时校验目录失败: %w", err)
	}
	defer os.RemoveAll(tmpDir)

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

	out, err := exec.CommandContext(ctx, "systemd-analyze", "verify", "--man=no", verifyTarget).CombinedOutput()
	outStr := string(out)
	if err != nil && (strings.Contains(outStr, "unrecognized option") || strings.Contains(outStr, "unknown option")) {
		out, _ = exec.CommandContext(ctx, "systemd-analyze", "verify", verifyTarget).CombinedOutput()
		outStr = string(out)
	}
	diags := ParseSystemdAnalyzeOutput(outStr, targetFile)
	return diags, outStr, nil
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

func saveServiceUnitFile(ctx context.Context, unit, content string, restart bool) (map[string]any, error) {
	fragmentPath, _ := resolveUnitPaths(ctx, unit)
	mode, targetPath := DetermineUnitEditTarget(unit, fragmentPath)

	if err := checkUnitSaveContentPolicy(unit, mode, content); err != nil {
		return nil, err
	}

	diags, _, verifyErr := verifyServiceUnitDraft(ctx, unit, content)
	if verifyErr != nil {
		return nil, verifyErr
	}
	for _, d := range diags {
		if d.Severity == "error" {
			return map[string]any{"diagnostics": diags}, fmt.Errorf("systemd-analyze 校验未通过（第 %d 行）: %s", d.Line, d.Message)
		}
	}

	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasSuffix(normalized, "\n") {
		normalized += "\n"
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return nil, fmt.Errorf("创建目标目录失败: %w", err)
	}
	if orig, err := os.ReadFile(targetPath); err == nil {
		_ = os.WriteFile(targetPath+".bak", orig, 0o644)
	}

	tmpPath := targetPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(normalized), 0o644); err != nil {
		return nil, fmt.Errorf("写入临时单元文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("替换单元文件失败: %w", err)
	}

	if reloadOut, err := exec.CommandContext(ctx, "systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("执行 systemctl daemon-reload 失败: %s (%v)", strings.TrimSpace(string(reloadOut)), err)
	}

	if restart {
		asyncRestart, _ := checkServiceControlPolicy(unit, "restart")
		if asyncRestart {
			if out, err := exec.CommandContext(ctx, "systemctl", "--no-block", "restart", unit).CombinedOutput(); err != nil {
				return nil, fmt.Errorf("执行 systemctl restart %s 失败: %s (%v)", unit, strings.TrimSpace(string(out)), err)
			}
		} else {
			if out, err := exec.CommandContext(ctx, "systemctl", "restart", unit).CombinedOutput(); err != nil {
				return nil, fmt.Errorf("执行 systemctl restart %s 失败: %s (%v)", unit, strings.TrimSpace(string(out)), err)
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
