package dap

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MontFerret/ferretd/internal/debug"

	protocol "github.com/google/go-dap"

	apidebugger "github.com/MontFerret/api/debugger"
	"github.com/MontFerret/ferret/v2/pkg/runtime"
)

const inspectionQuery = "LET results = TEST_VALUE()\nRETURN results"

func TestRuntimeCollectionPages(t *testing.T) {
	const size = 1_000_000
	for _, mode := range []string{"native", "wire"} {
		for _, collection := range []string{"array", "dataset"} {
			t.Run(mode+"/"+collection, func(t *testing.T) {
				query := inspectionQuery
				var value runtime.Value

				if collection == "array" {
					children := make([]runtime.Value, size)
					for i := range children {
						children[i] = runtime.Int(i)
					}

					value = runtime.NewArrayOf(children)
				} else {
					query = "LET results = (FOR n IN 0..999999 RETURN n)\nRETURN results"
				}

				f := newInspectionFixture(t, mode, true, query, value, &breakpointDebugger{})

				root := f.evaluate("results").Body
				if root.Indexed == nil || *root.Indexed != size || root.Named == nil || *root.Named != 0 || root.VariablesReference <= 0 || f.calls.Load() != 0 {
					t.Fatalf("shallow root: %+v, calls %d", root, f.calls.Load())
				}

				ref := root.VariablesReference
				for _, start := range []uint32{0, size / 2, size - 20, size - 10, size + 1} {
					before := f.calls.Load()
					rows := f.page(ref, "indexed", start, 20)

					want := max(0, min(20, size-int(start)))
					if len(rows) != want {
						t.Fatalf("page at %d: %d rows", start, len(rows))
					}

					for i, r := range rows {
						name := strconv.Itoa(int(start) + i)
						if r.Name != name || r.Value != name || r.VariablesReference != 0 {
							t.Fatalf("page at %d: %+v", start, r)
						}
					}

					if want > 0 && (f.calls.Load() != before+1 || f.last.Load().(apidebugger.VariablePage) != (apidebugger.VariablePage{Filter: apidebugger.VariableFilterIndexed, Start: int64(start), Count: int64(want)})) {
						t.Fatalf("hosted page: %v", f.last.Load())
					}
				}

				before := f.calls.Load()
				if rows := f.page(ref, "named", 0, 0); len(rows) != 0 || f.calls.Load() != before {
					t.Fatal("known-absent view read children")
				}

				f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, ref))
				assertDAPFailure(t, f.read(), "variables", errInspectionItems.Error())

				if rows := f.page(ref, "", size-2, 0); len(rows) != 2 {
					t.Fatal("missing all-remaining tail")
				}

				f.disconnect()
			})
		}
	}
}

