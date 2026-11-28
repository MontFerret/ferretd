package dap

import (
	"context"
	"strings"

	protocol "github.com/google/go-dap"

	apidebugger "github.com/MontFerret/api/debugger"
)

// scopeView borrows one immutable span of the bindings detached by debug.Scopes.
// Virtual ranges share its backing array and keep absolute binding offsets.
type scopeView struct {
	bindings []apidebugger.Variable
	first    int64
	stride   rangeStride
}

func newScopeView(bindings []apidebugger.Variable, first int64, directLimit int) scopeView {
	return scopeView{bindings: bindings, first: first, stride: newRangeStride(int64(len(bindings)), int64(directLimit))}
}

func (v scopeView) count() int {
	return int(v.stride.count(int64(len(v.bindings))))
}

func (v scopeView) variables(ctx context.Context, page variableSelection, batch *handleBatch, parent handleKey, options clientOptions) ([]inspectionVariable, error) {
	if page.filter == "indexed" {
		return []inspectionVariable{}, nil
	}

	start, end := page.bounds(int64(v.count()))
	if v.stride == 0 {
		return batch.variables(ctx, v.bindings[start:end], true, options)
	}

	result := make([]inspectionVariable, 0, end-start)
	for index := start; index < end; index++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		span := v.stride.interval(index, int64(len(v.bindings)))
		child := newScopeView(v.bindings[span.offset:span.offset+span.length], v.first+span.offset, scopeFanout)
		key := handleKey{kind: scopeRangeHandle, frame: parent.frame, scope: parent.scope, first: child.first, length: span.length}

		id, err := batch.stage(handleEntry{handleKey: key, view: child})
		if err != nil {
			return nil, err
		}

		result = append(result, inspectionVariable{
			Variable: protocol.Variable{
				Name:               span.label(v.first),
				VariablesReference: id,
				PresentationHint:   &protocol.VariablePresentationHint{Kind: "virtual"},
			},
			Named:   new(child.count()),
			Indexed: &noChildren,
		})
	}

	return result, nil
}

func (entry handleEntry) scopeResponse(id int) inspectionScope {
	return inspectionScope{
		Scope: protocol.Scope{Name: entry.name, PresentationHint: strings.ToLower(entry.name), VariablesReference: id},
		Named: entry.view.count(),
	}
}
