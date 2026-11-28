package dap

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	protocol "github.com/google/go-dap"
)

func writeProtocolMessage(w io.Writer, message protocol.Message) error {
	if response, ok := message.(protocol.ResponseMessage); ok {
		switch response.GetResponse().Command {
		case "stackTrace", "scopes", "variables", "evaluate":
			encoded, err := encodeInspectionResponse(response)
			if err != nil {
				return err
			}

			return protocol.WriteBaseMessage(w, encoded)
		}
	}

	return protocol.WriteProtocolMessage(w, message)
}

func encodeInspectionResponse(response protocol.ResponseMessage) ([]byte, error) {
	failure, ok := response.(*protocol.ErrorResponse)
	if !ok {
		return marshalInspection(response)
	}

	// Charge both copies of a diagnostic before allocating its escaped JSON.
	var details string

	if failure.Body.Error != nil {
		details = failure.Body.Error.Format
	}

	if len(failure.Message) <= maxInspectionBytes-len(details) {
		encoded, err := marshalInspection(failure)
		if !errors.Is(err, errInspectionSize) {
			return encoded, err
		}
	}

	failure.Message = errInspectionSize.Error()
	failure.Body.Error = &protocol.ErrorMessage{Id: 1, Format: failure.Message, ShowUser: true}

	return marshalInspection(failure)
}

func marshalInspection(response protocol.ResponseMessage) ([]byte, error) {
	encoded, err := json.Marshal(response)
	if len(encoded) > maxInspectionBytes {
		return nil, errInspectionSize
	}

	return encoded, err
}

func readProtocolMessage(reader *bufio.Reader) (protocol.Message, initializeClientOptions, error) {
	content, err := protocol.ReadBaseMessage(reader)
	if err != nil {
		return nil, initializeClientOptions{}, err
	}

	message, err := protocol.DecodeProtocolMessage(content)
	// go-dap returns a partially decoded request on argument type errors.
	// Decode variables separately so invalid arguments fail only that request,
	// including on platforms whose int cannot hold the full DAP uint32 range.
	if _, ok := message.(*protocol.VariablesRequest); ok {
		var raw variablesRequest
		if err := json.Unmarshal(content, &raw); err != nil {
			return nil, initializeClientOptions{}, err
		}

		return &raw, initializeClientOptions{}, nil
	}

	if err != nil {
		return nil, initializeClientOptions{}, err
	}

	switch typed := message.(type) {
	case *protocol.InitializeRequest:
		var raw struct {
			Arguments initializeClientOptions `json:"arguments"`
		}

		if err := json.Unmarshal(content, &raw); err != nil {
			return nil, initializeClientOptions{}, fmt.Errorf("decode initialize client options: %w", err)
		}

		return message, raw.Arguments, nil
	case *protocol.SetBreakpointsRequest:
		var raw struct {
			Arguments struct {
				Breakpoints []struct {
					Column json.RawMessage `json:"column"`
				} `json:"breakpoints"`
			} `json:"arguments"`
		}

		if err := json.Unmarshal(content, &raw); err != nil {
			return nil, initializeClientOptions{}, fmt.Errorf("decode breakpoint columns: %w", err)
		}

		request := &sourceBreakpointsRequest{
			SetBreakpointsRequest: *typed,
			columns:               make([]json.RawMessage, len(raw.Arguments.Breakpoints)),
		}
		for i, breakpoint := range raw.Arguments.Breakpoints {
			request.columns[i] = breakpoint.Column
		}

		return request, initializeClientOptions{}, nil
	default:
		return message, initializeClientOptions{}, nil
	}
}