func TestRuntimeProviderViews(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			p := &inspectionProvider{Value: runtime.True, info: runtime.DebugChildrenInfo{Named: runtime.DebugChildView{Readable: true}, Indexed: runtime.DebugChildView{Known: true, Readable: true, Count: math.MaxInt64}}}
			p.child = func(_ context.Context, k apidebugger.VariableFilter, i int64) (string, runtime.Value, bool, error) {
				if k == apidebugger.VariableFilterNamed {
					switch i {
					case 0:
						return "0", runtime.String("named"), true, nil
					case 1:
						return "\xff", runtime.True, true, nil
					case 2:
						return "\uFFFD", runtime.True, true, nil
					}

					return fmt.Sprint(i), runtime.True, i < 102, nil
				}

				return "", runtime.String("indexed"), true, nil
			}
			f := newInspectionFixture(t, mode, true, inspectionQuery, p, &breakpointDebugger{})

			root := f.evaluate("results").Body
			if root.Named == nil || *root.Named != 1 || root.Indexed == nil || *root.Indexed != 1 {
				t.Fatalf("group counts: %+v", root)
			}

			groups := f.page(root.VariablesReference, "", 0, 0)
			if len(groups) != 2 || groups[0].Name != "Named" || groups[1].Name != "Indexed" || groups[0].Named != nil || p.reads.Load() != 0 {
				t.Fatalf("groups: %+v", groups)
			}

			named := groups[0].VariablesReference

			indexed := groups[1].VariablesReference
			if rows := f.page(root.VariablesReference, "indexed", 0, 1); len(rows) != 1 || rows[0].VariablesReference != indexed {
				t.Fatal("group offsets")
			}

			if got := f.page(named, "named", 0, 1); got[0].Name != "0" || got[0].Value != `"named"` {
				t.Fatalf("named zero: %+v", got)
			}

			f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d,"start":1,"count":1}`, named))

			if _, ok := f.read().(*protocol.ErrorResponse); !ok {
				t.Fatal("malformed key succeeded")
			}

			if got := f.page(named, "named", 2, 1); got[0].Name != "\uFFFD" {
				t.Fatalf("valid replacement character: %+v", got)
			}

			link := f.page(named, "", 100, 1)
			if len(link) != 1 || link[0].Name != "[100…]" || link[0].Named != nil {
				t.Fatalf("continuation: %+v", link)
			}

			if got := f.page(link[0].VariablesReference, "", 0, 0); len(got) != 2 || got[1].Name != "101" {
				t.Fatalf("final page: %+v", got)
			}

			before := p.reads.Load()
			ranges := f.page(indexed, "indexed", 0, 0)
			for {
				if len(ranges) == 0 || len(ranges) > scopeFanout {
					t.Fatalf("range fanout = %d", len(ranges))
				}

				last := ranges[len(ranges)-1]
				if last.PresentationHint == nil {
					if last.Name != strconv.FormatInt(math.MaxInt64-1, 10) || p.reads.Load()-before != int64(len(ranges)) {
						t.Fatalf("last source row = %+v, reads %d", last, p.reads.Load()-before)
					}

					break
				}

				if p.reads.Load() != before {
					t.Fatal("range creation read source children")
				}

				ranges = f.page(last.VariablesReference, "", 0, 0)
			}

			f.disconnect()
		})
	}
}

func TestRuntimePageTargetedCancel(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			entered := make(chan struct{})
			var block atomic.Bool
			block.Store(true)
			d := &breakpointDebugger{}
			d.variablesFn = func(ctx context.Context, ref apidebugger.ValueReference, page apidebugger.VariablePage) ([]apidebugger.Variable, error) {
				children, err := d.Session.Variables(ctx, ref, page)

				if block.Swap(false) {
					close(entered)
					<-ctx.Done()

					return nil, ctx.Err()
				}

				return children, err
			}
			f := newInspectionFixture(t, mode, true, inspectionQuery, runtime.NewArrayWith(runtime.NewArrayWith(runtime.True)), d)
			ref := f.evaluate("results").Body.VariablesReference
			handles := f.handlesCount()
			req := f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d,"count":1}`, ref))
			awaitDAPSignal(t, entered)
			cancel := f.sendRawRequest("cancel", fmt.Sprintf(`{"requestId":%d}`, req.Seq))

			reply := f.read().(*protocol.ErrorResponse)
			if reply.RequestSeq != req.Seq || reply.Message != "cancelled" || f.handlesCount() != handles {
				t.Fatalf("cancelled page = %+v, handles = %d", reply, f.handlesCount())
			}

			if ack := f.read().(*protocol.CancelResponse); !ack.Success || ack.RequestSeq != cancel.Seq {
				t.Fatalf("cancel ack = %+v", ack)
			}

			if got := f.page(ref, "", 0, 1); len(got) != 1 || got[0].VariablesReference == 0 {
				t.Fatal("retry unavailable")
			}

			if f.handlesCount() != handles+1 {
				t.Fatal("incorrect retry handle count")
			}

			f.sendRawRequest("cancel", fmt.Sprintf(`{"requestId":%d}`, req.Seq))
			f.read()

			if got := f.page(ref, "", 0, 1); len(got) != 1 || f.handlesCount() != handles+1 {
				t.Fatal("late cancellation invalidated retry")
			}

			f.disconnect()
		})
	}
}

