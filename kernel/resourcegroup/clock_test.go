package resourcegroup_test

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
	// registered counts every Wait that blocked.
	registered int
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
	c.registered++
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

// Registered returns how many Waits have blocked so far.
func (c *fakeClock) Registered() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.registered
}

// WaitForRegistered blocks until at least n Waits have blocked in total.
func (c *fakeClock) WaitForRegistered(t *testing.T, n int) {
	t.Helper()
	c.waitUntil(t, "registrations", func(_ []time.Time, registered int) bool { return registered >= n })
}

// waitUntil blocks until cond holds for the pending waiter deadlines and the
// registration count. cond runs with c.mu held.
func (c *fakeClock) waitUntil(t *testing.T, what string, cond func([]time.Time, int) bool) {
	t.Helper()
	timeout := time.After(testTimeout)
	for {
		c.mu.Lock()
		deadlines := make([]time.Time, 0, len(c.waiters))
		for w := range c.waiters {
			deadlines = append(deadlines, w.until)
		}
		changed := c.changed
		ok := cond(deadlines, c.registered)
		c.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("timed out waiting for %s; pending deadlines %v", what, deadlines)
		}
	}
}

// WaitForDeadline blocks until some goroutine waits for exactly at.
func (c *fakeClock) WaitForDeadline(t *testing.T, at time.Time) {
	t.Helper()
	c.waitUntil(t, "deadline "+at.String(), func(ds []time.Time, _ int) bool {
		for _, d := range ds {
			if d.Equal(at) {
				return true
			}
		}
		return false
	})
}

// WaitForWaiters blocks until exactly n goroutines wait on the clock.
func (c *fakeClock) WaitForWaiters(t *testing.T, n int) {
	t.Helper()
	c.waitUntil(t, "waiter count", func(ds []time.Time, _ int) bool { return len(ds) == n })
}
