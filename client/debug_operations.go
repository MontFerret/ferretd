package client

import (
	"context"
	"errors"

	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/MontFerret/api/debugger"

	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	"github.com/MontFerret/ferretd/internal/debugwire"
)

// Start starts the prepared query asynchronously.
func (s *DebugSession) Start(ctx context.Context) error {
	_, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Start{Start: &emptypb.Empty{}}}, true)

	return err
}

// Continue resumes a paused query.
func (s *DebugSession) Continue(ctx context.Context) error {
	_, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Resume{Resume: &emptypb.Empty{}}}, true)

	return err
}

// Pause requests a safe suspension of the running query.
func (s *DebugSession) Pause(ctx context.Context) error {
	_, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Pause{Pause: &emptypb.Empty{}}}, true)

	return err
}

// StepIn resumes to the next logical location, entering calls.
func (s *DebugSession) StepIn(ctx context.Context) error {
	_, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_StepIn{StepIn: &emptypb.Empty{}}}, true)

	return err
}

// StepOver resumes to the next location in the same or a shallower frame.
func (s *DebugSession) StepOver(ctx context.Context) error {
	_, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_StepOver{StepOver: &emptypb.Empty{}}}, true)

	return err
}

// StepOut resumes to a location in the caller.
func (s *DebugSession) StepOut(ctx context.Context) error {
	_, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_StepOut{StepOut: &emptypb.Empty{}}}, true)

	return err
}

// Terminate requests termination. The terminal event and stream completion
// report the outcome and settlement.
func (s *DebugSession) Terminate(ctx context.Context) error {
	_, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Terminate{Terminate: &emptypb.Empty{}}}, true)

	return err
}

// ReplaceBreakpoints atomically replaces the complete breakpoint set for source.
func (s *DebugSession) ReplaceBreakpoints(ctx context.Context, source string, requests []debugger.BreakpointRequest) ([]debugger.Breakpoint, error) {
	reply, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_ReplaceBreakpoints{ReplaceBreakpoints: &debugv1.ReplaceBreakpoints{
		SourceName: source, Breakpoints: debugwire.Encode(requests, debugwire.BreakpointRequest),
	}}}, true)
	if err != nil {
		return nil, err
	}

	value, err := debugwire.Decode(reply.GetBreakpoints().Items, debugwire.FromBreakpoint)
	if err == nil && len(value) != len(requests) {
		err = ErrDebugProtocol
	}

	return value, s.checkDecode(err)
}

// StopSequence asks the daemon for the authoritative current stop.
func (s *DebugSession) StopSequence(ctx context.Context) (uint64, error) {
	reply, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_StopSequence{StopSequence: &emptypb.Empty{}}}, false)
	if err != nil {
		return 0, err
	}

	sequence := reply.GetStopSequence().Sequence
	if sequence == 0 {
		return 0, s.checkDecode(ErrDebugProtocol)
	}

	return sequence, nil
}

// Frames returns the paused stack in current-to-caller order.
func (s *DebugSession) Frames(ctx context.Context, stop uint64) ([]debugger.Frame, error) {
	reply, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Frames{Frames: &debugv1.Inspect{StopSequence: stop}}}, false)
	if err != nil {
		return nil, err
	}

	value, err := debugwire.Decode(reply.GetFrames().Items, debugwire.FromFrame)

	return value, s.checkDecode(err)
}

// Scopes returns the selected frame's locals and bind parameters.
func (s *DebugSession) Scopes(ctx context.Context, stop uint64, frame int) ([]DebugScope, error) {
	reply, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Scopes{Scopes: &debugv1.FrameOperation{StopSequence: stop, FrameIndex: int64(frame)}}}, false)
	if err != nil {
		return nil, err
	}

	value, err := debugwire.Decode(reply.GetScopes().Items, fromDebugScope)
	if err == nil && (len(value) != 2 || value[0].Kind != DebugLocals || value[1].Kind != DebugParameters) {
		err = ErrDebugProtocol
	}

	return value, s.checkDecode(err)
}

// Variables expands a bounded page of immediate children at the selected stop.
func (s *DebugSession) Variables(ctx context.Context, stop uint64, reference debugger.ValueReference, page debugger.VariablePage) ([]debugger.Variable, error) {
	normalized, err := page.Normalize()
	if err != nil {
		return nil, err
	}

	reply, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Variables{Variables: &debugv1.VariableOperation{
		StopSequence: stop, Reference: int64(reference), Page: debugwire.Page(page),
	}}}, false)
	if err != nil {
		return nil, err
	}

	value, err := debugwire.Decode(reply.GetVariables().Items, debugwire.FromVariable)
	if err == nil && int64(len(value)) > normalized.Count {
		err = ErrDebugProtocol
	}

	return value, s.checkDecode(err)
}

// Evaluate evaluates an expression in the selected paused frame.
func (s *DebugSession) Evaluate(ctx context.Context, stop uint64, frame int, expression string) (debugger.Value, error) {
	reply, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Evaluate{Evaluate: &debugv1.Evaluate{
		StopSequence: stop, FrameIndex: int64(frame), Expression: expression,
	}}}, false)
	if err != nil {
		return debugger.Value{}, err
	}

	value, err := debugwire.FromValue(reply.GetEvaluated())

	return value, s.checkDecode(err)
}

func (s *DebugSession) checkDecode(err error) error {
	if err == nil {
		return nil
	}

	failure := errors.Join(ErrDebugProtocol, err)
	s.cancel(failure)

	return failure
}
