package resourcegroup_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
)

func TestGroupRenewsLease(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	start := h.clock.Now()
	b.renew = func(ctx context.Context, gen groupstorage.Generation, ttl time.Duration) error {
		// Time passes during the call; validity counts from before it.
		h.clock.Advance(300 * time.Millisecond)
		return b.Backend.Renew(ctx, gen, ttl)
	}
	m := h.manager()
	h.load(m)
	for i := range 3 {
		due := start.Add(time.Duration(i+1) * renewInterval)
		h.clock.WaitForDeadline(t, due)
		h.clock.Advance(due.Sub(h.clock.Now()))
		h.clock.WaitForDeadline(t, due.Add(renewInterval))
		if got := b.renews.Load(); got != int32(i+1) {
			t.Fatalf("renews = %d, want %d", got, i+1)
		}
	}
	// The renewed lease still excludes other acquisitions past the first TTL.
	if !h.clock.Now().After(start.Add(leaseDuration)) {
		t.Fatal("test clock did not pass the first TTL")
	}
	if _, err := b.Backend.Claim(context.Background(), groupstorage.NewAcquisitionID(), leaseDuration); !errors.Is(err, groupstorage.ErrHeld) {
		t.Fatalf("competing Claim() = %v, want ErrHeld", err)
	}
}

func TestGroupRetriesTransientRenewal(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	start := h.clock.Now()
	b.renew = func(ctx context.Context, gen groupstorage.Generation, ttl time.Duration) error {
		if b.renews.Load() == 1 {
			return errTransient
		}
		return b.Backend.Renew(ctx, gen, ttl)
	}
	m := h.manager()
	g := h.load(m)
	h.clock.WaitForDeadline(t, start.Add(renewInterval))
	h.clock.Advance(renewInterval)
	retry := start.Add(renewInterval + retryInterval)
	h.clock.WaitForDeadline(t, retry)
	h.clock.Advance(retryInterval)
	h.clock.WaitForDeadline(t, retry.Add(renewInterval))
	if b.renews.Load() != 2 || g.Err() != nil {
		t.Fatalf("renews %d, Err %v", b.renews.Load(), g.Err())
	}
}

func TestGroupShutdownClean(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	m := h.manager()
	g := h.load(m)
	// Each resource finishes only after both started, proving concurrency, and
	// observes live ownership while draining.
	both := make(chan struct{})
	drain := func(r **testResource) func(context.Context) error {
		return func(ctx context.Context) error {
			<-both
			if ctx.Err() != nil || (*r).h.Context().Err() != nil {
				return errors.New("drain context not live")
			}
			return nil
		}
	}
	var r1, r2 *testResource
	r1 = createResource(t, g, drain(&r1))
	r2 = createResource(t, g, drain(&r2))
	shutdown := make(chan error, 1)
	go func() { shutdown <- g.Shutdown(context.Background()) }()
	recv(t, r1.shutdownStarted)
	recv(t, r2.shutdownStarted)
	close(both)
	if err := recv(t, shutdown); err != nil {
		t.Fatal(err)
	}
	recv(t, g.Done())
	if r1.h.Context().Err() == nil || r2.h.Context().Err() == nil {
		t.Fatal("Handle.Context() live after Done")
	}
	if b.releases.Load() != 1 || g.Err() != nil {
		t.Fatalf("releases %d, Err %v", b.releases.Load(), g.Err())
	}
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatalf("repeated Shutdown() = %v", err)
	}
	// Renewal stopped: nothing waits on the clock.
	h.clock.WaitForWaiters(t, 0)
	if r1.shutdownCalls.Load() != 1 || r2.shutdownCalls.Load() != 1 {
		t.Fatal("resource shut down more than once")
	}
}

func TestGroupRenewsDuringGracefulShutdown(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	start := h.clock.Now()
	m := h.manager()
	g := h.load(m)
	unblock := make(chan struct{})
	r := createResource(t, g, func(context.Context) error { <-unblock; return nil })
	shutdown := make(chan error, 1)
	go func() { shutdown <- g.Shutdown(context.Background()) }()
	recv(t, r.shutdownStarted)
	h.clock.WaitForDeadline(t, start.Add(renewInterval))
	h.clock.Advance(renewInterval)
	h.clock.WaitForDeadline(t, start.Add(2*renewInterval))
	close(unblock)
	if err := recv(t, shutdown); err != nil {
		t.Fatal(err)
	}
	if got := b.Events(); !slices.Equal(got, []string{"renew", "release"}) {
		t.Fatalf("events = %v, want renew then release", got)
	}
}

