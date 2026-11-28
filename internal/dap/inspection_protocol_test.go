package dap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	protocol "github.com/google/go-dap"
	"github.com/rs/zerolog"

	apidebugger "github.com/MontFerret/api/debugger"
	"github.com/MontFerret/ferret/v2/uapi"
)

func stoppedInspectionClient(t *testing.T, d *breakpointDebugger, options Options, types bool) *testClient {
	t.Helper()

	native, err := uapi.New("test")
	if err != nil {
		t.Fatal(err)
	}

	client := newTestClientWithRuntime(t, options, &breakpointRuntime{Runtime: native, debugger: d})
	client.sendRawRequest("initialize", fmt.Sprintf(`{"supportsVariableType":%t}`, types))

	if response, ok := client.read().(*protocol.InitializeResponse); !ok || !response.Success {
		t.Fatalf("initialize = %#v", response)
	}

	root := t.TempDir()
	launchDAP(t, client, writeDAPProgram(t, root, "RETURN 1"), root, true)
	completePendingDAPLaunch(t, client)

	return client
}

func inspectionLocalScope(t *testing.T, client *testClient) int {
	t.Helper()
	client.sendRawRequest("stackTrace", `{"threadId":1,"levels":1}`)
	frame := client.read().(*protocol.StackTraceResponse).Body.StackFrames[0].Id
	client.sendRawRequest("scopes", fmt.Sprintf(`{"frameId":%d}`, frame))

	return client.read().(*protocol.ScopesResponse).Body.Scopes[0].VariablesReference
}

func TestInspectionErrorResponseBudget(t *testing.T) {
	d := &breakpointDebugger{evaluateFn: func(_ context.Context, _ int, expression string) (apidebugger.Value, error) {
		switch expression {
		case "large":
			return apidebugger.Value{}, errors.New(strings.Repeat("x", maxInspectionBytes/2+1))
		case "escaped":
			return apidebugger.Value{}, errors.New(strings.Repeat("<", maxInspectionBytes/12+1))
		default:
			return apidebugger.Value{}, errors.New("unknown binding")
		}
	}}
	client := stoppedInspectionClient(t, d, Options{}, false)
	scope := inspectionLocalScope(t, client)

	for _, test := range []struct{ expression, want string }{
		{"ordinary", "unknown binding"}, {"large", errInspectionSize.Error()}, {"escaped", errInspectionSize.Error()},
	} {
		request := client.sendRawRequest("evaluate", fmt.Sprintf(`{"expression":%q}`, test.expression))
		reply := client.read()
		assertDAPFailure(t, reply, "evaluate", test.want)

		if reply.(*protocol.ErrorResponse).RequestSeq != request.Seq {
			t.Fatal("failure lost the request sequence")
		}
	}

	client.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, scope))

	if reply, ok := client.read().(*protocol.VariablesResponse); !ok || !reply.Success {
		t.Fatalf("previously published scope after failed inspections = %#v", reply)
	}

	client.disconnect()
}

func TestInspectionTypeBudget(t *testing.T) {
	for _, types := range []bool{false, true} {
		t.Run(fmt.Sprintf("types=%t", types), func(t *testing.T) {
			values := []apidebugger.Variable{
				{Name: "large", Value: apidebugger.Value{Display: "value", Type: strings.Repeat("T", maxInspectionBytes-1), Reference: 5}},
				{Name: "invalid", Value: apidebugger.Value{Display: "value", Type: "\xff"}},
			}
			d := &breakpointDebugger{
				evaluateFn: func(_ context.Context, _ int, expression string) (apidebugger.Value, error) {
					if expression == "invalid" {
						return values[1].Value, nil
					}

					return values[0].Value, nil
				},
				frameLocalsFn: func(context.Context, int) ([]apidebugger.Variable, error) { return values[:1], nil },
			}
			client := stoppedInspectionClient(t, d, Options{}, types)
			scope := inspectionLocalScope(t, client)

			for _, request := range []struct{ command, args string }{
				{"variables", fmt.Sprintf(`{"variablesReference":%d}`, scope)}, {"evaluate", `{"expression":"large"}`},
			} {
				client.sendRawRequest(request.command, request.args)

				if types {
					assertDAPFailure(t, client.read(), request.command, errInspectionSize.Error())

					continue
				}

				reply := client.readRaw()
				if string(reply["success"]) != "true" {
					t.Fatalf("%s failed with hidden type", request.command)
				}

				var body map[string]json.RawMessage
				if err := json.Unmarshal(reply["body"], &body); err != nil {
					t.Fatal(err)
				}

				if request.command == "variables" {
					var rows []map[string]json.RawMessage
					if err := json.Unmarshal(body["variables"], &rows); err != nil || len(rows) != 1 {
						t.Fatalf("variables = %d rows, %v", len(rows), err)
					}

					body = rows[0]
				}

				if body["type"] != nil || body["variablesReference"] == nil {
					t.Fatal("hidden type changed the expandable value's presentation")
				}
			}

			client.sendRawRequest("evaluate", `{"expression":"invalid"}`)
			assertDAPFailure(t, client.read(), "evaluate", errInspectionText.Error())
			client.disconnect()
		})
	}
}

