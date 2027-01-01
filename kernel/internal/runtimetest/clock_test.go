package runtimetest

import (
	"context"
	"errors"
	"testing"
	"time"
)

var epoch = time.Unix(1_000_000, 0)

// waitAsync runs c.Wait in a goroutine and returns its result channel.
func waitAsync(ctx context.Context, wait func(context.Context, time.Time) error, until time.Time) <-chan error {
	res := make(chan error, 1)
	go func() { res <- wait(ctx, until) }()
	return res
}

func expectResult(t *testing.T, res <-chan error, want error) {
	t.Helper()
	select {
	case err := <-res:
		if !errors.Is(err, want) {
			t.Fatalf("Wait = %v, want %v", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return")
	}
}

func expectPending(t *testing.T, res <-chan error) {
	t.Helper()
	select {
	case err := <-res:
		t.Fatalf("Wait returned early: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestWallClock(t *testing.T) {
	var c WallClock
	if c.Now().Location() != time.UTC {
		t.Fatalf("Now location = %v, want UTC", c.Now().Location())
	}
	if err := c.Wait(canceled(), c.Now().Add(-time.Second)); err != nil {
		t.Fatalf("Wait(past) = %v, want nil", err)
	}
	if err := c.Wait(context.Background(), c.Now().Add(5*time.Millisecond)); err != nil {
		t.Fatalf("Wait(near future) = %v, want nil", err)
	}
	if err := c.Wait(canceled(), c.Now().Add(time.Hour)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait(canceled) = %v, want context.Canceled", err)
	}
}

func TestFrozenClock(t *testing.T) {
	c := NewFrozenClock(epoch)
	if !c.Now().Equal(epoch) {
		t.Fatalf("Now = %v, want %v", c.Now(), epoch)
	}
	for name, until := range map[string]time.Time{"past": epoch.Add(-time.Second), "equal": epoch} {
		if err := c.Wait(canceled(), until); err != nil {
			t.Fatalf("Wait(%s) = %v, want nil", name, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	res := waitAsync(ctx, c.Wait, epoch.Add(time.Second))
	expectPending(t, res)
	cancel()
	expectResult(t, res, context.Canceled)
}

func TestGateClock(t *testing.T) {
	t.Run("release", func(t *testing.T) {
		release := make(chan struct{})
		c := GateClock{Release: release}
		res := waitAsync(context.Background(), c.Wait, epoch)
		expectPending(t, res)
		close(release)
		expectResult(t, res, nil)
	})
	t.Run("cancel", func(t *testing.T) {
		c := GateClock{Release: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		res := waitAsync(ctx, c.Wait, epoch)
		expectPending(t, res)
		cancel()
		expectResult(t, res, context.Canceled)
	})
	t.Run("now", func(t *testing.T) {
		if (GateClock{}).Now().Location() != time.UTC {
			t.Fatal("Now is not UTC")
		}
	})
}

func TestFakeClockAdvanceWakesDueWaitersOnly(t *testing.T) {
	c := NewFakeClock(epoch)
	soon, later := epoch.Add(time.Second), epoch.Add(time.Minute)
	soonRes := waitAsync(context.Background(), c.Wait, soon)
	ctx, cancel := context.WithCancel(context.Background())
	laterRes := waitAsync(ctx, c.Wait, later)
	c.WaitForDeadline(t, soon)
	c.WaitForDeadline(t, later)

	c.Advance(time.Second)
	expectResult(t, soonRes, nil)
	expectPending(t, laterRes)
	if !c.Now().Equal(soon) {
		t.Fatalf("Now = %v, want %v", c.Now(), soon)
	}

	c.Advance(time.Minute)
	expectResult(t, laterRes, nil)
	cancel()
}

func TestFakeClockWaitPastOrEqualReturnsNil(t *testing.T) {
	c := NewFakeClock(epoch)
	for name, until := range map[string]time.Time{"past": epoch.Add(-time.Second), "equal": epoch} {
		if err := c.Wait(canceled(), until); err != nil {
			t.Fatalf("Wait(%s) = %v, want nil", name, err)
		}
	}
}

func TestFakeClockWaitAlreadyCanceled(t *testing.T) {
	c := NewFakeClock(epoch)
	if err := c.Wait(canceled(), epoch.Add(time.Second)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait = %v, want context.Canceled", err)
	}
	if n := len(c.waiters); n != 0 {
		t.Fatalf("%d waiters registered for a canceled ctx", n)
	}
}

func TestFakeClockCancelRemovesWaiter(t *testing.T) {
	c := NewFakeClock(epoch)
	ctx, cancel := context.WithCancel(context.Background())
	until := epoch.Add(time.Second)
	res := waitAsync(ctx, c.Wait, until)
	c.WaitForDeadline(t, until)
	cancel()
	expectResult(t, res, context.Canceled)

	c.mu.Lock()
	n := len(c.waiters)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d waiters remain after cancel", n)
	}
}

func TestFakeClockWaitForDeadlineMatchesExactDeadline(t *testing.T) {
	c := NewFakeClock(epoch)
	target := epoch.Add(3 * time.Second)
	done := make(chan error, 1)
	go func() { done <- c.AwaitDeadline(target) }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A waiter at a different deadline must not satisfy the wait.
	other := waitAsync(ctx, c.Wait, epoch.Add(time.Second))
	c.WaitForDeadline(t, epoch.Add(time.Second))
	select {
	case <-done:
		t.Fatal("AwaitDeadline returned for a non-matching deadline")
	case <-time.After(20 * time.Millisecond):
	}
	exact := waitAsync(ctx, c.Wait, target)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("AwaitDeadline = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AwaitDeadline did not observe the exact deadline")
	}
	cancel()
	expectResult(t, other, context.Canceled)
	expectResult(t, exact, context.Canceled)
}

func TestFakeClockAwaitDeadlineWithRegisteredWaiter(t *testing.T) {
	c := NewFakeClock(epoch)
	target := epoch.Add(time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := waitAsync(ctx, c.Wait, target)
	if err := c.AwaitDeadline(target); err != nil {
		t.Fatalf("AwaitDeadline = %v, want nil", err)
	}
	cancel()
	expectResult(t, res, context.Canceled)
}