func TestGroupShutdownHungResource(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	m := h.manager()
	g := h.load(m)
	unblock := make(chan struct{})
	defer close(unblock)
	r := createResource(t, g, func(context.Context) error { <-unblock; return nil })
	ctx, cancel := context.WithCancel(context.Background())
	shutdown := make(chan error, 1)
	go func() { shutdown <- g.Shutdown(ctx) }()
	drainCtx := recv(t, r.shutdownCtx)
	if drainCtx.Err() != nil || r.h.Context().Err() != nil {
		t.Fatal("graceful drain started with canceled contexts")
	}
	cancel()
	if err := recv(t, shutdown); !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown() = %v", err)
	}
	recv(t, g.Done())
	recv(t, drainCtx.Done())
	if r.h.Context().Err() == nil {
		t.Fatal("Handle.Context() live after dirty teardown")
	}
	if b.releases.Load() != 0 {
		t.Fatal("dirty teardown released the lease")
	}
	if err := g.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Err() = %v", err)
	}
	h.clock.WaitForWaiters(t, 0)
}

func TestGroupShutdownResourceFailures(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	m := h.manager()
	g := h.load(m)
	failure := errors.New("shutdown failed")
	createResource(t, g, func(context.Context) error { panic("boom") })
	failing := createResource(t, g, func(context.Context) error { return failure })
	healthy := createResource(t, g, nil)
	err := g.Shutdown(context.Background())
	if !errors.Is(err, failure) || err == nil || !strings.Contains(err.Error(), "resource shutdown panic: boom") {
		t.Fatalf("Shutdown() = %v", err)
	}
	if failing.shutdownCalls.Load() != 1 || healthy.shutdownCalls.Load() != 1 {
		t.Fatal("sibling teardown skipped")
	}
	if b.releases.Load() != 0 {
		t.Fatal("teardown with resource errors released the lease")
	}
}

func TestGroupReleaseFailure(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	releaseErr := errors.New("release failed")
	b.release = func(context.Context, groupstorage.Generation) error { return releaseErr }
	m := h.manager()
	g := h.load(m)
	if err := g.Shutdown(context.Background()); !errors.Is(err, releaseErr) {
		t.Fatalf("Shutdown() = %v", err)
	}
	if !errors.Is(g.Err(), releaseErr) {
		t.Fatalf("Err() = %v", g.Err())
	}
}

func TestGroupUnstoppedRenewalSkipsRelease(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	start := h.clock.Now()
	entered, unblock := make(chan struct{}), make(chan struct{})
	defer close(unblock)
	b.renew = func(context.Context, groupstorage.Generation, time.Duration) error {
		close(entered)
		<-unblock // ignores cancellation
		return nil
	}
	m := h.manager()
	g := h.load(m)
	h.clock.WaitForDeadline(t, start.Add(renewInterval))
	h.clock.Advance(renewInterval)
	recv(t, entered)
	// The renewal attempt's timeout waiter registers asynchronously.
	h.clock.WaitForDeadline(t, start.Add(renewInterval+attemptTimeout))
	registered := h.clock.Registered()
	shutdown := make(chan error, 1)
	go func() { shutdown <- g.Shutdown(context.Background()) }()
	// With no resources, teardown's only clock wait bounds stopping renewal.
	h.clock.WaitForRegistered(t, registered+1)
	h.clock.Advance(attemptTimeout)
	if err := recv(t, shutdown); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown() = %v", err)
	}
	if b.releases.Load() != 0 {
		t.Fatal("released while renewal may still be running")
	}
}

