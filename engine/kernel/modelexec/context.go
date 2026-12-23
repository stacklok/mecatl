package modelexec

import (
	"context"

	"github.com/stacklok/mecatl/engine/kernel/session"
)

// WithRequestID returns a child of ctx carrying id as the invocation's
// correlation identity. An invalid (including zero) id shadows any inherited
// value, so RequestIDFromContext on the child reports absence. Like
// context.WithValue, it panics if ctx is nil.
//
// Interaction stamps its accepted request identity onto the admission context
// before calling Invoker.Invoke, replacing any value the caller supplied.
func WithRequestID(ctx context.Context, id session.ModelRequestID) context.Context {
	if id.Validate() != nil {
		id = session.ModelRequestID{}
	}
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestIDFromContext returns the valid ModelRequestID carried by ctx, or
// (zero, false) when ctx is nil, carries none, or WithRequestID cleared it.
//
// The value is a non-authoritative routing and correlation hint, like the
// contracts/sessionaffinity header it may feed: it grants no authority, and
// callers must never key authorization, tenant isolation, or billing on it.
// Propagating the root Session identity across delegated sessions is deferred
// to #2671.
func RequestIDFromContext(ctx context.Context) (session.ModelRequestID, bool) {
	if ctx == nil {
		return session.ModelRequestID{}, false
	}
	id, _ := ctx.Value(requestIDKey{}).(session.ModelRequestID)
	if id.Validate() != nil {
		return session.ModelRequestID{}, false
	}
	return id, true
}

// --- File-private state and helpers ---

// requestIDKey is the unexported context key for the invocation's
// ModelRequestID; only this package can set or shadow it.
type requestIDKey struct{}
