package server

import (
	"runtime"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
)

func TestMutationCapabilityInvalidateWaitsForAdmittedMutation(t *testing.T) {
	id := session.SessionID("mutation")
	capability := NewSessionMutationCapability(true)
	capability.Grant(id)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	mutated := make(chan error, 1)
	go func() {
		_, err := capability.withMutation(id, func() error {
			entered <- struct{}{}
			<-release
			return nil
		})
		mutated <- err
	}()
	<-entered

	invalidated := make(chan struct{})
	invalidateStarted := make(chan struct{})
	go func() {
		close(invalidateStarted)
		capability.Invalidate(id)
		close(invalidated)
	}()
	<-invalidateStarted
	deadline := time.Now().Add(time.Second)
	for capability.mu.TryRLock() {
		capability.mu.RUnlock()
		if time.Now().After(deadline) {
			t.Fatal("invalidation did not begin waiting for the admitted mutation")
		}
		runtime.Gosched()
	}
	select {
	case <-invalidated:
		t.Fatal("invalidation overtook an admitted in-memory mutation")
	default:
	}
	close(release)
	if err := <-mutated; err != nil {
		t.Fatal(err)
	}
	select {
	case <-invalidated:
	case <-time.After(time.Second):
		t.Fatal("invalidation did not proceed after in-memory mutation completed")
	}
}

func TestMutationCapabilityPreserveHandoffDeniesInBothModes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		leased bool
	}{
		{name: "without a lease"},
		{name: "with a lease", leased: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parked, other := session.SessionID("parked"), session.SessionID("other")
			capability := NewSessionMutationCapability(tc.leased)
			capability.Grant(parked)
			capability.Grant(other)
			capability.preserveHandoff(parked)
			if capability.allows(parked) {
				t.Fatal("preserved handoff admitted a mutation")
			}
			if !capability.allows(other) {
				t.Fatal("preserving one session denied another")
			}
			capability.Remove(parked)
			if got := capability.allows(parked); got != !tc.leased {
				t.Fatalf("allows after Remove = %t, want %t", got, !tc.leased)
			}
		})
	}
}

// Invalidate reports ownership loss, which has no meaning without a lease.
// Delegation-child liveness calls it on Close in that mode and relies on the
// children's cancellation saves still landing.
func TestMutationCapabilityInvalidateIsLeaseOnly(t *testing.T) {
	id := session.SessionID("child")
	capability := NewSessionMutationCapability(false)
	capability.Invalidate(id)
	if !capability.allows(id) {
		t.Fatal("Invalidate denied a mutation without a lease")
	}
}
