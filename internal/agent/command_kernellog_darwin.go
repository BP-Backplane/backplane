//go:build darwin

package agent

// macOS placeholder for kernel-log actions. The real dmesg handling is Linux-only
// (see command_kernellog_linux.go); non-Linux builds get the unsupported stub
// from command_kernellog_other.go. When darwin gains native kernel-log support
// (task T-KLOG), override by registering handlers here via registerCommand(...).
//
// This file intentionally contains no init() so registration order is
// deterministic: init functions run in filename order within a package, and
// command_kernellog_other.go (< command_kernellog_darwin.go) registers first;
// a later darwin-specific registration would replace it.
