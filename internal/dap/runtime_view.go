package dap

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"

	protocol "github.com/google/go-dap"

	apidebugger "github.com/MontFerret/api/debugger"
)

type (
	runtimePageReader func(apidebugger.VariablePage) ([]apidebugger.Variable, error)

	// Counts are detached scalars. -1 denotes an unknown source count. The
	// handle key carries the selected source kind and absolute origin of virtual nodes.
	runtimeView struct {
		named, indexed int64
		stride         rangeStride
		grouped        bool
	}
)

var (
	// Shared read-only JSON counts avoid allocating a pointer per row for common shapes.
	noChildren int
	oneChild   = 1

	errChangedView   = errors.New("debugger changed the child view of a live reference")
	errInvalidCounts = errors.New("invalid debugger child counts")
)

func newRuntimeEntry(key handleKey, named, indexed int64, paging bool) handleEntry {
	entry := handleEntry{handleKey: key, runtime: runtimeView{named: named, indexed: indexed}}

	if paging && named >= 0 && named <= maxInspectionItems && indexed >= 0 && indexed <= math.MaxInt32 {
		return entry
	}

	// Either kind may be unreadable even when its count is known.
	// Separate groups let a client discover each kind without a combined read.
	if named != 0 && indexed != 0 {
		entry.runtime.grouped = true

		return entry
	}

	length := named
	if named == 0 {
		length = indexed
	}

	// Unknown counts use a continuation instead of a range partition.
	entry.runtime.stride = newRangeStride(length, scopeFanout)

	return entry
}

func (v runtimeView) length(kind apidebugger.VariableFilter) int64 {
	switch kind {
	case apidebugger.VariableFilterIndexed:
		return v.indexed
	case apidebugger.VariableFilterNamed:
		return v.named
	default:
		// Called for combined source reads only after both counts fit a direct view.
		return v.indexed + v.named
	}
}

func (v runtimeView) immediate(count int64) *int {
	switch {
	case count < 0 && !v.grouped:
		return nil
	case count == 0:
		return &noChildren
	case v.grouped || count == 1:
		return &oneChild
	default:
		return new(int(v.stride.count(count)))
	}
}

func (e handleEntry) runtimeVariables(ctx context.Context, selection variableSelection, batch *handleBatch, options clientOptions, read runtimePageReader) ([]inspectionVariable, error) {
	v := e.runtime
	kind := apidebugger.VariableFilter(selection.filter)

	if v.grouped {
		return e.groups(selection, batch, options)
	}

	if kind != apidebugger.VariableFilterAll && v.length(kind) == 0 {
		return []inspectionVariable{}, nil
	}

	// Virtual nodes address one source sequence. A direct root forwards the
	// requested filter, including a combined view that the producer may reject.
	if kind == apidebugger.VariableFilterAll && (e.kind != variableHandle || v.stride != 0 || v.named < 0 || v.indexed < 0) {
		switch {
		case v.named == 0:
			kind = apidebugger.VariableFilterIndexed
		case v.indexed == 0:
			kind = apidebugger.VariableFilterNamed
		}
	}

	length := v.length(kind)
	if length < 0 {
		return e.continuation(ctx, selection, kind, batch, options, read)
	}

	start, end := selection.bounds(v.stride.count(length))
	if start == end {
		return []inspectionVariable{}, nil
	}

	if v.stride != 0 {
		result := make([]inspectionVariable, 0, end-start)
		for i := start; i < end; i++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			span := v.stride.interval(i, length)
			first := e.first + span.offset

			node, err := e.node(batch, runtimeRangeHandle, kind, first, span.length, false, span.label(e.first))
			if err != nil {
				return nil, err
			}

			result = append(result, node)
		}

		return result, nil
	}

	if end-start > maxInspectionItems {
		return nil, errInspectionItems
	}

	page := apidebugger.VariablePage{Filter: kind, Start: e.first + start, Count: end - start}

	children, err := e.readPage(page, true, read)
	if err != nil {
		return nil, err
	}

	return batch.variables(ctx, children, false, options)
}

