package dap

import (
	"context"
	"errors"

	"github.com/MontFerret/api/debugger"

	"github.com/MontFerret/ferretd/internal/debug"
	"github.com/MontFerret/ferretd/internal/exec"
	"github.com/MontFerret/ferretd/internal/runtimes"
	"github.com/MontFerret/ferretd/internal/workspace"
)

type localBackend struct {
	workspaces *workspace.Manager
	executions *exec.Manager
	debugs     *debug.Manager
	owner      *runtimes.Owner
	catalog    *runtimes.Catalog
}

func (b *localBackend) defaultRuntime() string { return b.catalog.DefaultName() }

func (b *localBackend) prepare(ctx context.Context, arguments launchArguments, runtimeName string) (preparation, error) {
	paths, err := arguments.resolvePaths()
	if err != nil {
		return preparation{}, err
	}

	result := preparation{owned: ownedSession{root: paths.root, program: paths.program, programIdentity: paths.identity}}

	options, err := arguments.runtimeOptions()
	if err != nil {
		return result, err
	}

	opened, err := b.workspaces.Open(ctx, paths.root)
	if err != nil {
		return result, err
	}

	result.owned.workspace = opened.ID()

	session, err := b.executions.CreateSession(ctx, opened.ID(), paths.relativePath, runtimeName)
	if err != nil {
		return result, err
	}

	result.owned.session = session.ID
	result.owned.runtimeName = session.RuntimeName

	created, err := b.debugs.CreateSession(ctx, session.ID, exec.Parameters(arguments.Parameters), options)
	if err != nil {
		return result, err
	}

	result.owned.debug = created.ID
	result.owned.workingDirectory = created.Options.WorkingDirectory
	result.watch, err = b.debugs.WatchSession(ctx, created.ID)
	result.text = session.Text

	return result, err
}

func (b *localBackend) closeLaunch(owned ownedSession) error {
	ctx := context.Background()
	var result error

	if owned.debug != "" {
		result = errors.Join(result, b.debugs.CloseSession(ctx, owned.debug))
	}

	if owned.session != "" {
		result = errors.Join(result, b.executions.CloseSession(ctx, owned.session))
	}

	if owned.workspace != "" {
		result = errors.Join(result, b.workspaces.Close(ctx, owned.workspace))
	}

	return result
}

func (b *localBackend) close() error {
	ctx := context.Background()

	return errors.Join(b.debugs.Close(ctx), b.executions.Close(ctx), b.workspaces.Clear(ctx), b.owner.Close(ctx))
}

func (b *localBackend) command(ctx context.Context, id debug.SessionID, command debugCommand) error {
	operation := [...]func(context.Context, debug.SessionID) (debug.SessionSnapshot, error){
		b.debugs.StartSession, b.debugs.ContinueSession, b.debugs.PauseSession,
		b.debugs.StepInSession, b.debugs.StepOverSession, b.debugs.StepOutSession,
	}
	_, err := operation[command](ctx, id)

	return err
}

func (b *localBackend) replaceBreakpoints(ctx context.Context, id debug.SessionID, source string, requests []debugger.BreakpointRequest) ([]debugger.Breakpoint, error) {
	return b.debugs.ReplaceBreakpoints(ctx, id, source, requests)
}

func (b *localBackend) stopSequence(ctx context.Context, id debug.SessionID) (uint64, error) {
	return b.debugs.StopSequence(ctx, id)
}

func (*localBackend) confirmStop(context.Context, debug.SessionID, uint64) error { return nil }

func (b *localBackend) checkStop(ctx context.Context, id debug.SessionID, stop uint64) error {
	actual, err := b.debugs.StopSequence(ctx, id)
	if err != nil {
		return err
	}

	if actual != stop {
		return errInspectionExpired
	}

	return nil
}

func (b *localBackend) frames(ctx context.Context, id debug.SessionID, _ uint64) ([]debugger.Frame, error) {
	return b.debugs.Frames(ctx, id)
}

func (b *localBackend) scopes(ctx context.Context, id debug.SessionID, _ uint64, frame int) ([]debug.Scope, error) {
	return b.debugs.Scopes(ctx, id, frame)
}

func (b *localBackend) variables(ctx context.Context, id debug.SessionID, _ uint64, reference debugger.ValueReference, page debugger.VariablePage) ([]debugger.Variable, error) {
	return b.debugs.Variables(ctx, id, reference, page)
}

func (b *localBackend) evaluate(ctx context.Context, id debug.SessionID, _ uint64, frame int, expression string) (debugger.Value, error) {
	return b.debugs.Evaluate(ctx, id, frame, expression)
}
