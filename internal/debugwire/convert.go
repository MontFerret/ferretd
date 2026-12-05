package debugwire

import (
	"bytes"
	"errors"

	"github.com/MontFerret/api"
	"github.com/MontFerret/api/debugger"
	"github.com/MontFerret/api/diagnostics"
	"github.com/MontFerret/api/source"

	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
)

// ErrMalformed reports a missing or invalid field in a debug protocol value.
var ErrMalformed = errors.New("malformed debug protocol value")

// Decode converts an ordered slice and discards the result on a malformed item.
func Decode[T, U any](items []T, decode func(T) (U, error)) ([]U, error) {
	result := make([]U, len(items))
	for i, item := range items {
		value, err := decode(item)
		if err != nil {
			return nil, err
		}

		result[i] = value
	}

	return result, nil
}

// Encode converts the items of an ordered slice.
func Encode[T, U any](items []T, encode func(T) U) []U {
	result := make([]U, len(items))
	for i, item := range items {
		result[i] = encode(item)
	}

	return result
}

// Int validates that a signed wire value fits the host integer width.
func Int(value int64) (int, error) {
	result := int(value)
	if int64(result) != value {
		return 0, ErrMalformed
	}

	return result, nil
}

// Position encodes a native source position.
func Position(value source.Position) *debugv1.Position {
	return &debugv1.Position{Line: int64(value.Line), Column: int64(value.Column)}
}

// FromPosition decodes a native source position.
func FromPosition(value *debugv1.Position) (source.Position, error) {
	if value == nil {
		return source.Position{}, ErrMalformed
	}

	line, lineErr := Int(value.Line)
	column, columnErr := Int(value.Column)

	return source.Position{Line: line, Column: column}, errors.Join(lineErr, columnErr)
}

// Location encodes a native source location.
func Location(value source.Location) *debugv1.Location {
	return &debugv1.Location{SourceName: value.SourceName, Position: Position(value.Position)}
}

// FromLocation decodes a native source location.
func FromLocation(value *debugv1.Location) (source.Location, error) {
	if value == nil {
		return source.Location{}, ErrMalformed
	}

	position, err := FromPosition(value.Position)

	return source.Location{SourceName: value.SourceName, Position: position}, err
}

// Range encodes a source location and span.
func Range(value source.Range) *debugv1.Range {
	return &debugv1.Range{Location: Location(value.Location), Start: int64(value.Span.Start), End: int64(value.Span.End)}
}

// FromRange decodes a source location and span.
func FromRange(value *debugv1.Range) (source.Range, error) {
	if value == nil {
		return source.Range{}, ErrMalformed
	}

	location, locationErr := FromLocation(value.Location)
	start, startErr := Int(value.Start)
	end, endErr := Int(value.End)

	return source.Range{Location: location, Span: source.Span{Start: start, End: end}}, errors.Join(locationErr, startErr, endErr)
}

func bindingMode(mode debugger.BreakpointBindingMode) debugv1.BindingMode {
	switch mode {
	case debugger.BreakpointBindNextExecutableInSource:
		return debugv1.BindingMode_BINDING_MODE_NEXT_EXECUTABLE_IN_SOURCE
	case debugger.BreakpointBindExact:
		return debugv1.BindingMode_BINDING_MODE_EXACT
	case debugger.BreakpointBindNextExecutableInFunction:
		return debugv1.BindingMode_BINDING_MODE_NEXT_EXECUTABLE_IN_FUNCTION
	default:
		return debugv1.BindingMode_BINDING_MODE_UNSPECIFIED
	}
}

func fromBindingMode(mode debugv1.BindingMode) (debugger.BreakpointBindingMode, error) {
	switch mode {
	case debugv1.BindingMode_BINDING_MODE_NEXT_EXECUTABLE_IN_SOURCE:
		return debugger.BreakpointBindNextExecutableInSource, nil
	case debugv1.BindingMode_BINDING_MODE_EXACT:
		return debugger.BreakpointBindExact, nil
	case debugv1.BindingMode_BINDING_MODE_NEXT_EXECUTABLE_IN_FUNCTION:
		return debugger.BreakpointBindNextExecutableInFunction, nil
	default:
		return 0, ErrMalformed
	}
}

