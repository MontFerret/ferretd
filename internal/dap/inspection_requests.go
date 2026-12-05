package dap

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	apidebugger "github.com/MontFerret/api/debugger"

	protocol "github.com/google/go-dap"
	"github.com/rs/zerolog"
)

func (s *Server) handleStackTrace(ctx context.Context, request *protocol.StackTraceRequest) error {
	stackFields := func(event *zerolog.Event) {
		event.
			Int("thread_id", request.Arguments.ThreadId).
			Int("start_frame", request.Arguments.StartFrame).
			Int("levels", request.Arguments.Levels)
	}
	s.traceRequest(request.GetRequest(), stackFields)

	debugID, ok := s.configuredDebug(true)
	if !ok || request.Arguments.ThreadId != threadID {
		return s.sendFailure(
			request.GetRequest(),
			errors.New("stackTrace requires the Ferret thread in a configured session"),
			stackFields,
		)
	}

	batch, err := s.beginInspection(ctx, debugID)
	if err != nil {
		return s.sendFailure(request.GetRequest(), err, stackFields)
	}

	frames, err := s.backend.frames(ctx, debugID, batch.stop)
	if err != nil {
		return s.sendFailure(
			request.GetRequest(),
			err,
			stackFields,
		)
	}

	start := request.Arguments.StartFrame
	if start < 0 || start > len(frames) {
		return s.sendFailure(
			request.GetRequest(),
			errors.New("startFrame is invalid"),
			func(event *zerolog.Event) {
				event.
					Int("thread_id", request.Arguments.ThreadId).
					Int("start_frame", start).
					Int("levels", request.Arguments.Levels)
			},
		)
	}

	end := len(frames)
	if request.Arguments.Levels > 0 && request.Arguments.Levels < end-start {
		end = start + request.Arguments.Levels
	}

	if end-start > maxInspectionItems {
		return s.sendFailure(request.GetRequest(), errInspectionItems, stackFields)
	}

	var size inspectionSize
	result := make([]protocol.StackFrame, 0, end-start)
	for offset, frame := range frames[start:end] {
		if err := size.add(frame.Name, frame.Location.SourceName); err != nil {
			return s.sendFailure(request.GetRequest(), err, stackFields)
		}

		path, pathErr := s.clientPath(frame.Location.SourceName)
		if pathErr != nil {
			return s.sendFailure(
				request.GetRequest(),
				pathErr,
				func(event *zerolog.Event) {
					event.
						Int("thread_id", request.Arguments.ThreadId).
						Str("source", frame.Location.SourceName)
				},
			)
		}

		position, err := s.owned.coordinates.toClient(frame.Location.Position)
		if err != nil {
			return s.sendFailure(request.GetRequest(), fmt.Errorf("convert native frame position: %w", err), stackFields)
		}

		if position.column == nil {
			return s.sendFailure(request.GetRequest(), errors.New("native frame position has no column"), stackFields)
		}

		// Universal frame indices address positions in the complete current Frames() result.
		frameIndex := start + offset

		frameID, err := batch.stage(handleEntry{handleKey: handleKey{kind: frameHandle, frame: frameIndex}})
		if err != nil {
			return s.sendFailure(request.GetRequest(), err, stackFields)
		}

		result = append(result, protocol.StackFrame{
			Id:     frameID,
			Name:   frame.Name,
			Source: &protocol.Source{Name: filepath.Base(frame.Location.SourceName), Path: path},
			Line:   position.line,
			Column: *position.column,
		})
	}

	response := &protocol.StackTraceResponse{
		Response: s.response(request.GetRequest()),
		Body:     protocol.StackTraceResponseBody{StackFrames: result, TotalFrames: len(frames)},
	}

	return s.sendInspection(ctx, request.GetRequest(), &batch, response, func(event *zerolog.Event) {
		event.Int("frames", len(result)).Int("total_frames", len(frames))
	})
}

func (s *Server) handleEvaluate(ctx context.Context, request *protocol.EvaluateRequest) error {
	evaluateFields := func(event *zerolog.Event) {
		event.
			Str("context", request.Arguments.Context).
			Int("frame_id", request.Arguments.FrameId).
			Int("expression_length", len(request.Arguments.Expression))
	}
	s.traceRequest(request.GetRequest(), evaluateFields)

	debugID, ok := s.configuredDebug(true)
	if !ok {
		return s.sendFailure(
			request.GetRequest(),
			errors.New("evaluate requires a configured session"),
			evaluateFields,
		)
	}

	if strings.TrimSpace(request.Arguments.Expression) == "" {
		return s.sendEmptyEvaluateResponse(request.GetRequest(), evaluateFields, true, false)
	}

	batch, stopErr := s.beginInspection(ctx, debugID)
	frame := 0

	if request.Arguments.FrameId != 0 {
		var status handleStatus

		frame, status = s.handles.FrameIndex(request.Arguments.FrameId)
		if status == handleStale &&
			(request.Arguments.Context == "hover" || request.Arguments.Context == "watch") {
			return s.sendEmptyEvaluateResponse(request.GetRequest(), evaluateFields, false, true)
		}

		if status != handleCurrent {
			return s.sendFailure(
				request.GetRequest(),
				errors.New("stack frame handle is stale or invalid"),
				evaluateFields,
			)
		}
	}

	if stopErr != nil {
		return s.sendFailure(request.GetRequest(), stopErr, evaluateFields)
	}

	value, err := s.backend.evaluate(ctx, debugID, batch.stop, frame, request.Arguments.Expression)
	if err != nil {
		diagnosticErr := err
		diagnosticFields := logEnricher(evaluateFields)

		if strings.TrimSpace(request.Arguments.Expression) != "" {
			diagnosticErr = errors.New("debug evaluation failed")
			diagnosticFields = func(event *zerolog.Event) {
				evaluateFields(event)
				event.Str("error_type", fmt.Sprintf("%T", err))
			}
		}

		return s.sendFailureWithDiagnostic(request.GetRequest(), err, diagnosticErr, diagnosticFields)
	}

	var size inspectionSize

	row, err := batch.describe(value, s.client, &size)
	if err != nil {
		return s.sendFailure(request.GetRequest(), err, evaluateFields)
	}

	response := &evaluateResponse{Response: s.response(request.GetRequest())}
	response.Body.EvaluateResponseBody = protocol.EvaluateResponseBody{Result: row.Value, Type: row.Type, VariablesReference: row.VariablesReference}
	response.Body.Named, response.Body.Indexed = row.Named, row.Indexed

	return s.sendInspection(ctx, request.GetRequest(), &batch, response)
}

