//go:build darwin

package agent

// macOS placeholder for systemd service actions. The non-Linux stubs from
// command_service_other.go (command_service_other.go < command_service_darwin.go
// in filename init order) register "当前平台暂不支持" handlers for all six
// service_* actions. When darwin gains a launchd-backed service backend
// (task T-SVC), override by registering real handlers here via
// registerCommand(...) — no changes to commands.go or command.go needed.
