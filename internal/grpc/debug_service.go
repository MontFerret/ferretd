package grpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	executionv1 "github.com/MontFerret/ferretd/gen/ferretd/execution/v1"
	"github.com/MontFerret/ferretd/internal/debug"
	"github.com/MontFerret/ferretd/internal/debugwire"
	"github.com/MontFerret/ferretd/internal/exec"
	"github.com/MontFerret/ferretd/internal/workspace"
)

type (
	debugService struct {
		debugv1.UnimplementedDebugServiceServer
		executions *exec.Manager
		debugs     *debug.Manager
		stopping   context.Context
		drain      context.CancelFunc
	}

	debugRequest struct {
		message *debugv1.ControlRequest
		ctx     context.Context
		cancel  context.CancelFunc
	}

	debugReply struct {
		message  *debugv1.Reply
		mutation bool
	}

	debugIngress struct {
		ctx            context.Context
		stop           context.CancelFunc
		work           context.Context
		stopOperations context.CancelFunc
		operations     chan debugRequest
		pauses         chan debugRequest
		urgent         chan debugRequest

		mu      sync.Mutex
		pending map[uint64]context.CancelFunc
		cause   error
	}
)

func newDebugService(executions *exec.Manager, debugs *debug.Manager) (*debugService, error) {
	if debugs == nil {
		return nil, errNilDebugManager
	}

	stopping, drain := context.WithCancel(context.Background())

	return &debugService{executions: executions, debugs: debugs, stopping: stopping, drain: drain}, nil
}

func (s *debugService) GetCapabilities(context.Context, *debugv1.GetCapabilitiesRequest) (*debugv1.GetCapabilitiesResponse, error) {
	if s.stopping.Err() != nil {
		return nil, status.Error(codes.Unavailable, "debug service is stopping")
	}

	return &debugv1.GetCapabilitiesResponse{SupportsBreakpoints: true}, nil
}

func (s *debugService) Control(stream debugv1.DebugService_ControlServer) (result error) {
	if s.stopping.Err() != nil {
		return status.Error(codes.Unavailable, "debug service is stopping")
	}

	ingress := newDebugIngress(stream)
	defer ingress.stop()

	go ingress.receive(stream)

	var first debugRequest
	select {
	case first = <-ingress.operations:
	case <-ingress.ctx.Done():
		return ingress.err()
	case <-s.stopping.Done():
		return status.Error(codes.Unavailable, "debug service is stopping")
	}

	stopAcquisition := context.AfterFunc(s.stopping, first.cancel)
	defer stopAcquisition()

	defer first.finish(ingress)

	session, created, err := s.acquire(first.ctx, first.message.GetAcquire())
	settled := false
	settle := func() error {
		if settled || session.ID == "" {
			return nil
		}

		settled = true

		return s.executions.CloseSession(context.Background(), session.ID)
	}

	defer func() {
		if cleanupErr := settle(); cleanupErr != nil && result == nil {
			result = debugCleanupStatus(cleanupErr)
		}
	}()

	reject := func(cause error) error {
		if cleanupErr := settle(); cleanupErr != nil {
			cause = errors.Join(cause, &exec.PreparationCleanupError{Cause: cleanupErr})
		}

		return sendDebugReply(ingress.ctx, stream, failedDebugReply(first.message.RequestId, cause), false)
	}

	if err != nil {
		return reject(err)
	}

	watch, err := s.debugs.WatchSession(first.ctx, created.ID)
	if err != nil {
		return reject(err)
	}

	defer watch.Cancel()

	lifetime, err := s.debugs.SessionDone(first.ctx, created.ID)
	if err != nil || watch.Current.Kind != debug.EventCreated {
		return reject(errors.Join(debug.ErrSessionTerminal, err))
	}

	if err := first.ctx.Err(); err != nil {
		return reject(err)
	}

	ack := &debugv1.Reply{RequestId: first.message.RequestId, Result: &debugv1.Reply_Acquired{Acquired: &debugv1.Acquisition{
		DebugSessionId: created.ID.String(), ExecutionSessionId: &executionv1.SessionId{Value: session.ID.String()},
		RuntimeName: session.RuntimeName, Source: toProtoSourceSnapshot(session.Source), Text: []byte(session.Text),
		Options: toProtoExecutionOptions(created.Options),
	}}}

	if err := sendDebugReply(ingress.ctx, stream, ack, true); err != nil {
		return err
	}

	first.finish(ingress)

	if err := sendDebugEvent(ingress.ctx, stream, watch.Current); err != nil {
		return err
	}

	return s.controlSession(stream, ingress, created.ID, lifetime, watch, settle)
}

