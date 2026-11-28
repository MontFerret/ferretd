package dap

import (
	"errors"
	"math"
	"sync"

	apidebugger "github.com/MontFerret/api/debugger"
	"github.com/MontFerret/ferretd/internal/debug"
)

type (
	handleStatus uint8
	handleKind   uint8

	handleKey struct {
		kind          handleKind
		frame         int
		scope         debug.ScopeKind
		reference     apidebugger.ValueReference
		first, length int64 // absolute source interval for a virtual range
		filter        apidebugger.VariableFilter
	}

	handleEntry struct {
		handleKey
		view    scopeView
		runtime runtimeView
		name    string // domain scope name
	}

	handleInvalidation struct {
		frames, scopes, variables, stale int
	}

	handleTable struct {
		mu      sync.Mutex
		session debug.SessionID
		stop    uint64
		next    int64
		entries map[int]handleEntry
		ids     map[handleKey]int
		stale   map[int]handleKind
	}

	// Only serialized dispatch stages new handles. Events can invalidate a batch
	// while a runtime read is blocked. Until commit, its IDs are private.
	handleBatch struct {
		table   *handleTable
		session debug.SessionID
		stop    uint64
		first   int64
		newIDs  map[handleKey]int
		entries []handleEntry
	}
)

const (
	handleInvalid handleStatus = iota
	handleCurrent
	handleStale
)

const (
	frameHandle handleKind = iota + 1
	scopeHandle
	variableHandle
	scopeRangeHandle
	runtimeGroupHandle
	runtimeRangeHandle
	continuationHandle
)

const maxLiveHandles = 1 << 16

var (
	errHandlesExhausted  = errors.New("DAP inspection handle limit exceeded")
	errInspectionExpired = errors.New("debugger stop changed during inspection")
)

func newHandleTable() *handleTable {
	return &handleTable{
		next:    1,
		entries: make(map[int]handleEntry),
		ids:     make(map[handleKey]int),
		stale:   make(map[int]handleKind),
	}
}

func (t *handleTable) invalidateLocked() handleInvalidation {
	var result handleInvalidation

	if len(t.entries) > 0 {
		clear(t.stale)
		for id, entry := range t.entries {
			t.stale[id] = entry.kind
			switch entry.kind {
			case frameHandle:
				result.frames++
			case scopeHandle:
				result.scopes++
			default:
				result.variables++
			}
		}
	}

	clear(t.entries)
	clear(t.ids)
	t.session = ""
	t.stop = 0
	result.stale = len(t.stale)

	return result
}

func (t *handleTable) begin(session debug.SessionID, stop uint64) handleBatch {
	t.mu.Lock()
	defer t.mu.Unlock()

	if session != t.session || stop > t.stop {
		t.invalidateLocked()
		t.session = session
		t.stop = stop
	}

	return handleBatch{table: t, session: session, stop: stop, first: t.next}
}

func (t *handleTable) lookup(id int) (handleEntry, handleStatus) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if entry, ok := t.entries[id]; ok {
		return entry, handleCurrent
	}

	if kind, ok := t.stale[id]; ok {
		return handleEntry{handleKey: handleKey{kind: kind}}, handleStale
	}

	return handleEntry{}, handleInvalid
}

func (t *handleTable) FrameIndex(id int) (int, handleStatus) {
	entry, status := t.lookup(id)
	if entry.kind != frameHandle {
		return 0, handleInvalid
	}

	return entry.frame, status
}

func (t *handleTable) cachedScopes(frame int) []inspectionScope {
	t.mu.Lock()
	defer t.mu.Unlock()

	var result [2]inspectionScope
	for index, kind := range [...]debug.ScopeKind{debug.ScopeLocals, debug.ScopeParameters} {
		id, ok := t.ids[handleKey{kind: scopeHandle, frame: frame, scope: kind}]
		if !ok {
			return nil
		}

		result[index] = t.entries[id].scopeResponse(id)
	}

	return result[:]
}

func (b *handleBatch) stage(entry handleEntry) (int, error) {
	t := b.table
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.session != b.session || t.stop != b.stop || b.stop == 0 || t.next != b.first {
		return 0, errInspectionExpired
	}

	if id := t.ids[entry.handleKey]; id > 0 {
		if t.entries[id].runtime != entry.runtime {
			return 0, errChangedView
		}

		return id, nil
	}

	if id := b.newIDs[entry.handleKey]; id > 0 {
		if b.entries[int64(id)-b.first].runtime != entry.runtime {
			return 0, errChangedView
		}

		return id, nil
	}

	id := b.first + int64(len(b.entries))
	if id > math.MaxInt32 || len(t.entries)+len(b.entries) >= maxLiveHandles {
		return 0, errHandlesExhausted
	}

	if b.newIDs == nil {
		b.newIDs = make(map[handleKey]int)
	}

	b.newIDs[entry.handleKey] = int(id)
	b.entries = append(b.entries, entry)

	return int(id), nil
}

func (b *handleBatch) commit() error {
	t := b.table
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.session != b.session || t.stop != b.stop || b.stop == 0 || t.next != b.first {
		return errInspectionExpired
	}

	for _, entry := range b.entries {
		id := int(t.next)
		t.next++
		t.entries[id] = entry
		t.ids[entry.handleKey] = id
	}

	return nil
}

func (s *Server) invalidateHandles(cause string) {
	s.handles.mu.Lock()
	invalidated := s.handles.invalidateLocked()
	s.handles.mu.Unlock()
	s.logger.Debug().
		Str("cause", cause).
		Int("frames", invalidated.frames).
		Int("scopes", invalidated.scopes).
		Int("variables", invalidated.variables).
		Int("stale_handles", invalidated.stale).
		Msg("DAP handles invalidated")
}
