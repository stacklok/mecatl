package resourcegroup_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// blockClaim makes b's first Claim signal entered and wait for unblock before
// delegating with a background context, ignoring cancellation like an
// uncooperative backend whose late grant still lands. Later claims delegate.
func blockClaim(b *faultBackend) (entered <-chan struct{}, unblock chan<- struct{}) {
	in, out := make(chan struct{}), make(chan struct{})
	b.claim = func(_ context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
		if b.claims.Load() == 1 {
			close(in)
			<-out
		}
		return b.innerClaim(context.Background(), acq, ttl)
	}
	return in, out
}

func TestManagerLoadCoalesces(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	entered, unblock := blockClaim(b)
	m := h.manager()
	const n = 5
	results := make([]<-chan result[*resourcegroup.Group], n)
	for i := range n {
		results[i] = goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) })
	}
	recv(t, entered)
	eventually(t, "all waiters joined", func() bool { return resourcegroup.OpenWaiters(m, h.gid) == n })
	close(unblock)
	first := recv(t, results[0])
	if first.err != nil || first.v == nil || first.v.GroupID() != h.gid {
		t.Fatalf("Load() = %v, %v", first.v, first.err)
	}
	for _, ch := range results[1:] {
		if got := recv(t, ch); got.v != first.v || got.err != nil {
			t.Fatalf("Load() = %p, %v; want %p", got.v, got.err, first.v)
		}
	}
	if got := b.claims.Load(); got != 1 {
		t.Fatalf("claims = %d, want 1", got)
	}
	// A resident group is returned without another claim.
	if g := h.load(m); g != first.v || b.claims.Load() != 1 {
		t.Fatalf("resident Load() = %p, claims %d", g, b.claims.Load())
	}
}

func TestManagerLoadRetriesLostClaimResponse(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	start := h.clock.Now()
	b.claim = func(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
		if b.claims.Load() == 1 {
			// The grant lands but its response is lost.
			if _, err := b.innerClaim(ctx, acq, ttl); err != nil {
				return 0, err
			}
			return 0, errTransient
		}
		// Time passes during the call; validity must count from before it.
		h.clock.Advance(200 * time.Millisecond)
		return b.innerClaim(ctx, acq, ttl)
	}
	m := h.manager()
	res := goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) })
	h.clock.WaitForDeadline(t, start.Add(retryInterval))
	h.clock.Advance(retryInterval)
	got := recv(t, res)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if b.claims.Load() != 2 || b.acqs[0] != b.acqs[1] || b.gens[0] == 0 || b.gens[0] != b.gens[1] {
		t.Fatalf("claims %d, acqs %v, gens %v; want two claims of one acquisition and generation", b.claims.Load(), b.acqs, b.gens)
	}
	// The first renewal is scheduled from the second Claim's send time.
	sendTime := start.Add(retryInterval)
	h.clock.WaitForDeadline(t, sendTime.Add(renewInterval))
}

func TestManagerLoadFailsFast(t *testing.T) {
	for name, test := range map[string]struct {
		claim  func(*harness) func(context.Context, groupstorage.AcquisitionID, time.Duration) (groupstorage.Generation, error)
		target error
	}{
		"held": {
			claim: func(h *harness) func(context.Context, groupstorage.AcquisitionID, time.Duration) (groupstorage.Generation, error) {
				if _, err := h.backend(h.gid).Backend.Claim(context.Background(), groupstorage.NewAcquisitionID(), leaseDuration); err != nil {
					h.t.Fatal(err)
				}
				return nil
			},
			target: groupstorage.ErrHeld,
		},
		"invalid": {
			claim: func(*harness) func(context.Context, groupstorage.AcquisitionID, time.Duration) (groupstorage.Generation, error) {
				return func(context.Context, groupstorage.AcquisitionID, time.Duration) (groupstorage.Generation, error) {
					return 0, fmt.Errorf("%w: rejected", groupstorage.ErrInvalid)
				}
			},
			target: groupstorage.ErrInvalid,
		},
		"zero generation": {
			claim: func(*harness) func(context.Context, groupstorage.AcquisitionID, time.Duration) (groupstorage.Generation, error) {
				return func(context.Context, groupstorage.AcquisitionID, time.Duration) (groupstorage.Generation, error) {
					return 0, nil
				}
			},
			target: resourcegroup.ErrInvalid,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b := h.backend(h.gid)
			b.claim = test.claim(h)
			m := h.manager()
			got := recv(t, goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) }))
			if got.v != nil || !errors.Is(got.err, test.target) {
				t.Fatalf("Load() = %v, %v; want %v", got.v, got.err, test.target)
			}
			if got := b.claims.Load(); got != 1 {
				t.Fatalf("claims = %d, want 1 (no retry)", got)
			}
			// The failed slot is gone: the next Load starts a fresh open.
			_ = recv(t, goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) }))
			if got := b.claims.Load(); got != 2 {
				t.Fatalf("claims after reload = %d, want 2", got)
			}
		})
	}
}

