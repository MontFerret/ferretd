package dap

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"

	protocol "github.com/google/go-dap"

	apidebugger "github.com/MontFerret/api/debugger"
	"github.com/MontFerret/ferret/v2/pkg/runtime"
)

// Measure a framed DAP request through the retained debugger. Construction,
// suspension, initial navigation, and warming overlapping handles precede timing.
func BenchmarkRuntimePages(b *testing.B) {
	for _, mode := range []string{"native", "wire"} {
		for _, size := range []int{100, 10_000, 1_000_000} {
			b.Run(mode+"/array/"+strconv.Itoa(size), func(b *testing.B) {
				items := make([]runtime.Value, size)
				for i := range items {
					items[i] = runtime.Int(42)
				}

				f := newInspectionFixture(b, mode, true, inspectionQuery, runtime.NewArrayOf(items), &breakpointDebugger{})
				ref := f.evaluate("results").Body.VariablesReference
				benchmarkRuntimePage(b, f, ref, size-20, 20, false, nil, 1)
			})
			b.Run(mode+"/dataset/"+strconv.Itoa(size), func(b *testing.B) {
				query := fmt.Sprintf("LET results = (FOR n IN 0..%d RETURN 42)\nRETURN results", size-1)
				f := newInspectionFixture(b, mode, true, query, nil, &breakpointDebugger{})
				ref := f.evaluate("results").Body.VariablesReference
				benchmarkRuntimePage(b, f, ref, size-20, 20, false, nil, 1)
			})
		}

		for _, view := range []string{"overlap", "ranges", "leaf", "continuation"} {
			b.Run(mode+"/"+view, func(b *testing.B) {
				p := &inspectionProvider{Value: runtime.True, info: runtime.DebugChildrenInfo{Named: runtime.DebugChildView{Known: true}, Indexed: runtime.DebugChildView{Known: view != "continuation", Count: 1_000_000, Readable: true}}}
				child := runtime.NewArrayWith(runtime.True)
				p.child = func(context.Context, apidebugger.VariableFilter, int64) (string, runtime.Value, bool, error) {
					return "", child, true, nil
				}
				f := newInspectionFixture(b, mode, view == "overlap" || view == "continuation", inspectionQuery, p, &breakpointDebugger{})

				ref := f.evaluate("results").Body.VariablesReference
				if p.reads.Load() != 0 || f.calls.Load() != 0 {
					b.Fatal("shallow description read children")
				}

				count, start := 20, 0
				calls := int64(1)
				switch view {
				case "ranges":
					count, calls = 0, 0
				case "leaf":
					for {
						rows := f.page(ref, "", 0, 0)
						if rows[0].PresentationHint == nil {
							break
						}

						ref = rows[0].VariablesReference
					}

					count = 0
				case "continuation":
					count = 0
				}

				benchmarkRuntimePage(b, f, ref, start, count, view == "overlap", &p.reads, calls)
			})
		}
	}
}

func benchmarkRuntimePage(b *testing.B, f *inspectionFixture, ref, start, count int, overlap bool, reads *atomic.Int64, wantCalls int64) {
	b.Helper()
	var encodedBytes int
	run := func(offset int) {
		f.sendRawRequest("variables", fmt.Sprintf(`{"variablesReference":%d,"filter":"indexed","start":%d,"count":%d}`, ref, offset, count))

		data, err := protocol.ReadBaseMessage(f.output)
		if err != nil {
			b.Fatal(err)
		}

		if !bytes.Contains(data, []byte(`"success":true`)) {
			b.Fatalf("page failed: %s", data)
		}

		encodedBytes = len(data)
	}
	last := start

	if overlap {
		last++
	}

	for _, offset := range []int{start, last} {
		rows := f.page(ref, "indexed", uint32(offset), uint32(count))
		if len(rows) == 0 {
			b.Fatal("missing benchmark children")
		}
	}

	handles := f.handlesCount()
	before := f.calls.Load()
	var initialReads int64

	if reads != nil {
		initialReads = reads.Load()
	}

	i := 0
	b.ReportAllocs()
	for b.Loop() {
		offset := start

		if overlap {
			offset += i % 2
		}

		run(offset)
		i++
	}

	if f.handlesCount() != handles || f.calls.Load()-before != int64(b.N)*wantCalls {
		b.Fatalf("handles %d -> %d, calls %d", handles, f.handlesCount(), f.calls.Load()-before)
	}

	b.ReportMetric(float64(encodedBytes), "JSON-B/op")
	b.ReportMetric(float64(handles), "handles")
	b.ReportMetric(float64(wantCalls), "Variables/op")

	if reads != nil {
		b.ReportMetric(float64(reads.Load()-initialReads)/float64(b.N), "reads/op")
	}
}
