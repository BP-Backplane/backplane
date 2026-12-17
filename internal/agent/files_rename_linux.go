//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func syscallClose(fd int) error { return unix.Close(fd) }

func openDirfdForRename(dir string) (int, error) {
	return unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY, 0)
}

func containerRenameat2(oldFd int, oldName string, newFd int, newName string) error {
	return unix.Renameat2(oldFd, oldName, newFd, newName, 0)
}

// hostRenameat2 使用容器描述符受限的 renameat2 执行宿主机 rename，
// 让宿主机 rename 与容器 rename 走同一条描述符受限路径。
func hostRenameat2(oldClean, newClean string) error {
	oldFd, err := openHostParentDirfd(oldClean)
	if err != nil {
		return err
	}
	defer func() { _ = syscallClose(oldFd) }()
	newFd, err := openHostParentDirfd(newClean)
	if err != nil {
		return err
	}
	defer func() { _ = syscallClose(newFd) }()
	return containerRenameat2(oldFd, filepath.Base(oldClean), newFd, filepath.Base(newClean))
}

func makeFifo(path string, perm os.FileMode) error {
	return syscall.Mkfifo(path, uint32(perm))
}
