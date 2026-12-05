package grpc

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	grpcgo "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/MontFerret/api"
	"github.com/MontFerret/api/debugger"

	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	workspacev1 "github.com/MontFerret/ferretd/gen/ferretd/workspace/v1"
	"github.com/MontFerret/ferretd/internal/debugwire"
	"github.com/MontFerret/ferretd/internal/exec"
	"github.com/MontFerret/ferretd/internal/workspace"
)

type (
	withheldDebugAck struct {
		grpcgo.ServerStream
		published chan<- *debugv1.Acquisition
	}

	debugCloseRuntime struct {
		unusedRuntime
		planCloses atomic.Int32
		dapCloses  atomic.Int32
	}

	debugClosePlan struct {
		api.Plan
		runtime *debugCloseRuntime
	}

	debugCloseSession struct {
		debugger.Session
		closes *atomic.Int32
	}
)

func TestLostDebugAcknowledgmentClosesOnlyItsResources(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "query.fql"), []byte("RETURN 1"), 0o600); err != nil {
		t.Fatal(err)
	}

	workspaces := workspace.New()
	t.Cleanup(func() { _ = workspaces.Clear(context.Background()) })

	opened, err := workspaces.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}

	runtime := &debugCloseRuntime{unusedRuntime: unusedRuntime{t: t}}

	manager, err := exec.New(workspaces, newTestOwner(t, runtime))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = manager.Close(context.Background()) })

	debugs := mustNewDebugManager(t, manager)

	debugService, err := newDebugService(manager, debugs)
	if err != nil {
		t.Fatal(err)
	}

	sibling, err := manager.CreateSession(ctx, opened.ID(), "query.fql", "")
	if err != nil {
		t.Fatal(err)
	}

	published := make(chan *debugv1.Acquisition, 1)
	settled := make(chan struct{})
	server := grpcgo.NewServer(grpcgo.StreamInterceptor(func(service any, stream grpcgo.ServerStream, _ *grpcgo.StreamServerInfo, next grpcgo.StreamHandler) error {
		defer close(settled)

		return next(service, withheldDebugAck{ServerStream: stream, published: published})
	}))
	debugv1.RegisterDebugServiceServer(server, debugService)
	listener := bufconn.Listen(1 << 20)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpcgo.NewClient("passthrough:///debug", grpcgo.WithTransportCredentials(insecure.NewCredentials()),
		grpcgo.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	streamCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()

	stream, err := debugv1.NewDebugServiceClient(conn).Control(streamCtx)
	if err != nil {
		t.Fatal(err)
	}

	err = stream.Send(&debugv1.ControlRequest{
		RequestId: 1, Operation: &debugv1.ControlRequest_Acquire{Acquire: &debugv1.Acquire{
			WorkspaceId: &workspacev1.WorkspaceId{Value: opened.ID().String()}, RelativePath: "query.fql",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var ack *debugv1.Acquisition

	select {
	case ack = <-published:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	disconnect()

	select {
	case <-settled:
	case <-ctx.Done():
		t.Fatal("stream did not settle after its acknowledgment was lost")
	}

	if runtime.dapCloses.Load() != 1 || runtime.planCloses.Load() != 2 {
		t.Fatalf("closed %d debugger sessions and %d plans", runtime.dapCloses.Load(), runtime.planCloses.Load())
	}

	if _, err := manager.GetSession(ctx, exec.SessionID(ack.GetExecutionSessionId().GetValue())); !errors.Is(err, exec.ErrSessionNotFound) {
		t.Fatalf("lost acquisition = %v", err)
	}

	if _, err := manager.GetSession(ctx, sibling.ID); err != nil {
		t.Fatalf("sibling execution was released: %v", err)
	}
}

func TestDebugResponseRejectsOversizeAndInvalidText(t *testing.T) {
	for _, item := range []struct {
		text string
		code codes.Code
	}{
		{text: strings.Repeat("x", debugwire.ResponseBytes), code: codes.ResourceExhausted},
		{text: "\xff", code: codes.Internal},
		{text: "snow 雪", code: codes.OK},
	} {
		response := &debugv1.ControlResponse{Payload: &debugv1.ControlResponse_Reply{Reply: &debugv1.Reply{
			RequestId: 1, Result: &debugv1.Reply_Evaluated{Evaluated: &debugv1.Value{Display: item.text}},
		}}}
		if err := validateDebugSize(response); status.Code(err) != item.code {
			t.Fatalf("validate %d bytes = %v, want %v", len(item.text), err, item.code)
		}
	}
}

func (s withheldDebugAck) SendMsg(message any) error {
	if frame, ok := message.(*debugv1.ControlResponse); ok && frame.GetReply().GetAcquired() != nil {
		s.published <- frame.GetReply().GetAcquired()
		<-s.Context().Done()

		return s.Context().Err()
	}

	return s.ServerStream.SendMsg(message)
}

func (r *debugCloseRuntime) Compile(context.Context, api.Source, ...api.PlanOption) (api.Plan, error) {
	return &debugClosePlan{runtime: r}, nil
}

func (r *debugCloseRuntime) CompileDebug(context.Context, api.Source, ...api.PlanOption) (api.Plan, error) {
	return &debugClosePlan{runtime: r}, nil
}

func (*debugClosePlan) Params(context.Context) ([]string, error) { return nil, nil }

func (p *debugClosePlan) NewDebugSession(context.Context, ...api.SessionOption) (debugger.Session, error) {
	return &debugCloseSession{closes: &p.runtime.dapCloses}, nil
}

func (p *debugClosePlan) Close() error {
	p.runtime.planCloses.Add(1)

	return nil
}

func (s *debugCloseSession) Close() error {
	s.closes.Add(1)

	return nil
}
