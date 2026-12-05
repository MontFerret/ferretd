package dap

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	protocol "github.com/google/go-dap"

	apidebugger "github.com/MontFerret/api/debugger"
	"github.com/MontFerret/ferretd/internal/debug"
)

func TestInspectionPublicationFences(t *testing.T) {
	client := newTestClient(t)
	initializeDAP(t, client)
	root := t.TempDir()
	launchDAP(t, client, writeDAPProgram(t, root, "LET x = 1\nRETURN x"), root, true)
	completePendingDAPLaunch(t, client)
	s := client.server
	debugID, _ := s.configuredDebug(true)
	client.send(&protocol.StackTraceRequest{Request: client.request("stackTrace"), Arguments: protocol.StackTraceArguments{ThreadId: threadID}})
	frame := client.read().(*protocol.StackTraceResponse).Body.StackFrames[0].Id

	batch, err := s.beginInspection(t.Context(), debugID)
	if err != nil {
		t.Fatal(err)
	}

	ref, err := batch.stage(handleEntry{handleKey: handleKey{kind: variableHandle, reference: 123}})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := s.commitInspection(ctx, &batch); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled commit = %v", err)
	}

	ctx, deadlineCancel := context.WithDeadline(t.Context(), time.Time{})
	t.Cleanup(deadlineCancel)

	if err := s.commitInspection(ctx, &batch); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired commit = %v", err)
	}

	request := client.request("variables")
	response := &variablesResponse{Response: s.response(&request)}

	response.Body.Variables = []inspectionVariable{{Variable: protocol.Variable{Name: strings.Repeat("<", maxInspectionBytes/6+1), VariablesReference: ref}}}
	if data, err := s.prepareInspection(t.Context(), &batch, response); !errors.Is(err, errInspectionSize) || data != nil {
		t.Fatalf("escaped response = %d bytes, %v", len(data), err)
	}

	if _, status := s.handles.lookup(ref); status != handleInvalid {
		t.Fatal("failed response published handle")
	}

	if _, status := s.handles.FrameIndex(frame); status != handleCurrent {
		t.Fatal("previously published frame lost")
	}

	client.send(&protocol.NextRequest{Request: client.request("next"), Arguments: protocol.NextArguments{ThreadId: threadID}})
	client.read()
	client.read()

	if err := s.commitInspection(t.Context(), &batch); !errors.Is(err, errInspectionExpired) {
		t.Fatalf("obsolete commit = %v", err)
	}

	if _, status := s.handles.lookup(ref); status != handleInvalid {
		t.Fatal("replacement stop inherited failed handle")
	}

	client.send(&protocol.StackTraceRequest{Request: client.request("stackTrace"), Arguments: protocol.StackTraceArguments{ThreadId: threadID}})
	newFrame := client.read().(*protocol.StackTraceResponse).Body.StackFrames[0].Id
	// Replay a delayed observation from before the newer inspection.
	s.eventMu.Lock()
	s.handleDebugEvent(t.Context(), debug.Event{Session: debugID, Sequence: batch.stop + 1, Snapshot: debug.SessionSnapshot{State: debug.StateRunning}})
	s.eventMu.Unlock()

	if _, status := s.handles.FrameIndex(newFrame); status != handleCurrent {
		t.Fatal("late running event cleared newer frame")
	}

	client.disconnect()
}

func TestInspectionVariableNamesAndProducerFailures(t *testing.T) {
	table := newHandleTable()
	batch := table.begin("s", 1)
	var values []apidebugger.Variable
	for _, name := range []string{"", "0", "雪", " a.b ", "\uFFFD", "local"} {
		values = append(values, apidebugger.Variable{Name: name, Value: apidebugger.Value{Display: "{}", Type: "Object", Reference: 5}})
	}

	children, err := batch.variables(t.Context(), values, false, clientOptions{variableType: true})
	if err != nil {
		t.Fatal(err)
	}

	for i, child := range children {
		if child.Name != values[i].Name || child.Type != "Object" || child.VariablesReference != children[0].VariablesReference || child.EvaluateName != "" || child.PresentationHint != nil {
			t.Fatalf("child %d = %+v", i, child)
		}
	}

	for _, bad := range []apidebugger.Variable{
		{Name: string([]byte{0xff})},
		{Value: apidebugger.Value{Type: "\xff"}},
		{Value: apidebugger.Value{Reference: -1}},
		{Value: apidebugger.Value{Display: strings.Repeat("a", maxInspectionBytes+1)}},
	} {
		partial := append([]apidebugger.Variable{values[0]}, bad)
		if got, err := batch.variables(t.Context(), partial, false, clientOptions{}); err == nil || got != nil {
			t.Fatalf("invalid producer returned partial page: %v, %v", got, err)
		}
	}

	if len(table.entries) != 0 {
		t.Fatal("failed conversion installed a handle")
	}
}

func TestScopeRangeTraversal(t *testing.T) {
	bindings := make([]apidebugger.Variable, 10_001)
	bindings[9_999].Name = "lastInFirstRange"
	root := newScopeView(bindings, 0, scopeFanout)
	table := newHandleTable()
	key := handleKey{kind: scopeHandle, scope: debug.ScopeParameters}
	read := func(view scopeView, start, count uint32) []inspectionVariable {
		t.Helper()
		batch := table.begin("session", 1)

		rows, err := view.variables(t.Context(), variableSelection{filter: "named", start: start, count: count}, &batch, key, clientOptions{})
		if err != nil {
			t.Fatal(err)
		}

		if err := batch.commit(); err != nil {
			t.Fatal(err)
		}

		return rows
	}

	ranges := read(root, 0, 0)
	if len(ranges) != 2 || ranges[0].Name != "[0–9999]" || ranges[1].Name != "[10000–10000]" {
		t.Fatalf("root = %+v", ranges)
	}

	first, _ := table.lookup(ranges[0].VariablesReference)

	leaf := read(first.view, 99, 20)
	if len(leaf) != 1 || leaf[0].Name != "[9900–9999]" || *leaf[0].Named != 100 {
		t.Fatalf("leaf = %+v", leaf)
	}

	entry, _ := table.lookup(leaf[0].VariablesReference)

	rows := read(entry.view, 99, 0)
	if len(rows) != 1 || rows[0].Name != "lastInFirstRange" {
		t.Fatalf("last binding = %+v", rows)
	}

	if got := read(entry.view, 100, 0); len(got) != 0 {
		t.Fatalf("past end = %v", got)
	}
}
