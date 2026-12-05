package client

import (
	"context"
	"errors"
	"fmt"
	"net"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	daemonv1 "github.com/MontFerret/ferretd/gen/ferretd/daemon/v1"
	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	executionv1 "github.com/MontFerret/ferretd/gen/ferretd/execution/v1"
	workspacev1 "github.com/MontFerret/ferretd/gen/ferretd/workspace/v1"
	"github.com/MontFerret/ferretd/internal/transport"
)

var currentAPIVersion = APIVersion{Major: 1, Minor: 5}

// Client owns a negotiated connection to a local daemon.
type Client struct {
	connection *grpc.ClientConn
	daemon     daemonv1.DaemonServiceClient
	workspaces *WorkspaceClient
	executions *ExecutionClient
	debug      *DebugClient
}

// Dial discovers or selects an endpoint, connects, and negotiates API compatibility.
func Dial(ctx context.Context, options ...Option) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	configuration := dialOptions{}
	for _, option := range options {
		if option == nil {
			continue
		}

		if err := option(&configuration); err != nil {
			return nil, err
		}
	}

	transportEndpoint, err := configuration.resolvedEndpoint()
	if err != nil {
		return nil, err
	}

	grpcOptions := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return transport.Dial(ctx, transportEndpoint)
		}),
	}

	if configuration.bearerToken != "" {
		grpcOptions = append(
			grpcOptions,
			grpc.WithPerRPCCredentials(newBearerCredentials(configuration.bearerToken)),
		)
	}

	connection, err := grpc.NewClient("passthrough:///ferretd", grpcOptions...)
	if err != nil {
		return nil, fmt.Errorf("create daemon client: %w", err)
	}

	result := &Client{
		connection: connection,
		daemon:     daemonv1.NewDaemonServiceClient(connection),
	}
	result.workspaces = &WorkspaceClient{
		client: workspacev1.NewWorkspaceServiceClient(connection),
	}
	result.executions = &ExecutionClient{
		client: executionv1.NewExecutionServiceClient(connection),
	}

	info, err := result.Info(ctx)
	if err != nil {
		_ = result.Close()

		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.Join(ErrDaemonUnavailable, err)
		}

		return nil, err
	}

	result.executions.serverAPI = info.APIVersion
	result.debug = &DebugClient{rpc: debugv1.NewDebugServiceClient(connection), serverAPI: info.APIVersion}

	return result, nil
}

// Info returns daemon identity and version information.
func (c *Client) Info(ctx context.Context) (ServerInfo, error) {
	response, err := c.daemon.GetInfo(ctx, &daemonv1.GetInfoRequest{
		ClientApi: toProtoAPIVersion(currentAPIVersion),
	})
	if err != nil {
		return ServerInfo{}, mapError(ctx, err)
	}

	if response == nil || response.ServerInfo == nil || response.ServerInfo.ApiVersion == nil {
		return ServerInfo{}, errIncompleteServerInfo
	}

	return ServerInfo{
		Version:    response.ServerInfo.Version,
		InstanceID: response.ServerInfo.InstanceId,
		APIVersion: fromProtoAPIVersion(response.ServerInfo.ApiVersion),
	}, nil
}

// Shutdown requests an idempotent graceful daemon shutdown.
func (c *Client) Shutdown(ctx context.Context) error {
	_, err := c.daemon.Shutdown(ctx, &daemonv1.ShutdownRequest{})

	return mapError(ctx, err)
}

// Workspaces returns the workspace operations for this connection.
func (c *Client) Workspaces() *WorkspaceClient {
	return c.workspaces
}

// Executions returns the Session and Execution operations for this connection.
func (c *Client) Executions() *ExecutionClient {
	return c.executions
}

// Debug returns debugger operations for this connection.
func (c *Client) Debug() *DebugClient { return c.debug }

// Close releases the client connection without changing daemon state.
func (c *Client) Close() error {
	return c.connection.Close()
}