// BreakpointRequest encodes one requested breakpoint position and binding policy.
func BreakpointRequest(value debugger.BreakpointRequest) *debugv1.BreakpointRequest {
	return &debugv1.BreakpointRequest{Position: Position(value.Position), BindingMode: bindingMode(value.Options.BindingMode)}
}

// FromBreakpointRequest validates and decodes a breakpoint request.
func FromBreakpointRequest(value *debugv1.BreakpointRequest) (debugger.BreakpointRequest, error) {
	if value == nil {
		return debugger.BreakpointRequest{}, ErrMalformed
	}

	position, positionErr := FromPosition(value.Position)
	mode, modeErr := fromBindingMode(value.BindingMode)

	return debugger.BreakpointRequest{Position: position, Options: debugger.BreakpointOptions{BindingMode: mode}}, errors.Join(positionErr, modeErr)
}

// Breakpoint encodes the requested and resolved locations and runtime identities.
func Breakpoint(value debugger.Breakpoint) *debugv1.Breakpoint {
	return &debugv1.Breakpoint{
		Id: int64(value.ID), PointId: int64(value.PointID), FunctionId: int64(value.FunctionID),
		RequestedLocation: Location(value.RequestedLocation), Location: Range(value.Location),
		BindingMode: bindingMode(value.BindingMode), Bound: value.Bound,
	}
}

// FromBreakpoint decodes a resolved or unbound breakpoint.
func FromBreakpoint(value *debugv1.Breakpoint) (debugger.Breakpoint, error) {
	if value == nil || value.Id <= 0 {
		return debugger.Breakpoint{}, ErrMalformed
	}

	id, idErr := Int(value.Id)
	point, pointErr := Int(value.PointId)
	function, functionErr := Int(value.FunctionId)
	requested, requestedErr := FromLocation(value.RequestedLocation)
	location, locationErr := FromRange(value.Location)
	mode, modeErr := fromBindingMode(value.BindingMode)
	result := debugger.Breakpoint{
		ID: debugger.BreakpointID(id), PointID: debugger.PointID(point), FunctionID: debugger.FunctionID(function),
		RequestedLocation: requested, Location: location, BindingMode: mode, Bound: value.Bound,
	}

	return result, errors.Join(idErr, pointErr, functionErr, requestedErr, locationErr, modeErr)
}

// Frame encodes one canonical stack frame.
func Frame(value debugger.Frame) *debugv1.Frame {
	return &debugv1.Frame{Name: value.Name, FunctionId: int64(value.FunctionID), Location: Location(value.Location)}
}

// FromFrame decodes one canonical stack frame.
func FromFrame(value *debugv1.Frame) (debugger.Frame, error) {
	if value == nil {
		return debugger.Frame{}, ErrMalformed
	}

	function, functionErr := Int(value.FunctionId)
	location, locationErr := FromLocation(value.Location)

	return debugger.Frame{Name: value.Name, FunctionID: debugger.FunctionID(function), Location: location}, errors.Join(functionErr, locationErr)
}

// Value encodes the canonical value summary and optional counts.
func Value(value debugger.Value) *debugv1.Value {
	return &debugv1.Value{Type: value.Type, Display: value.Display, Reference: int64(value.Reference), IndexedCount: value.IndexedCount, NamedCount: value.NamedCount}
}

// FromValue decodes the value summary while preserving count presence.
func FromValue(value *debugv1.Value) (debugger.Value, error) {
	if value == nil || value.Reference < 0 || value.GetNamedCount() < 0 || value.GetIndexedCount() < 0 {
		return debugger.Value{}, ErrMalformed
	}

	ref, err := Int(value.Reference)

	return debugger.Value{
		Type: value.Type, Display: value.Display, Reference: debugger.ValueReference(ref),
		IndexedCount: value.IndexedCount, NamedCount: value.NamedCount,
	}, err
}

// Variable encodes one variable and its metadata.
func Variable(value debugger.Variable) *debugv1.Variable {
	return &debugv1.Variable{Name: value.Name, Value: Value(value.Value), Mutable: value.Mutable, Param: value.Param}
}

