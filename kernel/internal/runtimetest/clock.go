package runtimetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/resourcegroup"
)

// WallClock is a resourcegroup.Clock over real UTC time. The zero value is
// ready to use.
type WallClock struct{}

// Now returns the current UTC time.
func (WallClock) Now() time.Time { return time.Now().UTC() }

// Wait returns nil once until is reached (immediately if it already has), or
// ctx.Err() if ctx is canceled first.
func (WallClock) Wait(ctx context.Context, until time.Time) error {
	d := time.Until(until)
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// FrozenClock is a resourcegroup.Clock that never advances, so leases never
// renew and timed waits never elapse. Construct it with [NewFrozenClock]; the
// zero value is the zero time.
type FrozenClock struct{ now time.Time }

// NewFrozenClock returns a FrozenClock fixed at now.
func NewFrozenClock(now time.Time) FrozenClock { return FrozenClock{now: now} }

// Now returns the fixed time.
func (c FrozenClock) Now() time.Time { return c.now }

// Wait returns nil when until is not after the fixed time; otherwise it blocks
// until ctx is canceled and returns ctx.Err().
func (c FrozenClock) Wait(ctx context.Context, until time.Time) error {
	if !c.now.Before(until) {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// GateClock is a resourcegroup.Clock over real UTC time whose Wait ignores its
// deadline and blocks until Release is closed, so a test can observe a waiting
// state (such as a retry backoff) without spending wall-clock time.
type GateClock struct {
	// Release unblocks every Wait when closed. A nil Release never unblocks.
	Release <-chan struct{}
}

// Now returns the current UTC time.
func (GateClock) Now() time.Time { return time.Now().UTC() }

// Wait returns nil once Release is closed, ctx.Err() if ctx is canceled first,
// or an error if neither happens within a 10 second safety bound.
func (c GateClock) Wait(ctx context.Context, _ time.Time) error {
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-c.Release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("gate clock: wait timed out before release")
	}
}

// FakeClock is a deterministic resourcegroup.Clock advanced only by [FakeClock.Advance].
// It is safe for concurrent use. Construct it with [NewFakeClock].
type FakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters map[*clockWaiter]struct{}
	// changed is closed and replaced whenever the waiter set changes.
	changed chan struct{}
}

// NewFakeClock returns a FakeClock starting at now.
func NewFakeClock(now time.Time) *FakeClock {
	return &FakeClock{now: now, waiters: map[*clockWaiter]struct{}{}, changed: make(chan struct{})}
}

// Now returns the current fake time.
func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Wait returns nil once the fake time reaches until (immediately if it already
// has), or ctx.Err() if ctx is canceled first. A canceled waiter is removed.
func (c *FakeClock) Wait(ctx context.Context, until time.Time) error {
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

// Advance moves time forward by d and wakes every waiter whose deadline is
// reached.
func (c *FakeClock) Advance(d time.Duration) {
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

// WaitForDeadline blocks until some goroutine is waiting for exactly at, and
// fails t if that does not happen within 10 seconds. Call it on the test
// goroutine; use [FakeClock.AwaitDeadline] elsewhere.
func (c *FakeClock) WaitForDeadline(t testing.TB, at time.Time) {
	t.Helper()
	if err := c.AwaitDeadline(at); err != nil {
		t.Fatal(err)
	}
}

// AwaitDeadline blocks until some goroutine is waiting for exactly at, or
// returns an error after 10 seconds. Unlike [FakeClock.WaitForDeadline] it is
// safe to call off the test goroutine.
func (c *FakeClock) AwaitDeadline(at time.Time) error {
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		c.mu.Lock()
		found := false
		for w := range c.waiters {
			found = found || w.until.Equal(at)
		}
		changed := c.changed
		c.mu.Unlock()
		if found {
			return nil
		}
		select {
		case <-changed:
		case <-timer.C:
			return fmt.Errorf("timed out waiting for clock deadline %v", at)
		}
	}
}

// --- File-private clock helpers ---

var (
	_ resourcegroup.Clock = WallClock{}
	_ resourcegroup.Clock = FrozenClock{}
	_ resourcegroup.Clock = GateClock{}
	_ resourcegroup.Clock = (*FakeClock)(nil)
)

// clockWaiter is one blocked FakeClock.Wait call.
type clockWaiter struct {
	until time.Time
	ch    chan struct{}
}

// broadcastLocked wakes WaitForDeadline pollers; the caller holds c.mu.
func (c *FakeClock) broadcastLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}
