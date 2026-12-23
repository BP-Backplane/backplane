package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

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