func TestRuntimeCancelQueuedPage(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		for _, cancelActive := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cancel-active=%t", mode, cancelActive), func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				d := &breakpointDebugger{}
				d.variablesFn = func(ctx context.Context, ref apidebugger.ValueReference, page apidebugger.VariablePage) ([]apidebugger.Variable, error) {
					if page.Start == 0 {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}

					return d.Session.Variables(ctx, ref, page)
				}
				f := newInspectionFixture(t, mode, true, "LET results = TEST_VALUE()\nRETURN LENGTH(results) - 1", runtime.NewArrayWith(runtime.True, runtime.False), d)
				ref := f.evaluate("results").Body.VariablesReference
				handles := f.handlesCount()
				page := func(start int) protocol.Request {
					return f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d,"start":%d,"count":1}`, ref, start))
				}
				cancel := func(request protocol.Request) protocol.Request {
					return f.sendRawRequest("cancel", fmt.Sprintf(`{"requestId":%d}`, request.Seq))
				}

				active := page(0)
				awaitDAPSignal(t, entered)
				queued := page(1)
				acks := []protocol.Request{cancel(queued), cancel(queued)}

				if cancelActive {
					acks = append(acks, cancel(active))
				}

				// The next frame cannot be read until ingress has matched every preceding cancel.
				next := f.sendRawRequest("next", fmt.Sprintf(`{"threadId":%d}`, threadID))
				close(release)
				readCancelled := func(req protocol.Request) {
					t.Helper()

					msg := f.read()
					if reply, ok := msg.(*protocol.ErrorResponse); !ok || reply.RequestSeq != req.Seq || reply.Message != "cancelled" {
						t.Fatalf("expected cancelled page %d, got %#v", req.Seq, msg)
					}
				}

				if cancelActive {
					readCancelled(active)
				} else if reply, ok := f.read().(*protocol.VariablesResponse); !ok || reply.RequestSeq != active.Seq || !reply.Success || len(reply.Body.Variables) != 1 {
					t.Fatalf("active page failed: %+v", reply)
				}

				readCancelled(queued)

				if f.calls.Load() != 1 || f.handlesCount() != handles {
					t.Fatal("abandoned page read the runtime or changed the stopped handles")
				}

				for _, request := range acks {
					if ack, ok := f.read().(*protocol.CancelResponse); !ok || !ack.Success || ack.RequestSeq != request.Seq {
						t.Fatalf("cancel acknowledgment for %d: %+v", request.Seq, ack)
					}
				}

				if reply, ok := f.read().(*protocol.NextResponse); !ok || !reply.Success || reply.RequestSeq != next.Seq {
					t.Fatalf("step after cancellation: %+v", reply)
				}

				readInitialDAPCompletion(t, f.testClient)
				f.disconnect()
			})
		}
	}
}

func TestRuntimeUnsupportedGroupsAndMalformedPages(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			p := &inspectionProvider{Value: runtime.True, info: runtime.DebugChildrenInfo{Indexed: runtime.DebugChildView{Readable: true}}}
			p.child = func(_ context.Context, _ apidebugger.VariableFilter, i int64) (string, runtime.Value, bool, error) {
				return "", runtime.True, i == 0, nil
			}
			f := newInspectionFixture(t, mode, true, inspectionQuery, p, &breakpointDebugger{})
			ref := f.evaluate("results").Body.VariablesReference
			nodes := f.page(ref, "", 0, 0)
			f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, nodes[0].VariablesReference))

			if _, ok := f.read().(*protocol.ErrorResponse); !ok {
				t.Fatal("unavailable group succeeded")
			}

			if rows := f.page(nodes[1].VariablesReference, "", 0, 0); len(rows) != 1 || rows[0].Name != "0" {
				t.Fatal("supported group lost")
			}

			f.disconnect()
		})
	}
}

func TestRuntimePageValidationAndLastContinuation(t *testing.T) {
	table := newHandleTable()
	batch := table.begin("s", 1)
	entry := newRuntimeEntry(handleKey{kind: continuationHandle, reference: 5, first: math.MaxInt64 - 2}, 0, -1, true)

	rows, err := entry.runtimeVariables(t.Context(), variableSelection{}, &batch, clientOptions{}, func(p apidebugger.VariablePage) ([]apidebugger.Variable, error) {
		if p.Start != math.MaxInt64-2 || p.Count != 2 {
			t.Fatalf("overflowing page: %+v", p)
		}

		return []apidebugger.Variable{{Name: fmt.Sprint(p.Start)}, {Name: fmt.Sprint(p.Start + 1)}}, nil
	})
	if err != nil || len(rows) != 2 || rows[1].VariablesReference != 0 {
		t.Fatalf("last continuation: %+v, %v", rows, err)
	}

	for _, bad := range [][]apidebugger.Variable{nil, {{Name: "00"}}, {{Name: "0"}, {Name: "1"}}} {
		direct := newRuntimeEntry(handleKey{kind: variableHandle, reference: 6}, 0, 1, true)
		if got, err := direct.runtimeVariables(t.Context(), variableSelection{}, &batch, clientOptions{}, func(apidebugger.VariablePage) ([]apidebugger.Variable, error) { return bad, nil }); err == nil || got != nil {
			t.Fatalf("accepted invalid page: %v", bad)
		}
	}

	for _, val := range []apidebugger.Value{{NamedCount: new(int64(-1))}, {Reference: 1, IndexedCount: new(int64), NamedCount: new(int64)}} {
		var size inspectionSize
		if _, err := batch.describe(val, clientOptions{}, &size); !errors.Is(err, errInvalidCounts) {
			t.Fatalf("metadata %+v: %v", val, err)
		}
	}
}

func TestRuntimeKnownVirtualAndOverlappingReads(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		for _, kind := range []string{"indexed", "named"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				known := runtime.DebugChildView{Known: true, Readable: true, Count: 1_000_000}
				absent := runtime.DebugChildView{Known: true}
				p := &inspectionProvider{Value: runtime.True, info: runtime.DebugChildrenInfo{Named: absent, Indexed: known}}

				if kind == "named" {
					p.info.Named, p.info.Indexed = known, absent
				}

				child := runtime.NewArrayWith(runtime.True)
				p.child = func(_ context.Context, _ apidebugger.VariableFilter, i int64) (string, runtime.Value, bool, error) {
					return fmt.Sprintf("key.%d", i), child, true, nil
				}
				f := newInspectionFixture(t, mode, kind == "named", inspectionQuery, p, &breakpointDebugger{})
				ref := f.evaluate("results").Body.VariablesReference
				for {
					rows := f.page(ref, kind, 0, 0)
					if len(rows) == 0 || len(rows) > 100 {
						t.Fatalf("invalid fanout %d", len(rows))
					}

					last := rows[len(rows)-1]
					if last.PresentationHint == nil {
						want := "999999"

						if kind == "named" {
							want = "key." + want
						}

						if last.Name != want || p.reads.Load() != int64(len(rows)) {
							t.Fatalf("last %q, reads %d", last.Name, p.reads.Load())
						}

						before := f.handlesCount()
						repeat := f.page(ref, kind, 1, 20)
						first := 0

						if kind == "named" {
							first = 1
						} // non-paging clients ignore both range arguments

						if rows[first].VariablesReference != repeat[0].VariablesReference || f.handlesCount() != before {
							t.Fatal("overlapping child handles changed")
						}

						break
					}

					if p.reads.Load() != 0 {
						t.Fatal("creating range descriptors read children")
					}

					repeat := f.page(ref, kind, 0, 0)
					if repeat[len(repeat)-1].VariablesReference != last.VariablesReference {
						t.Fatal("range handle changed")
					}

					ref = last.VariablesReference
				}

				f.disconnect()
			})
		}

		t.Run(mode+"/direct-provider", func(t *testing.T) {
			p := &inspectionProvider{Value: runtime.True, info: runtime.DebugChildrenInfo{Named: runtime.DebugChildView{Known: true}, Indexed: runtime.DebugChildView{Known: true, Readable: true, Count: 1_000_000}}}
			child := runtime.NewArrayWith(runtime.True)
			p.child = func(context.Context, apidebugger.VariableFilter, int64) (string, runtime.Value, bool, error) {
				return "", child, true, nil
			}
			f := newInspectionFixture(t, mode, true, inspectionQuery, p, &breakpointDebugger{})

			root := f.evaluate("results").Body
			if p.reads.Load() != 0 || root.Indexed == nil || *root.Indexed != 1_000_000 {
				t.Fatal("non-shallow root")
			}

			rows := f.page(root.VariablesReference, "indexed", 999980, 20)
			if p.reads.Load() != 20 || f.calls.Load() != 1 {
				t.Fatalf("tail reads %d, calls %d", p.reads.Load(), f.calls.Load())
			}

			handles := f.handlesCount()

			again := f.page(root.VariablesReference, "indexed", 999983, 10)
			if rows[3].VariablesReference != again[0].VariablesReference || f.handlesCount() != handles {
				t.Fatal("handles grew on overlap")
			}

			f.disconnect()
		})
	}
}

func TestRuntimeDelayedPageAcrossStops(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			d := &breakpointDebugger{}
			d.variablesFn = func(ctx context.Context, ref apidebugger.ValueReference, p apidebugger.VariablePage) ([]apidebugger.Variable, error) {
				rows, err := d.Session.Variables(ctx, ref, p)
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}

				return rows, err
			}
			f := newInspectionFixture(t, mode, true, "LET results = TEST_VALUE()\nRETURN FOR n IN 1..2\n RETURN results", runtime.NewArrayWith(runtime.NewArrayWith(runtime.True)), d)
			ref := f.evaluate("results").Body.VariablesReference
			s := f.server
			id, _ := s.configuredDebug(true)

			watch, err := s.backend.(*localBackend).debugs.WatchSession(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			defer watch.Cancel()
			initial := watch.Current
			f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, ref))
			awaitDAPSignal(t, entered)
			// Hold DAP publication while the real runtime reaches its next
			// breakpoint. Its watch may present that stop before or after the reply.
			func() {
				s.eventMu.Lock()
				defer s.eventMu.Unlock()
				close(release)

				if _, err := s.backend.(*localBackend).debugs.ContinueSession(t.Context(), id); err != nil {
					t.Fatal(err)
				}

				for {
					select {
					case ev, open := <-watch.Events:
						if !open || ev.Snapshot.State.Terminal() {
							t.Fatalf("session ended before next breakpoint: %+v", ev)
						}

						if ev.Kind == debug.EventStopped && ev.Sequence > initial.Sequence {
							return
						}
					case <-time.After(5 * time.Second):
						t.Fatal("missing replacement stop")
					}
				}
			}()
			var failure, stopped bool
			for range 2 {
				switch msg := f.read().(type) {
				case *protocol.ErrorResponse:
					failure = msg.Command == "variables"
				case *protocol.StoppedEvent:
					stopped = msg.Body.Reason == "breakpoint"
				default:
					t.Fatalf("unexpected reply %T", msg)
				}
			}

			if !failure || !stopped {
				t.Fatal("delayed page crossed replacement stop")
			}

			if got := f.page(ref, "", 0, 0); len(got) != 0 {
				t.Fatalf("stale page: %+v", got)
			}

			if next := f.evaluate("results").Body.VariablesReference; next != ref+1 {
				t.Fatalf("discarded page consumed handles: %d -> %d", ref, next)
			}

			f.disconnect()
		})
	}
}

func TestRuntimePageCancellationAfterCommit(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			f := newInspectionFixture(t, mode, true, inspectionQuery, runtime.NewArrayWith(runtime.NewArrayWith(runtime.True)), &breakpointDebugger{})
			ref := f.evaluate("results").Body.VariablesReference
			gate := f.gateWrites()
			request := f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, ref))
			awaitDAPSignal(t, gate.entered)
			f.sendRawRequest("cancel", fmt.Sprintf(`{"requestId":%d}`, request.Seq))
			f.sendRawRequest("cancel", "{}") // ingress has finished matching the preceding cancel
			gate.unblock()

			reply := f.read().(*protocol.VariablesResponse)
			if !reply.Success || reply.RequestSeq != request.Seq || len(reply.Body.Variables) != 1 {
				t.Fatalf("committed response: %+v", reply)
			}

			for range 2 {
				if !f.read().(*protocol.CancelResponse).Success {
					t.Fatal("missing cancel acknowledgment")
				}
			}

			if rows := f.page(ref, "", 0, 0); rows[0].VariablesReference != reply.Body.Variables[0].VariablesReference {
				t.Fatal("cancel revoked a committed handle")
			}

			f.disconnect()
		})
	}
}

func TestRuntimeSummaryAndEmptyCounts(t *testing.T) {
	sparse := runtime.NewObjectOf(256)
	sparse.SetString("only", runtime.True)
	large := runtime.NewObject()
	for i := range 256 {
		large.SetString(strconv.Itoa(i), runtime.True)
	}

	values := runtime.NewArrayWith(runtime.NewArray(0), runtime.NewObject(), sparse, large)
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			f := newInspectionFixture(t, mode, true, inspectionQuery, values, &breakpointDebugger{})
			root := f.evaluate("results").Body

			rows := f.page(root.VariablesReference, "", 0, 0)
			if len(rows) != 4 || rows[0].Indexed == nil || *rows[0].Indexed != 0 || rows[1].Named == nil || *rows[1].Named != 0 {
				t.Fatalf("empty counts: %+v", rows)
			}

			for _, row := range rows {
				if row.VariablesReference != 0 {
					t.Fatalf("inaccessible child: %+v", row)
				}
			}

			if rows[2].Value != "Object(1)" || rows[3].Value != "Object(256)" || rows[2].Named != nil || rows[3].Named != nil {
				t.Fatalf("summary counts: %+v", rows)
			}

			f.disconnect()
		})
	}
}

func TestRuntimePageHandleExhaustionRetry(t *testing.T) {
	f := newInspectionFixture(t, "native", true, inspectionQuery, runtime.NewArrayWith(runtime.NewArrayWith(runtime.True), runtime.NewArrayWith(runtime.False)), &breakpointDebugger{})
	ref := f.evaluate("results").Body.VariablesReference
	table := f.server.handles
	table.mu.Lock()
	table.next = math.MaxInt32
	table.mu.Unlock()
	f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, ref))
	assertDAPFailure(t, f.read(), "variables", errHandlesExhausted.Error())

	if f.handlesCount() != 1 {
		t.Fatal("failed page published partial mappings")
	}

	row := f.page(ref, "", 0, 1)[0]
	if row.VariablesReference != math.MaxInt32 || f.page(row.VariablesReference, "", 0, 0)[0].Value != "true" {
		t.Fatal("retry lost root or exhausted the last valid ID")
	}

	f.disconnect()
}

func TestRuntimeInspectionLossAndTerminate(t *testing.T) {
	for _, action := range []string{"host loss", "terminate", "disconnect"} {
		t.Run(action, func(t *testing.T) {
			entered := make(chan struct{})
			d := &breakpointDebugger{variablesFn: func(ctx context.Context, _ apidebugger.ValueReference, _ apidebugger.VariablePage) ([]apidebugger.Variable, error) {
				close(entered)
				<-ctx.Done()

				return nil, ctx.Err()
			}}
			f := newInspectionFixture(t, "wire", true, inspectionQuery, runtime.NewArrayWith(runtime.NewArrayWith(runtime.True)), d)
			ref := f.evaluate("results").Body.VariablesReference
			f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, ref))
			awaitDAPSignal(t, entered)
			switch action {
			case "host loss":
				f.stopHost()
			default:
				f.sendRawRequest(action, "{}")
			}

			var failed bool
			ack, terminal := action == "host loss", action == "disconnect"
			for !failed || !ack || !terminal {
				switch msg := f.read().(type) {
				case *protocol.ErrorResponse:
					if msg.Command != "variables" || failed {
						t.Fatalf("unexpected failure: %+v", msg)
					}

					failed = true
				case *protocol.TerminateResponse, *protocol.DisconnectResponse:
					ack = true
				case *protocol.TerminatedEvent:
					terminal = true
				case *protocol.OutputEvent, *protocol.ExitedEvent:
				default:
					t.Fatalf("unexpected response %T", msg)
				}
			}

			switch action {
			case "host loss":
				// Child cleanup may retain a transport error when the host has gone.
				f.sendRawRequest("disconnect", "{}")

				if !f.read().(*protocol.DisconnectResponse).Success {
					t.Fatal("disconnect after host loss failed")
				}
			case "terminate":
				f.disconnect()
			}
		})
	}
}

func TestRuntimePageByteLimitAndRetry(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			d := &breakpointDebugger{}
			d.variablesFn = func(ctx context.Context, ref apidebugger.ValueReference, page apidebugger.VariablePage) ([]apidebugger.Variable, error) {
				rows, err := d.Session.Variables(ctx, ref, page)
				if err == nil && len(rows) == 2 {
					rows[1].Value.Display = strings.Repeat("<", maxInspectionBytes/6+1)
				}

				return rows, err
			}
			f := newInspectionFixture(t, mode, true, inspectionQuery, runtime.NewArrayWith(runtime.NewArrayWith(runtime.True), runtime.False), d)
			ref := f.evaluate("results").Body.VariablesReference
			f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, ref))
			assertDAPFailure(t, f.read(), "variables", errInspectionSize.Error())

			if f.handlesCount() != 1 {
				t.Fatal("failed delivery published a child handle")
			}

			if got := f.page(ref, "", 0, 1); got[0].VariablesReference != ref+1 {
				t.Fatalf("retry = %+v", got)
			}

			f.disconnect()
		})
	}
}

func TestRuntimeMixedDirectFilters(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			kind := runtime.DebugChildView{Known: true, Readable: true, Count: 2}
			p := &inspectionProvider{Value: runtime.True, info: runtime.DebugChildrenInfo{Named: kind, Indexed: kind}}
			p.child = func(_ context.Context, k apidebugger.VariableFilter, i int64) (string, runtime.Value, bool, error) {
				return strconv.FormatInt(i, 10), runtime.String(k), true, nil
			}
			d := &breakpointDebugger{}
			var reject atomic.Bool
			d.variablesFn = func(ctx context.Context, ref apidebugger.ValueReference, p apidebugger.VariablePage) ([]apidebugger.Variable, error) {
				if reject.Load() && p.Filter == apidebugger.VariableFilterAll {
					return nil, errors.ErrUnsupported
				}

				return d.Session.Variables(ctx, ref, p)
			}
			f := newInspectionFixture(t, mode, true, inspectionQuery, p, d)
			ref := f.evaluate("results").Body.VariablesReference

			rows := f.page(ref, "", 1, 2)
			if len(rows) != 2 || rows[0].Name != "1" || rows[1].Name != "0" || rows[0].Value == rows[1].Value {
				t.Fatalf("combined boundary: %+v", rows)
			}

			reject.Store(true)
			entry, _ := f.server.handles.lookup(ref)
			id, _ := f.server.configuredDebug(true)
			for _, tc := range []struct {
				ref  apidebugger.ValueReference
				page apidebugger.VariablePage
				want error
			}{
				{entry.reference, apidebugger.VariablePage{Count: 1}, errors.ErrUnsupported},
				{entry.reference, apidebugger.VariablePage{Filter: apidebugger.VariableFilterIndexed, Count: -1}, apidebugger.ErrInvalidVariablePage},
				{apidebugger.ValueReference(math.MaxInt32), apidebugger.VariablePage{Filter: apidebugger.VariableFilterIndexed, Count: 1}, apidebugger.ErrInvalidValueReference},
			} {
				if _, err := f.server.backend.(*localBackend).debugs.Variables(t.Context(), id, tc.ref, tc.page); !errors.Is(err, tc.want) {
					t.Fatalf("domain error %v, want %v", err, tc.want)
				}
			}

			f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, ref))

			if _, ok := f.read().(*protocol.ErrorResponse); !ok {
				t.Fatal("unsupported combined view succeeded")
			}

			named := f.page(ref, "named", 0, 1)

			indexed := f.page(ref, "indexed", 0, 1)
			if named[0].Name != "0" || indexed[0].Name != "0" || named[0].Value == indexed[0].Value || f.handlesCount() != 1 {
				t.Fatal("combined failure changed the immediate view")
			}

			f.disconnect()
		})
	}
}

func TestNonPagingMixedRuntimeGroups(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		for _, unsupported := range []string{"named", "indexed", "none"} {
			t.Run(mode+"/unsupported="+unsupported, func(t *testing.T) {
				p := &inspectionProvider{Value: runtime.True, info: runtime.DebugChildrenInfo{
					Named:   runtime.DebugChildView{Known: true, Count: 2, Readable: unsupported != "named"},
					Indexed: runtime.DebugChildView{Known: true, Count: 10, Readable: unsupported != "indexed"},
				}}
				p.child = func(_ context.Context, k apidebugger.VariableFilter, i int64) (string, runtime.Value, bool, error) {
					return fmt.Sprintf("key.%d", i), runtime.String(k), true, nil
				}
				f := newInspectionFixture(t, mode, false, inspectionQuery, p, &breakpointDebugger{})
				defer f.disconnect()

				root := f.evaluate("results").Body
				assertRuntimeCounts(t, root.Named, root.Indexed, 1, 1)

				groups := f.page(root.VariablesReference, "", 0, 0)
				if len(groups) != 2 || groups[0].Name != "Named" || groups[1].Name != "Indexed" {
					t.Fatalf("mixed groups = %+v", groups)
				}

				assertRuntimeCounts(t, groups[0].Named, groups[0].Indexed, 2, 0)
				assertRuntimeCounts(t, groups[1].Named, groups[1].Indexed, 0, 10)

				var unsupportedRef int
				for _, group := range groups {
					kind := strings.ToLower(group.Name)
					if kind == unsupported {
						unsupportedRef = group.VariablesReference
					}

					again := f.page(root.VariablesReference, kind, 7, 1)
					if len(again) != 1 || group.VariablesReference <= 0 || again[0].VariablesReference != group.VariablesReference {
						t.Fatalf("%s group handle changed: %+v, %+v", kind, group, again)
					}
				}

				if f.calls.Load() != 0 || p.reads.Load() != 0 {
					t.Fatalf("listing groups made %d hosted calls and %d child reads", f.calls.Load(), p.reads.Load())
				}

				if unsupportedRef != 0 {
					req := f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d}`, unsupportedRef))

					msg, ok := f.read().(*protocol.ErrorResponse)
					if !ok || msg.Success || msg.RequestSeq != req.Seq || msg.Message == "" {
						t.Fatalf("expanding unsupported %s group: %+v", unsupported, msg)
					}
				}

				for _, group := range groups {
					kind := strings.ToLower(group.Name)
					if kind == unsupported {
						continue
					}

					rows := f.page(group.VariablesReference, "", 7, 1)

					want := *group.Named + *group.Indexed
					if len(rows) != want || f.last.Load() != (apidebugger.VariablePage{Filter: apidebugger.VariableFilter(kind), Count: int64(want)}) {
						t.Fatalf("%s group returned %d rows, hosted page %+v", kind, len(rows), f.last.Load())
					}

					for i, row := range rows {
						name := strconv.Itoa(i)

						if kind == "named" {
							name = "key." + name
						}

						if row.Name != name || row.Value != strconv.Quote(kind) {
							t.Fatalf("%s row %d = %+v", kind, i, row)
						}
					}
				}
			})
		}
	}
}

