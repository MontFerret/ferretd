package dap

import (
	"context"

	"github.com/MontFerret/api"
	apidebugger "github.com/MontFerret/api/debugger"
)

type (
	breakpointRuntime struct {
		api.Runtime
		debugger *breakpointDebugger
	}
	breakpointPlan struct {
		api.Plan
		debugger *breakpointDebugger
	}
	breakpointDebugger struct {
		apidebugger.Session
		framesFn      func(context.Context) ([]apidebugger.Frame, error)
		frameLocalsFn func(context.Context, int) ([]apidebugger.Variable, error)
		variablesFn   func(context.Context, apidebugger.ValueReference, apidebugger.VariablePage) ([]apidebugger.Variable, error)
		evaluateFn    func(context.Context, int, string) (apidebugger.Value, error)
		startFn       func(context.Context) (*apidebugger.Event, error)
		continueFn    func(context.Context) (*apidebugger.Event, error)
		replaceFn     func(context.Context, string, []apidebugger.BreakpointRequest) ([]apidebugger.Breakpoint, error)
	}
)

func (r *breakpointRuntime) CompileDebug(ctx context.Context, source api.Source, options ...api.PlanOption) (api.Plan, error) {
	plan, err := r.Runtime.CompileDebug(ctx, source, options...)
	if err != nil {
		return nil, err
	}

	return &breakpointPlan{Plan: plan, debugger: r.debugger}, nil
}

func (p *breakpointPlan) NewDebugSession(ctx context.Context, options ...api.SessionOption) (apidebugger.Session, error) {
	session, err := p.Plan.NewDebugSession(ctx, options...)
	if err != nil {
		return nil, err
	}

	p.debugger.Session = session

	return p.debugger, nil
}

func (d *breakpointDebugger) Start(ctx context.Context) (*apidebugger.Event, error) {
	if d.startFn != nil {
		return d.startFn(ctx)
	}

	return d.Session.Start(ctx)
}

func (d *breakpointDebugger) Continue(ctx context.Context) (*apidebugger.Event, error) {
	if d.continueFn != nil {
		return d.continueFn(ctx)
	}

	return d.Session.Continue(ctx)
}

func (d *breakpointDebugger) ReplaceBreakpoints(ctx context.Context, source string, requests []apidebugger.BreakpointRequest) ([]apidebugger.Breakpoint, error) {
	if d.replaceFn != nil {
		return d.replaceFn(ctx, source, requests)
	}

	return d.Session.ReplaceBreakpoints(ctx, source, requests)
}

func (d *breakpointDebugger) Frames(ctx context.Context) ([]apidebugger.Frame, error) {
	if d.framesFn != nil {
		return d.framesFn(ctx)
	}

	return d.Session.Frames(ctx)
}

func (d *breakpointDebugger) FrameLocals(ctx context.Context, frame int) ([]apidebugger.Variable, error) {
	if d.frameLocalsFn != nil {
		return d.frameLocalsFn(ctx, frame)
	}

	return d.Session.FrameLocals(ctx, frame)
}

func (d *breakpointDebugger) EvaluateFrame(ctx context.Context, frame int, expression string) (apidebugger.Value, error) {
	if d.evaluateFn != nil {
		return d.evaluateFn(ctx, frame, expression)
	}

	return d.Session.EvaluateFrame(ctx, frame, expression)
}

func (d *breakpointDebugger) Variables(ctx context.Context, ref apidebugger.ValueReference, page apidebugger.VariablePage) ([]apidebugger.Variable, error) {
	if d.variablesFn != nil {
		return d.variablesFn(ctx, ref, page)
	}

	return d.Session.Variables(ctx, ref, page)
}
