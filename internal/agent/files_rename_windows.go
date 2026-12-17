//go:build windows

package agent

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func syscallClose(fd int) error { return windows.Close(windows.Handle(fd)) }

func openDirfdForRename(dir string) (int, error) {
	h, err := windows.CreateFile(
		windows.StringToUTF16Ptr(dir),
		windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return -1, err
	}
	return int(h), nil
}

func containerRenameat2(_ int, oldName string, _ int, newName string) error {
	return fmt.Errorf("容器容器容器容器: %s -> %s", oldName, newName)
}

// hostRenameat2 使用容器描述符受限的 renameat2 执行宿主机 rename。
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
	oldPath := windows.StringToUTF16Ptr(filepath.Join(hostParent(oldClean), filepath.Base(oldClean)))
	newPath := windows.StringToUTF16Ptr(filepath.Join(hostParent(newClean), filepath.Base(newClean)))
	if err := windows.MoveFileEx(oldPath, newPath, windows.MOVEFILE_REPLACE_EXISTING); err != nil {
		return err
	}
	return nil
}

func hostParent(rel string) string {
	dir := filepath.Dir(rel)
	if dir == "." || dir == "" || dir == "/" {
		return ""
	}
	return dir
}

func makeFifo(string, os.FileMode) error { return fmt.Errorf("mkfifo 仅在 Linux 可用") }