func (s *debugService) acquire(ctx context.Context, request *debugv1.Acquire) (exec.SessionSnapshot, debug.SessionSnapshot, error) {
	if request == nil || request.GetWorkspaceId().GetValue() == "" || request.RelativePath == "" {
		return exec.SessionSnapshot{}, debug.SessionSnapshot{}, fmt.Errorf("%w: workspace ID and relative source path are required", errInvalidDebug)
	}

	options, err := fromProtoExecutionOptions(request.Options)
	if err != nil {
		return exec.SessionSnapshot{}, debug.SessionSnapshot{}, err
	}

	session, err := s.executions.CreateSession(ctx, workspace.ID(request.WorkspaceId.Value), request.RelativePath, request.RuntimeName)
	if err != nil {
		return session, debug.SessionSnapshot{}, err
	}

	if len(session.Text) > debugwire.SourceBytes {
		return session, debug.SessionSnapshot{}, fmt.Errorf("%w: compiled source exceeds 4 MiB", errDebugLimit)
	}

	created, err := s.debugs.CreateSession(ctx, session.ID, request.Parameters.AsMap(), options)

	return session, created, err
}

func (s *debugService) controlSession(
	stream debugv1.DebugService_ControlServer,
	ingress *debugIngress,
	id debug.SessionID,
	lifetime <-chan struct{},
	watch debug.Subscription,
	settle func() error,
) error {
	dispatch, stopDispatch := context.WithCancel(ingress.ctx)
	replies := make(chan debugReply)
	workers := make(chan struct{})

	var group sync.WaitGroup
	for _, queue := range []<-chan debugRequest{ingress.operations, ingress.pauses} {
		group.Go(func() { s.dispatchDebug(dispatch, ingress, id, queue, replies) })
	}

	go func() {
		group.Wait()
		close(workers)
	}()
	defer func() {
		stopDispatch()
		ingress.stop()
		<-workers
	}()

	var shutdown <-chan time.Time
	draining := s.stopping.Done()

	for {
		select {
		case <-ingress.ctx.Done():
			return ingress.err()
		case <-draining:
			draining = nil
			timer := time.NewTimer(debugwire.SettleTimeout)
			defer timer.Stop()
			shutdown = timer.C
			ingress.stopOperations()
		case <-shutdown:
			return status.Error(codes.Unavailable, "debug service is stopping")
		case <-lifetime:
			lifetime = nil
			ingress.stopOperations()
		case request := <-ingress.urgent:
			if _, release := request.message.Operation.(*debugv1.ControlRequest_Release); release {
				ingress.stopOperations()
				stopDispatch()
				err := settle()
				reply := &debugv1.Reply{RequestId: request.message.RequestId, Result: &debugv1.Reply_Accepted{Accepted: &emptypb.Empty{}}}

				if err != nil {
					reply = cleanupReply(request.message.RequestId, err)
				}

				request.finish(ingress)

				return sendDebugReply(ingress.ctx, stream, reply, false)
			}

			reply, err := runDebugOperation(request.ctx, s.debugs, id, request.message)
			if err != nil {
				reply = failedDebugReply(request.message.RequestId, err)
			}

			request.finish(ingress)

			if err := sendDebugReply(ingress.ctx, stream, reply, true); err != nil {
				return err
			}
		case reply := <-replies:
			if err := sendDebugReply(ingress.ctx, stream, reply.message, reply.mutation); err != nil {
				return err
			}
		case event, ok := <-watch.Events:
			if !ok {
				return debugWatchError(watch)
			}

			if event.Snapshot.State.Terminal() {
				ingress.stopOperations()
				stopDispatch()

				return finishDebugStream(ingress.ctx, stream, workers, replies, event, settle)
			}

			if err := sendDebugEvent(ingress.ctx, stream, event); err != nil {
				return err
			}
		}
	}
}

