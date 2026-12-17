package agent

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// targetPreservation 捕获自已存在 regular 目标文件的权限/属主/安全元数据。
// apply 在替换文件落盘后、rename 之前调用；失败则整体替换失败，
// 原文件保持不动。
type targetPreservation struct {
	mode  os.FileMode
	apply func(tmpRealPath string) error
}

// beginTargetPreservation 检查 rel 处已存在的目标：必须为 regular 文件
// （符号链接、目录、FIFO 等特殊文件一律拒绝，避免静默改变目标身份），
// 并捕获其权限与属主/安全元数据。目标不存在时返回默认 0644。
func beginTargetPreservation(root *fsRoot, rel string) (*targetPreservation, error) {
	li, err := root.Lstat(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return &targetPreservation{mode: 0o644}, nil
		}
		return nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, fmt.Errorf("目标路径是符号链接或非普通文件，无法原子替换: %s", rel)
	}
	p := &targetPreservation{
		// 保留完整权限位（含 setuid/setgid/sticky）。
		mode: li.Mode().Perm() | (li.Mode() & (os.ModeSetuid | os.ModeSetgid | os.ModeSticky)),
	}
	apply, err := captureTargetSecurity(li, root, rel)
	if err != nil {
		return nil, err
	}
	p.apply = apply
	return p, nil
}

// createTempReplacement 在目标同目录创建随机命名临时文件，返回文件句柄、
// 相对路径与宿主机绝对路径。容器目标复用受限根描述符（rel 为相对 rootfs 根），
// 宿主机目标在目标目录上打开临时 os.Root 并使用相对文件名。
func createTempReplacement(root *fsRoot, rel string) (*os.File, string, string, error) {
	dir := parentOf(root, rel)
	realDir := root.realDir(dir)
	base := "." + filepath.Base(rel) + "-"
	for i := 0; i < 16; i++ {
		name := fmt.Sprintf("%s%d-%d.tmp", base, os.Getpid(), time.Now().UnixNano())
		relTmp := filepath.Join(dir, name)
		f, err := openTempFile(root, dir, name)
		if err == nil {
			return f, relTmp, realDir + "/" + name, nil
		}
		if !os.IsExist(err) {
			return nil, "", "", err
		}
	}
	return nil, "", "", fmt.Errorf("创建临时文件失败: %s", rel)
}

// parentOf 返回 rel 的父目录路径（相对根：容器为 rootfs 根内路径，宿主机为绝对路径）。
func parentOf(root *fsRoot, rel string) string {
	if root.root == nil {
		return filepath.Dir(rel)
	}
	return path.Dir(rel)
}

// openTempFile 在 dir 下创建名为 name 的临时文件。容器目标复用受限根描述符
// （去掉前导斜杠，避免 os.Root 把绝对路径当逃逸）；宿主机目标在 dir 上打开临时 os.Root。
func openTempFile(root *fsRoot, dir, name string) (*os.File, error) {
	if root.root != nil {
		rel := strings.TrimPrefix(path.Join(dir, name), "/")
		return root.root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return r.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
}

// replaceFileAtomic 将 data 原子写入 root 下的 rel：同目录临时文件落盘、
// 沿用已有目标的权限/属主/安全元数据（Windows NTFS SD 含 ACL），
// 最后 rename 覆盖。任何一步失败都不触碰原文件，且清理临时文件。
func replaceFileAtomic(root *fsRoot, rel string, data []byte) error {
	p, err := beginTargetPreservation(root, rel)
	if err != nil {
		return err
	}
	if err := root.MkdirAll(parentOf(root, rel)); err != nil {
		return fmt.Errorf("创建父目录失败: %w", err)
	}
	tmp, tmpRel, tmpReal, err := createTempReplacement(root, rel)
	if err != nil {
		return fmt.Errorf("创建目标文件失败: %w", err)
	}
	committed := false
	defer func() {
		_ = tmp.Close()
		if !committed {
			_ = os.Remove(tmpReal)
		}
	}()
	if _, wErr := tmp.Write(data); wErr != nil {
		return fmt.Errorf("写入文件失败: %w", wErr)
	}
	// Lchown 会在部分平台上清掉 setuid/setgid/sticky，先落属主再落权限位。
	if p.apply != nil {
		if aErr := p.apply(tmpReal); aErr != nil {
			return aErr
		}
	}
	if cErr := tmp.Chmod(p.mode); cErr != nil {
		return fmt.Errorf("设置文件权限失败: %w", cErr)
	}
	if cErr := tmp.Close(); cErr != nil {
		return fmt.Errorf("落盘关闭文件失败: %w", cErr)
	}
	if rErr := root.Rename(tmpRel, rel); rErr != nil {
		return fmt.Errorf("原子替换目标文件失败: %w", rErr)
	}
	committed = true
	return nil
}