func TestGroupInvoluntaryLeaseLoss(t *testing.T) {
	for name, trigger := range map[string]func(h *harness, start time.Time){
		"local expiry": func(h *harness, start time.Time) {
			h.clock.WaitForDeadline(h.t, start.Add(renewInterval))
			h.clock.Advance(leaseDuration + time.Second)
		},
		"superseded": func(h *harness, start time.Time) {
			h.backend(h.gid).renew = func(context.Context, groupstorage.Generation, time.Duration) error {
				return fmt.Errorf("renew: %w", groupstorage.ErrSuperseded)
			}
			h.clock.WaitForDeadline(h.t, start.Add(renewInterval))
			h.clock.Advance(renewInterval)
		},
		"released": func(h *harness, start time.Time) {
			h.backend(h.gid).renew = func(context.Context, groupstorage.Generation, time.Duration) error {
				return groupstorage.ErrReleased
			}
			h.clock.WaitForDeadline(h.t, start.Add(renewInterval))
			h.clock.Advance(renewInterval)
		},
		"invalid": func(h *harness, start time.Time) {
			h.backend(h.gid).renew = func(context.Context, groupstorage.Generation, time.Duration) error {
				return groupstorage.ErrInvalid
			}
			h.clock.WaitForDeadline(h.t, start.Add(renewInterval))
			h.clock.Advance(renewInterval)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b := h.backend(h.gid)
			start := h.clock.Now()
			m := h.manager()
			g := h.load(m)
			unblock := make(chan struct{})
			defer close(unblock)
			hung := createResource(t, g, func(context.Context) error { <-unblock; return nil })
			quick := createResource(t, g, nil)
			trigger(h, start)

			drainCtx := recv(t, hung.shutdownCtx)
			if drainCtx.Err() == nil || hung.h.Context().Err() == nil {
				t.Fatal("involuntary teardown started with live contexts")
			}
			if quickCtx := recv(t, quick.shutdownCtx); quickCtx.Err() == nil {
				t.Fatal("involuntary Shutdown ctx is live")
			}
			if err := g.Err(); err != resourcegroup.ErrLeaseLost {
				t.Fatalf("Err() = %v", err)
			}
			if _, err := resourcegroup.Load(context.Background(), g, engineid.New(testKind), construct); err != resourcegroup.ErrGroupShuttingDown {
				t.Fatalf("Load() after lease loss = %v", err)
			}
			// Waiting for the hung resource is bounded by ShutdownTimeout and does not finish early.
			h.clock.WaitForDeadline(t, h.clock.Now().Add(shutdownTimeout))
			h.clock.Advance(shutdownTimeout - 100*time.Millisecond)
			select {
			case <-g.Done():
				t.Fatal("Done closed before ShutdownTimeout elapsed")
			default:
			}
			h.clock.Advance(100 * time.Millisecond)
			recv(t, g.Done())
			if err := g.Shutdown(context.Background()); !errors.Is(err, resourcegroup.ErrLeaseLost) {
				t.Fatalf("Shutdown() after loss = %v", err)
			}
			if b.releases.Load() != 0 {
				t.Fatal("lease loss released the lease")
			}
			if g.Err() != resourcegroup.ErrLeaseLost {
				t.Fatalf("Err() after Done = %v", g.Err())
			}
		})
	}
}

func TestGroupLeaseLossDuringGracefulShutdown(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	start := h.clock.Now()
	b.renew = func(context.Context, groupstorage.Generation, time.Duration) error {
		return groupstorage.ErrSuperseded
	}
	m := h.manager()
	g := h.load(m)
	unblock := make(chan struct{})
	defer close(unblock)
	r := createResource(t, g, func(context.Context) error { <-unblock; return nil })
	shutdown := make(chan error, 1)
	go func() { shutdown <- g.Shutdown(context.Background()) }()
	drainCtx := recv(t, r.shutdownCtx)
	h.clock.WaitForDeadline(t, start.Add(renewInterval))
	h.clock.Advance(renewInterval)
	// Lease loss cancels the drain at once even though the caller's ctx is
	// Background, then bounds the wait by ShutdownTimeout.
	recv(t, drainCtx.Done())
	if r.h.Context().Err() == nil {
		t.Fatal("Handle.Context() live after lease loss")
	}
	h.clock.WaitForDeadline(t, h.clock.Now().Add(shutdownTimeout))
	h.clock.Advance(shutdownTimeout - 100*time.Millisecond)
	select {
	case <-g.Done():
		t.Fatal("Done closed before ShutdownTimeout elapsed")
	default:
	}
	h.clock.Advance(100 * time.Millisecond)
	if err := recv(t, shutdown); !errors.Is(err, resourcegroup.ErrLeaseLost) {
		t.Fatalf("Shutdown() = %v", err)
	}
	if b.releases.Load() != 0 {
		t.Fatal("lease loss released the lease")
	}
}