func TestManagerLoadResolveFailures(t *testing.T) {
	h := newHarness(t)
	other := groupid.NewGroupID()
	resolveErr := errors.New("resolve failed")
	h.cfg.ResolveStorage = func(_ context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
		if gid == h.gid {
			return h.backend(other), nil // backend for the wrong group
		}
		return nil, resolveErr
	}
	m := h.manager()
	if g, err := m.Load(context.Background(), h.gid); g != nil || err != resourcegroup.ErrInvalid {
		t.Fatalf("Load(mismatched backend) = %v, %v", g, err)
	}
	if g, err := m.Load(context.Background(), groupid.NewGroupID()); g != nil || err != resolveErr {
		t.Fatalf("Load(resolve error) = %v, %v", g, err)
	}
	if got := h.backend(other).claims.Load(); got != 0 {
		t.Fatalf("claims = %d, want 0", got)
	}
}

func TestManagerLoadCanceledBeforeStart(t *testing.T) {
	h := newHarness(t)
	m := h.manager()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if g, err := m.Load(ctx, h.gid); g != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Load() = %v, %v", g, err)
	}
	if got := h.backend(h.gid).claims.Load(); got != 0 {
		t.Fatalf("claims = %d, want 0", got)
	}
}

func TestManagerLoadWaiterCancellationKeepsSharedOpen(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	entered, unblock := blockClaim(b)
	m := h.manager()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := goResult(func() (*resourcegroup.Group, error) { return m.Load(ctx, h.gid) })
	kept := goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) })
	recv(t, entered)
	eventually(t, "both waiters joined", func() bool { return resourcegroup.OpenWaiters(m, h.gid) == 2 })
	cancel()
	if got := recv(t, canceled); got.v != nil || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled Load() = %v, %v", got.v, got.err)
	}
	if got := resourcegroup.OpenWaiters(m, h.gid); got != 1 {
		t.Fatalf("waiters = %d, want 1", got)
	}
	close(unblock)
	if got := recv(t, kept); got.v == nil || got.err != nil {
		t.Fatalf("kept Load() = %v, %v", got.v, got.err)
	}
	if b.claims.Load() != 1 || b.releases.Load() != 0 {
		t.Fatalf("claims %d releases %d", b.claims.Load(), b.releases.Load())
	}
}

func TestManagerLoadLastWaiterCancelInstallsResidentGroup(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	entered, unblock := blockClaim(b)
	m := h.manager()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := goResult(func() (*resourcegroup.Group, error) { return m.Load(ctx, h.gid) })
	recv(t, entered)
	cancel()
	if got := recv(t, canceled); got.v != nil || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled Load() = %v, %v", got.v, got.err)
	}
	// Let the in-flight Claim finish with 0 waiters: it still installs the Group.
	close(unblock)
	eventually(t, "open installed resident group", func() bool { return resourcegroup.OpenWaiters(m, h.gid) == -1 })
	g, err := m.Load(context.Background(), h.gid)
	if g == nil || err != nil {
		t.Fatalf("next Load() = %v, %v", g, err)
	}
	if b.claims.Load() != 1 || b.releases.Load() != 0 {
		t.Fatalf("claims %d releases %d; want 1 and 0", b.claims.Load(), b.releases.Load())
	}
}

func TestManagerLoadDuringGroupTeardown(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	m := h.manager()
	g := h.load(m)
	unblock := make(chan struct{})
	r := createResource(t, g, func(context.Context) error { <-unblock; return nil })
	shutdown := make(chan error, 1)
	go func() { shutdown <- g.Shutdown(context.Background()) }()
	recv(t, r.shutdownStarted)
	if got, err := m.Load(context.Background(), h.gid); got != nil || err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("Load(closing) = %v, %v", got, err)
	}
	close(unblock)
	if err := recv(t, shutdown); err != nil {
		t.Fatal(err)
	}
	next := h.load(m)
	if next == g || b.claims.Load() != 2 || b.releases.Load() != 1 {
		t.Fatalf("reload = %p (old %p), claims %d releases %d", next, g, b.claims.Load(), b.releases.Load())
	}
}