func (s *debugService) dispatchDebug(
	ctx context.Context,
	ingress *debugIngress,
	id debug.SessionID,
	queue <-chan debugRequest,
	replies chan<- debugReply,
) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case request := <-queue:
			reply, err := runDebugOperation(request.ctx, s.debugs, id, request.message)
			if err != nil {
				reply = failedDebugReply(request.message.RequestId, err)
			}

			request.finish(ingress)

			select {
			case <-ingress.ctx.Done():
				return
			case replies <- debugReply{message: reply, mutation: isDebugMutation(request.message) && err == nil}:
			}
		}
	}
}

func finishDebugStream(
	ctx context.Context,
	stream debugv1.DebugService_ControlServer,
	workers <-chan struct{},
	replies <-chan debugReply,
	event debug.Event,
	settle func() error,
) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-workers:
			if err := sendDebugEvent(ctx, stream, event); err != nil {
				return err
			}

			return debugCleanupStatus(settle())
		case reply := <-replies:
			if err := sendDebugReply(ctx, stream, reply.message, reply.mutation); err != nil {
				return err
			}
		}
	}
}

func debugWatchError(watch debug.Subscription) error {
	for err := range watch.Errors {
		if err != nil {
			return status.Error(codes.ResourceExhausted, err.Error())
		}
	}

	return status.Error(codes.Internal, "debug watch ended without a terminal event")
}

func sendDebugReply(ctx context.Context, stream debugv1.DebugService_ControlServer, reply *debugv1.Reply, mutation bool) error {
	message := &debugv1.ControlResponse{Payload: &debugv1.ControlResponse_Reply{Reply: reply}}

	limitErr := validateDebugSize(message)
	if limitErr == nil {
		return sendDebugFrame(ctx, stream, message)
	}

	if mutation {
		return limitErr
	}

	if status.Code(limitErr) == codes.ResourceExhausted {
		reply = failedDebugReply(reply.RequestId, errDebugLimit)
	} else {
		reply = failedDebugReply(reply.RequestId, errors.New("debugger returned invalid response data"))
	}

	return sendDebugFrame(ctx, stream, &debugv1.ControlResponse{Payload: &debugv1.ControlResponse_Reply{Reply: reply}})
}

func sendDebugEvent(ctx context.Context, stream debugv1.DebugService_ControlServer, event debug.Event) error {
	message := &debugv1.ControlResponse{Payload: &debugv1.ControlResponse_Event{Event: debugEvent(event)}}
	if err := validateDebugSize(message); err != nil {
		return err
	}

	return sendDebugFrame(ctx, stream, message)
}

func validateDebugSize(message *debugv1.ControlResponse) error {
	if proto.Size(message) > debugwire.ResponseBytes {
		return status.Error(codes.ResourceExhausted, errDebugLimit.Error())
	}

	if _, err := proto.Marshal(message); err != nil {
		return status.Error(codes.Internal, "debugger returned invalid response data")
	}

	return nil
}

func sendDebugFrame(ctx context.Context, stream debugv1.DebugService_ControlServer, message *debugv1.ControlResponse) error {
	sent := make(chan error, 1)
	go func() { sent <- stream.Send(message) }()

	timer := time.NewTimer(debugwire.SettleTimeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return status.Error(codes.DeadlineExceeded, "debug peer stopped receiving")
	case err := <-sent:
		return err
	}
}