// FromVariable decodes one variable and its metadata.
func FromVariable(value *debugv1.Variable) (debugger.Variable, error) {
	if value == nil {
		return debugger.Variable{}, ErrMalformed
	}

	described, err := FromValue(value.Value)

	return debugger.Variable{Name: value.Name, Value: described, Mutable: value.Mutable, Param: value.Param}, err
}

// Page encodes the requested variable interval and filter.
func Page(value debugger.VariablePage) *debugv1.VariablePage {
	var filter debugv1.VariableFilter
	switch value.Filter {
	case debugger.VariableFilterAll:
		filter = debugv1.VariableFilter_VARIABLE_FILTER_ALL
	case debugger.VariableFilterNamed:
		filter = debugv1.VariableFilter_VARIABLE_FILTER_NAMED
	case debugger.VariableFilterIndexed:
		filter = debugv1.VariableFilter_VARIABLE_FILTER_INDEXED
	}

	return &debugv1.VariablePage{Filter: filter, Start: value.Start, Count: value.Count}
}

// FromPage validates and decodes the requested variable page.
func FromPage(value *debugv1.VariablePage) (debugger.VariablePage, error) {
	if value == nil {
		return debugger.VariablePage{}, nil
	}

	var filter debugger.VariableFilter
	switch value.Filter {
	case debugv1.VariableFilter_VARIABLE_FILTER_ALL:
		filter = debugger.VariableFilterAll
	case debugv1.VariableFilter_VARIABLE_FILTER_NAMED:
		filter = debugger.VariableFilterNamed
	case debugv1.VariableFilter_VARIABLE_FILTER_INDEXED:
		filter = debugger.VariableFilterIndexed
	default:
		return debugger.VariablePage{}, debugger.ErrInvalidVariablePage
	}

	page := debugger.VariablePage{Filter: filter, Start: value.Start, Count: value.Count}
	_, err := page.Normalize()

	return page, err
}

// Content encodes detached output and its length descriptor.
func Content(value *api.Content) *debugv1.Content {
	if value == nil {
		return nil
	}

	return &debugv1.Content{
		ContentType: value.Metadata.ContentType, Length: value.Metadata.Length,
		LengthKnown: value.Metadata.LengthKnown, Data: bytes.Clone(value.Data),
	}
}

// FromContent decodes and detaches received output.
func FromContent(value *debugv1.Content) (*api.Content, error) {
	if value == nil {
		return nil, nil
	}

	if value.LengthKnown && (value.Length < 0 || int64(len(value.Data)) > value.Length) {
		return nil, ErrMalformed
	}

	return &api.Content{
		Metadata: api.Metadata{ContentType: value.ContentType, Length: value.Length, LengthKnown: value.LengthKnown},
		Data:     bytes.Clone(value.Data),
	}, nil
}

// Diagnostic encodes native diagnostics and their original annotations.
func Diagnostic(value diagnostics.Diagnostic) *debugv1.Diagnostic {
	return &debugv1.Diagnostic{
		SourceName: value.Source.Name, Kind: string(value.Kind), Message: value.Message, Hint: value.Hint, Note: value.Note,
		Annotations: Encode(value.Annotations, func(annotation diagnostics.Annotation) *debugv1.Annotation {
			result := &debugv1.Annotation{Range: Range(annotation.Range), Primary: annotation.Primary}
			if annotation.Message != "" {
				result.Message = &annotation.Message
			}

			return result
		}),
	}
}

// FromDiagnostic decodes diagnostic annotations in their original order.
func FromDiagnostic(value *debugv1.Diagnostic) (diagnostics.Diagnostic, error) {
	if value == nil {
		return diagnostics.Diagnostic{}, ErrMalformed
	}

	annotations, err := Decode(value.Annotations, func(annotation *debugv1.Annotation) (diagnostics.Annotation, error) {
		if annotation == nil {
			return diagnostics.Annotation{}, ErrMalformed
		}

		location, err := FromRange(annotation.Range)

		return diagnostics.Annotation{Range: location, Message: annotation.GetMessage(), Primary: annotation.Primary}, err
	})

	return diagnostics.Diagnostic{
		Source: source.Source{Name: value.SourceName}, Kind: diagnostics.Kind(value.Kind), Message: value.Message,
		Hint: value.Hint, Note: value.Note, Annotations: annotations,
	}, err
}
