package debugwire

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/MontFerret/api"
	"github.com/MontFerret/api/debugger"
	"github.com/MontFerret/api/source"

	debugv1 "github.com/MontFerret/ferretd/gen/ferretd/debug/v1"
)

func TestDebugWirePresenceAndLocations(t *testing.T) {
	point := debugger.Breakpoint{
		ID: 32, FunctionID: debugger.NoFunction, PointID: 19, BindingMode: debugger.BreakpointBindNextExecutableInFunction,
		RequestedLocation: source.Location{SourceName: "/root/雪.fql", Position: source.Position{Line: 0, Column: -1}},
		Location: source.Range{
			Location: source.Location{SourceName: "/root/雪.fql", Position: source.Position{Line: 0, Column: 0}},
			Span:     source.Span{Start: 0, End: 3},
		},
		Bound: true,
	}
	wirePoint := new(debugv1.Breakpoint)
	roundTripDebugWire(t, Breakpoint(point), wirePoint)

	if actual, err := FromBreakpoint(wirePoint); err != nil || actual != point {
		t.Fatalf("breakpoint = %+v, %v", actual, err)
	}

	value := new(debugv1.Value)
	roundTripDebugWire(t, Value(debugger.Value{Display: "[…]", Reference: 7, IndexedCount: new(int64(0))}), value)

	if actual, err := FromValue(value); err != nil || actual.IndexedCount == nil || *actual.IndexedCount != 0 || actual.NamedCount != nil {
		t.Fatalf("count presence = %+v, %v", actual, err)
	}

	for _, data := range [][]byte{nil, {}, {0xff, 0x00}} {
		wire := new(debugv1.Content)
		roundTripDebugWire(t, Content(&api.Content{Data: data, Metadata: api.Metadata{ContentType: "application/octet-stream", Length: 12, LengthKnown: true}}), wire)

		actual, err := FromContent(wire)
		if err != nil || !bytes.Equal(actual.Data, data) || (actual.Data == nil) != (data == nil) ||
			actual.Metadata.Length != 12 || !actual.Metadata.LengthKnown {
			t.Fatalf("content = %+v, %v", actual, err)
		}
	}

	if absent, err := FromContent(nil); err != nil || absent != nil {
		t.Fatalf("absent output = %+v, %v", absent, err)
	}
}

func roundTripDebugWire(t *testing.T, value, output proto.Message) {
	t.Helper()

	encoded, err := proto.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	if err := proto.Unmarshal(encoded, output); err != nil {
		t.Fatal(err)
	}
}
