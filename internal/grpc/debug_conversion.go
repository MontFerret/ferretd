package grpc

import (
	"context"
	"errors"
	"strings"

	"github.com/MontFerret/api/debugger"

	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	"github.com/MontFerret/ferretd/internal/debug"
	"github.com/MontFerret/ferretd/internal/debugwire"
	"github.com/MontFerret/ferretd/internal/diagnostic"
	"github.com/MontFerret/ferretd/internal/exec"
	"github.com/MontFerret/ferretd/internal/runtimes"
	"github.com/MontFerret/ferretd/internal/workspace"
)

var (
	errDebugStopChanged = errors.New("debugger stop changed")
	errDebugLimit       = errors.New("debug protocol size limit exceeded")
	errInvalidDebug     = errors.New("invalid debug request")
	errNilDebugManager  = errors.New("gRPC: nil debug manager")
)

func debugFailure(err error) *debugv1.Failure {
	result := &debugv1.Failure{Message: strings.ToValidUTF8(err.Error(), "\uFFFD")}
	for _, classification := range []struct {
		err  error
		kind debugv1.FailureKind
	}{
		{context.Canceled, debugv1.FailureKind_FAILURE_KIND_CANCELLED},
		{context.DeadlineExceeded, debugv1.FailureKind_FAILURE_KIND_DEADLINE},
		{workspace.ErrNotFound, debugv1.FailureKind_FAILURE_KIND_WORKSPACE_NOT_FOUND},
		{workspace.ErrClosed, debugv1.FailureKind_FAILURE_KIND_WORKSPACE_CLOSED},
		{workspace.ErrDocumentNotFound, debugv1.FailureKind_FAILURE_KIND_SOURCE_NOT_FOUND},
		{workspace.ErrDocumentUnavailable, debugv1.FailureKind_FAILURE_KIND_SOURCE_CLOSED},
		{runtimes.ErrRuntimeNotFound, debugv1.FailureKind_FAILURE_KIND_RUNTIME_NOT_FOUND},
		{runtimes.ErrRuntimeUnavailable, debugv1.FailureKind_FAILURE_KIND_RUNTIME_UNAVAILABLE},
		{errors.ErrUnsupported, debugv1.FailureKind_FAILURE_KIND_UNSUPPORTED},
		{exec.ErrInvalidExecutionOptions, debugv1.FailureKind_FAILURE_KIND_INVALID_OPTIONS},
		{debug.ErrSessionNotStopped, debugv1.FailureKind_FAILURE_KIND_NOT_STOPPED},
		{debug.ErrSessionRunning, debugv1.FailureKind_FAILURE_KIND_RUNNING},
		{debug.ErrSessionNotRunning, debugv1.FailureKind_FAILURE_KIND_NOT_RUNNING},
		{debug.ErrSessionTerminal, debugv1.FailureKind_FAILURE_KIND_TERMINAL},
		{debug.ErrSessionNotFound, debugv1.FailureKind_FAILURE_KIND_TERMINAL},
		{debug.ErrClosed, debugv1.FailureKind_FAILURE_KIND_TERMINAL},
		{exec.ErrSessionClosed, debugv1.FailureKind_FAILURE_KIND_TERMINAL},
		{debugger.ErrInvalidVariablePage, debugv1.FailureKind_FAILURE_KIND_INVALID_PAGE},
		{debugger.ErrInvalidValueReference, debugv1.FailureKind_FAILURE_KIND_INVALID_REFERENCE},
		{errDebugStopChanged, debugv1.FailureKind_FAILURE_KIND_STOP_CHANGED},
		{errDebugLimit, debugv1.FailureKind_FAILURE_KIND_LIMIT},
		{errInvalidDebug, debugv1.FailureKind_FAILURE_KIND_INVALID_REQUEST},
		{debugwire.ErrMalformed, debugv1.FailureKind_FAILURE_KIND_INVALID_REQUEST},
	} {
		if errors.Is(err, classification.err) {
			result.Kinds = append(result.Kinds, classification.kind)
		}
	}

	var compilation *exec.CompilationError
	if errors.As(err, &compilation) {
		result.Kinds = append(result.Kinds, debugv1.FailureKind_FAILURE_KIND_COMPILE)
		result.Source = toProtoSourceSnapshot(compilation.Source)
		result.Diagnostics = debugDiagnostics(compilation.Diagnostics)
	}

	var cleanup *exec.PreparationCleanupError
	if errors.As(err, &cleanup) {
		result.Kinds = append(result.Kinds, debugv1.FailureKind_FAILURE_KIND_CLEANUP)
	}

	if len(result.Kinds) == 0 {
		result.Kinds = []debugv1.FailureKind{debugv1.FailureKind_FAILURE_KIND_OPERATION}
	}

	return result
}

func debugDiagnostics(values []diagnostic.Diagnostic) []*debugv1.Diagnostic {
	return debugwire.Encode(values, func(value diagnostic.Diagnostic) *debugv1.Diagnostic {
		return debugwire.Diagnostic(value.Native)
	})
}

func debugEvent(event debug.Event) *debugv1.Event {
	snapshot := event.Snapshot
	result := &debugv1.Event{
		Sequence: event.Sequence, State: debugState(snapshot.State),
		Reason: string(snapshot.Reason), Location: debugwire.Location(snapshot.Location),
		HitBreakpointIds: debugwire.Encode(snapshot.HitBreakpointIDs, func(id debugger.BreakpointID) int64 { return int64(id) }),
		Output:           debugwire.Content(snapshot.Output),
	}

	if snapshot.Failure != nil {
		result.Failure = &debugv1.Failure{
			Message: snapshot.Failure.Message, Kinds: []debugv1.FailureKind{debugv1.FailureKind_FAILURE_KIND_OPERATION},
			Diagnostics: debugDiagnostics(snapshot.Failure.Diagnostics),
		}
	}

	return result
}

func debugState(state debug.State) debugv1.State {
	switch state {
	case debug.StateCreated:
		return debugv1.State_STATE_CREATED
	case debug.StateRunning:
		return debugv1.State_STATE_RUNNING
	case debug.StateStopped:
		return debugv1.State_STATE_STOPPED
	case debug.StateCompleted:
		return debugv1.State_STATE_COMPLETED
	case debug.StateFailed:
		return debugv1.State_STATE_FAILED
	case debug.StateTerminated:
		return debugv1.State_STATE_TERMINATED
	default:
		return debugv1.State_STATE_UNSPECIFIED
	}
}
