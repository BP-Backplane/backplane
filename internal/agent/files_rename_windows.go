//go:build windows

package agent

import (
	"fmt"
	"os"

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
	return fmt.Errorf("容器 rename 在 Windows 不可用: %s -> %s", oldName, newName)
}
func makeFifo(string, os.FileMode) error { return fmt.Errorf("mkfifo 仅在 Linux 可用") }
