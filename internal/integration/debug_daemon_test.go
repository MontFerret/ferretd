package integration_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/MontFerret/api/debugger"

	wirev1 "github.com/MontFerret/wire/gen/ferret/wire/v1"
	wireserver "github.com/MontFerret/wire/server"

	"github.com/MontFerret/ferretd/client"
	ferretdap "github.com/MontFerret/ferretd/internal/dap"
	"github.com/MontFerret/ferretd/internal/runtimes"
)

func TestDaemonDebuggerCancellationAndHostLoss(t *testing.T) {
	entered := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	var started atomic.Bool
	host := newWireFixture(t, 41, wireserver.WithUnaryInterceptors(func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if _, ok := request.(*wirev1.VariablesRequest); ok && started.CompareAndSwap(false, true) {
			entered <- struct{}{}
			<-ctx.Done()
			cancelled <- struct{}{}

			return nil, ctx.Err()
		}

		return next(ctx, request)
	}))
	fixture := newDaemonFixture(t, runtimes.Config{Runtimes: []runtimes.DefinitionConfig{{
		Name: "application", Provider: runtimes.ProviderWire, Endpoint: host.endpoint, Insecure: true,
	}}})
	root := t.TempDir()
	writeSourceFile(t, root, "query.fql", "LET results = [TASK3_APPLICATION_VALUE(), 2]\nRETURN results")

	opened, err := fixture.connection.Workspaces().Open(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	acquired, err := fixture.connection.Debug().Acquire(ctx, client.AcquireDebugRequest{
		WorkspaceID: opened.ID, RelativePath: "query.fql", RuntimeName: "application",
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeContext, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()

		if err := acquired.Close(closeContext); err != nil && !errors.Is(err, client.ErrDebugCleanup) {
			t.Error(err)
		}
	})

	info := acquired.Info()
	if info.Source.WorkspaceID != opened.ID || info.Source.Revision == 0 || info.RuntimeName != "application" {
		t.Fatalf("acquisition = %+v", info)
	}

	// The retained bytes must be independent of the caller's copy.
	info.Text[0] = 0
	if acquired.Info().Text[0] != 'L' {
		t.Fatal("caller mutated retained source")
	}

	created := nextDaemonDebugEvent(ctx, t, acquired)
	if created.Sequence != 1 || created.State != client.DebugCreated {
		t.Fatalf("created = %+v", created)
	}

	if err := acquired.Start(ctx); err != nil {
		t.Fatal(err)
	}

	running := nextDaemonDebugEvent(ctx, t, acquired)

	entry := nextDaemonDebugEvent(ctx, t, acquired)
	if running.State != client.DebugRunning || entry.Reason != debugger.ReasonEntry {
		t.Fatalf("start events = %+v %+v", running, entry)
	}

	if err := acquired.StepOver(ctx); err != nil {
		t.Fatal(err)
	}

	running = nextDaemonDebugEvent(ctx, t, acquired)

	stopped := nextDaemonDebugEvent(ctx, t, acquired)
	if running.State != client.DebugRunning || stopped.State != client.DebugStopped || stopped.Sequence != entry.Sequence+2 {
		t.Fatalf("step events = %+v %+v", running, stopped)
	}

	if _, err := acquired.Frames(ctx, entry.Sequence); !errors.Is(err, client.ErrDebugStopChanged) {
		t.Fatalf("stale stop = %v", err)
	}

	value, err := acquired.Evaluate(ctx, stopped.Sequence, 0, "results")
	if err != nil || value.Reference <= 0 || value.IndexedCount == nil || *value.IndexedCount != 2 {
		t.Fatalf("evaluate = %+v, %v", value, err)
	}

	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()

	result := make(chan error, 1)
	go func() {
		_, err := acquired.Variables(readCtx, stopped.Sequence, value.Reference, debugger.VariablePage{Filter: debugger.VariableFilterIndexed, Count: 1})
		result <- err
	}()
	waitDebuggerFixture(ctx, t, entered)
	cancelRead()

	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled variable page = %v", err)
	}

	waitDebuggerFixture(ctx, t, cancelled)

	page, err := acquired.Variables(ctx, stopped.Sequence, value.Reference, debugger.VariablePage{Filter: debugger.VariableFilterIndexed, Count: 1})
	if err != nil || len(page) != 1 || page[0].Value.Display != "41" {
		t.Fatalf("retry page = %+v, %v", page, err)
	}

	host.closeServer(t)

	failed := nextDaemonDebugEvent(ctx, t, acquired)
	if failed.State != client.DebugFailed || failed.Sequence != stopped.Sequence+1 || failed.Failure == nil {
		t.Fatalf("host loss = %+v", failed)
	}

	waitDebuggerFixture(ctx, t, acquired.Done())

	// A graceful Wire shutdown can settle the logical connection before
	// ferretd's cleanup attempt, so the release outcome may already be clean.
	if err := acquired.Close(ctx); err != nil && !errors.Is(err, client.ErrDebugCleanup) {
		t.Fatalf("lost host cleanup = %v", err)
	}

	if _, err := fixture.connection.Executions().GetSession(ctx, info.ExecutionSessionID); !errors.Is(err, client.ErrSessionNotFound) {
		t.Fatalf("released session = %v", err)
	}

	if _, err := fixture.connection.Workspaces().Get(ctx, opened.ID); err != nil {
		t.Fatalf("borrowed registration = %v", err)
	}
}

