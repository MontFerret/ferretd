package dap

import (
	"encoding/json"
	"fmt"
	"testing"

	protocol "github.com/google/go-dap"

	apidebugger "github.com/MontFerret/api/debugger"
	"github.com/MontFerret/ferretd/internal/debug"
)

// These collections are detached frame bindings. Navigation to the selected
// leaf and initial publication happen before timing the overlapping pages.
func BenchmarkScopeInspection(b *testing.B) {
	for _, size := range []int{100, 10_000, 1_000_000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			bindings := make([]apidebugger.Variable, size)
			for i := range bindings[:100] {
				bindings[i] = apidebugger.Variable{Name: fmt.Sprintf("item%d", i), Value: apidebugger.Value{Display: "Object", Reference: apidebugger.ValueReference(i + 1)}}
			}

			root := newScopeView(bindings, 0, scopeFanout)
			table := newHandleTable()
			options := clientOptions{variablePaging: true}
			key := handleKey{kind: scopeHandle, scope: debug.ScopeLocals}
			leaf := root
			for leaf.stride != 0 {
				batch := table.begin("session", 1)

				rows, err := leaf.variables(b.Context(), variableSelection{count: 1}, &batch, key, options)
				if err != nil {
					b.Fatal(err)
				}

				if err := batch.commit(); err != nil {
					b.Fatal(err)
				}

				entry, _ := table.lookup(rows[0].VariablesReference)
				leaf, key = entry.view, entry.handleKey
			}

			page := variableSelection{count: 20}
			var bytes int
			run := func(b *testing.B, view scopeView) {
				batch := table.begin("session", 1)

				rows, err := view.variables(b.Context(), page, &batch, key, options)
				if err != nil {
					b.Fatal(err)
				}

				response := variablesResponse{Response: protocol.Response{ProtocolMessage: protocol.ProtocolMessage{Seq: 2, Type: "response"}, RequestSeq: 1, Command: "variables", Success: true}}
				response.Body.Variables = rows

				encoded, err := json.Marshal(&response)
				if err != nil {
					b.Fatal(err)
				}

				bytes = len(encoded)

				if err := batch.commit(); err != nil {
					b.Fatal(err)
				}
			}
			for _, item := range []struct {
				name string
				view scopeView
			}{{"overlap", leaf}, {"range", root}} {
				if item.name == "range" && root.stride == 0 {
					continue
				}

				b.Run(item.name, func(b *testing.B) {
					page.start = 0
					run(b, item.view)
					page.start = 1
					run(b, item.view)
					handles := len(table.entries)
					b.ReportAllocs()
					for b.Loop() {
						page.start = 1 - page.start
						run(b, item.view)
					}

					if len(table.entries) != handles {
						b.Fatal("repeated pages grew handle table")
					}

					b.ReportMetric(float64(handles), "handles")
					b.ReportMetric(float64(bytes), "JSON-B/op")
				})
			}
		})
	}
}
