package agent

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"git.itouc.cn/Backplane/backplane/pkg/protocol"
)

// fsRoot 将一次请求的所有文件系统操作约束在单一目录根下。
//
// 宿主机目标：root 为 nil，直接操作绝对路径。
// 容器目标：root 是在容器 rootfs（/proc/<pid>/root）上打开的 *os.Root 描述符，
// 相对路径各组件可跟随符号链接，但解析结果不得逃出根（os.Root 语义），
// 防止容器内符号链接经绝对路径逃逸到宿主机命名空间。
type fsRoot struct {
	root *os.Root
	base string // 宿主机为 ""；容器为 /proc/<pid>/root
}

func newHostFSRoot() *fsRoot { return &fsRoot{} }

func newContainerFSRoot(ctx context.Context, targetType protocol.ExecTargetType, targetID string) (*fsRoot, error) {
	rootBase, err := containerRootBase(ctx, targetType, targetID)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootBase)
	if err != nil {
		return nil, fmt.Errorf("打开容器 rootfs 描述符失败 (%s): %v", rootBase, err)
	}
	return &fsRoot{root: root, base: rootBase}, nil
}

// resolveFSRoot 解析原始路径为描述符受限的根 + 虚拟路径 + 相对路径。
// 容器目标的 rel 一律为相对 rootfs 根的路径；宿主机目标 rel 即绝对路径本身。
func resolveFSRoot(ctx context.Context, targetType protocol.ExecTargetType, targetID, rawPath string) (*fsRoot, string, string, error) {
	if err := validateTargetID(targetType, targetID); err != nil {
		return nil, "", "", err
	}
	if targetType != protocol.TargetHost {
		root, err := newContainerFSRoot(ctx, targetType, targetID)
		if err != nil {
			return nil, "", "", err
		}
		p := strings.TrimSpace(rawPath)
		if p == "" {
			p = "/"
		}
		vPath := path.Clean("/" + strings.ReplaceAll(p, "\\", "/"))
		return root, vPath, vPath, nil
	}
	vPath, _, err := resolveFSPath(ctx, targetType, targetID, rawPath)
	if err != nil {
		return nil, "", "", err
	}
	return newHostFSRoot(), vPath, vPath, nil
}

// realDir 返回目录 dir 的宿主机绝对路径（容器内为 rootBase + dir）。
func (r *fsRoot) realDir(dir string) string {
	if r.root == nil {
		// base 为 ""：filepath.Join 保留 dir 原样（绝对路径不丢前导斜杠）。
		if dir == "" || dir == "." {
			return "/"
		}
		return filepath.Join(r.base, dir)
	}
	if dir == "" || dir == "." || dir == "/" {
		return r.base
	}
	return r.base + "/" + strings.TrimPrefix(dir, "/")
}

// abs 返回 rel 的宿主机绝对路径。宿主机路径（如 C:\dir\file、/var/log）原样
// 解析，宿主机严格使用 filepath；容器目标 rel 相对 rootfs 根，严格使用 path。
func (r *fsRoot) abs(rel string) string {
	if r.root == nil {
		if filepath.IsAbs(rel) {
			return filepath.Clean(rel)
		}
		return filepath.Join(r.base, filepath.Clean("/"+rel))
	}
	clean := path.Clean("/" + rel)
	if clean == "." || clean == "" {
		return r.base
	}
	return r.realDir(clean)
}

// relName 将 rel 规整为 os.Root 方法接受的名字（无前导斜杠，根为 "."）。
func (r *fsRoot) relName(rel string) string {
	clean := path.Clean("/" + rel)
	if clean == "/" || clean == "." {
		return "."
	}
	return strings.TrimPrefix(clean, "/")
}

func (r *fsRoot) Lstat(rel string) (os.FileInfo, error) {
	if r.root == nil {
		return os.Lstat(r.abs(rel))
	}
	return r.root.Lstat(r.relName(rel))
}

func (r *fsRoot) Stat(rel string) (os.FileInfo, error) {
	if r.root == nil {
		return os.Stat(r.abs(rel))
	}
	return r.root.Stat(r.relName(rel))
}

func (r *fsRoot) ReadDir(rel string) ([]os.DirEntry, error) {
	if r.root == nil {
		return os.ReadDir(r.abs(rel))
	}
	f, err := r.root.Open(r.relName(rel))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadDir(-1)
}

