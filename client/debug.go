package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"

	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
	executionv1 "github.com/MontFerret/ferretd/gen/ferretd/execution/v1"
	workspacev1 "github.com/MontFerret/ferretd/gen/ferretd/workspace/v1"
	"github.com/MontFerret/ferretd/internal/debugwire"
)

type (
	// DebugClient acquires debuggers through a negotiated daemon connection.
	DebugClient struct {
		rpc       debugv1.DebugServiceClient
		serverAPI APIVersion
	}

	// DebugSession owns one debugger stream. Its requester may issue operations
	// concurrently. Only one consumer should read the ordered event channel.
	DebugSession struct {
		info   DebugSessionInfo
		out    chan *debugv1.ControlRequest
		events chan DebugEvent
		done   chan struct{}
		cancel context.CancelCauseFunc

		mu       sync.Mutex
		pending  map[uint64]debugPending
		nextID   uint64
		observed DebugEvent
		failure  error
		closing  bool
		acquired bool
		rejected bool
		released bool

		closeOnce sync.Once
		closeDone chan struct{}
		closeErr  error
	}

	debugPending struct {
		request *debugv1.ControlRequest
		result  chan debugResult
	}

	debugResult struct {
		reply *debugv1.Reply
		err   error
	}
)

// Capabilities reports support for debug operations without contacting a runtime.
func (c *DebugClient) Capabilities(ctx context.Context) (DebugCapabilities, error) {
	if err := c.checkDebugSupport(ctx); err != nil {
		return DebugCapabilities{}, err
	}

	reply, err := c.rpc.GetCapabilities(ctx, &debugv1.GetCapabilitiesRequest{})
	if err != nil {
		return DebugCapabilities{}, mapDebugTransportError(ctx, err)
	}

	if reply == nil {
		return DebugCapabilities{}, ErrDebugProtocol
	}

	return DebugCapabilities{SupportsBreakpoints: reply.SupportsBreakpoints}, nil
}

func (c *DebugClient) checkDebugSupport(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrDebugInvalidRequest)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if c.serverAPI.Major != 1 || c.serverAPI.Minor < 5 {
		return fmt.Errorf("%w: debugger requires daemon API 1.5", ErrUnsupportedOperation)
	}

	return nil
}

// Acquire compiles the saved source and prepares a debugger. The acquisition
// context bounds preparation. Close or closing the Client ends a successful
// acquisition's lifetime.
func (c *DebugClient) Acquire(ctx context.Context, request AcquireDebugRequest) (*DebugSession, error) {
	if err := c.checkDebugSupport(ctx); err != nil {
		return nil, err
	}

	parameters, err := structpb.NewStruct(request.Parameters)
	if err != nil {
		return nil, errors.Join(ErrInvalidExecutionParameters, err)
	}

	lifetime, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	interrupt := context.AfterFunc(ctx, func() { cancel(ctx.Err()) })
	defer interrupt()

	stream, err := c.rpc.Control(lifetime, grpc.MaxCallRecvMsgSize(debugwire.ResponseBytes),
		grpc.MaxCallSendMsgSize(debugwire.RequestBytes), grpc.MaxRetryRPCBufferSize(0))
	if err != nil {
		cancel(err)

		return nil, mapDebugTransportError(ctx, err)
	}

	session := &DebugSession{
		out:    make(chan *debugv1.ControlRequest, 2*debugwire.Operations+2),
		events: make(chan DebugEvent, debugwire.Events), done: make(chan struct{}), cancel: cancel,
		pending: make(map[uint64]debugPending), closeDone: make(chan struct{}),
	}

	go session.write(lifetime, stream)
	go session.read(lifetime, stream)

	options := &executionv1.ExecutionOptions{OutputContentType: request.Options.OutputContentType}
	if request.Options.WorkingDirectory != "" {
		options.WorkingDirectory = &request.Options.WorkingDirectory
	}

	reply, err := session.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Acquire{
		Acquire: &debugv1.Acquire{WorkspaceId: &workspacev1.WorkspaceId{Value: request.WorkspaceID},
			RelativePath: request.RelativePath, RuntimeName: request.RuntimeName, Parameters: parameters, Options: options},
	}}, false)
	if err == nil {
		session.info, err = debugInfo(reply.GetAcquired(), request)
	}

	interrupt()

	if err = errors.Join(err, ctx.Err()); err != nil {
		cancel(err)

		return nil, err
	}

	return session, nil
}

