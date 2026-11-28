package dap

import (
	"errors"
	"math"
	"testing"

	"github.com/MontFerret/ferretd/internal/debug"
)

func TestHandleTableStableIdentitiesAndTypedTombstones(t *testing.T) {
	table := newHandleTable()
	keys := []handleKey{
		{kind: frameHandle}, {kind: frameHandle, frame: 1},
		{kind: scopeHandle, scope: debug.ScopeLocals}, {kind: scopeHandle, scope: debug.ScopeParameters},
		{kind: scopeHandle, frame: 1, scope: debug.ScopeLocals},
		{kind: variableHandle, reference: 11},
		{kind: scopeRangeHandle, scope: debug.ScopeLocals, first: 100, length: 100},
	}
	previous := 0
	for stop := uint64(1); stop <= 100; stop++ {
		batch := table.begin("session", stop)
		for i, key := range keys {
			id, err := batch.stage(handleEntry{handleKey: key})
			if err != nil || id != previous+i+1 {
				t.Fatalf("stage %+v = %d, %v", key, id, err)
			}

			again, err := batch.stage(handleEntry{handleKey: key})
			if err != nil || again != id {
				t.Fatalf("duplicate staged = %d, %v", again, err)
			}

			if _, status := table.lookup(id); status != handleInvalid {
				t.Fatal("unpublished handle visible")
			}
		}

		if err := batch.commit(); err != nil {
			t.Fatal(err)
		}

		repeat := table.begin("session", stop)
		for i, key := range keys {
			id, err := repeat.stage(handleEntry{handleKey: key})
			if err != nil || id != previous+i+1 || len(repeat.entries) != 0 {
				t.Fatalf("repeat handle = %d, %v", id, err)
			}

			entry, status := table.lookup(id)
			if entry.handleKey != key || status != handleCurrent {
				t.Fatalf("lookup(%d) = %+v, %v", id, entry, status)
			}

			if stop > 1 {
				old, status := table.lookup(id - len(keys))
				if status != handleStale || old.kind != key.kind || old.view.bindings != nil {
					t.Fatal("latest typed tombstone lost")
				}
			}

			if stop > 2 {
				if _, status := table.lookup(id - 2*len(keys)); status != handleInvalid {
					t.Fatal("obsolete tombstone retained")
				}
			}
		}

		previous += len(keys)
	}
}

func TestHandleBatchExhaustionAndReplacementStop(t *testing.T) {
	table := newHandleTable()
	table.next = math.MaxInt32 - 1
	batch := table.begin("session", 1)

	old, err := batch.stage(handleEntry{handleKey: handleKey{kind: variableHandle, reference: 7}})
	if err != nil {
		t.Fatal(err)
	}

	if err := batch.commit(); err != nil {
		t.Fatal(err)
	}

	failed := table.begin("session", 1)

	last, err := failed.stage(handleEntry{handleKey: handleKey{kind: variableHandle, reference: 8}})
	if err != nil || last != math.MaxInt32 {
		t.Fatalf("last handle = %d, %v", last, err)
	}

	if _, err := failed.stage(handleEntry{handleKey: handleKey{kind: variableHandle, reference: 9}}); !errors.Is(err, errHandlesExhausted) {
		t.Fatalf("exhaustion = %v", err)
	}

	if _, status := table.lookup(last); status != handleInvalid {
		t.Fatal("failed response published a handle")
	}

	if _, status := table.lookup(old); status != handleCurrent {
		t.Fatal("old handle lost")
	}

	next := table.begin("session", 3)

	if err := failed.commit(); !errors.Is(err, errInspectionExpired) {
		t.Fatalf("late commit = %v", err)
	}

	id, err := next.stage(handleEntry{handleKey: handleKey{kind: variableHandle, reference: 9}})
	if err != nil || id != last {
		t.Fatalf("retry = %d, %v", id, err)
	}
}

func TestHandleBatchLiveLimitPreservesExistingHandles(t *testing.T) {
	table := newHandleTable()
	batch := table.begin("session", 1)
	for i := 1; i <= maxLiveHandles; i++ {
		if _, err := batch.stage(handleEntry{handleKey: handleKey{kind: frameHandle, frame: i}}); err != nil {
			t.Fatal(err)
		}
	}

	if err := batch.commit(); err != nil {
		t.Fatal(err)
	}

	full := table.begin("session", 1)
	if _, err := full.stage(handleEntry{handleKey: handleKey{kind: variableHandle, reference: 1}}); !errors.Is(err, errHandlesExhausted) {
		t.Fatalf("live limit = %v", err)
	}

	if id, err := full.stage(handleEntry{handleKey: handleKey{kind: frameHandle, frame: maxLiveHandles}}); id != maxLiveHandles || err != nil {
		t.Fatalf("existing handle = %d, %v", id, err)
	}

	if len(table.entries) != maxLiveHandles {
		t.Fatal("live handles evicted")
	}
}