func TestNonPagingSingleKindRuntimeViews(t *testing.T) {
	object := runtime.NewObject()
	object.SetString("key", runtime.True)

	for _, mode := range []string{"native", "wire"} {
		for _, tc := range []struct {
			child, absent  string
			value          runtime.Value
			named, indexed int
		}{
			{"key", "indexed", object, 1, 0},
			{"0", "named", runtime.NewArrayWith(runtime.True), 0, 1},
		} {
			t.Run(mode+"/"+tc.child, func(t *testing.T) {
				f := newInspectionFixture(t, mode, false, inspectionQuery, tc.value, &breakpointDebugger{})
				defer f.disconnect()

				root := f.evaluate("results").Body
				assertRuntimeCounts(t, root.Named, root.Indexed, tc.named, tc.indexed)

				if rows := f.page(root.VariablesReference, tc.absent, 0, 0); len(rows) != 0 || f.calls.Load() != 0 {
					t.Fatalf("absent %s view: %+v, %d calls", tc.absent, rows, f.calls.Load())
				}

				if rows := f.page(root.VariablesReference, "", 0, 0); len(rows) != 1 || rows[0].Name != tc.child || rows[0].VariablesReference != 0 {
					t.Fatalf("expected direct child %q, got %+v", tc.child, rows)
				}
			})
		}
	}
}