// Info returns an independent copy of the resolved acquisition.
func (s *DebugSession) Info() DebugSessionInfo {
	info := s.info
	info.Text = bytes.Clone(info.Text)

	return info
}

// Events delivers lifecycle observations in order and closes before Done signals.
func (s *DebugSession) Events() <-chan DebugEvent { return s.events }

// Done closes after the stream ends.
func (s *DebugSession) Done() <-chan struct{} { return s.done }

// Err returns the recorded stream failure, if any.
func (s *DebugSession) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.failure
}

// LatestSequence returns the last event received, including events still queued
// for consumption. It does not perform an authoritative stop check.
func (s *DebugSession) LatestSequence() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.observed.Sequence
}

// Close releases the acquisition. An individual caller can stop waiting while
// cleanup proceeds. A missing release acknowledgment cancels the owning stream.
func (s *DebugSession) Close(ctx context.Context) error {
	if ctx == nil {
		return ErrDebugInvalidRequest
	}

	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()

		go s.close()
	})

	select {
	case <-s.closeDone:
		return s.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *DebugSession) close() {
	defer close(s.closeDone)

	ctx, cancel := context.WithTimeout(context.Background(), debugwire.SettleTimeout)
	defer cancel()

	_, err := s.call(ctx, &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Release{Release: &emptypb.Empty{}}}, false)
	if err != nil && !errors.Is(err, ErrDebugClosed) {
		s.cancel(err)

		<-s.done
		s.closeErr = errors.Join(err, s.Err())

		return
	}

	select {
	case <-s.done:
		s.closeErr = s.Err()
	case <-ctx.Done():
		s.cancel(ctx.Err())
		<-s.done
		s.closeErr = ctx.Err()
	}
}

func (s *DebugSession) write(ctx context.Context, stream debugv1.DebugService_ControlClient) {
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-s.out:
			if err := stream.Send(message); err != nil {
				// After Send returns EOF, only Recv reports the definitive status.
				if !errors.Is(err, io.EOF) {
					s.cancel(err)
				}

				return
			}
		}
	}
}

func (s *DebugSession) read(ctx context.Context, stream debugv1.DebugService_ControlClient) {
	var failure error
	defer func() {
		s.mu.Lock()
		s.failure = failure
		clear(s.pending)
		close(s.events)
		close(s.done)
		s.mu.Unlock()
		s.cancel(failure)
	}()

	for {
		frame, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			s.mu.Lock()
			clean := s.observed.State.Terminal() || s.released || s.rejected
			s.mu.Unlock()

			if !clean {
				// A rejected acquisition sends a correlated failure before EOF.
				// The pending result still wins if that failure was received.
				failure = errors.Join(ErrDebugProtocol, io.ErrUnexpectedEOF)
			}

			return
		}

		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				failure = cause
			} else {
				failure = mapDebugTransportError(ctx, err)
			}

			return
		}

		switch payload := frame.Payload.(type) {
		case *debugv1.ControlResponse_Reply:
			failure = s.receiveReply(payload.Reply)
		case *debugv1.ControlResponse_Event:
			failure = s.receiveEvent(payload.Event)
		default:
			failure = ErrDebugProtocol
		}

		if failure != nil {
			return
		}
	}
}

func (s *DebugSession) receiveReply(reply *debugv1.Reply) error {
	id := reply.GetRequestId()
	s.mu.Lock()
	pending, ok := s.pending[id]
	delete(s.pending, id)
	s.mu.Unlock()

	if !ok || reply.Result == nil {
		return ErrDebugProtocol
	}

	result := debugResult{reply: reply}
	if failure := reply.GetFailure(); failure != nil {
		value, err := fromDebugFailure(failure)
		if err != nil {
			return err
		}

		result.err = value
	} else if !matchesDebugReply(pending.request, reply) {
		return ErrDebugProtocol
	}

	s.mu.Lock()
	if pending.request.GetAcquire() != nil {
		s.acquired = result.err == nil
		s.rejected = result.err != nil
	}

	if pending.request.GetRelease() != nil {
		s.released = true
	}

	s.mu.Unlock()

	pending.result <- result

	return nil
}

func (s *DebugSession) receiveEvent(value *debugv1.Event) error {
	s.mu.Lock()
	if !s.acquired {
		s.mu.Unlock()

		return ErrDebugProtocol
	}

	event, err := fromDebugEvent(value, s.observed)
	if err == nil {
		s.observed = DebugEvent{Sequence: event.Sequence, State: event.State}
	}

	s.mu.Unlock()

	if err != nil {
		return err
	}

	select {
	case s.events <- event:
		return nil
	default:
		return ErrDebugEventLagged
	}
}