func TestInspectionDeepStackPages(t *testing.T) {
	const depth = 1001
	d := &breakpointDebugger{}
	d.framesFn = func(ctx context.Context) ([]apidebugger.Frame, error) {
		actual, err := d.Session.Frames(ctx)
		if err != nil {
			return nil, err
		}

		frames := make([]apidebugger.Frame, depth)
		for i := range frames {
			frames[i] = actual[0]
			frames[i].Name = strconv.Itoa(i)
		}

		return frames, nil
	}
	client := stoppedInspectionClient(t, d, Options{}, false)
	client.sendRawRequest("stackTrace", `{"threadId":1}`)
	assertDAPFailure(t, client.read(), "stackTrace", errInspectionItems.Error())

	page := func(start, levels, want int) []protocol.StackFrame {
		t.Helper()
		client.sendRawRequest("stackTrace", fmt.Sprintf(`{"threadId":1,"startFrame":%d,"levels":%d}`, start, levels))

		body := client.read().(*protocol.StackTraceResponse).Body
		if body.TotalFrames != depth || len(body.StackFrames) != want {
			t.Fatalf("page at %d = %d of %d frames", start, len(body.StackFrames), body.TotalFrames)
		}

		for i, frame := range body.StackFrames {
			if frame.Name != strconv.Itoa(start+i) || frame.Id <= 0 {
				t.Fatalf("frame at %d = %+v", start+i, frame)
			}
		}

		return body.StackFrames
	}
	first := page(0, 1000, 1000)

	last := page(999, 20, 2)
	if first[999].Id != last[0].Id || last[0].Id == last[1].Id {
		t.Fatal("overlapping pages did not preserve frame identity")
	}

	client.disconnect()
}

func TestCachedInspectionAfterWatchFailureBeforeCancellation(t *testing.T) {
	// Stop dispatch at the request trace, after ingress has installed its cancel function.
	var gate atomic.Bool
	admitted, resume := make(chan struct{}), make(chan struct{})
	logger := zerolog.New(io.Discard).Hook(zerolog.HookFunc(func(_ *zerolog.Event, _ zerolog.Level, msg string) {
		if msg == "DAP request" && gate.Swap(false) {
			close(admitted)
			select {
			case <-resume:
			case <-t.Context().Done():
			}
		}
	}))
	d := &breakpointDebugger{frameLocalsFn: func(context.Context, int) ([]apidebugger.Variable, error) {
		return []apidebugger.Variable{{Name: "child", Value: apidebugger.Value{Reference: 1}}}, nil
	}}
	client := stoppedInspectionClient(t, d, Options{Logger: &logger}, false)
	scope := inspectionLocalScope(t, client)
	gate.Store(true)
	client.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, scope))
	awaitDAPSignal(t, admitted)

	s := client.server
	known, release := make(chan struct{}), make(chan struct{})
	s.stateMu.Lock()
	cancel := s.activeCancel
	s.activeCancel = func(err error) {
		close(known)
		select {
		case <-release:
		case <-t.Context().Done():
		}

		cancel(err)
	}
	s.stateMu.Unlock()

	s.handles.mu.Lock()
	next := s.handles.next
	s.handles.mu.Unlock()
	lost := errors.New("debug watch failed")
	go s.failWatch(lost)
	awaitDAPSignal(t, known)
	close(resume)
	assertDAPFailure(t, client.read(), "variables", lost.Error())
	close(release)

	if _, ok := client.read().(*protocol.OutputEvent); !ok {
		t.Fatal("missing watch failure output")
	}

	if _, ok := client.read().(*protocol.TerminatedEvent); !ok {
		t.Fatal("missing terminated event")
	}

	select {
	case err := <-client.done:
		if !errors.Is(err, lost) {
			t.Fatalf("adapter result = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not settle the watch failure")
	}

	if s.handles.next != next {
		t.Fatal("cached response published a new handle after watch failure")
	}
}