func assertRuntimeCounts(t *testing.T, named, indexed *int, wantNamed, wantIndexed int) {
	t.Helper()

	if named == nil || indexed == nil {
		t.Fatalf("missing named or indexed count, want (%d, %d)", wantNamed, wantIndexed)
	}

	if *named != wantNamed || *indexed != wantIndexed {
		t.Fatalf("named and indexed counts = (%d, %d), want (%d, %d)", *named, *indexed, wantNamed, wantIndexed)
	}
}

func TestCancelReachesChildReadAndLeavesRetryAlone(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			first, retry, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			p := &inspectionProvider{Value: runtime.True, info: runtime.DebugChildrenInfo{Named: runtime.DebugChildView{Known: true}, Indexed: runtime.DebugChildView{Known: true, Readable: true, Count: 1}}}
			p.child = func(ctx context.Context, _ apidebugger.VariableFilter, _ int64) (string, runtime.Value, bool, error) {
				if p.reads.Load() == 1 {
					close(first)
					<-ctx.Done()

					return "", nil, false, ctx.Err()
				}

				close(retry)
				select {
				case <-release:
					return "", runtime.True, true, nil
				case <-ctx.Done():
					return "", nil, false, ctx.Err()
				}
			}
			f := newInspectionFixture(t, mode, true, inspectionQuery, p, &breakpointDebugger{})
			ref := f.evaluate("results").Body.VariablesReference
			args := fmt.Sprintf(`{"variablesReference":%d}`, ref)
			req := f.sendRawRequest("variables", args)
			awaitDAPSignal(t, first)
			cancel := fmt.Sprintf(`{"requestId":%d}`, req.Seq)
			f.sendRawRequest("cancel", cancel)
			assertDAPFailure(t, f.read(), "variables", "cancelled")
			f.read()
			newReq := f.sendRawRequest("variables", args)
			awaitDAPSignal(t, retry)
			f.sendRawRequest("cancel", cancel)
			f.sendRawRequest("cancel", "{}")
			close(release)

			if msg := f.read().(*protocol.VariablesResponse); msg.RequestSeq != newReq.Seq || len(msg.Body.Variables) != 1 {
				t.Fatalf("retry: %+v", msg)
			}

			f.read()
			f.read()
			f.disconnect()
		})
	}
}

