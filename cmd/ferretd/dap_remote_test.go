package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/grpc"

	"github.com/MontFerret/ferret/v2"
	ferruntime "github.com/MontFerret/ferret/v2/pkg/runtime"
	"github.com/MontFerret/ferret/v2/uapi"
	wirev1 "github.com/MontFerret/wire/gen/ferret/wire/v1"
	wireserver "github.com/MontFerret/wire/server"

	"github.com/MontFerret/ferretd/client"
	"github.com/MontFerret/ferretd/internal/daemon"
	"github.com/MontFerret/ferretd/internal/runtimes"
	"github.com/MontFerret/ferretd/internal/transport"
)

const testDAPBearerEnvironment = "FERRETD_TEST_DAP_TOKEN"

type dapTestDaemon struct {
	connection *client.Client
	endpoint   string
	tcp        bool
}

func startDAPTestDaemon(t *testing.T, config runtimes.Config, tcp bool) *dapTestDaemon {
	t.Helper()

	var endpointValue string
	var token string

	if tcp {
		endpointValue = "tcp://127.0.0.1:0"
		token = "ferretd-debug-process-test"
		t.Setenv(testDAPBearerEnvironment, token)
	} else {
		endpointValue = testClientEndpoint(t).String()
	}

	endpoint, err := transport.ParseEndpoint(endpointValue)
	if err != nil {
		t.Fatal(err)
	}

	writer := newReadyDiagnosticWriter()
	logger := zerolog.New(writer)

	server, err := daemon.New(daemon.Options{
		Endpoint: endpoint, BearerToken: token, RuntimeConfig: config, Logger: &logger,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		stopCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()

		if err := server.Stop(stopCtx); err != nil {
			t.Error(err)
		}

		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-stopCtx.Done():
			t.Error("daemon did not stop")
		}
	})

	var record struct {
		Endpoint string `json:"endpoint"`
	}

	select {
	case raw := <-writer.records:
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not become ready")
	}

	parsed, err := client.ParseEndpoint(record.Endpoint)
	if err != nil {
		t.Fatal(err)
	}

	dialOptions := []client.Option{client.WithEndpoint(parsed)}

	if tcp {
		dialOptions = append(dialOptions, client.WithBearerToken(token))
	}

	dial, stopDial := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopDial()

	connection, err := client.Dial(dial, dialOptions...)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = connection.Close() })

	return &dapTestDaemon{connection: connection, endpoint: record.Endpoint, tcp: tcp}
}

func (d *dapTestDaemon) register(t *testing.T, root string) client.Workspace {
	t.Helper()

	registration, err := d.connection.Workspaces().Open(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := d.connection.Workspaces().Close(ctx, registration.ID); err != nil {
			t.Error(err)
		}
	})

	return registration
}

func (d *dapTestDaemon) adapter(t *testing.T, binary, workspace string) *dapProcessClient {
	t.Helper()

	args := []string{"--endpoint", d.endpoint, "--workspace-id", workspace}
	if d.tcp {
		args = append(args, "--auth-token-env", testDAPBearerEnvironment)
	}

	return newDAPProcessClient(t, binary, args...)
}

func TestRemoteDAPProcessNative(t *testing.T) {
	binary := buildDAPProcess(t)
	fixture := startDAPTestDaemon(t, runtimes.Config{}, false)
	root := t.TempDir()
	writeRemoteDAPQuery(t, root, "LET n = 12\nLET items = [n, n + 1]\nRETURN items")
	registration := fixture.register(t, root)
	adapter := fixture.adapter(t, binary, registration.ID)

	launchRemoteDAP(t, adapter, "local")
	checkRemoteDAPValue(t, adapter, "n", "12")
	adapter.send("setBreakpoints", map[string]any{
		"source": map[string]string{"path": "query.fql"}, "breakpoints": []int{},
	})

	if reply := adapter.response("setBreakpoints"); !strings.Contains(string(reply.Body), `"breakpoints":[]`) {
		t.Fatalf("live breakpoint clear = %s", reply.Body)
	}

	adapter.send("next", map[string]int{"threadId": 1})
	adapter.response("next")
	adapter.event("stopped")
	adapter.send("continue", map[string]int{"threadId": 1})
	adapter.response("continue")

	if value := adapter.event("output"); !strings.Contains(string(value.Body), "[12,13]") {
		t.Fatalf("native result = %s", value.Body)
	}

	adapter.event("exited")
	adapter.event("terminated")
	adapter.disconnect()
}

