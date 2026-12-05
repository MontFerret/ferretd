package dap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MontFerret/api/debugger"

	"github.com/MontFerret/ferretd/client"
	"github.com/MontFerret/ferretd/internal/debug"
	"github.com/MontFerret/ferretd/internal/debugwire"
	"github.com/MontFerret/ferretd/internal/exec"
	"github.com/MontFerret/ferretd/internal/source"
	"github.com/MontFerret/ferretd/internal/workspace"
)

type (
	// RemoteOptions selects an existing daemon registration. Dial options carry
	// the local endpoint and optional authentication without logging credentials.
	RemoteOptions struct {
		WorkspaceID string
		Dial        []client.Option
	}

	remoteBackend struct {
		options    RemoteOptions
		connection *client.Client
		session    *client.DebugSession
	}
)

// NewRemote creates a DAP adapter that connects and acquires a debugger during launch.
func NewRemote(input io.Reader, output io.Writer, options Options, remote RemoteOptions) (*Server, error) {
	if input == nil {
		return nil, errNilInput
	}

	if output == nil {
		return nil, errNilOutput
	}

	if strings.TrimSpace(remote.WorkspaceID) == "" {
		return nil, errors.New("daemon workspace ID is required")
	}

	return newBackendServer(input, output, options, &remoteBackend{options: remote}), nil
}

func (*remoteBackend) defaultRuntime() string { return "" }

func (b *remoteBackend) prepare(ctx context.Context, arguments launchArguments, runtimeName string) (preparation, error) {
	options, err := arguments.runtimeOptions()
	if err != nil {
		return preparation{}, err
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, 5*time.Second)
	defer cancelDial()

	connection, err := client.Dial(dialCtx, b.options.Dial...)
	if err != nil {
		return preparation{}, fmt.Errorf("connect to daemon: %w", err)
	}

	b.connection = connection

	capabilities, err := connection.Debug().Capabilities(dialCtx)
	if err != nil {
		return preparation{}, fmt.Errorf("discover daemon debugging capability: %w", err)
	}

	if !capabilities.SupportsBreakpoints {
		return preparation{}, fmt.Errorf("%w: daemon debugger does not support breakpoints", client.ErrUnsupportedOperation)
	}

	registration, err := connection.Workspaces().Get(dialCtx, b.options.WorkspaceID)
	if err != nil {
		return preparation{}, fmt.Errorf("resolve daemon workspace: %w", err)
	}

	if registration.ID != b.options.WorkspaceID || !filepath.IsAbs(registration.Root) {
		return preparation{}, errors.New("daemon returned an invalid workspace registration")
	}

	paths, err := remoteLaunchPaths(arguments, registration.Root)
	if err != nil {
		return preparation{}, err
	}

	result := preparation{owned: ownedSession{root: paths.root, program: paths.program, workspace: workspace.ID(registration.ID)}}

	acquired, err := connection.Debug().Acquire(ctx, client.AcquireDebugRequest{
		WorkspaceID: registration.ID, RelativePath: paths.relativePath, RuntimeName: runtimeName,
		Parameters: arguments.Parameters, Options: client.ExecutionOptions{
			WorkingDirectory: options.WorkingDirectory, OutputContentType: options.OutputContentType,
		},
	})
	if err != nil {
		return result, err
	}

	b.session = acquired
	info := acquired.Info()
	result.owned.debug = debug.SessionID(info.ID)
	result.owned.session = exec.SessionID(info.ExecutionSessionID)
	result.owned.runtimeName = info.RuntimeName
	result.owned.workingDirectory = info.Options.WorkingDirectory

	program, err := source.URI(info.Source.URI).Path()

	expectedProgram := filepath.Join(paths.root, filepath.FromSlash(paths.relativePath))
	if err != nil || filepath.Clean(program) != expectedProgram {
		return result, errors.New("daemon returned an unexpected compiled source path")
	}

	identity, err := newSourceIdentity(program, paths.root)
	if err != nil {
		// Acquisition owns the saved snapshot even if the file disappeared
		// after compilation. Filesystem identity is used only for DAP aliases.
		identity = sourceIdentity{path: program, canonical: program}
	}

	result.owned.programIdentity = identity
	result.owned.program = program
	result.text = string(info.Text)
	result.watch = watchRemoteDebug(acquired, result.owned.debug, result.owned.session)

	return result, nil
}

func remoteLaunchPaths(arguments launchArguments, root string) (launchPaths, error) {
	root = filepath.Clean(root)
	launchRoot := root

	if arguments.cwdSupplied || arguments.CWD != "" {
		if strings.TrimSpace(arguments.CWD) == "" {
			return launchPaths{}, errors.New("launch cwd must agree with the registered workspace root")
		}

		cwd, err := filepath.Abs(arguments.CWD)
		if err != nil {
			return launchPaths{}, fmt.Errorf("resolve launch cwd: %w", err)
		}

		if cwd != root {
			requested, requestedErr := os.Stat(cwd)

			registered, registeredErr := os.Stat(root)
			if requestedErr != nil || registeredErr != nil || !os.SameFile(requested, registered) {
				return launchPaths{}, errors.New("launch cwd must agree with the registered workspace root")
			}
		}

		launchRoot = cwd
	}

	program := strings.TrimSpace(arguments.Program)
	if program == "" {
		return launchPaths{}, errors.New("launch program is required")
	}

	if !filepath.IsAbs(program) {
		program = filepath.Join(root, program)
	}

	program = filepath.Clean(program)

	relative, contained := remoteRelativePath(root, program)
	if !contained && launchRoot != root {
		relative, contained = remoteRelativePath(launchRoot, program)
	}

	if !contained {
		return launchPaths{}, errors.New("launch program must be contained within the registered workspace")
	}

	return launchPaths{root: root, program: program, relativePath: filepath.ToSlash(relative)}, nil
}

