package dap

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	protocol "github.com/google/go-dap"

	apidebugger "github.com/MontFerret/api/debugger"
	"github.com/MontFerret/ferret/v2"
	"github.com/MontFerret/ferret/v2/pkg/runtime"
	"github.com/MontFerret/ferret/v2/uapi"
)

type (
	inspectionFixture struct {
		*testClient
		calls    atomic.Int64
		last     atomic.Value
		stopHost func()
	}
	inspectionProvider struct {
		runtime.Value
		info  runtime.DebugChildrenInfo
		reads atomic.Int64
		child func(context.Context, apidebugger.VariableFilter, int64) (string, runtime.Value, bool, error)
	}
)

func (p *inspectionProvider) DebugChildrenInfo() runtime.DebugChildrenInfo { return p.info }
func (p *inspectionProvider) DebugInfo() runtime.DebugInfo {
	return runtime.DebugInfo{TypeName: "TestRows", Display: "rows"}
}
func (p *inspectionProvider) DebugChildAt(ctx context.Context, k apidebugger.VariableFilter, i int64) (string, runtime.Value, bool, error) {
	p.reads.Add(1)

	return p.child(ctx, k, i)
}

func newInspectionFixture(t testing.TB, mode string, paging bool, query string, value runtime.Value, d *breakpointDebugger) *inspectionFixture {
	t.Helper()
	f := new(inspectionFixture)
	read := d.variablesFn
	d.variablesFn = func(ctx context.Context, ref apidebugger.ValueReference, page apidebugger.VariablePage) ([]apidebugger.Variable, error) {
		f.calls.Add(1)
		f.last.Store(page)

		if read != nil {
			return read(ctx, ref, page)
		}

		return d.Session.Variables(ctx, ref, page)
	}
	register := ferret.WithFunctionsRegistrar(func(ns runtime.Namespace) {
		ns.Function().A0().Add("TEST_VALUE", func(context.Context) (runtime.Value, error) { return value, nil })
	})

	native, err := uapi.New("test", register)
	if err != nil {
		t.Fatal(err)
	}

	if mode == "wire" {
		f.testClient, f.stopHost = wireDebugClientWithHost(t, d, native)
	} else {
		f.testClient = newTestClientWithRuntime(t, Options{}, &breakpointRuntime{Runtime: native, debugger: d})
	}

	f.sendRawRequest("initialize", fmt.Sprintf(`{"supportsVariablePaging":%t,"supportsVariableType":true}`, paging))
	f.read()
	root := t.TempDir()
	path := writeDAPProgram(t, root, query)
	launchDAP(t, f.testClient, path, root, false)
	f.send(&protocol.SetBreakpointsRequest{Request: f.request("setBreakpoints"), Arguments: protocol.SetBreakpointsArguments{Source: protocol.Source{Path: path}, Breakpoints: []protocol.SourceBreakpoint{{Line: strings.Count(query, "\n") + 1}}}})

	if msg := f.read().(*protocol.SetBreakpointsResponse); !msg.Body.Breakpoints[0].Verified {
		t.Fatal("unbound breakpoint")
	}

	f.sendRawRequest("configurationDone", "{}")

	if _, ok := f.read().(*protocol.ConfigurationDoneResponse); !ok {
		t.Fatal("configuration failed")
	}

	if _, ok := f.read().(*protocol.LaunchResponse); !ok {
		t.Fatal("launch failed")
	}

	// Compiled FQL may build a million-row dataset before reaching this breakpoint.
	if msg, ok := f.readWithin(60 * time.Second).(*protocol.StoppedEvent); !ok || msg.Body.Reason != "breakpoint" {
		t.Fatalf("expected breakpoint stop, got %#v", msg)
	}

	return f
}

func (f *inspectionFixture) evaluate(expression string) evaluateResponse {
	f.t.Helper()
	f.sendRawRequest("evaluate", fmt.Sprintf(`{"context":"watch","expression":%q}`, expression))
	msg := f.readRaw()
	var result evaluateResponse

	if string(msg["success"]) != "true" {
		f.t.Fatalf("evaluate %q: %s", expression, msg["message"])
	}

	if err := json.Unmarshal(msg["body"], &result.Body); err != nil {
		f.t.Fatal(err)
	}

	return result
}

func (f *inspectionFixture) page(ref int, kind string, start, count uint32) []inspectionVariable {
	f.t.Helper()
	args := fmt.Sprintf(`{"variablesReference":%d,"start":%d,"count":%d`, ref, start, count)

	if kind != "" {
		args += `,"filter":` + strconv.Quote(kind)
	}

	f.sendRawRequest("variables", args+"}")

	msg := f.readRaw()
	if string(msg["success"]) != "true" {
		f.t.Fatalf("%s: %s", args, msg["message"])
	}

	var result variablesResponse
	if err := json.Unmarshal(msg["body"], &result.Body); err != nil {
		f.t.Fatal(err)
	}

	return result.Body.Variables
}

func (f *inspectionFixture) handlesCount() int {
	f.server.handles.mu.Lock()
	defer f.server.handles.mu.Unlock()

	return len(f.server.handles.entries)
}
