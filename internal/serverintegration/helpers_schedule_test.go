package serverintegration

import (
	"context"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// eventually polls f every 20ms until it returns true or the deadline elapses.
// A copy of the server tests' helper.
func eventually(deadline time.Duration, f func() bool) bool {
	deadlineAt := time.Now().Add(deadline)
	for time.Now().Before(deadlineAt) {
		if f() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return f()
}

// fakeLease is a port.SessionLease that grants every Acquire and counts
// acquires and releases. A copy of the server tests' fakeLease, reduced to
// what the schedule tests read: no scripted failures or hooks.
type fakeLease struct {
	mu sync.Mutex

	acquires int
	releases int
}

func (f *fakeLease) Acquire(_ context.Context, id session.SessionID, owner string) (port.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquires++
	return port.Lease{SessionID: id, Owner: owner, Token: 1, Expiry: time.Now().Add(time.Hour)}, nil
}

func (*fakeLease) Renew(_ context.Context, l port.Lease) (port.Lease, error) {
	return l, nil
}

func (f *fakeLease) Release(_ context.Context, _ port.Lease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases++
	return nil
}
