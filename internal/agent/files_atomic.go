package agent

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"time"
)

// targetPreservation 捕获自已存在regular目标文件的权限/属主/安全元数据。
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
// 相对路径与宿主机绝对路径。
func createTempReplacement(root *fsRoot, rel string) (*os.File, string, string, error) {
	dir := path.Dir(rel)
	realDir := root.realDir(dir)
	base := "." + path.Base(rel) + "-"
	if root.root == nil {
		tmp, err := os.CreateTemp(realDir, base+"*.tmp")
		if err != nil {
			return nil, "", "", err
		}
		// tmp.Name() 已是完整绝对路径。
		return tmp, path.Join(dir, filepath.Base(tmp.Name())), tmp.Name(), nil
	}
	for i := 0; i < 16; i++ {
		name := fmt.Sprintf("%s%d-%d.tmp", base, os.Getpid(), time.Now().UnixNano())
		relTmp := path.Join(dir, name)
		f, err := root.root.OpenFile(relTmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			return f, relTmp, realDir + "/" + name, nil
		}
		if !os.IsExist(err) {
			return nil, "", "", err
		}
	}
	return nil, "", "", fmt.Errorf("创建临时文件失败: %s", rel)
}

// replaceFileAtomic 将 data 原子写入 root 下的 rel：同目录临时文件落盘、
// 沿用已有目标的权限/属主/安全元数据（Windows NTFS SD 含 ACL），
// 最后 rename 覆盖。任何一步失败都不触碰原文件，且清理临时文件。
func replaceFileAtomic(root *fsRoot, rel string, data []byte) error {
	p, err := beginTargetPreservation(root, rel)
	if err != nil {
		return err
	}
	if err := root.MkdirAll(path.Dir(rel)); err != nil {
		return fmt.Errorf("创建父目录失败: %w", err)
	}
	tmp, _, tmpReal, err := createTempReplacement(root, rel)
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
	if cErr := tmp.Chmod(p.mode); cErr != nil {
		return fmt.Errorf("设置文件权限失败: %w", cErr)
	}
	if p.apply != nil {
		if aErr := p.apply(tmpReal); aErr != nil {
			return aErr
		}
	}
	if cErr := tmp.Close(); cErr != nil {
		return fmt.Errorf("落盘关闭文件失败: %w", cErr)
	}
	relTmp := path.Join(path.Dir(rel), path.Base(tmpReal))
	if rErr := root.Rename(relTmp, rel); rErr != nil {
		return fmt.Errorf("原子替换目标文件失败: %w", rErr)
	}
	committed = true
	return nil
}