func TestManagerShutdown(t *testing.T) {
	h := newHarness(t)
	m := h.manager()
	resident := h.load(m)
	r := createResource(t, resident, nil)

	opening := groupid.NewGroupID()
	ob := h.backend(opening)
	entered, unblock := blockClaim(ob)
	pending := goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), opening) })
	recv(t, entered)

	shutdown := make(chan error, 1)
	go func() { shutdown <- m.Shutdown(context.Background()) }()
	eventually(t, "manager closed", func() bool { return resourcegroup.ManagerClosed(m) })
	for _, gid := range []groupid.GroupID{h.gid, opening, groupid.NewGroupID()} {
		if g, err := m.Load(context.Background(), gid); g != nil || err != resourcegroup.ErrManagerClosed {
			t.Fatalf("Load() after Shutdown = %v, %v", g, err)
		}
	}
	// The late grant is released rather than installed.
	close(unblock)
	if got := recv(t, pending); got.v != nil || got.err != resourcegroup.ErrManagerClosed {
		t.Fatalf("pending Load() = %v, %v", got.v, got.err)
	}
	if err := recv(t, shutdown); err != nil {
		t.Fatal(err)
	}
	if ob.releases.Load() != 1 {
		t.Fatalf("opening releases = %d, want 1", ob.releases.Load())
	}
	recv(t, resident.Done())
	if r.shutdownCalls.Load() != 1 || h.backend(h.gid).releases.Load() != 1 {
		t.Fatalf("resource shutdowns %d, releases %d", r.shutdownCalls.Load(), h.backend(h.gid).releases.Load())
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("repeated Shutdown() = %v", err)
	}
}

func TestManagerShutdownGroupsConcurrently(t *testing.T) {
	h := newHarness(t)
	m := h.manager()
	first := h.load(m)
	second, err := m.Load(context.Background(), groupid.NewGroupID())
	if err != nil {
		t.Fatal(err)
	}
	// Each resource finishes only after both have started: a sequential
	// Manager.Shutdown would hang.
	both := make(chan struct{})
	var a, b *testResource
	a = createResource(t, first, func(context.Context) error { <-both; return nil })
	b = createResource(t, second, func(context.Context) error { <-both; return nil })
	shutdown := make(chan error, 1)
	go func() { shutdown <- m.Shutdown(context.Background()) }()
	recv(t, a.shutdownStarted)
	recv(t, b.shutdownStarted)
	close(both)
	if err := recv(t, shutdown); err != nil {
		t.Fatal(err)
	}
}

func TestManagerShutdownContextEndsBeforeOpenSettles(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	entered, unblock := blockClaim(b)
	m := h.manager()
	pending := goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) })
	recv(t, entered)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown() = %v", err)
	}
	close(unblock)
	if got := recv(t, pending); got.err != resourcegroup.ErrManagerClosed {
		t.Fatalf("pending Load() = %v, %v", got.v, got.err)
	}
	eventually(t, "late grant released", func() bool { return b.releases.Load() == 1 })
}

func TestManagerLoadRetriesLocallyExpiredClaimGrant(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	start := h.clock.Now()
	b.claim = func(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
		if b.claims.Load() == 1 {
			// Grant arrives after sendTime+LeaseDuration: must NOT be installed.
			gen, err := b.innerClaim(ctx, acq, ttl)
			h.clock.Advance(leaseDuration + time.Millisecond)
			return gen, err
		}
		return b.innerClaim(ctx, acq, ttl)
	}
	m := h.manager()
	res := goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) })
	retryAt := start.Add(leaseDuration + time.Millisecond + retryInterval)
	h.clock.WaitForDeadline(t, retryAt)
	h.clock.Advance(retryInterval)
	got := recv(t, res)
	if got.err != nil || got.v == nil {
		t.Fatalf("Load() = %v, %v", got.v, got.err)
	}
	if b.claims.Load() != 2 || b.acqs[0] != b.acqs[1] {
		t.Fatalf("claims=%d acqs=%v; want retry with same AcquisitionID", b.claims.Load(), b.acqs)
	}
}