func (s *DebugSession) call(ctx context.Context, request *debugv1.ControlRequest, mutation bool) (*debugv1.Reply, error) {
	if ctx == nil {
		return nil, ErrDebugInvalidRequest
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	result := make(chan debugResult, 1)

	id, err := s.enqueue(request, result)
	if err != nil {
		return nil, err
	}

	select {
	case answer := <-result:
		return answer.forContext(ctx)
	case <-s.done:
		return s.finishedResult(ctx, result)
	case <-ctx.Done():
		return s.cancelCall(ctx, id, result, mutation)
	}
}

func (s *DebugSession) enqueue(request *debugv1.ControlRequest, result chan debugResult) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	select {
	case <-s.done:
		return 0, errors.Join(ErrDebugClosed, s.failure)
	default:
	}

	release := request.GetRelease() != nil

	if s.closing && !release {
		return 0, ErrDebugClosed
	}

	if len(s.pending) >= debugwire.Operations && !release {
		return 0, ErrDebugLimit
	}

	id := s.nextID + 1
	request.RequestId = id

	if proto.Size(request) > debugwire.RequestBytes {
		return 0, ErrDebugLimit
	}

	select {
	case s.out <- request:
		s.nextID = id
		s.pending[id] = debugPending{request: request, result: result}

		return id, nil
	default:
		return 0, ErrDebugLimit
	}
}

func (s *DebugSession) cancelCall(ctx context.Context, id uint64, result <-chan debugResult, mutation bool) (*debugv1.Reply, error) {
	select {
	case answer := <-result:
		return answer.forContext(ctx)
	default:
	}

	cancel := &debugv1.ControlRequest{Operation: &debugv1.ControlRequest_Cancel{Cancel: &debugv1.Cancel{RequestId: id}}}
	select {
	case s.out <- cancel:
	case <-s.done:
		return s.finishedResult(ctx, result)
	default:
		s.cancel(ErrDebugLimit)

		return nil, errors.Join(ctx.Err(), ErrDebugLimit)
	}

	if !mutation {
		return nil, ctx.Err()
	}

	timer := time.NewTimer(debugwire.SettleTimeout)
	defer timer.Stop()

	select {
	case answer := <-result:
		return answer.forContext(ctx)
	case <-s.done:
		return s.finishedResult(ctx, result)
	case <-timer.C:
		s.cancel(ctx.Err())

		return nil, ctx.Err()
	}
}

func (s *DebugSession) finishedResult(ctx context.Context, result <-chan debugResult) (*debugv1.Reply, error) {
	select {
	case answer := <-result:
		return answer.forContext(ctx)
	default:
		return nil, errors.Join(ErrDebugClosed, s.Err())
	}
}

// A server receives a cancel control after the local deadline expires. Preserve
// the caller's cause while retaining any accompanying remote failure details.
func (r debugResult) forContext(ctx context.Context) (*debugv1.Reply, error) {
	if ctx.Err() == nil || !errors.Is(r.err, context.Canceled) {
		return r.reply, r.err
	}

	var failure *DebugFailure
	if !errors.As(r.err, &failure) {
		return r.reply, ctx.Err()
	}

	adjusted := *failure
	adjusted.causes = append([]error(nil), failure.causes...)
	for i, cause := range adjusted.causes {
		if errors.Is(cause, context.Canceled) {
			adjusted.causes[i] = ctx.Err()
		}
	}

	return r.reply, &adjusted
}

func matchesDebugReply(request *debugv1.ControlRequest, reply *debugv1.Reply) bool {
	switch request.Operation.(type) {
	case *debugv1.ControlRequest_Acquire:
		return reply.GetAcquired() != nil
	case *debugv1.ControlRequest_ReplaceBreakpoints:
		return reply.GetBreakpoints() != nil
	case *debugv1.ControlRequest_StopSequence:
		return reply.GetStopSequence() != nil
	case *debugv1.ControlRequest_Frames:
		return reply.GetFrames() != nil
	case *debugv1.ControlRequest_Scopes:
		return reply.GetScopes() != nil
	case *debugv1.ControlRequest_Variables:
		return reply.GetVariables() != nil
	case *debugv1.ControlRequest_Evaluate:
		return reply.GetEvaluated() != nil
	default:
		return reply.GetAccepted() != nil
	}
}