func nextDaemonDebugEvent(ctx context.Context, t *testing.T, session *client.DebugSession) client.DebugEvent {
	t.Helper()

	select {
	case event, ok := <-session.Events():
		if !ok {
			t.Fatalf("debug stream ended: %v", session.Err())
		}

		return event
	case <-ctx.Done():
		t.Fatal(ctx.Err())

		return client.DebugEvent{}
	}
}

func waitDebuggerFixture(ctx context.Context, t *testing.T, signal <-chan struct{}) {
	t.Helper()

	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestDAPWireHostLossEventOrder(t *testing.T) {
	for _, mode := range []string{"standalone", "daemon"} {
		t.Run(mode, func(t *testing.T) {
			host := newWireFixture(t, 41)
			config := runtimes.Config{DefaultRuntime: new("application"), Runtimes: []runtimes.DefinitionConfig{{
				Name: "application", Provider: runtimes.ProviderWire, Endpoint: host.endpoint, Insecure: true,
			}}}
			root := t.TempDir()
			program := filepath.Join(root, "query.fql")
			writeSourceFile(t, root, "query.fql", "RETURN TASK3_APPLICATION_VALUE()")

			var adapter *framedDAPClient

			if mode == "standalone" {
				adapter = newFramedDAPClient(t, config)
			} else {
				fixture := newDaemonFixture(t, config)

				registration, err := fixture.connection.Workspaces().Open(t.Context(), root)
				if err != nil {
					t.Fatal(err)
				}

				adapter = newFramedDAPAdapter(t, func(input io.Reader, output io.Writer) (*ferretdap.Server, error) {
					return ferretdap.NewRemote(input, output, ferretdap.Options{}, ferretdap.RemoteOptions{
						WorkspaceID: registration.ID,
						Dial:        []client.Option{client.WithEndpoint(fixture.endpoint), client.WithBearerToken("test-token")},
					})
				})
			}

			adapter.send("initialize", map[string]any{})
			adapter.response("initialize", true)
			adapter.send("launch", map[string]any{"program": program, "cwd": root, "stopOnEntry": true})
			adapter.event("initialized")
			adapter.send("configurationDone", map[string]any{})
			adapter.response("configurationDone", true)
			adapter.response("launch", true)
			adapter.event("stopped")
			host.closeServer(t)

			if output := adapter.event("output"); !strings.Contains(string(output.Body), "lost connection to Wire runtime") {
				t.Fatalf("Wire host loss output = %s", output.Body)
			}

			adapter.event("exited")
			adapter.event("terminated")
			adapter.send("disconnect", map[string]any{})
			adapter.response("disconnect", true)
		})
	}
}

func TestDaemonDebugCloseRetainsCleanupFailure(t *testing.T) {
	var planCloses atomic.Int32
	host := newWireFixture(t, 41, wireserver.WithUnaryInterceptors(func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		response, err := next(ctx, request)
		if _, ok := request.(*wirev1.ClosePlanRequest); ok && err == nil {
			planCloses.Add(1)

			return nil, status.Error(codes.Internal, "injected plan close failure")
		}

		return response, err
	}))
	config := runtimes.Config{Runtimes: []runtimes.DefinitionConfig{{
		Name: "application", Provider: runtimes.ProviderWire, Endpoint: host.endpoint, Insecure: true,
	}}}
	fixture := newDaemonFixture(t, config)
	root := t.TempDir()
	writeSourceFile(t, root, "query.fql", "RETURN TASK3_APPLICATION_VALUE()")

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	registration, err := fixture.connection.Workspaces().Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}

	acquired, err := fixture.connection.Debug().Acquire(ctx, client.AcquireDebugRequest{
		WorkspaceID: registration.ID, RelativePath: "query.fql", RuntimeName: "application",
	})
	if err != nil {
		t.Fatal(err)
	}

	parent := acquired.Info().ExecutionSessionID
	for range 2 {
		if err := acquired.Close(ctx); !errors.Is(err, client.ErrDebugCleanup) || !strings.Contains(err.Error(), "injected plan close failure") {
			t.Fatalf("close = %v", err)
		}
	}

	if count := planCloses.Load(); count != 2 {
		t.Fatalf("expected two one-time Plan close attempts, got %d", count)
	}

	if _, err := fixture.connection.Executions().GetSession(ctx, parent); !errors.Is(err, client.ErrSessionNotFound) {
		t.Fatalf("execution session survived cleanup failure: %v", err)
	}
}