func remoteRelativePath(root, program string) (string, bool) {
	relative, err := filepath.Rel(root, program)
	contained := err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))

	return relative, contained
}

func watchRemoteDebug(session *client.DebugSession, id debug.SessionID, parent exec.SessionID) debug.Subscription {
	events := make(chan debug.Event)
	failures := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		defer close(events)
		defer close(failures)

		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-session.Events():
				if !ok {
					if err := session.Err(); err != nil {
						failures <- err
					}

					return
				}

				select {
				case <-ctx.Done():
					return
				case events <- projectRemoteDebugEvent(event, id, parent):
				}
			}
		}
	}()

	return debug.Subscription{Events: events, Errors: failures, Cancel: cancel}
}

func projectRemoteDebugEvent(event client.DebugEvent, id debug.SessionID, parent exec.SessionID) debug.Event {
	states := [...]debug.State{
		0, debug.StateCreated, debug.StateRunning, debug.StateStopped, debug.StateCompleted, debug.StateFailed, debug.StateTerminated,
	}

	kinds := [...]debug.EventKind{
		0, debug.EventCreated, debug.EventRunning, debug.EventStopped, debug.EventCompleted, debug.EventFailed, debug.EventTerminated,
	}

	snapshot := debug.SessionSnapshot{
		ID: id, ExecutionSession: parent, State: states[event.State], Location: event.Location, Reason: event.Reason,
		HitBreakpointIDs: event.HitBreakpointIDs, Output: event.Output,
	}
	if event.Failure != nil {
		snapshot.Failure = &exec.RuntimeFailure{Message: event.Failure.Message}
	}

	return debug.Event{Session: id, Sequence: event.Sequence, Kind: kinds[event.State], Snapshot: snapshot}
}

func (b *remoteBackend) closeLaunch(ownedSession) error {
	var result error

	if b.session != nil {
		ctx, cancel := context.WithTimeout(context.Background(), debugwire.SettleTimeout+time.Second)
		result = b.session.Close(ctx)
		cancel()
		b.session = nil
	}

	if b.connection != nil {
		result = errors.Join(result, b.connection.Close())
		b.connection = nil
	}

	return result
}

func (*remoteBackend) close() error { return nil }

func (b *remoteBackend) command(ctx context.Context, _ debug.SessionID, command debugCommand) error {
	operation := [...]func(context.Context) error{
		b.session.Start, b.session.Continue, b.session.Pause, b.session.StepIn, b.session.StepOver, b.session.StepOut,
	}

	return mapRemoteDebugError(operation[command](ctx))
}

func (b *remoteBackend) replaceBreakpoints(ctx context.Context, _ debug.SessionID, source string, requests []debugger.BreakpointRequest) ([]debugger.Breakpoint, error) {
	points, err := b.session.ReplaceBreakpoints(ctx, source, requests)

	return points, mapRemoteDebugError(err)
}

func (b *remoteBackend) stopSequence(ctx context.Context, _ debug.SessionID) (uint64, error) {
	stop, err := b.session.StopSequence(ctx)

	return stop, mapRemoteDebugError(err)
}

func (b *remoteBackend) confirmStop(ctx context.Context, id debug.SessionID, stop uint64) error {
	actual, err := b.stopSequence(ctx, id)
	if err != nil {
		return err
	}

	if actual != stop {
		return errInspectionExpired
	}

	return nil
}

func (b *remoteBackend) checkStop(ctx context.Context, _ debug.SessionID, stop uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := b.session.Err(); err != nil {
		return err
	}

	if b.session.LatestSequence() > stop {
		return errInspectionExpired
	}

	return nil
}

func (b *remoteBackend) frames(ctx context.Context, _ debug.SessionID, stop uint64) ([]debugger.Frame, error) {
	value, err := b.session.Frames(ctx, stop)

	return value, mapRemoteDebugError(err)
}

func (b *remoteBackend) scopes(ctx context.Context, _ debug.SessionID, stop uint64, frame int) ([]debug.Scope, error) {
	scopes, err := b.session.Scopes(ctx, stop, frame)
	if err != nil {
		return nil, mapRemoteDebugError(err)
	}

	return []debug.Scope{
		{Kind: debug.ScopeLocals, Name: "Locals", Variables: scopes[0].Variables},
		{Kind: debug.ScopeParameters, Name: "Parameters", Variables: scopes[1].Variables},
	}, nil
}

func (b *remoteBackend) variables(ctx context.Context, _ debug.SessionID, stop uint64, reference debugger.ValueReference, page debugger.VariablePage) ([]debugger.Variable, error) {
	value, err := b.session.Variables(ctx, stop, reference, page)

	return value, mapRemoteDebugError(err)
}

func (b *remoteBackend) evaluate(ctx context.Context, _ debug.SessionID, stop uint64, frame int, expression string) (debugger.Value, error) {
	value, err := b.session.Evaluate(ctx, stop, frame, expression)

	return value, mapRemoteDebugError(err)
}

func mapRemoteDebugError(err error) error {
	switch {
	case errors.Is(err, client.ErrDebugClosed):
		return errors.Join(debug.ErrSessionTerminal, err)
	case errors.Is(err, client.ErrDebugStopChanged):
		return errors.Join(errInspectionExpired, err)
	default:
		return err
	}
}