func TestRuntimeExceptionStopReplacesPageHandles(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			f := newInspectionFixture(t, mode, true, "LET results = TEST_VALUE()\nRETURN results[0] / 0", runtime.NewArrayWith(runtime.Int(7)), &breakpointDebugger{})
			old := f.evaluate("results").Body.VariablesReference
			f.sendRawRequest("continue", `{"threadId":1}`)

			if !f.read().(*protocol.ContinueResponse).Success {
				t.Fatal("continue failed")
			}

			if msg := f.read().(*protocol.StoppedEvent); msg.Body.Reason != "exception" {
				t.Fatalf("stop: %+v", msg)
			}

			if got := f.page(old, "", 0, 1); len(got) != 0 {
				t.Fatal("exception stop retained the old page")
			}

			fresh := f.evaluate("results").Body.VariablesReference
			if fresh == old || f.page(fresh, "indexed", 0, 1)[0].Value != "7" {
				t.Fatal("exception stop is not inspectable")
			}

			f.disconnect()
		})
	}
}

func TestUnknownFullPageEndsAtEmptyContinuation(t *testing.T) {
	entry := newRuntimeEntry(handleKey{kind: variableHandle, reference: 5}, 0, -1, true)
	batch := newHandleTable().begin("s", 1)
	read := func(p apidebugger.VariablePage) ([]apidebugger.Variable, error) {
		if p.Start >= scopeFanout {
			return nil, nil
		}

		rows := make([]apidebugger.Variable, p.Count)
		for i := range rows {
			rows[i].Name = strconv.FormatInt(p.Start+int64(i), 10)
		}

		return rows, nil
	}

	rows, err := entry.runtimeVariables(t.Context(), variableSelection{}, &batch, clientOptions{}, read)
	if err != nil || len(rows) != scopeFanout+1 {
		t.Fatalf("first window: %d rows, %v", len(rows), err)
	}

	if err := batch.commit(); err != nil {
		t.Fatal(err)
	}

	next, _ := batch.table.lookup(rows[scopeFanout].VariablesReference)
	if tail, err := next.runtimeVariables(t.Context(), variableSelection{}, &batch, clientOptions{}, read); err != nil || len(tail) != 0 {
		t.Fatalf("final continuation: %+v, %v", tail, err)
	}

	_, err = entry.runtimeVariables(t.Context(), variableSelection{start: scopeFanout, count: 1}, &batch, clientOptions{}, func(apidebugger.VariablePage) ([]apidebugger.Variable, error) {
		return []apidebugger.Variable{{Name: "99", Value: apidebugger.Value{Display: "\xff"}}}, nil
	})
	if !errors.Is(err, errInspectionText) {
		t.Fatalf("malformed continuation proof: %v", err)
	}
}

