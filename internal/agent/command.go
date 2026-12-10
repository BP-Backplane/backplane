package agent

import (
	"context"
	"io"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/BP-Backplane/backplane/pkg/protocol"
)

// runtimeGOOS returns the runtime's target OS name (used in unsupported-platform errors).
func runtimeGOOS() string { return runtime.GOOS }

// CommandContext bundles everything a command handler may touch, so new handlers
// (BMC / service / kernel-log modules, possibly in separate files or packages)
// register against a stable signature without needing to change this file.
type CommandContext struct {
	// Client is the owning agent client (for self_refresh style callbacks, logging, etc).
	Client *Client
	// Creds is the node's persisted credentials (NodeID etc).
	Creds *Credentials
	// ControlStream is the Yamux control channel used to push snapshots back to the master.
	ControlStream interface{ Write([]byte) (int, error) }
	// SendMu guards concurrent writes to ControlStream.
	SendMu *sync.Mutex
}

// CommandHandler executes one master command action. It must be safe to call
// from multiple goroutines concurrently.
type CommandHandler func(ctx context.Context, req protocol.CommandRequest, cctx *CommandContext) protocol.CommandResponse

// commandTimeouts / defaultActionTimeout below control per-action execution timeouts.
var (
	commandRegistryMu sync.RWMutex
	// commandRegistry maps master command actions to their handlers.
	commandRegistry = map[string]CommandHandler{}
	// commandTimeouts maps actions to execution timeouts, defaulting to defaultActionTimeout.
	commandTimeouts = map[string]time.Duration{}
	// defaultActionTimeout is the timeout applied to actions without a registered override.
	defaultActionTimeout = 15 * time.Second
)

// commandTimeoutFor returns the execution timeout for an action.
func commandTimeoutFor(action string) time.Duration {
	commandRegistryMu.RLock()
	defer commandRegistryMu.RUnlock()
	if d, ok := commandTimeouts[action]; ok {
		return d
	}
	return defaultActionTimeout
}

// registerCommand registers (or replaces) the handler for a master command action.
// Intended to be called from package-level init functions or TestMain of the
// module owning the action; commands.go itself never needs modification for
// later modules to plug in.
//
// Registering a handler without a matching registerTimeout call is fine: the
// action then falls back to the 15s defaultActionTimeout. Call registerTimeout
// from the same init for actions whose runtime may exceed the default (apt,
// BMC probes, bulk log reads, ...).
func registerCommand(action string, handler CommandHandler) {
	commandRegistryMu.Lock()
	defer commandRegistryMu.Unlock()
	commandRegistry[action] = handler
}

// unregisterCommand removes a previously registered action handler.
// Intended for tests only.
func unregisterCommand(action string) {
	commandRegistryMu.Lock()
	defer commandRegistryMu.Unlock()
	delete(commandRegistry, action)
	delete(commandTimeouts, action)
}

// registerTimeout overrides the execution timeout for an action; actions
// without an override use defaultActionTimeout (15s).
// Intended to be called from package-level init functions.
func registerTimeout(action string, d time.Duration) {
	commandRegistryMu.Lock()
	defer commandRegistryMu.Unlock()
	commandTimeouts[action] = d
}

// lookupCommand returns the handler registered for an action.
func lookupCommand(action string) (CommandHandler, bool) {
	commandRegistryMu.RLock()
	defer commandRegistryMu.RUnlock()
	h, ok := commandRegistry[action]
	return h, ok
}

// registeredActions returns all registered actions in sorted order (for diagnostics/tests).
func registeredActions() []string {
	commandRegistryMu.RLock()
	defer commandRegistryMu.RUnlock()
	actions := make([]string, 0, len(commandRegistry))
	for a := range commandRegistry {
		actions = append(actions, a)
	}
	sort.Strings(actions)
	return actions
}

// executeCommand dispatches a master command request to its registered handler.
func (c *Client) executeCommand(ctx context.Context, req protocol.CommandRequest, creds *Credentials, controlStream io.Writer, sendMu *sync.Mutex) protocol.CommandResponse {
	handler, ok := lookupCommand(req.Action)
	if !ok {
		return protocol.CommandResponse{OK: false, Error: "未知的指令动作: " + req.Action}
	}
	return handler(ctx, req, &CommandContext{Client: c, Creds: creds, ControlStream: controlStream, SendMu: sendMu})
}
