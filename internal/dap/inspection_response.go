package dap

import (
	"context"
	"fmt"

	protocol "github.com/google/go-dap"

	"github.com/MontFerret/ferretd/internal/debug"
)

// Inspect against the domain's current stop even if its watch is still
// delivering earlier events. Runtime work always follows outside eventMu.
func (s *Server) beginInspection(ctx context.Context, id debug.SessionID) (handleBatch, error) {
	stop, err := s.backend.stopSequence(ctx, id)
	if err != nil {
		return handleBatch{}, err
	}

	s.eventMu.Lock()
	defer s.eventMu.Unlock()

	if err := s.backend.checkStop(ctx, id, stop); err != nil {
		return handleBatch{}, err
	}

	return s.handles.begin(id, stop), nil
}

func (s *Server) sendInspection(ctx context.Context, request *protocol.Request, batch *handleBatch, response protocol.ResponseMessage, fields ...logEnricher) error {
	if err := s.backend.confirmStop(ctx, batch.session, batch.stop); err != nil {
		return s.sendFailure(request, err, fields...)
	}

	s.eventMu.Lock()
	defer s.eventMu.Unlock()

	s.writeMu.Lock()

	encoded, err := s.prepareInspection(ctx, batch, response)
	if err != nil {
		s.writeMu.Unlock()

		return s.sendFailure(request, err, fields...)
	}

	defer s.writeMu.Unlock()

	s.sequence++
	if err := protocol.WriteBaseMessage(s.writer, encoded); err != nil {
		failure := fmt.Errorf("write DAP message: %w", err)
		s.stop(failure)

		return failure
	}

	for key, id := range batch.newIDs {
		if key.kind == frameHandle {
			s.logger.Debug().Int("frame_id", id).Int("frame_index", key.frame).Msg("DAP stack frame handle allocated")
		}
	}

	s.logResponse(request, s.sequence, fields...)

	return nil
}

// The writer owns the outbound sequence and the event lock orders publication
// before the next lifecycle event. Ingress can interrupt a write independently.
func (s *Server) prepareInspection(ctx context.Context, batch *handleBatch, response protocol.ResponseMessage) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	response.GetResponse().ProtocolMessage = protocol.ProtocolMessage{Seq: s.sequence + 1, Type: "response"}

	encoded, err := marshalInspection(response)
	if err != nil {
		return nil, err
	}

	if err := s.commitInspection(ctx, batch); err != nil {
		return nil, err
	}

	return encoded, nil
}

func (s *Server) commitInspection(ctx context.Context, batch *handleBatch) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if s.closing || s.ownedClosed || s.disconnected || s.owned.debug != batch.session {
		return errInspectionExpired
	}

	if s.activeLaunch != nil && s.activeLaunch.cause != nil {
		return s.activeLaunch.cause
	}

	if s.watchFailure != nil {
		return s.watchFailure
	}

	if err := s.backend.checkStop(ctx, batch.session, batch.stop); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if s.variablesCancelled {
		return errRequestCancelled
	}

	if err := batch.commit(); err != nil {
		return err
	}

	s.activeVariables = 0

	return nil
}

// Successful batches finish at handle publication. An error or a recognized
// stale request has no batch to commit but still competes with targeted cancel.
func (s *Server) finishVariables(sequence int) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if s.activeVariables == 0 || s.activeVariables != sequence {
		return false
	}

	s.activeVariables = 0

	return s.variablesCancelled
}