func (e handleEntry) groups(selection variableSelection, batch *handleBatch, options clientOptions) ([]inspectionVariable, error) {
	kinds := []apidebugger.VariableFilter{apidebugger.VariableFilterNamed, apidebugger.VariableFilterIndexed}

	if selection.filter != "" {
		kinds = []apidebugger.VariableFilter{apidebugger.VariableFilter(selection.filter)}
	}

	start, end := selection.bounds(int64(len(kinds)))
	result := make([]inspectionVariable, 0, end-start)
	for _, kind := range kinds[start:end] {
		label := "Named"

		if kind == apidebugger.VariableFilterIndexed {
			label = "Indexed"
		}

		node, err := e.node(batch, runtimeGroupHandle, kind, 0, e.runtime.length(kind), options.variablePaging, label)
		if err != nil {
			return nil, err
		}

		result = append(result, node)
	}

	return result, nil
}

func (e handleEntry) node(batch *handleBatch, nodeKind handleKind, filter apidebugger.VariableFilter, first, length int64, paging bool, name string) (inspectionVariable, error) {
	key := handleKey{kind: nodeKind, reference: e.reference, filter: filter, first: first, length: length}
	named, indexed := length, int64(0)

	if filter == apidebugger.VariableFilterIndexed {
		named, indexed = 0, length
	}

	child := newRuntimeEntry(key, named, indexed, paging)

	id, err := batch.stage(child)
	if err != nil {
		return inspectionVariable{}, err
	}

	return inspectionVariable{
		Variable: protocol.Variable{
			Name: name, VariablesReference: id,
			PresentationHint: &protocol.VariablePresentationHint{Kind: "virtual"},
		},
		Named: child.runtime.immediate(named), Indexed: child.runtime.immediate(indexed),
	}, nil
}

// The possible continuation occupies the slot after the bounded source window.
// When only that slot is requested, reading the last source position proves
// the window is full without reading its prefix or probing the following page.
func (e handleEntry) continuation(ctx context.Context, selection variableSelection, kind apidebugger.VariableFilter, batch *handleBatch, options clientOptions, read runtimePageReader) ([]inspectionVariable, error) {
	width := min(int64(scopeFanout), math.MaxInt64-e.first)

	limit := width
	if e.first+width < math.MaxInt64 {
		limit++
	}

	start, end := selection.bounds(limit)
	if start == end {
		return []inspectionVariable{}, nil
	}

	first := min(start, width-1)
	page := apidebugger.VariablePage{Filter: kind, Start: e.first + first, Count: min(end, width) - first}

	children, err := e.readPage(page, false, read)
	if err != nil {
		return nil, err
	}

	full := int64(len(children)) == page.Count

	if start == width && full {
		// Validate the proof row like any other hosted result, without issuing
		// a DAP handle for a child the client did not request.
		var size inspectionSize
		if err := size.add(children[0].Name); err != nil {
			return nil, err
		}

		if _, _, err := newValueDescription(children[0].Value, options, &size); err != nil {
			return nil, err
		}

		children = nil
	}

	rows, err := batch.variables(ctx, children, false, options)
	if err != nil {
		return nil, err
	}

	if end > width && full {
		next := e.first + width

		node, err := e.node(batch, continuationHandle, kind, next, -1, false, fmt.Sprintf("[%d…]", next))
		if err != nil {
			return nil, err
		}

		rows = append(rows, node)
	}

	return rows, nil
}

func (e handleEntry) readPage(page apidebugger.VariablePage, exact bool, read runtimePageReader) ([]apidebugger.Variable, error) {
	children, err := read(page)
	if err != nil {
		return nil, err
	}

	n := int64(len(children))
	if n > page.Count || (exact && n != page.Count) {
		return nil, errors.New("debugger returned an inconsistent variable page length")
	}

	if page.Filter == apidebugger.VariableFilterNamed {
		return children, nil
	}

	var digits [20]byte
	for i, child := range children {
		index := page.Start + int64(i)
		if page.Filter == apidebugger.VariableFilterAll {
			index -= e.runtime.named
		}

		if index >= 0 && child.Name != string(strconv.AppendInt(digits[:0], index, 10)) {
			return nil, errors.New("debugger returned an invalid indexed child name")
		}
	}

	return children, nil
}
