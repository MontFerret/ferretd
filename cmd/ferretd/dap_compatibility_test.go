package main

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"

	daemonv1 "github.com/MontFerret/ferretd/gen/ferretd/daemon/v1"
)

type api14DAPDaemon struct {
	daemonv1.UnimplementedDaemonServiceServer
}

func (api14DAPDaemon) GetInfo(context.Context, *daemonv1.GetInfoRequest) (*daemonv1.GetInfoResponse, error) {
	return &daemonv1.GetInfoResponse{ServerInfo: &daemonv1.ServerInfo{
		Version: "api-1.4", InstanceId: "older-daemon", ApiVersion: &daemonv1.ApiVersion{Major: 1, Minor: 4},
	}}, nil
}

func TestRemoteDAPProcessRejectsOlderDaemonBeforeAcquisition(t *testing.T) {
	binary := buildDAPProcess(t)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var unexpected atomic.Int32

	unknown := func(any, grpc.ServerStream) error {
		unexpected.Add(1)

		return nil
	}
	server := grpc.NewServer(grpc.UnknownServiceHandler(unknown))
	daemonv1.RegisterDaemonServiceServer(server, api14DAPDaemon{})

	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()

		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	t.Setenv(testDAPBearerEnvironment, "compatibility-test")
	adapter := newDAPProcessClient(t, binary, "--endpoint", "tcp://"+listener.Addr().String(),
		"--workspace-id", "registered", "--auth-token-env", testDAPBearerEnvironment)
	adapter.send("initialize", map[string]any{})
	adapter.response("initialize")
	adapter.send("launch", map[string]any{"program": "query.fql"})

	reply := adapter.read()
	if reply.Type != "response" || reply.Command != "launch" || reply.Success || !strings.Contains(string(reply.Body), "daemon API 1.5") {
		t.Fatalf("old daemon launch = %+v %s", reply, reply.Body)
	}

	adapter.disconnect()

	if unexpected.Load() != 0 {
		t.Fatalf("sent %d calls after incompatible debugger negotiation", unexpected.Load())
	}
}
