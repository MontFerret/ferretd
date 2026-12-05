package dap

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/MontFerret/api"
	"github.com/MontFerret/ferret/v2/uapi"

	"github.com/MontFerret/ferretd/internal/debug"
	"github.com/MontFerret/ferretd/internal/exec"
	"github.com/MontFerret/ferretd/internal/runtimes"
	"github.com/MontFerret/ferretd/internal/workspace"
)

// New creates a single-session DAP server over non-nil input and output using
// the supplied options. It returns an error when either stream is nil or its
// owned service graph cannot be constructed. Run may close interruptible streams
// when ending the adapter to unblock ingress or an in-flight framed write.
func New(input io.Reader, output io.Writer, options Options) (*Server, error) {
	return bootstrap(input, output, options, func() (api.Runtime, error) { return uapi.New(runtimes.NativeVersion) })
}

func bootstrap(input io.Reader, output io.Writer, options Options, createRuntime runtimes.Factory) (*Server, error) {
	if input == nil {
		return nil, errNilInput
	}

	if output == nil {
		return nil, errNilOutput
	}

	catalog, err := runtimes.NewCatalog(options.RuntimeConfig)
	if err != nil {
		return nil, err
	}

	options = options.normalized()

	runtime, err := createRuntime()
	if err != nil {
		if runtime != nil {
			err = errors.Join(err, runtime.Close())
		}

		return nil, fmt.Errorf("create runtime: %w", err)
	}

	return newServer(input, output, options, runtime, catalog)
}

// newServer consumes runtime ownership, including on construction failure.
func newServer(input io.Reader, output io.Writer, options Options, runtime api.Runtime, catalog *runtimes.Catalog) (*Server, error) {
	owner, err := runtimes.NewOwner(catalog, runtime)
	if err != nil {
		if runtime != nil {
			err = errors.Join(err, runtime.Close())
		}

		return nil, err
	}

	workspaces := workspace.New()

	executions, err := exec.New(workspaces, owner)
	if err != nil {
		cleanupErr := errors.Join(workspaces.Clear(context.Background()), owner.Close(context.Background()))

		return nil, errors.Join(fmt.Errorf("create execution manager: %w", err), cleanupErr)
	}

	debugs, err := debug.New(executions)
	if err != nil {
		ctx := context.Background()
		cleanupErr := errors.Join(executions.Close(ctx), workspaces.Clear(ctx), owner.Close(ctx))

		return nil, errors.Join(fmt.Errorf("create debug manager: %w", err), cleanupErr)
	}

	backend := &localBackend{workspaces: workspaces, executions: executions, debugs: debugs, owner: owner, catalog: catalog}

	return newBackendServer(input, output, options, backend), nil
}

func newBackendServer(input io.Reader, output io.Writer, options Options, backend debugBackend) *Server {
	options = options.normalized()
	readerClose, _ := input.(io.Closer)
	writerClose, _ := output.(io.Closer)

	return &Server{
		queuedLaunches:  make(map[*launchAttempt]struct{}),
		queuedVariables: make(map[int]bool),
		wake:            make(chan struct{}, 1),
		reader:          bufio.NewReader(input),
		readerClose:     readerClose,
		writer:          output,
		writerClose:     writerClose,
		backend:         backend,
		logger:          options.Logger.With().Str("component", "dap").Logger(),
		handles:         newHandleTable(),
		breakpoints:     newBreakpointIDs(),
		client: clientOptions{
			pathFormat:      pathFormatPath,
			linesStartAt1:   true,
			columnsStartAt1: true,
		},
	}
}
