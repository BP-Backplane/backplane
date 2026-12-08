//go:build windows

package agent

// Windows placeholder for kernel-log actions. The real dmesg handling is
// Linux-only (see command_kernellog_linux.go); non-Linux builds get the
// unsupported stub from command_kernellog_other.go. When windows gains native
// kernel/event-log support (task T-KLOG), override by registering handlers
// here via registerCommand(...).
