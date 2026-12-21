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

func TestMutationCapabilityWithoutLeaseDeniesOnlyInvalidatedSessions(t *testing.T) {
	parked, other := session.SessionID("parked"), session.SessionID("other")
	capability := NewSessionMutationCapability(false)
	capability.Invalidate(parked)
	if capability.allows(parked) {
		t.Fatal("invalidated session admitted without a lease")
	}
	if !capability.allows(other) {
		t.Fatal("untouched session denied without a lease")
	}
	capability.Remove(parked)
	if !capability.allows(parked) {
		t.Fatal("removed session still denied without a lease")
	}
	capability.Invalidate(parked)
	capability.Grant(parked)
	if !capability.allows(parked) {
		t.Fatal("granted session still denied without a lease")
	}
}
