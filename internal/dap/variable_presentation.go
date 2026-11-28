package dap

import (
	"context"
	"errors"
	"unicode/utf8"

	protocol "github.com/google/go-dap"

	apidebugger "github.com/MontFerret/api/debugger"
)

const (
	maxInspectionItems = 1000
	maxInspectionBytes = 4 << 20
)

var (
	errInspectionSize  = errors.New("DAP inspection response exceeds the byte limit")
	errInspectionItems = errors.New("DAP inspection response exceeds the item limit")
	errInspectionText  = errors.New("invalid UTF-8 in debugger inspection metadata")
)

// Charge unescaped bytes before allocating protocol strings or encoding JSON.
// The writer also checks the exact size including escapes and the envelope.
type inspectionSize int

func (size *inspectionSize) add(fields ...string) error {
	for _, field := range fields {
		if len(field) > maxInspectionBytes-int(*size) {
			return errInspectionSize
		}

		if !utf8.ValidString(field) {
			return errInspectionText
		}

		*size += inspectionSize(len(field))
	}

	return nil
}

// addValue validates producer text and charges only the type the client will see.
func (size *inspectionSize) addValue(value apidebugger.Value, options clientOptions) (string, error) {
	if options.variableType {
		return value.Type, size.add(value.Display, value.Type)
	}

	if !utf8.ValidString(value.Type) {
		return "", errInspectionText
	}

	return "", size.add(value.Display)
}

// describe projects the shallow value and establishes its immediate view without a child read.
func (b *handleBatch) describe(value apidebugger.Value, options clientOptions, size *inspectionSize) (inspectionVariable, error) {
	row, entry, err := newValueDescription(value, options, size)
	if err != nil || entry.reference == 0 {
		return row, err
	}

	id, err := b.stage(entry)
	if err != nil {
		return inspectionVariable{}, err
	}

	row.VariablesReference = id

	return row, nil
}

func newValueDescription(value apidebugger.Value, options clientOptions, size *inspectionSize) (inspectionVariable, handleEntry, error) {
	semanticType, err := size.addValue(value, options)
	if err != nil {
		return inspectionVariable{}, handleEntry{}, err
	}

	row := inspectionVariable{Variable: protocol.Variable{Value: value.Display, Type: semanticType}}
	named, indexed := int64(-1), int64(-1)

	if value.NamedCount != nil {
		named = *value.NamedCount
		if named < 0 {
			return inspectionVariable{}, handleEntry{}, errInvalidCounts
		}
	}

	if value.IndexedCount != nil {
		indexed = *value.IndexedCount
		if indexed < 0 {
			return inspectionVariable{}, handleEntry{}, errInvalidCounts
		}
	}

	if value.Reference == 0 {
		if named == 0 {
			row.Named = &noChildren
		}

		if indexed == 0 {
			row.Indexed = &noChildren
		}

		return row, handleEntry{}, nil
	}

	if !value.Reference.Valid() {
		return inspectionVariable{}, handleEntry{}, apidebugger.ErrInvalidValueReference
	}

	if named == 0 && indexed == 0 {
		return inspectionVariable{}, handleEntry{}, errInvalidCounts
	}

	entry := newRuntimeEntry(handleKey{kind: variableHandle, reference: value.Reference}, named, indexed, options.variablePaging)
	row.Named = entry.runtime.immediate(named)
	row.Indexed = entry.runtime.immediate(indexed)

	return row, entry, nil
}

func (b *handleBatch) variables(ctx context.Context, variables []apidebugger.Variable, bindings bool, options clientOptions) ([]inspectionVariable, error) {
	if len(variables) > maxInspectionItems {
		return nil, errInspectionItems
	}

	var size inspectionSize
	result := make([]inspectionVariable, 0, len(variables))
	for _, variable := range variables {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if err := size.add(variable.Name); err != nil {
			return nil, err
		}

		presented, err := b.describe(variable.Value, options, &size)
		if err != nil {
			return nil, err
		}

		presented.Name = variable.Name

		if bindings {
			presented.EvaluateName = bindingExpression(variable)
			if err := size.add(presented.EvaluateName); err != nil {
				return nil, err
			}
		}

		result = append(result, presented)
	}

	return result, nil
}
