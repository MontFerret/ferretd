package client

import (
	"bytes"
	"context"
	"errors"
	"path"
	"path/filepath"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/MontFerret/api/debugger"

	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	executionv1 "github.com/MontFerret/ferretd/gen/ferretd/execution/v1"
	"github.com/MontFerret/ferretd/internal/debugwire"
	localsource "github.com/MontFerret/ferretd/internal/source"
)

func debugInfo(value *debugv1.Acquisition, request AcquireDebugRequest) (DebugSessionInfo, error) {
	if value == nil || value.DebugSessionId == "" || value.ExecutionSessionId.GetValue() == "" ||
		value.RuntimeName == "" || strings.TrimSpace(value.RuntimeName) != value.RuntimeName ||
		(request.RuntimeName != "" && request.RuntimeName != value.RuntimeName) || value.Options == nil ||
		value.Options.OutputContentType == "" || len(value.Text) > debugwire.SourceBytes {
		return DebugSessionInfo{}, ErrDebugProtocol
	}

	source := fromDebugSource(value.Source)
	_, uriErr := localsource.ParseURI(source.URI)

	if source.WorkspaceID != request.WorkspaceID || source.RelativePath != path.Clean(filepath.ToSlash(request.RelativePath)) ||
		source.Revision == 0 || uriErr != nil {
		return DebugSessionInfo{}, ErrDebugProtocol
	}

	return DebugSessionInfo{
		ID: DebugSessionID(value.DebugSessionId), ExecutionSessionID: SessionID(value.ExecutionSessionId.Value),
		RuntimeName: value.RuntimeName, Source: source, Text: bytes.Clone(value.Text),
		Options: ExecutionOptions{WorkingDirectory: value.Options.GetWorkingDirectory(), OutputContentType: value.Options.OutputContentType},
	}, nil
}

func fromDebugEvent(value *debugv1.Event, previous DebugEvent) (DebugEvent, error) {
	if value == nil || value.Sequence == 0 || value.Sequence != previous.Sequence+1 || previous.State.Terminal() {
		return DebugEvent{}, ErrDebugProtocol
	}

	state := fromDebugState(value.State)

	reason := debugger.Reason(value.Reason)
	if !validDebugTransition(previous.State, state, reason) {
		return DebugEvent{}, ErrDebugProtocol
	}

	location, locationErr := debugwire.FromLocation(value.Location)
	output, outputErr := debugwire.FromContent(value.Output)
	hits, hitsErr := debugwire.Decode(value.HitBreakpointIds, func(value int64) (debugger.BreakpointID, error) {
		if value <= 0 {
			return 0, ErrDebugProtocol
		}

		id, err := debugwire.Int(value)

		return debugger.BreakpointID(id), err
	})

	var failure *DebugFailure
	var failureErr error

	if value.Failure != nil {
		failure, failureErr = fromDebugFailure(value.Failure)
	}

	if err := errors.Join(locationErr, outputErr, hitsErr, failureErr); err != nil {
		return DebugEvent{}, errors.Join(ErrDebugProtocol, err)
	}

	return DebugEvent{
		Sequence: value.Sequence, State: state, Reason: reason, Location: location,
		HitBreakpointIDs: hits, Output: output, Failure: failure,
	}, nil
}

func validDebugTransition(previous, state DebugState, reason debugger.Reason) bool {
	switch state {
	case DebugCreated:
		return previous == 0 && reason == ""
	case DebugRunning:
		return (previous == DebugCreated || previous == DebugStopped) && reason == ""
	case DebugStopped:
		switch reason {
		case debugger.ReasonEntry, debugger.ReasonBreakpoint, debugger.ReasonStep, debugger.ReasonPause, debugger.ReasonRuntimeError:
			return previous == DebugRunning
		}
	case DebugCompleted:
		return previous == DebugRunning && reason == ""
	case DebugFailed:
		return (previous == DebugRunning || previous == DebugStopped) && reason == ""
	case DebugTerminated:
		return previous != 0 && reason == ""
	}

	return false
}

func fromDebugState(state debugv1.State) DebugState {
	switch state {
	case debugv1.State_STATE_CREATED:
		return DebugCreated
	case debugv1.State_STATE_RUNNING:
		return DebugRunning
	case debugv1.State_STATE_STOPPED:
		return DebugStopped
	case debugv1.State_STATE_COMPLETED:
		return DebugCompleted
	case debugv1.State_STATE_FAILED:
		return DebugFailed
	case debugv1.State_STATE_TERMINATED:
		return DebugTerminated
	default:
		return 0
	}
}

func fromDebugScope(value *debugv1.Scope) (DebugScope, error) {
	var kind DebugScopeKind
	switch value.GetKind() {
	case debugv1.ScopeKind_SCOPE_KIND_LOCALS:
		kind = DebugLocals
	case debugv1.ScopeKind_SCOPE_KIND_PARAMETERS:
		kind = DebugParameters
	default:
		return DebugScope{}, ErrDebugProtocol
	}

	variables, err := debugwire.Decode(value.Variables, debugwire.FromVariable)

	return DebugScope{Kind: kind, Variables: variables}, err
}