func failedDebugReply(id uint64, err error) *debugv1.Reply {
	return &debugv1.Reply{RequestId: id, Result: &debugv1.Reply_Failure{Failure: debugFailure(err)}}
}

func cleanupReply(id uint64, err error) *debugv1.Reply {
	reply := failedDebugReply(id, err)
	reply.GetFailure().Kinds = append(reply.GetFailure().Kinds, debugv1.FailureKind_FAILURE_KIND_CLEANUP)

	return reply
}

func debugCleanupStatus(err error) error {
	if err == nil {
		return nil
	}

	base := status.New(codes.Internal, "debug resources reported a cleanup failure")

	detailed, detailErr := base.WithDetails(cleanupReply(0, err).GetFailure())
	if detailErr != nil {
		return base.Err()
	}

	return detailed.Err()
}

func isDebugMutation(request *debugv1.ControlRequest) bool {
	return inspectionStop(request) == 0 && request.GetStopSequence() == nil
}

func newDebugIngress(stream debugv1.DebugService_ControlServer) *debugIngress {
	ctx, stop := context.WithCancel(stream.Context())
	work, stopOperations := context.WithCancel(ctx)

	return &debugIngress{
		ctx: ctx, stop: stop, work: work, stopOperations: stopOperations,
		operations: make(chan debugRequest, debugwire.Operations), pauses: make(chan debugRequest, 1),
		urgent: make(chan debugRequest, 1), pending: make(map[uint64]context.CancelFunc),
	}
}

func (i *debugIngress) receive(stream debugv1.DebugService_ControlServer) {
	var last uint64

	for {
		request, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}

			i.fail(err)

			return
		}

		if cancel, ok := request.Operation.(*debugv1.ControlRequest_Cancel); ok {
			if request.RequestId != 0 || cancel.Cancel.GetRequestId() == 0 || cancel.Cancel.GetRequestId() > last {
				i.fail(status.Error(codes.InvalidArgument, "invalid debug cancellation"))

				return
			}

			i.cancel(cancel.Cancel.RequestId)

			continue
		}

		if request.RequestId <= last || request.Operation == nil || (last == 0) != (request.GetAcquire() != nil) {
			i.fail(status.Error(codes.InvalidArgument, "debug stream requires one acquisition followed by increasing request IDs"))

			return
		}

		last = request.RequestId
		if !i.enqueue(request) {
			i.fail(status.Error(codes.ResourceExhausted, "too many outstanding debug operations"))

			return
		}
	}
}

func (i *debugIngress) enqueue(message *debugv1.ControlRequest) bool {
	queue, parent := i.operations, i.work
	switch message.Operation.(type) {
	case *debugv1.ControlRequest_Pause:
		queue = i.pauses
	case *debugv1.ControlRequest_Terminate:
		queue, parent = i.urgent, i.ctx
	case *debugv1.ControlRequest_Release:
		queue, parent = i.urgent, i.ctx
		i.stopOperations()
	}

	ctx, cancel := context.WithCancel(parent)

	i.mu.Lock()
	if len(i.pending) >= debugwire.Operations && queue != i.urgent {
		i.mu.Unlock()
		cancel()

		return false
	}

	i.pending[message.RequestId] = cancel
	i.mu.Unlock()

	request := debugRequest{message: message, ctx: ctx, cancel: cancel}

	select {
	case queue <- request:
		return true
	default:
		request.finish(i)

		return false
	}
}

func (r debugRequest) finish(i *debugIngress) {
	r.cancel()
	i.mu.Lock()
	delete(i.pending, r.message.RequestId)
	i.mu.Unlock()
}

func (i *debugIngress) cancel(id uint64) {
	i.mu.Lock()
	cancel := i.pending[id]
	i.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (i *debugIngress) fail(err error) {
	i.mu.Lock()
	i.cause = err
	i.mu.Unlock()
	i.stop()
}

func (i *debugIngress) err() error {
	i.mu.Lock()
	defer i.mu.Unlock()

	return i.cause
}
