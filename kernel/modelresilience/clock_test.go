package modelresilience

import (
	"context"
	"sync"
	"testing"
	"time"
)

// testTimeout is a wall-clock safety net that fails a hung test; tests never
// rely on it for ordering.
const testTimeout = 10 * time.Second

// fakeClock is a deterministic Clock advanced explicitly by tests.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters map[*clockWaiter]struct{}
	// changed is closed and replaced whenever waiters or now change.
	changed chan struct{}
}

type clockWaiter struct {
	until time.Time
	ch    chan struct{}
}

func newFakeClock() *fakeClock {
	return &fakeClock{
		now:     time.Unix(1_000_000, 0),
		waiters: make(map[*clockWaiter]struct{}),
		changed: make(chan struct{}),
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Wait(ctx context.Context, until time.Time) error {
	c.mu.Lock()
	if !c.now.Before(until) {
		c.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	w := &clockWaiter{until: until, ch: make(chan struct{})}
	c.waiters[w] = struct{}{}
	c.broadcastLocked()
	c.mu.Unlock()
	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.waiters, w)
		c.broadcastLocked()
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *fakeClock) broadcastLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// Advance moves time forward and wakes every waiter whose deadline is reached.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for w := range c.waiters {
		if !c.now.Before(w.until) {
			close(w.ch)
			delete(c.waiters, w)
		}
	}
	c.broadcastLocked()
}

// waitForDeadline blocks until at least one waiter is waiting on until.
func (c *fakeClock) waitForDeadline(t *testing.T, until time.Time) {
	t.Helper()
	timer := time.NewTimer(testTimeout)
	defer timer.Stop()
	for {
		c.mu.Lock()
		for w := range c.waiters {
			if w.until.Equal(until) {
				c.mu.Unlock()
				return
			}
		}
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ch:
		case <-timer.C:
			t.Fatalf("timed out waiting for clock waiter at %v", until)
		}
	}
}

var _ Clock = (*fakeClock)(nil)