func (s *Server) handleScopes(ctx context.Context, request *protocol.ScopesRequest) error {
	fields := func(event *zerolog.Event) { event.Int("frame_id", request.Arguments.FrameId) }
	s.traceRequest(request.GetRequest(), fields)

	debugID, ok := s.configuredDebug(true)
	if !ok {
		return s.sendFailure(request.GetRequest(), errors.New("scopes requires a configured session"), fields)
	}

	batch, stopErr := s.beginInspection(ctx, debugID)
	frame, status := s.handles.FrameIndex(request.Arguments.FrameId)
	response := &scopesResponse{Response: s.response(request.GetRequest())}
	switch status {
	case handleInvalid:
		return s.sendFailure(request.GetRequest(), errors.New("stack frame handle is stale or invalid"), fields)
	case handleStale:
		response.Body.Scopes = []inspectionScope{}

		return s.sendResponse(request.GetRequest(), func(base protocol.ProtocolMessage) protocol.Message {
			response.ProtocolMessage = base

			return response
		}, fields, func(event *zerolog.Event) { event.Int("scopes", 0).Bool("stale", true) })
	}

	if stopErr != nil {
		return s.sendFailure(request.GetRequest(), stopErr, fields)
	}

	response.Body.Scopes = s.handles.cachedScopes(frame)
	if response.Body.Scopes == nil {
		scopes, err := s.backend.scopes(ctx, debugID, batch.stop, frame)
		if err != nil {
			return s.sendFailure(request.GetRequest(), err, fields)
		}

		limit := scopeFanout

		if s.client.variablePaging {
			limit = maxInspectionItems
		}

		for _, scope := range scopes {
			entry := handleEntry{
				handleKey: handleKey{kind: scopeHandle, frame: frame, scope: scope.Kind},
				name:      scope.Name, view: newScopeView(scope.Variables, 0, limit),
			}

			id, err := batch.stage(entry)
			if err != nil {
				return s.sendFailure(request.GetRequest(), err, fields)
			}

			response.Body.Scopes = append(response.Body.Scopes, entry.scopeResponse(id))
		}
	}

	return s.sendInspection(ctx, request.GetRequest(), &batch, response, fields, func(event *zerolog.Event) { event.Int("scopes", len(response.Body.Scopes)) })
}

func (s *Server) handleVariables(ctx context.Context, request *variablesRequest) error {
	if errors.Is(context.Cause(ctx), errRequestCancelled) {
		return s.sendFailure(request.GetRequest(), errRequestCancelled)
	}

	page, err := request.selection(s.client.variablePaging)
	fields := func(event *zerolog.Event) { event.Int32("variables_reference", page.reference) }
	s.traceRequest(request.GetRequest(), fields)

	if err != nil {
		return s.sendFailure(request.GetRequest(), err, fields)
	}

	debugID, ok := s.configuredDebug(true)
	if !ok {
		return s.sendFailure(request.GetRequest(), errors.New("variables requires a configured session"), fields)
	}

	batch, stopErr := s.beginInspection(ctx, debugID)

	entry, status := s.handles.lookup(int(page.reference))
	if status == handleInvalid || entry.kind == frameHandle {
		return s.sendFailure(request.GetRequest(), errors.New("variable handle is stale or invalid"), fields)
	}

	response := &variablesResponse{Response: s.response(request.GetRequest())}

	if status == handleStale {
		if s.finishVariables(request.Seq) {
			return s.sendFailure(request.GetRequest(), errRequestCancelled, fields)
		}

		response.Body.Variables = []inspectionVariable{}

		return s.sendResponse(request.GetRequest(), func(base protocol.ProtocolMessage) protocol.Message {
			response.ProtocolMessage = base

			return response
		}, fields, func(event *zerolog.Event) { event.Int("variables", 0).Bool("stale", true) })
	}

	if stopErr != nil {
		return s.sendFailure(request.GetRequest(), stopErr, fields)
	}

	if entry.kind == scopeHandle || entry.kind == scopeRangeHandle {
		response.Body.Variables, err = entry.view.variables(ctx, page, &batch, entry.handleKey, s.client)
	} else {
		response.Body.Variables, err = entry.runtimeVariables(ctx, page, &batch, s.client, func(source apidebugger.VariablePage) ([]apidebugger.Variable, error) {
			return s.backend.variables(ctx, debugID, batch.stop, entry.reference, source)
		})
	}

	if err != nil {
		return s.sendFailureWithDiagnostic(request.GetRequest(), err, errors.New("debug variable inspection failed"), func(event *zerolog.Event) {
			fields(event)
			event.Str("error_type", fmt.Sprintf("%T", err))
		})
	}

	return s.sendInspection(ctx, request.GetRequest(), &batch, response, fields, func(event *zerolog.Event) { event.Int("variables", len(response.Body.Variables)) })
}
