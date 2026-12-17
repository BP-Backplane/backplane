//go:build linux

package agent

import (
	"os"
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
func makeFifo(path string, perm os.FileMode) error {
	return syscall.Mkfifo(path, uint32(perm))
}