func TestManagerOpenCancellationObserved(t *testing.T) {
	t.Run("last waiter cancel does not cancel in-flight Claim", func(t *testing.T) {
		h := newHarness(t)
		b := h.backend(h.gid)
		entered, unblock := make(chan struct{}), make(chan struct{})
		var claimCtxErr error
		b.claim = func(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
			close(entered)
			<-unblock
			claimCtxErr = ctx.Err()
			return b.innerClaim(ctx, acq, ttl)
		}
		m := h.manager()
		ctx, cancel := context.WithCancel(context.Background())
		res := goResult(func() (*resourcegroup.Group, error) { return m.Load(ctx, h.gid) })
		recv(t, entered)
		cancel()
		if got := recv(t, res); !errors.Is(got.err, context.Canceled) {
			t.Fatalf("Load() = %v, %v", got.v, got.err)
		}
		close(unblock)
		eventually(t, "open installed resident group", func() bool { return resourcegroup.OpenWaiters(m, h.gid) == -1 })
		if claimCtxErr != nil {
			t.Fatalf("in-flight Claim observed canceled ctx: %v", claimCtxErr)
		}
		if g, err := m.Load(context.Background(), h.gid); g == nil || err != nil || b.claims.Load() != 1 {
			t.Fatalf("resident Load() = %v, %v; claims=%d", g, err, b.claims.Load())
		}
	})

	t.Run("last waiter cancel stops retry after transient Claim error", func(t *testing.T) {
		h := newHarness(t)
		b := h.backend(h.gid)
		entered, unblock := make(chan struct{}), make(chan struct{})
		b.claim = func(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
			if b.claims.Load() == 1 {
				close(entered)
				<-unblock
				return 0, errTransient
			}
			return b.innerClaim(ctx, acq, ttl)
		}
		m := h.manager()
		ctx, cancel := context.WithCancel(context.Background())
		res := goResult(func() (*resourcegroup.Group, error) { return m.Load(ctx, h.gid) })
		recv(t, entered)
		cancel()
		if got := recv(t, res); !errors.Is(got.err, context.Canceled) {
			t.Fatalf("Load() = %v, %v", got.v, got.err)
		}
		close(unblock)
		eventually(t, "failed slot removed", func() bool { return resourcegroup.OpenWaiters(m, h.gid) == -1 })
		if b.claims.Load() != 1 {
			t.Fatalf("claims = %d, want 1 (no retry with 0 waiters)", b.claims.Load())
		}
		// Error is not cached: a fresh Load succeeds with a new AcquisitionID.
		if g, err := m.Load(context.Background(), h.gid); g == nil || err != nil {
			t.Fatalf("fresh Load() = %v, %v", g, err)
		}
		if b.claims.Load() != 2 || b.acqs[0] == b.acqs[1] {
			t.Fatalf("claims=%d acqs=%v; want fresh acquisition", b.claims.Load(), b.acqs)
		}
	})

	t.Run("last waiter cancel stops retry after RetryInterval", func(t *testing.T) {
		h := newHarness(t)
		b := h.backend(h.gid)
		start := h.clock.Now()
		b.claim = func(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
			if b.claims.Load() == 1 {
				return 0, errTransient
			}
			return b.innerClaim(ctx, acq, ttl)
		}
		m := h.manager()
		ctx, cancel := context.WithCancel(context.Background())
		res := goResult(func() (*resourcegroup.Group, error) { return m.Load(ctx, h.gid) })
		h.clock.WaitForDeadline(t, start.Add(retryInterval))
		cancel()
		if got := recv(t, res); !errors.Is(got.err, context.Canceled) {
			t.Fatalf("Load() = %v, %v", got.v, got.err)
		}
		h.clock.Advance(retryInterval)
		eventually(t, "aborted slot removed", func() bool { return resourcegroup.OpenWaiters(m, h.gid) == -1 })
		if b.claims.Load() != 1 {
			t.Fatalf("claims = %d, want 1 (no second Claim with 0 waiters)", b.claims.Load())
		}
		if g, err := m.Load(context.Background(), h.gid); g == nil || err != nil {
			t.Fatalf("fresh Load() = %v, %v", g, err)
		}
		if b.claims.Load() != 2 || b.acqs[0] == b.acqs[1] {
			t.Fatalf("claims=%d acqs=%v; want fresh acquisition", b.claims.Load(), b.acqs)
		}
	})

	t.Run("last waiter cancel releases locally-expired grant and stops retry", func(t *testing.T) {
		h := newHarness(t)
		b := h.backend(h.gid)
		entered, unblock := make(chan struct{}), make(chan struct{})
		b.claim = func(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
			if b.claims.Load() == 1 {
				gen, err := b.innerClaim(ctx, acq, ttl)
				h.clock.Advance(leaseDuration + time.Millisecond)
				close(entered)
				<-unblock
				return gen, err
			}
			return b.innerClaim(ctx, acq, ttl)
		}
		m := h.manager()
		ctx, cancel := context.WithCancel(context.Background())
		res := goResult(func() (*resourcegroup.Group, error) { return m.Load(ctx, h.gid) })
		recv(t, entered)
		cancel()
		if got := recv(t, res); !errors.Is(got.err, context.Canceled) {
			t.Fatalf("Load() = %v, %v", got.v, got.err)
		}
		close(unblock)
		eventually(t, "expired grant released and slot removed", func() bool { return resourcegroup.OpenWaiters(m, h.gid) == -1 })
		if b.claims.Load() != 1 || b.releases.Load() != 1 {
			t.Fatalf("claims=%d releases=%d; want 1 and 1", b.claims.Load(), b.releases.Load())
		}
		if g, err := m.Load(context.Background(), h.gid); g == nil || err != nil {
			t.Fatalf("fresh Load() = %v, %v", g, err)
		}
		if b.claims.Load() != 2 || b.acqs[0] == b.acqs[1] {
			t.Fatalf("claims=%d acqs=%v; want fresh acquisition", b.claims.Load(), b.acqs)
		}
	})

	t.Run("last waiter cancel during RetryInterval after locally-expired grant releases and stops", func(t *testing.T) {
		h := newHarness(t)
		b := h.backend(h.gid)
		start := h.clock.Now()
		b.claim = func(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
			if b.claims.Load() == 1 {
				gen, err := b.innerClaim(ctx, acq, ttl)
				h.clock.Advance(leaseDuration + time.Millisecond)
				return gen, err
			}
			return b.innerClaim(ctx, acq, ttl)
		}
		m := h.manager()
		ctx, cancel := context.WithCancel(context.Background())
		res := goResult(func() (*resourcegroup.Group, error) { return m.Load(ctx, h.gid) })
		h.clock.WaitForDeadline(t, start.Add(leaseDuration+time.Millisecond+retryInterval))
		cancel()
		if got := recv(t, res); !errors.Is(got.err, context.Canceled) {
			t.Fatalf("Load() = %v, %v", got.v, got.err)
		}
		h.clock.Advance(retryInterval)
		eventually(t, "expired grant released and slot removed", func() bool { return resourcegroup.OpenWaiters(m, h.gid) == -1 })
		if b.claims.Load() != 1 || b.releases.Load() != 1 {
			t.Fatalf("claims=%d releases=%d; want 1 and 1", b.claims.Load(), b.releases.Load())
		}
	})

	t.Run("Manager.Shutdown cancels cooperative Claim", func(t *testing.T) {
		h := newHarness(t)
		b := h.backend(h.gid)
		entered, canceled := make(chan struct{}), make(chan struct{})
		b.claim = func(ctx context.Context, _ groupstorage.AcquisitionID, _ time.Duration) (groupstorage.Generation, error) {
			close(entered)
			<-ctx.Done()
			close(canceled)
			return 0, ctx.Err()
		}
		m := h.manager()
		res := goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) })
		recv(t, entered)
		shutdown := make(chan error, 1)
		go func() { shutdown <- m.Shutdown(context.Background()) }()
		recv(t, canceled)
		if err := recv(t, shutdown); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		if got := recv(t, res); got.err != resourcegroup.ErrManagerClosed {
			t.Fatalf("Load() = %v, %v", got.v, got.err)
		}
	})

	t.Run("Manager.Shutdown cancels open waiting in RetryInterval", func(t *testing.T) {
		h := newHarness(t)
		b := h.backend(h.gid)
		start := h.clock.Now()
		b.claim = func(context.Context, groupstorage.AcquisitionID, time.Duration) (groupstorage.Generation, error) {
			return 0, errTransient
		}
		m := h.manager()
		res := goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) })
		h.clock.WaitForDeadline(t, start.Add(retryInterval))
		shutdown := make(chan error, 1)
		go func() { shutdown <- m.Shutdown(context.Background()) }()
		if err := recv(t, shutdown); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		if got := recv(t, res); got.err != resourcegroup.ErrManagerClosed {
			t.Fatalf("Load() = %v, %v", got.v, got.err)
		}
	})
}

