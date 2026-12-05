package dap

import (
	"context"

	"github.com/MontFerret/api/debugger"

	"github.com/MontFerret/ferretd/internal/debug"
)

type (
	debugBackend interface {
		defaultRuntime() string
		prepare(context.Context, launchArguments, string) (preparation, error)
		closeLaunch(ownedSession) error
		close() error
		command(context.Context, debug.SessionID, debugCommand) error
		replaceBreakpoints(context.Context, debug.SessionID, string, []debugger.BreakpointRequest) ([]debugger.Breakpoint, error)
		stopSequence(context.Context, debug.SessionID) (uint64, error)
		confirmStop(context.Context, debug.SessionID, uint64) error
		checkStop(context.Context, debug.SessionID, uint64) error
		frames(context.Context, debug.SessionID, uint64) ([]debugger.Frame, error)
		scopes(context.Context, debug.SessionID, uint64, int) ([]debug.Scope, error)
		variables(context.Context, debug.SessionID, uint64, debugger.ValueReference, debugger.VariablePage) ([]debugger.Variable, error)
		evaluate(context.Context, debug.SessionID, uint64, int, string) (debugger.Value, error)
	}

	preparation struct {
		owned ownedSession
		watch debug.Subscription
		text  string
	}

	debugCommand uint8
)

const (
	startCommand debugCommand = iota
	continueCommand
	pauseCommand
	stepInCommand
	stepOverCommand
	stepOutCommand
)