func (r *fsRoot) OpenFile(rel string, flag int, perm os.FileMode) (*os.File, error) {
	if r.root == nil {
		return os.OpenFile(r.abs(rel), flag, perm)
	}
	return r.root.OpenFile(r.relName(rel), flag, perm)
}

func (r *fsRoot) MkdirAll(rel string) error {
	clean := path.Clean("/" + rel)
	if clean == "." || clean == "" {
		return nil
	}
	if r.root == nil {
		return os.MkdirAll(r.abs(clean), 0o755)
	}
	if info, err := r.root.Lstat(r.relName(rel)); err == nil {
		if info.IsDir() {
			return nil
		}
		return fmt.Errorf("%s 已存在且不是目录", clean)
	}
	acc := ""
	for _, comp := range strings.Split(clean, "/") {
		if comp == "" || comp == "." {
			continue
		}
		acc = path.Join(acc, comp)
		if err := r.root.Mkdir(acc, 0o755); err != nil && !os.IsExist(err) {
			return err
		}
	}
	return nil
}

func (r *fsRoot) Remove(rel string) error {
	if r.root == nil {
		return os.Remove(r.abs(rel))
	}
	return r.root.Remove(r.relName(rel))
}

func (r *fsRoot) RemoveAll(rel string) error {
	clean := path.Clean("/" + rel)
	if r.root == nil {
		return os.RemoveAll(r.abs(clean))
	}
	return r.containerRemoveAll(clean)
}

func (r *fsRoot) containerRemoveAll(rel string) error {
	rel = r.relName(rel)
	if rel == "." {
		// 容器 rootfs 根本身：procfs 条目仅做清理，不删除描述符目录。
		return nil
	}
	info, err := r.root.Lstat(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return r.root.Remove(rel)
	}
	f, err := r.root.Open(rel)
	if err != nil {
		return err
	}
	entries, rErr := f.ReadDir(-1)
	_ = f.Close()
	if rErr != nil {
		return rErr
	}
	for _, e := range entries {
		if eErr := r.containerRemoveAll(path.Join(rel, e.Name())); eErr != nil {
			return eErr
		}
	}
	return r.root.Remove(rel)
}

func (r *fsRoot) Rename(oldRel, newRel string) error {
	oldClean := path.Clean("/" + oldRel)
	newClean := path.Clean("/" + newRel)
	if r.root == nil {
		return hostRenameat2(oldClean, newClean)
	}
	return r.containerRename(oldClean, newClean)
}

func (r *fsRoot) containerRename(oldClean, newClean string) error {
	oldName := r.relName(oldClean)
	newName := r.relName(newClean)
	if _, err := r.root.Lstat(oldName); err != nil {
		return err
	}
	// 目标已存在且为目录：移入其中。
	if info, err := r.root.Lstat(newName); err == nil && info.IsDir() {
		newName = path.Join(newName, path.Base(oldName))
	}
	oldFd, err := r.openParentDirfd(oldName)
	if err != nil {
		return err
	}
	defer func() { _ = syscallClose(oldFd) }()
	newFd, err := r.openParentDirfd(newName)
	if err != nil {
		return err
	}
	defer func() { _ = syscallClose(newFd) }()
	return containerRenameat2(oldFd, path.Base(oldName), newFd, path.Base(newName))
}

// openParentDirfd 打开 rel 父目录的描述符（容器 rootfs 内），供 renameat 使用。
func (r *fsRoot) openParentDirfd(rel string) (int, error) {
	dir := path.Dir(rel)
	target := r.base
	if dir != "." && dir != "" && dir != "/" {
		target = r.base + "/" + strings.TrimPrefix(dir, "/")
	}
	return openDirfdForRename(target)
}

// openHostParentDirfd 打开宿主机 rel 父目录的描述符，供 renameat2 使用。
// 宿主机严格使用 filepath 切分（Windows 盘符目录 C:\dir 不被 path 当成 "."）。
func openHostParentDirfd(rel string) (int, error) {
	dir := filepath.Dir(rel)
	if dir == "." || dir == "" || dir == "/" {
		return openDirfdForRename("/")
	}
	return openDirfdForRename(dir)
}
