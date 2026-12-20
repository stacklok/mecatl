package modelexec_test

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// requestID builds a structurally valid ModelRequestID in a fresh Session.
func requestID(t *testing.T, run, request uint64) session.ModelRequestID {
	t.Helper()
	runID, err := session.NewRunID(session.NewSessionID(), run)
	if err != nil {
		t.Fatal(err)
	}
	id, err := session.NewModelRequestID(runID, request)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRequestIDContextRoundTrip(t *testing.T) {
	id := requestID(t, 2, 3)
	got, ok := modelexec.RequestIDFromContext(modelexec.WithRequestID(context.Background(), id))
	if !ok || got != id {
		t.Fatalf("RequestIDFromContext() = %v, %v; want %v, true", got, ok, id)
	}
	// A child context inherits the value; a nearer valid value shadows it.
	child, cancel := context.WithCancel(modelexec.WithRequestID(context.Background(), id))
	defer cancel()
	if got, ok := modelexec.RequestIDFromContext(child); !ok || got != id {
		t.Fatalf("inherited RequestIDFromContext() = %v, %v", got, ok)
	}
	other := requestID(t, 1, 1)
	if got, ok := modelexec.RequestIDFromContext(modelexec.WithRequestID(child, other)); !ok || got != other {
		t.Fatalf("shadowed RequestIDFromContext() = %v, %v; want %v", got, ok, other)
	}
}

func TestRequestIDContextAbsentAndCleared(t *testing.T) {
	//nolint:staticcheck // SA1012: nil context is the documented safe case.
	if got, ok := modelexec.RequestIDFromContext(nil); ok || got != (session.ModelRequestID{}) {
		t.Fatalf("nil ctx = %v, %v", got, ok)
	}
	if got, ok := modelexec.RequestIDFromContext(context.Background()); ok || got != (session.ModelRequestID{}) {
		t.Fatalf("absent = %v, %v", got, ok)
	}
	// A zero (invalid) identity clears rather than exposes an inherited value;
	// session constructors cannot produce other invalid identities.
	parent := modelexec.WithRequestID(context.Background(), requestID(t, 1, 1))
	if got, ok := modelexec.RequestIDFromContext(modelexec.WithRequestID(parent, session.ModelRequestID{})); ok || got != (session.ModelRequestID{}) {
		t.Fatalf("cleared = %v, %v", got, ok)
	}
	// Values under a foreign key of the same type are not visible.
	type foreignKey struct{}
	foreign := context.WithValue(context.Background(), foreignKey{}, requestID(t, 1, 1))
	if got, ok := modelexec.RequestIDFromContext(foreign); ok || got != (session.ModelRequestID{}) {
		t.Fatalf("foreign key = %v, %v", got, ok)
	}
}