func TestRuntimeMalformedContinuationKeepsStopInspectable(t *testing.T) {
	for _, mode := range []string{"native", "wire"} {
		t.Run(mode, func(t *testing.T) {
			p := &inspectionProvider{Value: runtime.True, info: runtime.DebugChildrenInfo{
				Named: runtime.DebugChildView{Readable: true}, Indexed: runtime.DebugChildView{Known: true},
			}}
			child := runtime.NewArrayWith(runtime.Int(42))
			p.child = func(_ context.Context, _ apidebugger.VariableFilter, i int64) (string, runtime.Value, bool, error) {
				switch i {
				case 0:
					return "first", child, true, nil
				case 99:
					return "\xff", child, true, nil
				default:
					return fmt.Sprintf("key.%d", i), runtime.Int(i), i < 102, nil
				}
			}
			f := newInspectionFixture(t, mode, true, inspectionQuery, p, &breakpointDebugger{})
			defer f.disconnect()
			ref := f.evaluate("results").Body.VariablesReference

			first := f.page(ref, "", 0, 1)
			if len(first) != 1 || first[0].VariablesReference == 0 {
				t.Fatalf("expected an expandable child: %+v", first)
			}

			handles, calls, reads := f.handlesCount(), f.calls.Load(), p.reads.Load()
			req := f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d,"start":100,"count":1}`, ref))

			msg, ok := f.read().(*protocol.ErrorResponse)
			if !ok || msg.Success || msg.RequestSeq != req.Seq || msg.Message == "" {
				t.Fatalf("malformed proof response = %+v", msg)
			}

			want := apidebugger.VariablePage{Filter: apidebugger.VariableFilterNamed, Start: 99, Count: 1}
			if f.last.Load() != want || f.calls.Load() != calls+1 || p.reads.Load() != reads+1 || f.handlesCount() != handles {
				t.Fatalf("proof page %+v, calls %d, reads %d, handles %d", f.last.Load(), f.calls.Load()-calls, p.reads.Load()-reads, f.handlesCount())
			}

			if rows := f.page(first[0].VariablesReference, "", 0, 0); len(rows) != 1 || rows[0].Value != "42" {
				t.Fatalf("previous child handle: %+v", rows)
			}

			if rows := f.page(ref, "named", 98, 1); len(rows) != 1 || rows[0].Name != "key.98" {
				t.Fatalf("previous root handle: %+v", rows)
			}
		})
	}
}
