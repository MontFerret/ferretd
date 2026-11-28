package dap

import (
	"encoding/json"
	"errors"
	"fmt"

	protocol "github.com/google/go-dap"
)

type (
	variablesRequest struct {
		protocol.Request
		Arguments json.RawMessage `json:"arguments"`
	}

	variableSelection struct {
		reference    int32
		filter       string
		start, count uint32
	}

	inspectionVariable struct {
		protocol.Variable
		Named   *int `json:"namedVariables,omitempty"`
		Indexed *int `json:"indexedVariables,omitempty"`
	}

	evaluateResponse struct {
		protocol.Response
		Body struct {
			protocol.EvaluateResponseBody
			Named   *int `json:"namedVariables,omitempty"`
			Indexed *int `json:"indexedVariables,omitempty"`
		} `json:"body"`
	}

	variablesResponse struct {
		protocol.Response
		Body struct {
			Variables []inspectionVariable `json:"variables"`
		} `json:"body"`
	}

	inspectionScope struct {
		protocol.Scope
		Named   int `json:"namedVariables"`
		Indexed int `json:"indexedVariables"`
	}

	scopesResponse struct {
		protocol.Response
		Body struct {
			Scopes []inspectionScope `json:"scopes"`
		} `json:"body"`
	}
)

func (r *variablesRequest) selection(paging bool) (variableSelection, error) {
	var raw struct {
		Format    *protocol.ValueFormat `json:"format"`
		Reference int32                 `json:"variablesReference"`
		Filter    json.RawMessage       `json:"filter"`
		Start     json.RawMessage       `json:"start"`
		Count     json.RawMessage       `json:"count"`
	}

	if err := json.Unmarshal(r.Arguments, &raw); err != nil || raw.Reference <= 0 {
		return variableSelection{}, errors.New("variables requires valid arguments and a positive int32 variablesReference")
	}

	page := variableSelection{reference: raw.Reference}
	if raw.Filter != nil {
		if err := json.Unmarshal(raw.Filter, &page.filter); err != nil || (page.filter != "named" && page.filter != "indexed") {
			return variableSelection{}, errors.New("variable filter must be named or indexed")
		}
	}

	for _, field := range []struct {
		name string
		raw  json.RawMessage
		dst  *uint32
	}{{"start", raw.Start, &page.start}, {"count", raw.Count, &page.count}} {
		if field.raw != nil && (string(field.raw) == "null" || json.Unmarshal(field.raw, field.dst) != nil) {
			return variableSelection{}, fmt.Errorf("variable %s must be an unsigned 32-bit integer", field.name)
		}
	}

	if !paging {
		page.start, page.count = 0, 0
	}

	return page, nil
}

// bounds applies the DAP all-remaining convention to a known immediate view.
func (p variableSelection) bounds(length int64) (int64, int64) {
	first := min(int64(p.start), length)

	count := length - first
	if p.count > 0 {
		count = min(count, int64(p.count))
	}

	return first, first + count
}
