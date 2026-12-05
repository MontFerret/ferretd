package client

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDebugCancellationPreservesDeadlineAndCommittedSuccess(t *testing.T) {
	expired, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()

	failure := &DebugFailure{Message: "cancelled", causes: []error{context.Canceled, ErrDebugCleanup}}
	reply := debugResult{err: failure}

	_, err := reply.forContext(expired)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || !errors.Is(err, ErrDebugCleanup) {
		t.Fatalf("expired result = %v", err)
	}

	if !errors.Is(failure, context.Canceled) || errors.Is(failure, context.DeadlineExceeded) {
		t.Fatalf("the decoded failure was mutated: %v", failure)
	}

	if _, err := (debugResult{}).forContext(expired); err != nil {
		t.Fatalf("committed success lost to deadline: %v", err)
	}
}
