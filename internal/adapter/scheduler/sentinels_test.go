package scheduler_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/scheduler"
)

// TestFireNowSentinelsUnwrapToPortAndKeepTheirText: a host that may not import
// this package recognises each rejection through its engine/port sentinel, and the
// text a client sees does not change.
func TestFireNowSentinelsUnwrapToPortAndKeepTheirText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		sentinel error
		port     error
		text     string
	}{
		{"overlap", scheduler.ErrFireNowOverlap, port.ErrFireNowOverlap, "scheduler: fire-now skipped (prior fire still running)"},
		{"disabled", scheduler.ErrFireNowDisabled, port.ErrFireNowDisabled, "scheduler: fire-now rejected (schedule disabled)"},
		{"exhausted", scheduler.ErrFireNowExhausted, port.ErrFireNowExhausted, "scheduler: fire-now rejected (one-shot already fired)"},
		{"not leader", scheduler.ErrNotLeader, port.ErrFireNowNotLeader, "scheduler: not the leader (a peer replica is; retry against the leader)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.sentinel.Error(); got != tc.text {
				t.Errorf("text = %q, want %q", got, tc.text)
			}
			if !errors.Is(tc.sentinel, tc.port) {
				t.Errorf("errors.Is(sentinel, %v) = false", tc.port)
			}
			wrapped := fmt.Errorf("fire: %w", tc.sentinel)
			if !errors.Is(wrapped, tc.sentinel) || !errors.Is(wrapped, tc.port) {
				t.Error("a wrapped sentinel stops matching itself or its port sentinel")
			}
			for _, other := range tests {
				if other.name != tc.name && errors.Is(tc.sentinel, other.port) {
					t.Errorf("sentinel %s matches the port sentinel of %s", tc.name, other.name)
				}
			}
		})
	}
}
