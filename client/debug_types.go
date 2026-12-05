package client

import (
	"errors"

	"github.com/MontFerret/api"
	"github.com/MontFerret/api/debugger"
	"github.com/MontFerret/api/diagnostics"
	"github.com/MontFerret/api/source"
)

type (
	// DebugSessionID identifies one debugger acquisition.
	DebugSessionID string

	// DebugCapabilities describes the daemon service independently of any runtime.
	DebugCapabilities struct {
		SupportsBreakpoints bool
	}

	// AcquireDebugRequest selects a saved workspace document and an exact runtime
	// name. An empty runtime name selects the daemon default.
	AcquireDebugRequest struct {
		WorkspaceID  string
		RelativePath string
		RuntimeName  string
		Parameters   map[string]any
		Options      ExecutionOptions
	}

	// DebugSessionInfo describes a resolved acquisition. Text contains the exact
	// compiled bytes and may contain malformed UTF-8.
	DebugSessionInfo struct {
		ID                 DebugSessionID
		ExecutionSessionID SessionID
		RuntimeName        string
		Source             SourceSnapshot
		Text               []byte
		Options            ExecutionOptions
	}

	// DebugState identifies the state reported by a lifecycle event.
	DebugState uint8

	// DebugEvent carries one retained, ordered debugger observation. A stopped
	// event's Sequence identifies the stop for subsequent inspection calls.
	DebugEvent struct {
		Sequence         uint64
		State            DebugState
		Reason           debugger.Reason
		Location         source.Location
		HitBreakpointIDs []debugger.BreakpointID
		Output           *api.Content
		Failure          *DebugFailure
	}

	// DebugScopeKind identifies a frame's locals or caller parameters.
	DebugScopeKind uint8

	// DebugScope groups one frame's visible bindings.
	DebugScope struct {
		Kind      DebugScopeKind
		Variables []debugger.Variable
	}

	// DebugFailure preserves the classification and any native diagnostic annotations.
	DebugFailure struct {
		Message     string
		Source      *SourceSnapshot
		Diagnostics []diagnostics.Diagnostic
		causes      []error
	}
)

// Debugger states correspond to the retained lifecycle events.
const (
	DebugCreated DebugState = iota + 1
	DebugRunning
	DebugStopped
	DebugCompleted
	DebugFailed
	DebugTerminated
)

// Frame scope kinds distinguish locals and caller parameters.
const (
	DebugLocals DebugScopeKind = iota + 1
	DebugParameters
)

// Debug errors classify operation, lifecycle, and transport outcomes.
var (
	ErrDebugWorkspaceClosed = errors.New("debug workspace closed")
	ErrDebugClosed          = errors.New("debug session closed")
	ErrDebugNotStopped      = errors.New("debug session not stopped")
	ErrDebugRunning         = errors.New("debug session running")
	ErrDebugNotRunning      = errors.New("debug session not running")
	ErrDebugStopChanged     = errors.New("debugger stop changed")
	ErrDebugLimit           = errors.New("debug protocol limit exceeded")
	ErrDebugInvalidRequest  = errors.New("invalid debug request")
	ErrDebugCleanup         = errors.New("debug cleanup failed")
	ErrDebugProtocol        = errors.New("invalid daemon debug protocol response")
	ErrDebugEventLagged     = errors.New("debug event consumer lagged")
	ErrDebugOperationFailed = errors.New("debug operation failed")
)

// Terminal reports whether the debugger can no longer transition.
func (state DebugState) Terminal() bool {
	return state == DebugCompleted || state == DebugFailed || state == DebugTerminated
}

func (e *DebugFailure) Error() string { return e.Message }

// Unwrap exposes the failure's stable error identities.
func (e *DebugFailure) Unwrap() []error { return e.causes }
