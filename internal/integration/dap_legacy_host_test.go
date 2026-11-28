package integration_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/MontFerret/ferretd/internal/runtimes"
	wirev1 "github.com/MontFerret/wire/gen/ferret/wire/v1"
	wireserver "github.com/MontFerret/wire/server"
)

// An alpha.5 host accepts the request and allocates a connection, but replies
// with revision v1. Exercise the actual client's rollback through DAP launch.
type legacyHandshakeStream struct{ grpc.ServerStream }

func (s legacyHandshakeStream) SendMsg(msg any) error {
	if reply, ok := msg.(*wirev1.ConnectResponse); ok {
		legacy := proto.CloneOf(reply)
		legacy.Protocol.Version = "v1"

		return s.ServerStream.SendMsg(legacy)
	}

	return s.ServerStream.SendMsg(msg)
}

func TestDAPRejectsLegacyWireHost(t *testing.T) {
	ended := make(chan struct{})
	var closes, compiles atomic.Int32
	host := newWireFixture(t, 0, wireserver.WithStreamInterceptors(func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "/Connect") {
			defer close(ended)

			return next(srv, legacyHandshakeStream{stream})
		}

		return next(srv, stream)
	}), wireserver.WithUnaryInterceptors(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		switch req.(type) {
		case *wirev1.CloseConnectionRequest:
			closes.Add(1)
		case *wirev1.CompileRequest, *wirev1.CompileDebugRequest:
			compiles.Add(1)
		}

		return next(ctx, req)
	}))
	f := newFramedDAPClient(t, runtimes.Config{Runtimes: []runtimes.DefinitionConfig{{Name: "old", Provider: runtimes.ProviderWire, Endpoint: host.endpoint, Insecure: true}}})
	root := t.TempDir()
	writeSourceFile(t, root, "main.fql", "RETURN 42")
	f.send("initialize", map[string]any{})
	f.response("initialize", true)
	f.send("launch", map[string]any{"program": "main.fql", "cwd": root, "runtimeName": "old"})
	f.response("launch", false)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("legacy connection remained open")
	}

	if closes.Load() != 1 || compiles.Load() != 0 {
		t.Fatalf("cleanup calls %d, compile calls %d", closes.Load(), compiles.Load())
	}

	f.disconnect()
}
