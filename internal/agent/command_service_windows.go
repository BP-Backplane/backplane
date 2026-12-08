//go:build windows

package agent

// Windows placeholder for systemd service actions. The non-Linux stubs from
// command_service_other.go (command_service_other.go < command_service_windows.go
// in filename init order) register "当前平台暂不支持" handlers for all six
// service_* actions. When windows gains a service-control backend
// (task T-SVC), override by registering real handlers here via
// registerCommand(...) — no changes to commands.go or command.go needed.