func TestRemoteDAPProcessWireIsolation(t *testing.T) {
	binary := buildDAPProcess(t)
	compileEntered := make(chan struct{}, 1)
	releaseCompile := make(chan struct{})
	rolledBack := make(chan struct{}, 1)
	endpoint := startRemoteDAPWireHost(t, compileEntered, releaseCompile, rolledBack)
	config := runtimes.Config{
		DefaultRuntime: new("application"),
		Runtimes: []runtimes.DefinitionConfig{{
			Name: "application", Provider: runtimes.ProviderWire, Endpoint: endpoint, Insecure: true,
		}},
	}
	fixture := startDAPTestDaemon(t, config, true)
	root := t.TempDir()
	writeRemoteDAPQuery(t, root, "LET n = DEBUG_APPLICATION_VALUE()\nLET items = [n, n + 1]\nRETURN items")

	if err := os.WriteFile(filepath.Join(root, "blocked.fql"), []byte("RETURN DEBUG_APPLICATION_VALUE()"), 0o600); err != nil {
		t.Fatal(err)
	}

	registration := fixture.register(t, root)

	t.Run("abrupt disconnect", func(t *testing.T) {
		first := fixture.adapter(t, binary, registration.ID)
		second := fixture.adapter(t, binary, registration.ID)
		launchRemoteDAP(t, first, "application")
		launchRemoteDAP(t, second, "application")
		checkRemoteDAPValue(t, first, "n", "41")

		if err := first.command.Process.Kill(); err != nil {
			t.Fatal(err)
		}

		_ = first.command.Wait()
		first.waited = true
		verifyDAPExecutionReleased(t, fixture.connection, first.stderr.String())

		checkRemoteDAPValue(t, second, "n", "41")
		second.send("next", map[string]int{"threadId": 1})
		second.response("next")
		second.event("stopped")
		second.send("evaluate", map[string]any{"expression": "items", "context": "watch", "frameId": remoteDAPFrame(t, second)})

		var value struct {
			VariablesReference int `json:"variablesReference"`
		}
		if err := json.Unmarshal(second.response("evaluate").Body, &value); err != nil || value.VariablesReference == 0 {
			t.Fatalf("Wire collection: %+v, %v", value, err)
		}

		second.send("variables", map[string]any{"variablesReference": value.VariablesReference, "filter": "indexed", "start": 1, "count": 1})

		if page := second.response("variables"); !strings.Contains(string(page.Body), `"value":"42"`) || strings.Contains(string(page.Body), `"value":"41"`) {
			t.Fatalf("Wire page = %s", page.Body)
		}

		second.send("continue", map[string]int{"threadId": 1})
		second.response("continue")

		if output := second.event("output"); !strings.Contains(string(output.Body), "[41,42]") {
			t.Fatalf("Wire result = %s", output.Body)
		}

		second.event("exited")
		second.event("terminated")
		second.disconnect()
		verifyDAPExecutionReleased(t, fixture.connection, second.stderr.String())
	})

	t.Run("cancelled acquisition", func(t *testing.T) {
		adapter := fixture.adapter(t, binary, registration.ID)
		peer := fixture.adapter(t, binary, registration.ID)
		launchRemoteDAP(t, peer, "application")
		adapter.send("initialize", map[string]any{})
		adapter.response("initialize")
		adapter.send("launch", map[string]any{"program": "blocked.fql"})
		waitDAPSignal(t, compileEntered)
		adapter.send("cancel", map[string]int{"requestId": adapter.sequence})

		if reply := adapter.read(); reply.Command != "launch" || reply.Success {
			t.Fatalf("cancelled launch response = %+v", reply)
		}

		adapter.response("cancel")
		close(releaseCompile)
		waitDAPSignal(t, rolledBack)
		adapter.disconnect()
		checkRemoteDAPValue(t, peer, "n", "41")
		peer.disconnect()
		verifyDAPExecutionReleased(t, fixture.connection, peer.stderr.String())
	})

	session, err := fixture.connection.Executions().CreateSession(t.Context(), client.CreateSessionRequest{WorkspaceID: registration.ID, RelativePath: "query.fql"})
	if err != nil || session.RuntimeName != "application" {
		t.Fatalf("reuse registration and Wire host = %+v, %v", session, err)
	}

	if err := fixture.connection.Executions().CloseSession(t.Context(), session.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteDAPProcessWorkspaceClose(t *testing.T) {
	binary := buildDAPProcess(t)
	fixture := startDAPTestDaemon(t, runtimes.Config{}, false)
	root := t.TempDir()
	writeRemoteDAPQuery(t, root, "LET n = 12\nLET items = [n, n + 1]\nRETURN items")
	registration := fixture.register(t, root)
	other := fixture.register(t, t.TempDir())
	adapter := fixture.adapter(t, binary, registration.ID)
	launchRemoteDAP(t, adapter, "local")

	if err := fixture.connection.Workspaces().Close(t.Context(), registration.ID); err != nil {
		t.Fatal(err)
	}

	adapter.event("terminated")
	adapter.disconnect()
	verifyDAPExecutionReleased(t, fixture.connection, adapter.stderr.String())

	if _, err := fixture.connection.Workspaces().Get(t.Context(), other.ID); err != nil {
		t.Fatalf("unrelated registration: %v", err)
	}
}

func startRemoteDAPWireHost(t *testing.T, entered chan<- struct{}, release <-chan struct{}, rolledBack chan<- struct{}) string {
	t.Helper()

	host, err := uapi.New(runtimes.NativeVersion, ferret.WithFunctionsRegistrar(func(ns ferruntime.Namespace) {
		ns.Function().A0().Add("DEBUG_APPLICATION_VALUE", func(context.Context) (ferruntime.Value, error) {
			return ferruntime.NewInt(41), nil
		})
	}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = host.Close() })

	var blockedPlan atomic.Pointer[string]

	server, err := wireserver.New(host, wireserver.WithUnaryInterceptors(func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if compile, ok := request.(*wirev1.CompileRequest); ok && strings.HasSuffix(compile.GetSource().GetName(), "blocked.fql") {
			entered <- struct{}{}
			// Wire deliberately waits for a late allocation receipt so it can
			// release that exact Plan after caller cancellation.
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}

			response, err := next(ctx, request)
			if compiled, ok := response.(*wirev1.CompileResponse); ok {
				blockedPlan.Store(new(compiled.GetPlan().GetId().GetValue()))
			}

			return response, err
		}

		response, err := next(ctx, request)
		if closePlan, ok := request.(*wirev1.ReleasePlanRequest); ok {
			if blocked := blockedPlan.Load(); blocked != nil && closePlan.GetPlanId().GetValue() == *blocked && err == nil {
				rolledBack <- struct{}{}
			}
		}

		return response, err
	}))
	if err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- server.Serve(t.Context(), listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := server.Shutdown(ctx); err != nil {
			t.Error(err)
		}

		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			t.Error("Wire host did not stop")
		}
	})

	return "tcp://" + listener.Addr().String()
}