func TestGroupLocalValidityAnchoredAtSendTime(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	start := h.clock.Now()
	const callLatency = 500 * time.Millisecond
	b.renew = func(ctx context.Context, gen groupstorage.Generation, ttl time.Duration) error {
		if b.renews.Load() == 1 {
			h.clock.Advance(callLatency)
			return b.Backend.Renew(ctx, gen, ttl)
		}
		// Subsequent renewals fail transiently and must never extend validUntil.
		return errTransient
	}
	m := h.manager()
	g := h.load(m)
	firstRenewSend := start.Add(renewInterval)
	h.clock.WaitForDeadline(t, firstRenewSend)
	h.clock.Advance(renewInterval)
	// First renew succeeded with sendTime = firstRenewSend, responseTime = firstRenewSend + 500ms.
	// Local validUntil MUST be firstRenewSend + leaseDuration (not responseTime + leaseDuration).
	validUntil := firstRenewSend.Add(leaseDuration)
	nextWake := firstRenewSend.Add(renewInterval)
	for h.clock.Now().Before(validUntil.Add(-100 * time.Millisecond)) {
		h.clock.WaitForDeadline(t, nextWake)
		step := min(nextWake.Sub(h.clock.Now()), validUntil.Add(-100*time.Millisecond).Sub(h.clock.Now()))
		if step <= 0 {
			break
		}
		h.clock.Advance(step)
		if g.Err() != nil {
			t.Fatalf("unexpected Err() before validUntil: %v", g.Err())
		}
		if !h.clock.Now().Before(nextWake) {
			nextWake = h.clock.Now().Add(retryInterval)
			if validUntil.Before(nextWake) {
				nextWake = validUntil
			}
		}
	}
	if g.Err() != nil {
		t.Fatalf("group lost lease early: %v", g.Err())
	}
	// Advance to exact sendTime+LeaseDuration (still 400ms before responseTime+LeaseDuration).
	h.clock.WaitForDeadline(t, validUntil)
	h.clock.Advance(validUntil.Sub(h.clock.Now()))
	eventually(t, "lease lost at sendTime+LeaseDuration", func() bool {
		return g.Err() == resourcegroup.ErrLeaseLost
	})
	h.clock.Advance(shutdownTimeout)
	recv(t, g.Done())
}

func TestGroupShutdownSynchronouslyMarksClosing(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	start := h.clock.Now()
	renewIn, renewGo := make(chan struct{}), make(chan struct{})
	b.renew = func(context.Context, groupstorage.Generation, time.Duration) error {
		close(renewIn)
		<-renewGo
		return nil
	}
	m := h.manager()
	g := h.load(m)
	h.clock.WaitForDeadline(t, start.Add(renewInterval))
	h.clock.Advance(renewInterval)
	recv(t, renewIn)
	// Renewal is blocked, so runTeardown cannot remove the group before renewGo closes.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.Shutdown(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown(canceled) = %v", err)
	}
	// Immediately after Shutdown returns, Manager.Load must observe slotClosing.
	if got, err := m.Load(context.Background(), h.gid); got != nil || err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("Load() after canceled Shutdown = %v, %v; want ErrGroupShuttingDown", got, err)
	}
	close(renewGo)
	recv(t, g.Done())
}

func TestGroupMembers(t *testing.T) {
	h := newHarness(t)
	m := h.manager()
	g := h.load(m)
	if g.GroupID() != h.gid {
		t.Fatalf("GroupID() = %v", g.GroupID())
	}
	r := createResource(t, g, nil)
	if err := appendRoot(r.h.Backend(), r.h.ResourceID()); err != nil {
		t.Fatal(err)
	}
	page, err := g.Members(context.Background(), testKind, groupstorage.MemberPageRequest{Limit: 10})
	if err != nil || !slices.Equal(page.Members, []engineid.ID{r.h.ResourceID()}) {
		t.Fatalf("Members() = %+v, %v", page, err)
	}
	if _, err := g.Members(context.Background(), testKind, groupstorage.MemberPageRequest{}); !errors.Is(err, groupstorage.ErrInvalid) {
		t.Fatalf("Members(invalid) = %v", err)
	}
}
