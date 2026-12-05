package grpc

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/MontFerret/api/debugger"

	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	"github.com/MontFerret/ferretd/internal/debug"
	"github.com/MontFerret/ferretd/internal/debugwire"
)

func runDebugOperation(ctx context.Context, manager *debug.Manager, id debug.SessionID, request *debugv1.ControlRequest) (*debugv1.Reply, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	reply := &debugv1.Reply{RequestId: request.RequestId}
	switch op := request.Operation.(type) {
	case *debugv1.ControlRequest_ReplaceBreakpoints:
		if op.ReplaceBreakpoints == nil {
			return nil, errInvalidDebug
		}

		requests, err := debugwire.Decode(op.ReplaceBreakpoints.Breakpoints, debugwire.FromBreakpointRequest)
		if err != nil {
			return nil, err
		}

		points, err := manager.ReplaceBreakpoints(ctx, id, op.ReplaceBreakpoints.SourceName, requests)
		if err != nil {
			return nil, err
		}

		reply.Result = &debugv1.Reply_Breakpoints{Breakpoints: &debugv1.Breakpoints{Items: debugwire.Encode(points, debugwire.Breakpoint)}}
	case *debugv1.ControlRequest_StopSequence:
		sequence, err := manager.StopSequence(ctx, id)
		if err != nil {
			return nil, err
		}

		reply.Result = &debugv1.Reply_StopSequence{StopSequence: &debugv1.StopSequence{Sequence: sequence}}
	case *debugv1.ControlRequest_Frames, *debugv1.ControlRequest_Scopes, *debugv1.ControlRequest_Variables, *debugv1.ControlRequest_Evaluate:
		return inspectDebug(ctx, manager, id, request, reply)
	default:
		if err := debugCommand(ctx, manager, id, request); err != nil {
			return nil, err
		}

		reply.Result = &debugv1.Reply_Accepted{Accepted: &emptypb.Empty{}}
	}

	return reply, nil
}

func inspectDebug(ctx context.Context, manager *debug.Manager, id debug.SessionID, request *debugv1.ControlRequest, reply *debugv1.Reply) (*debugv1.Reply, error) {
	sequence := inspectionStop(request)
	if sequence == 0 {
		return nil, errInvalidDebug
	}

	if err := checkDebugStop(ctx, manager, id, sequence); err != nil {
		return nil, err
	}

	switch op := request.Operation.(type) {
	case *debugv1.ControlRequest_Frames:
		frames, err := manager.Frames(ctx, id)
		if err != nil {
			return nil, err
		}

		reply.Result = &debugv1.Reply_Frames{Frames: &debugv1.Frames{Items: debugwire.Encode(frames, debugwire.Frame)}}
	case *debugv1.ControlRequest_Scopes:
		frame, err := frameIndex(op.Scopes.FrameIndex)
		if err != nil {
			return nil, err
		}

		scopes, err := manager.Scopes(ctx, id, frame)
		if err != nil {
			return nil, err
		}

		reply.Result = &debugv1.Reply_Scopes{Scopes: &debugv1.Scopes{Items: debugwire.Encode(scopes, encodeDebugScope)}}
	case *debugv1.ControlRequest_Variables:
		reference, err := debugwire.Int(op.Variables.Reference)
		if err != nil || reference <= 0 {
			return nil, debugger.ErrInvalidValueReference
		}

		page, err := debugwire.FromPage(op.Variables.Page)
		if err != nil {
			return nil, err
		}

		variables, err := manager.Variables(ctx, id, debugger.ValueReference(reference), page)
		if err != nil {
			return nil, err
		}

		reply.Result = &debugv1.Reply_Variables{Variables: &debugv1.Variables{Items: debugwire.Encode(variables, debugwire.Variable)}}
	case *debugv1.ControlRequest_Evaluate:
		frame, err := frameIndex(op.Evaluate.FrameIndex)
		if err != nil {
			return nil, err
		}

		value, err := manager.Evaluate(ctx, id, frame, op.Evaluate.Expression)
		if err != nil {
			return nil, err
		}

		reply.Result = &debugv1.Reply_Evaluated{Evaluated: debugwire.Value(value)}
	}

	return reply, checkDebugStop(ctx, manager, id, sequence)
}

func inspectionStop(request *debugv1.ControlRequest) uint64 {
	switch op := request.Operation.(type) {
	case *debugv1.ControlRequest_Frames:
		return op.Frames.GetStopSequence()
	case *debugv1.ControlRequest_Scopes:
		return op.Scopes.GetStopSequence()
	case *debugv1.ControlRequest_Variables:
		return op.Variables.GetStopSequence()
	case *debugv1.ControlRequest_Evaluate:
		return op.Evaluate.GetStopSequence()
	default:
		return 0
	}
}

func checkDebugStop(ctx context.Context, manager *debug.Manager, id debug.SessionID, expected uint64) error {
	actual, err := manager.StopSequence(ctx, id)
	if err != nil {
		return err
	}

	if actual != expected {
		return errDebugStopChanged
	}

	return nil
}

func encodeDebugScope(scope debug.Scope) *debugv1.Scope {
	kind := debugv1.ScopeKind_SCOPE_KIND_LOCALS

	if scope.Kind == debug.ScopeParameters {
		kind = debugv1.ScopeKind_SCOPE_KIND_PARAMETERS
	}

	return &debugv1.Scope{Kind: kind, Variables: debugwire.Encode(scope.Variables, debugwire.Variable)}
}

func frameIndex(index int64) (int, error) {
	frame, err := debugwire.Int(index)
	if err != nil || frame < 0 {
		return 0, fmt.Errorf("%w: invalid frame index", errInvalidDebug)
	}

	return frame, nil
}

func debugCommand(ctx context.Context, manager *debug.Manager, id debug.SessionID, request *debugv1.ControlRequest) error {
	var run func(context.Context, debug.SessionID) (debug.SessionSnapshot, error)
	switch request.Operation.(type) {
	case *debugv1.ControlRequest_Start:
		run = manager.StartSession
	case *debugv1.ControlRequest_Resume:
		run = manager.ContinueSession
	case *debugv1.ControlRequest_Pause:
		run = manager.PauseSession
	case *debugv1.ControlRequest_StepIn:
		run = manager.StepInSession
	case *debugv1.ControlRequest_StepOver:
		run = manager.StepOverSession
	case *debugv1.ControlRequest_StepOut:
		run = manager.StepOutSession
	case *debugv1.ControlRequest_Terminate:
		run = manager.TerminateSession
	default:
		return errInvalidDebug
	}

	_, err := run(ctx, id)

	return err
}
