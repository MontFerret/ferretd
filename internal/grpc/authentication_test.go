package grpc

import (
	"context"
	"net"
	"testing"
	"time"

	grpcgo "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	daemonv1 "github.com/MontFerret/ferretd/gen/ferretd/daemon/v1"
	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	"github.com/MontFerret/ferretd/internal/workspace"
)

func TestBearerAuthenticationProtectsUnaryAndStreamingRPCs(t *testing.T) {
	listener := bufconn.Listen(1024 * 1024)
	workspaces := workspace.New()

	executions := mustNewExecutionManager(t, workspaces)

	server, err := New(
		workspaces,
		executions,
		mustNewDebugManager(t, executions),
		mustNewRuntimeCatalog(t),
		"dev",
		"instance",
		func() {},
		Options{BearerToken: "correct-token"},
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	server.SetServing()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(listener)
	}()

	connection, err := grpcgo.NewClient(
		"passthrough:///bufnet",
		grpcgo.WithTransportCredentials(insecure.NewCredentials()),
		grpcgo.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	t.Cleanup(func() { _ = connection.Close() })

	client := healthv1.NewHealthClient(connection)
	debugClient := debugv1.NewDebugServiceClient(connection)
	for _, authorization := range []string{"", "Bearer wrong-token"} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)

		if authorization != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, authorizationMetadataKey, authorization)
		}

		_, checkErr := client.Check(ctx, &healthv1.HealthCheckRequest{})
		if status.Code(checkErr) != codes.Unauthenticated {
			t.Fatalf("Check authorization %q error = %v, want Unauthenticated", authorization, checkErr)
		}

		_, discoveryErr := daemonv1.NewDaemonServiceClient(connection).ListRuntimes(ctx, &daemonv1.ListRuntimesRequest{})
		if status.Code(discoveryErr) != codes.Unauthenticated {
			t.Fatalf("unauthenticated discovery = %v", discoveryErr)
		}

		watch, watchErr := client.Watch(ctx, &healthv1.HealthCheckRequest{})
		if watchErr == nil {
			_, watchErr = watch.Recv()
		}

		if status.Code(watchErr) != codes.Unauthenticated {
			t.Fatalf("Watch authorization %q error = %v, want Unauthenticated", authorization, watchErr)
		}

		if _, err := debugClient.GetCapabilities(ctx, &debugv1.GetCapabilitiesRequest{}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("unauthenticated debug capabilities = %v", err)
		}

		stream, streamErr := debugClient.Control(ctx)
		if streamErr == nil {
			_, streamErr = stream.Recv()
		}

		if status.Code(streamErr) != codes.Unauthenticated {
			t.Fatalf("unauthenticated control = %v", streamErr)
		}

		cancel()
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	t.Cleanup(cancel)
	ctx = metadata.AppendToOutgoingContext(ctx, authorizationMetadataKey, "Bearer correct-token")

	if _, err := daemonv1.NewDaemonServiceClient(connection).ListRuntimes(ctx, &daemonv1.ListRuntimesRequest{}); err != nil {
		t.Fatalf("authenticated discovery: %v", err)
	}

	response, err := client.Check(ctx, &healthv1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("authenticated Check: %v", err)
	}

	if response.Status != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("health status = %v, want SERVING", response.Status)
	}

	watch, err := client.Watch(ctx, &healthv1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("authenticated Watch: %v", err)
	}

	response, err = watch.Recv()
	if err != nil {
		t.Fatalf("authenticated Watch Recv: %v", err)
	}

	if response.Status != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("watched health status = %v, want SERVING", response.Status)
	}

	if caps, err := debugClient.GetCapabilities(ctx, &debugv1.GetCapabilitiesRequest{}); err != nil || !caps.GetSupportsBreakpoints() {
		t.Fatalf("authenticated debug capabilities = %v, %v", caps, err)
	}

	// This authenticated peer never submits an acquisition. Independent debug
	// draining must end the RPC so GracefulStop cannot wait for it indefinitely.
	idleContext := metadata.AppendToOutgoingContext(t.Context(), authorizationMetadataKey, "Bearer correct-token")

	idle, err := debugClient.Control(idleContext)
	if err != nil {
		t.Fatal(err)
	}

	server.DrainDebug()

	if _, err := idle.Recv(); status.Code(err) != codes.Unavailable {
		t.Fatalf("idle debug stream during drain = %v", err)
	}

	cancel()

	stopCtx, cancelStop := context.WithTimeout(context.Background(), time.Second)
	defer cancelStop()

	if err := server.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	if err := <-serveDone; err != nil && !IsStoppedError(err) {
		t.Fatalf("Serve error = %v, want normal stop", err)
	}
}
