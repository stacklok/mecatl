package mem

import (
	"context"
	"sync"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/history"
)

// Backend is a standalone, unfenced in-memory history.Backend for unit tests
// and examples that do not exercise groups or leases. Construct it with
// NewUnfenced; its zero value is not usable and it must not be copied after
// use. Callers exercising groups and leases should use Store via New instead.
type Backend struct {
	mu   sync.RWMutex
	logs logStore
}

var _ history.Backend = (*Backend)(nil)

// NewUnfenced returns an empty isolated unfenced byte backend with no group
// leases, codec, or retry policy. Use New for the group-leased Store.
func NewUnfenced() *Backend {
	return &Backend{logs: newLogStore()}
}

// Observe reads the head and requested ordinal under one lock. An absent history
// has zero evidence. Returned references contain no mutable storage.
func (s *Backend) Observe(ctx context.Context, id resourceid.ID, sequence int64) (history.Observation, error) {
	if err := checkScope(ctx, id); err != nil {
		return history.Observation{}, err
	}
	if sequence < 0 {
		return history.Observation{}, invalid("sequence must not be negative")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return history.Observation{}, err
	}
	return s.logs.observe(id, sequence), nil
}

// Append copies opaque bytes only on successful expected-head comparison. It
// validates index metadata, not canonical encoding or parent links. A failed CAS
// returns coherent head/ordinal evidence without copying or retrying the write.
func (s *Backend) Append(ctx context.Context, id resourceid.ID, expected history.CommitRef, commit history.ByteCommit) (history.Observation, error) {
	if err := checkScope(ctx, id); err != nil {
		return history.Observation{}, err
	}
	if err := validateAppend(expected, commit); err != nil {
		return history.Observation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return history.Observation{}, err
	}
	o, _, err := s.logs.append(ctx, id, expected, commit)
	return o, err
}

// Read verifies indexed boundaries and captures immutable entries under one lock.
// It sizes the result and checks every byte/count cap before allocating or copying
// commit storage. Errors return nil output, including on a per-commit cap breach.
func (s *Backend) Read(ctx context.Context, id resourceid.ID, request history.ByteReadRequest) ([]history.ByteCommit, error) {
	if err := checkScope(ctx, id); err != nil {
		return nil, err
	}
	if err := validateByteReadRequest(request); err != nil {
		return nil, err
	}
	entries, err := s.readEntries(ctx, id, request)
	if err != nil {
		return nil, err
	}
	return materializeRead(ctx, entries, request)
}

// --- File-private helpers ---

func (s *Backend) readEntries(ctx context.Context, id resourceid.ID, request history.ByteReadRequest) ([]history.ByteCommit, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.logs.readEntries(id, request)
}