func fromDebugFailure(value *debugv1.Failure) (*DebugFailure, error) {
	if value == nil || len(value.Kinds) == 0 || value.Message == "" {
		return nil, ErrDebugProtocol
	}

	diagnostics, err := debugwire.Decode(value.Diagnostics, debugwire.FromDiagnostic)
	if err != nil {
		return nil, errors.Join(ErrDebugProtocol, err)
	}

	failure := &DebugFailure{Message: value.Message, Diagnostics: diagnostics}
	if value.Source != nil {
		result := fromDebugSource(value.Source)
		failure.Source = &result
	}

	for _, kind := range value.Kinds {
		cause := debugFailureCause(kind)
		if cause == nil {
			return nil, ErrDebugProtocol
		}

		failure.causes = append(failure.causes, cause)
	}

	return failure, nil
}

func debugFailureCause(kind debugv1.FailureKind) error {
	switch kind {
	case debugv1.FailureKind_FAILURE_KIND_OPERATION:
		return ErrDebugOperationFailed
	case debugv1.FailureKind_FAILURE_KIND_CANCELLED:
		return context.Canceled
	case debugv1.FailureKind_FAILURE_KIND_DEADLINE:
		return context.DeadlineExceeded
	case debugv1.FailureKind_FAILURE_KIND_WORKSPACE_NOT_FOUND:
		return ErrWorkspaceNotFound
	case debugv1.FailureKind_FAILURE_KIND_WORKSPACE_CLOSED:
		return ErrDebugWorkspaceClosed
	case debugv1.FailureKind_FAILURE_KIND_SOURCE_NOT_FOUND:
		return ErrExecutionSourceNotFound
	case debugv1.FailureKind_FAILURE_KIND_SOURCE_CLOSED:
		return ErrExecutionSourceClosed
	case debugv1.FailureKind_FAILURE_KIND_RUNTIME_NOT_FOUND:
		return ErrRuntimeNotFound
	case debugv1.FailureKind_FAILURE_KIND_RUNTIME_UNAVAILABLE:
		return ErrRuntimeUnavailable
	case debugv1.FailureKind_FAILURE_KIND_UNSUPPORTED:
		return errors.ErrUnsupported
	case debugv1.FailureKind_FAILURE_KIND_COMPILE:
		return ErrCompilationFailed
	case debugv1.FailureKind_FAILURE_KIND_INVALID_OPTIONS:
		return ErrInvalidExecutionOptions
	case debugv1.FailureKind_FAILURE_KIND_INVALID_PARAMETERS:
		return ErrInvalidExecutionParameters
	case debugv1.FailureKind_FAILURE_KIND_NOT_STOPPED:
		return ErrDebugNotStopped
	case debugv1.FailureKind_FAILURE_KIND_RUNNING:
		return ErrDebugRunning
	case debugv1.FailureKind_FAILURE_KIND_NOT_RUNNING:
		return ErrDebugNotRunning
	case debugv1.FailureKind_FAILURE_KIND_TERMINAL:
		return ErrDebugClosed
	case debugv1.FailureKind_FAILURE_KIND_INVALID_PAGE:
		return debugger.ErrInvalidVariablePage
	case debugv1.FailureKind_FAILURE_KIND_INVALID_REFERENCE:
		return debugger.ErrInvalidValueReference
	case debugv1.FailureKind_FAILURE_KIND_STOP_CHANGED:
		return ErrDebugStopChanged
	case debugv1.FailureKind_FAILURE_KIND_LIMIT:
		return ErrDebugLimit
	case debugv1.FailureKind_FAILURE_KIND_INVALID_REQUEST:
		return ErrDebugInvalidRequest
	case debugv1.FailureKind_FAILURE_KIND_CLEANUP:
		return ErrDebugCleanup
	default:
		return nil
	}
}

func mapDebugTransportError(ctx context.Context, err error) error {
	switch status.Code(err) {
	case codes.Unimplemented:
		return errors.Join(ErrUnsupportedOperation, err)
	case codes.ResourceExhausted:
		return errors.Join(ErrDebugLimit, err)
	case codes.Internal:
		for _, detail := range status.Convert(err).Details() {
			if value, ok := detail.(*debugv1.Failure); ok {
				failure, decodeErr := fromDebugFailure(value)
				if decodeErr != nil {
					return errors.Join(err, decodeErr)
				}

				return errors.Join(err, failure)
			}
		}
	}

	return mapError(ctx, err)
}

func fromDebugSource(value *executionv1.SourceSnapshot) SourceSnapshot {
	return SourceSnapshot{WorkspaceID: value.GetWorkspaceId().GetValue(), RelativePath: value.GetRelativePath(),
		URI: value.GetUri(), Revision: value.GetRevision()}
}