func writeRemoteDAPQuery(t *testing.T, root, query string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(root, "query.fql"), []byte(query), 0o600); err != nil {
		t.Fatal(err)
	}
}

func launchRemoteDAP(t *testing.T, adapter *dapProcessClient, runtimeName string) {
	t.Helper()

	adapter.send("initialize", map[string]bool{"supportsVariablePaging": true})
	adapter.response("initialize")
	adapter.send("launch", map[string]any{"program": "query.fql"})
	adapter.event("initialized")
	adapter.send("setBreakpoints", map[string]any{
		"source": map[string]string{"path": "query.fql"}, "breakpoints": []map[string]int{{"line": 2}},
	})

	if reply := adapter.response("setBreakpoints"); !strings.Contains(string(reply.Body), `"verified":true`) {
		t.Fatalf("breakpoint = %s", reply.Body)
	}

	adapter.send("configurationDone", map[string]any{})
	adapter.response("configurationDone")

	if reply := adapter.response("launch"); !strings.Contains(string(reply.Body), `"runtimeName":"`+runtimeName+`"`) {
		t.Fatalf("launch = %s", reply.Body)
	}

	if event := adapter.event("stopped"); !strings.Contains(string(event.Body), `"reason":"breakpoint"`) {
		t.Fatalf("stop = %s", event.Body)
	}
}

func remoteDAPFrame(t *testing.T, adapter *dapProcessClient) int {
	t.Helper()

	adapter.send("stackTrace", map[string]int{"threadId": 1})

	var body struct {
		StackFrames []struct{ ID int } `json:"stackFrames"`
	}
	if err := json.Unmarshal(adapter.response("stackTrace").Body, &body); err != nil || len(body.StackFrames) == 0 {
		t.Fatalf("stack = %+v, %v", body, err)
	}

	return body.StackFrames[0].ID
}

func checkRemoteDAPValue(t *testing.T, adapter *dapProcessClient, expression, expected string) {
	t.Helper()

	adapter.send("evaluate", map[string]any{"frameId": remoteDAPFrame(t, adapter), "expression": expression, "context": "watch"})

	if reply := adapter.response("evaluate"); !strings.Contains(string(reply.Body), `"result":"`+expected+`"`) {
		t.Fatalf("evaluation = %s", reply.Body)
	}
}

func verifyDAPExecutionReleased(t *testing.T, connection *client.Client, diagnostics string) {
	t.Helper()

	var id client.SessionID
	for _, line := range strings.Split(diagnostics, "\n") {
		var record struct {
			ID client.SessionID `json:"execution_session_id"`
		}

		if json.Unmarshal([]byte(line), &record) == nil && record.ID != "" {
			id = record.ID

			break
		}
	}

	if id == "" {
		t.Fatalf("missing execution session ID: %s", diagnostics)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		_, err := connection.Executions().GetSession(ctx, id)
		if errors.Is(err, client.ErrSessionNotFound) {
			return
		}

		if err != nil {
			t.Fatalf("get execution session: %v", err)
		}

		select {
		case <-ctx.Done():
			t.Fatalf("execution session %s remained registered", id)
		case <-ticker.C:
		}
	}
}

func waitDAPSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runtime fixture")
	}
}