func TestManagerLoadJoinsInFlightOpenAfterWaiterLeaves(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	entered, unblock := blockClaim(b)
	m := h.manager()
	ctx, cancel := context.WithCancel(context.Background())
	first := goResult(func() (*resourcegroup.Group, error) { return m.Load(ctx, h.gid) })
	recv(t, entered)
	cancel()
	if got := recv(t, first); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("first Load() = %v, %v", got.v, got.err)
	}
	// First flight has 0 waiters, still blocked in Claim.
	if got := resourcegroup.OpenWaiters(m, h.gid); got != 0 {
		t.Fatalf("OpenWaiters = %d, want 0", got)
	}
	// A new loader joins the same in-flight open instead of restarting it.
	second := goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) })
	eventually(t, "second loader joined", func() bool { return resourcegroup.OpenWaiters(m, h.gid) == 1 })
	close(unblock)
	got := recv(t, second)
	if got.err != nil || got.v == nil {
		t.Fatalf("second Load() = %v, %v", got.v, got.err)
	}
	if b.claims.Load() != 1 || b.releases.Load() != 0 {
		t.Fatalf("claims=%d releases=%d; want 1 and 0", b.claims.Load(), b.releases.Load())
	}
}

func TestManagerShutdownAbortsStuckGracefulDrain(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	m := h.manager()
	g := h.load(m)
	unblock := make(chan struct{})
	defer close(unblock)
	r := createResource(t, g, func(context.Context) error { <-unblock; return nil })

	// First caller starts graceful shutdown with Background, stuck on hung resource.
	bgShutdown := make(chan error, 1)
	go func() { bgShutdown <- g.Shutdown(context.Background()) }()
	drainCtx := recv(t, r.shutdownCtx)

	// Manager.Shutdown with an expiring ctx aborts the stuck drain so renewal stops.
	mCtx, cancel := context.WithCancel(context.Background())
	mShutdown := make(chan error, 1)
	go func() { mShutdown <- m.Shutdown(mCtx) }()
	eventually(t, "manager closed", func() bool { return resourcegroup.ManagerClosed(m) })
	cancel()
	if err := recv(t, mShutdown); !errors.Is(err, context.Canceled) {
		t.Fatalf("Manager.Shutdown() = %v, want Canceled", err)
	}
	recv(t, drainCtx.Done())
	recv(t, r.h.Context().Done())
	recv(t, g.Done())
	if err := recv(t, bgShutdown); !errors.Is(err, context.Canceled) {
		t.Fatalf("stuck Group.Shutdown() = %v, want Canceled", err)
	}
	if b.releases.Load() != 0 {
		t.Fatal("aborted dirty drain must skip Release")
	}
	// Renewal has stopped: advancing past renewInterval triggers no more Renew calls,
	// and after TTL elapses another owner can claim.
	renewsBefore := b.renews.Load()
	h.clock.Advance(renewInterval + time.Millisecond)
	if got := b.renews.Load(); got != renewsBefore {
		t.Fatalf("renewal continued after abort: renews %d -> %d", renewsBefore, got)
	}
	h.clock.Advance(leaseDuration)
	if _, err := b.Backend.Claim(context.Background(), groupstorage.NewAcquisitionID(), leaseDuration); err != nil {
		t.Fatalf("successor Claim after TTL = %v", err)
	}
}

func TestManagerClockTimeoutDoesNotLeakFakeDeadline(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	var sawDeadline bool
	b.claim = func(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
		_, sawDeadline = ctx.Deadline()
		// A child wall-clock timeout must not be pre-expired by a 1970 fake-clock deadline.
		child, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := child.Err(); err != nil {
			return 0, err
		}
		return b.innerClaim(ctx, acq, ttl)
	}
	m := h.manager()
	got := recv(t, goResult(func() (*resourcegroup.Group, error) { return m.Load(context.Background(), h.gid) }))
	if got.err != nil || got.v == nil {
		t.Fatalf("Load() = %v, %v", got.v, got.err)
	}
	if sawDeadline {
		t.Fatal("withClockTimeout leaked injected-clock Deadline() into storage ctx")
	}
}
