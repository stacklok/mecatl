package server

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// SessionMutationCapability is the process-local proof that this Service may
// start a durable mutation for a session. It is deliberately not a backend
// fencing token: admission and invalidation are atomic locally, while a backend
// call admitted before invalidation may finish.
type SessionMutationCapability struct {
	mu       sync.RWMutex
	disabled bool
	states   map[session.SessionID]bool
}

// NewSessionMutationCapability constructs the local mutation gate. When leasing
// is not configured, enabled is false and the gate admits every mutation except
// those of a session whose persisted handoff a shutdown preserves.
func NewSessionMutationCapability(enabled bool) *SessionMutationCapability {
	return &SessionMutationCapability{disabled: !enabled, states: make(map[session.SessionID]bool)}
}

// Grant marks id as owned by this process.
func (c *SessionMutationCapability) Grant(id session.SessionID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.disabled {
		c.states[id] = true
	}
}

// Invalidate denies new mutations for id after ownership loss.
func (c *SessionMutationCapability) Invalidate(id session.SessionID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.disabled {
		c.states[id] = false
	}
}

// Remove forgets a normally released capability. It is safe only after every
// owner using the capability has settled.
func (c *SessionMutationCapability) Remove(id session.SessionID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.states, id)
}

// preserveHandoff denies new mutations for id whether or not leasing is
// configured. Shutdown calls it before cancelling a run whose awaiting snapshot
// is already persisted, so the engine's cancellation save cannot replace that
// handoff. Invalidate stays lease-only: it reports ownership loss, which has no
// meaning without a lease.
func (c *SessionMutationCapability) preserveHandoff(id session.SessionID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.states[id] = false
}

// Disable permanently turns the capability into the no-lease pass-through mode.
// It is used when an optional lease backend reports ErrLeaseUnsupported.
func (c *SessionMutationCapability) Disable() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disabled = true
	clear(c.states)
}

func (c *SessionMutationCapability) withMutation(id session.SessionID, mutate func() error) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.allowsLocked(id) {
		return false, nil
	}
	return true, mutate()
}

func (c *SessionMutationCapability) allows(id session.SessionID) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.allowsLocked(id)
}

// allowsLocked requires c.mu. With leasing configured, only an exact live Grant
// is authority. Creation uses the unwrapped store before an owner can exist;
// every later write must carry a tracked hold. Without leasing, the only entries
// are preserveHandoff denials. In both modes an explicit false entry keeps its
// denial during unwind.
func (c *SessionMutationCapability) allowsLocked(id session.SessionID) bool {
	valid, tracked := c.states[id]
	if c.disabled {
		return !tracked || valid
	}
	return tracked && valid
}

// GuardStore gates engine-owned snapshot saves at operation admission. Loads are
// read-only and pass through. Creation remains on Service's unwrapped store path.
func (c *SessionMutationCapability) GuardStore(next port.SessionStore) port.SessionStore {
	if next == nil {
		return nil
	}
	return capabilityStore{capability: c, next: next}
}

type capabilityStore struct {
	capability *SessionMutationCapability
	next       port.SessionStore
}

func (s capabilityStore) Save(ctx context.Context, sess *session.Session) error {
	if !s.capability.allows(sess.ID) {
		return fmt.Errorf("%w: %q", ErrSessionLeasedElsewhere, sess.ID)
	}
	return s.next.Save(ctx, sess)
}

func (s capabilityStore) Load(ctx context.Context, id session.SessionID) (*session.Session, error) {
	return s.next.Load(ctx, id)
}

// GuardToolCallRecorder drops audit-sidecar mutations that begin after local
// lease capability invalidation. The recorder port has no error return.
func (c *SessionMutationCapability) GuardToolCallRecorder(next port.ToolCallRecorder) port.ToolCallRecorder {
	if next == nil {
		return nil
	}
	return capabilityToolCallRecorder{capability: c, next: next}
}

type capabilityToolCallRecorder struct {
	capability *SessionMutationCapability
	next       port.ToolCallRecorder
}

func (r capabilityToolCallRecorder) ToolCall(id session.SessionID, call session.ToolCall, result session.ToolResult, queued, took time.Duration) {
	if r.capability.allows(id) {
		r.next.ToolCall(id, call, result, queued, took)
	}
}

// ToolCallForRun satisfies port.RunAwareToolCallRecorder, forwarding to
// r.next's richer form under the SAME capability.allows(id) gate ToolCall
// uses. Without this method, wrapping a RunAwareToolCallRecorder-capable
// recorder (e.g. productmetrics.Recorder) behind this capability guard would
// ERASE the optional capability: the engine's dispatch.go type-assertion is
// on Deps.ToolCallRecorder itself, so a wrapper implementing only the base
// interface fails that assertion regardless of what it wraps, silently
// disabling had_tool_call/tool_calls_per_run/time_to_first_value.
func (r capabilityToolCallRecorder) ToolCallForRun(runID string, id session.SessionID, call session.ToolCall, result session.ToolResult, queued, took time.Duration) {
	if !r.capability.allows(id) {
		return
	}
	if aware, ok := r.next.(port.RunAwareToolCallRecorder); ok {
		aware.ToolCallForRun(runID, id, call, result, queued, took)
		return
	}
	r.next.ToolCall(id, call, result, queued, took)
}

// Compile-time interface check: capabilityToolCallRecorder must keep
// forwarding port.RunAwareToolCallRecorder, or the same capability silently
// goes inert whenever a productmetrics.Recorder is guarded by it.
var _ port.RunAwareToolCallRecorder = capabilityToolCallRecorder{}
