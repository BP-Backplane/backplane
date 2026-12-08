package main

import (
	"errors"
	"syscall"
)

// Win32 error codes used by the SCM dispatcher fallback decision.
const (
	errorServiceNotActive               = 1062 // ERROR_SERVICE_NOT_ACTIVE
	errorFailedServiceControllerConnect = 1063 // ERROR_FAILED_SERVICE_CONTROLLER_CONNECT
	errorInvalidParameter               = 87   // ERROR_INVALID_PARAMETER (non-SCM launch via Go runtime)
)

// errServiceNotActive marks the dispatcher failure that proves the process was
// NOT started by the SCM, so setupContext can fall back to foreground mode.
//
// Go's runtime consumes the SCM service-candidate flags (via GetCommandLineW /
// GetStartupInfoW) before main runs, so a non-SCM launch of a -service process
// typically fails StartServiceCtrlDispatcherW with ERROR_INVALID_PARAMETER (87)
// rather than the documented ERROR_SERVICE_NOT_ACTIVE (1062). Both codes are
// therefore treated as "not SCM-launched"; the real code is always logged.
var errServiceNotActive = errors.New("process was not started by the SCM (dispatcher rejected service-candidate state)")

// dispatcherOutcome classifies a StartServiceCtrlDispatcherW result.
type dispatcherOutcome int

const (
	// outcomeGeneric: dispatcher failed with an unexpected code.
	outcomeGeneric dispatcherOutcome = iota
	// outcomeNotSCMLaunched: the process was not started by the SCM (87/1062).
	outcomeNotSCMLaunched
	// outcomeDispatched: the dispatcher ran and returned — the service stopped.
	outcomeDispatched
)

// dispatcherFailure classifies a StartServiceCtrlDispatcherW failure for the
// graceful-fallback decision. Pure function, unit testable on any platform.
//
// A non-SCM launch typically yields ERROR_INVALID_PARAMETER (87) because the
// Go runtime consumed the SCM service-candidate flags before main; 1062 is
// kept for the documented case. Any other code falls through to generic.
func dispatcherFailure(err error) dispatcherOutcome {
	if err == nil {
		return outcomeDispatched
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch int(errno) {
		case errorServiceNotActive, // 1062 ERROR_SERVICE_NOT_ACTIVE
			errorFailedServiceControllerConnect, // 1063 ERROR_FAILED_SERVICE_CONTROLLER_CONNECT
			errorInvalidParameter:               // 87   ERROR_INVALID_PARAMETER (runtime consumed SCM flags)
			return outcomeNotSCMLaunched
		}
	}
	return outcomeGeneric
}

// contextDecision is the pure outcome of decideContext.
type contextDecision struct {
	// cancelled: the service already stopped; the returned ctx is cancelled.
	cancelled bool
	// mode: "not-scm-launched" or "generic-error" when falling back to the
	// signal-driven foreground context; empty when cancelled.
	mode string
}

// decideContext maps a dispatchToScm outcome onto the agent runtime context
// choice. Pure decision logic, unit tested on any platform; the actual Win32
// context construction lives in scmContext (service_windows.go).
//
//	outcomeDispatched      → service already stopped; return cancelled ctx
//	outcomeNotSCMLaunched  → log (with the real error code), fall back to signals
//	outcomeGeneric        → log (with the real error code), fall back to signals
func decideContext(outcome dispatcherOutcome) contextDecision {
	switch outcome {
	case outcomeDispatched:
		return contextDecision{cancelled: true}
	case outcomeNotSCMLaunched:
		return contextDecision{mode: "not-scm-launched"}
	default:
		return contextDecision{mode: "generic-error"}
	}
}
