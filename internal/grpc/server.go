// Package grpc adapts daemon services to the gRPC protocol.
package grpc

import (
	"context"
	"net"

	grpcgo "google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"

	daemonv1 "github.com/MontFerret/ferretd/gen/ferretd/daemon/v1"
	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	executionv1 "github.com/MontFerret/ferretd/gen/ferretd/execution/v1"
	workspacev1 "github.com/MontFerret/ferretd/gen/ferretd/workspace/v1"
	"github.com/MontFerret/ferretd/internal/debug"
	"github.com/MontFerret/ferretd/internal/exec"
	"github.com/MontFerret/ferretd/internal/runtimes"
	"github.com/MontFerret/ferretd/internal/workspace"
)

type (
	// Options configures the gRPC transport adapter.
	Options struct {
		BearerToken string
	}

	// Server owns the gRPC transport adapter and its health state.
	Server struct {
		server *grpcgo.Server
		health *health.Server
		debug  *debugService
	}
)

// New constructs the daemon's gRPC adapter over the supplied domain services.
// It returns an error when a required service, catalog, or shutdown callback is nil.
func New(
	workspaces *workspace.Manager,
	executions *exec.Manager,
	debugs *debug.Manager,
	catalog *runtimes.Catalog,
	version string,
	instanceID string,
	shutdown func(),
	options Options,
) (*Server, error) {
	workspaceAdapter, err := newWorkspaceService(workspaces)
	if err != nil {
		return nil, err
	}

	executionAdapter, err := newExecutionService(executions)
	if err != nil {
		return nil, err
	}

	debugAdapter, err := newDebugService(executions, debugs)
	if err != nil {
		return nil, err
	}

	daemonAdapter, err := newDaemonService(version, instanceID, shutdown, catalog)
	if err != nil {
		return nil, err
	}

	serverOptions := make([]grpcgo.ServerOption, 0, 2)

	if options.BearerToken != "" {
		authentication := newBearerAuthentication(options.BearerToken)
		serverOptions = append(
			serverOptions,
			grpcgo.UnaryInterceptor(authentication.interceptUnary),
			grpcgo.StreamInterceptor(authentication.interceptStream),
		)
	}

	server := grpcgo.NewServer(serverOptions...)
	healthServer := health.NewServer()

	daemonv1.RegisterDaemonServiceServer(server, daemonAdapter)
	workspacev1.RegisterWorkspaceServiceServer(server, workspaceAdapter)
	executionv1.RegisterExecutionServiceServer(server, executionAdapter)
	debugv1.RegisterDebugServiceServer(server, debugAdapter)
	healthv1.RegisterHealthServer(server, healthServer)

	result := &Server{
		server: server,
		health: healthServer,
		debug:  debugAdapter,
	}
	result.SetNotServing()

	return result, nil
}

// Serve accepts gRPC traffic until the server is stopped or the listener fails.
func (s *Server) Serve(listener net.Listener) error {
	return s.server.Serve(listener)
}

// SetServing marks the daemon and all registered services healthy.
func (s *Server) SetServing() {
	s.setHealth(healthv1.HealthCheckResponse_SERVING)
}

// SetNotServing marks the daemon and all registered services unavailable.
func (s *Server) SetNotServing() {
	s.setHealth(healthv1.HealthCheckResponse_NOT_SERVING)
}

// DrainDebug stops admitting debugger streams and interrupts pending operations.
func (s *Server) DrainDebug() {
	s.debug.drain()
}

// Stop gracefully drains active RPCs until the context expires.
func (s *Server) Stop(ctx context.Context) error {
	s.DrainDebug()
	done := make(chan struct{})
	go func() {
		s.server.GracefulStop()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.server.Stop()
		<-done

		return ctx.Err()
	}
}

func (s *Server) setHealth(value healthv1.HealthCheckResponse_ServingStatus) {
	s.health.SetServingStatus("", value)
	s.health.SetServingStatus(daemonv1.DaemonService_ServiceDesc.ServiceName, value)
	s.health.SetServingStatus(workspacev1.WorkspaceService_ServiceDesc.ServiceName, value)
	s.health.SetServingStatus(debugv1.DebugService_ServiceDesc.ServiceName, value)
	s.health.SetServingStatus(executionv1.ExecutionService_ServiceDesc.ServiceName, value)
}
