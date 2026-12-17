//go:build !linux && !windows

package agent

import (
	"fmt"
	"os"
)

func syscallClose(fd int) error { return os.NewFile(uintptr(fd), "").Close() }

func openDirfdForRename(dir string) (int, error) {
	f, err := os.Open(dir)
	if err != nil {
		return -1, err
	}
	return int(f.Fd()), nil
}

func containerRenameat2(_ int, oldName string, _ int, newName string) error {
	return fmt.Errorf("容器 rename 在当前平台不可用: %s -> %s", oldName, newName)
}

// hostRenameat2 在当前平台退化为 os.Rename 执行宿主机 rename。
func hostRenameat2(oldClean, newClean string) error {
	return os.Rename(oldClean, newClean)
}

func makeFifo(string, os.FileMode) error { return fmt.Errorf("mkfifo 仅在 Linux 可用") }
