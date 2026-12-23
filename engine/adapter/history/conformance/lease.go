package conformance

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// --- Package-internal caller surface ---

func openGroup(t *testing.T, h Harness) {
	if b, err := h.Store.OpenGroup(context.Background(), groupid.GroupID{}); !errors.Is(err, groupstorage.ErrInvalid) || b != nil {
		t.Fatalf("zero OpenGroup = %v, %v", b, err)
	}
	if b, err := h.Store.OpenGroup(canceledContext(), groupid.NewGroupID()); !errors.Is(err, context.Canceled) || b != nil {
		t.Fatalf("canceled OpenGroup = %v, %v", b, err)
	}
	// A new group needs no creation step before its first Claim.
	b := open(t, h)
	gen := claim(t, h, b)
	other := open(t, h)
	if otherGen := claim(t, h, other); otherGen == 0 {
		t.Fatal("independent groups must not share leases")
	}
	// Reopening the same group sees the existing lease.
	again, err := h.Store.OpenGroup(context.Background(), b.GroupID())
	if err != nil || again.GroupID() != b.GroupID() {
		t.Fatalf("reopen = %v, %v", again, err)
	}
	wantHeld(t, h, again, groupstorage.NewAcquisitionID())
	if err := again.Renew(context.Background(), gen, h.LeaseTTL); err != nil {
		t.Fatalf("Renew through reopened backend = %v", err)
	}
}

func claimValidation(t *testing.T, h Harness) {
	b := open(t, h)
	acq := groupstorage.NewAcquisitionID()
	for _, test := range []struct {
		name string
		acq  groupstorage.AcquisitionID
		ttl  time.Duration
	}{
		{"zero acquisition", groupstorage.AcquisitionID{}, h.LeaseTTL},
		{"zero ttl", acq, 0},
		{"negative ttl", acq, -time.Second},
	} {
		if got, err := b.Claim(context.Background(), test.acq, test.ttl); !errors.Is(err, groupstorage.ErrInvalid) || got != 0 {
			t.Fatalf("%s Claim = %d, %v; want ErrInvalid", test.name, got, err)
		}
	}
	if got, err := b.Claim(canceledContext(), acq, h.LeaseTTL); !errors.Is(err, context.Canceled) || got != 0 {
		t.Fatalf("canceled Claim = %d, %v", got, err)
	}
	// Rejected claims grant nothing, even to their acquisition.
	wantClaim(t, h, b, groupstorage.NewAcquisitionID(), 0, 0)
	wantHeld(t, h, b, acq)
}

func claimIdempotentRefresh(t *testing.T, h Harness) {
	b := open(t, h)
	acq := groupstorage.NewAcquisitionID()
	gen := wantClaim(t, h, b, acq, 0, 0)
	wantClaim(t, h, b, acq, 0, gen)
	h.Advance(most(h.LeaseTTL))
	wantClaim(t, h, b, acq, 0, gen)
	// Past the original expiry, the reconciling Claim's refresh still holds.
	h.Advance(most(h.LeaseTTL))
	wantHeld(t, h, b, groupstorage.NewAcquisitionID())
	h.Advance(most(h.LeaseTTL))
	wantClaim(t, h, b, groupstorage.NewAcquisitionID(), gen, 0)
}

func claimHeldAndTakeover(t *testing.T, h Harness) {
	b := open(t, h)
	first := groupstorage.NewAcquisitionID()
	gen := wantClaim(t, h, b, first, 0, 0)
	wantHeld(t, h, b, groupstorage.NewAcquisitionID())
	h.Advance(most(h.LeaseTTL))
	wantHeld(t, h, b, groupstorage.NewAcquisitionID())
	h.Advance(most(h.LeaseTTL))
	second := groupstorage.NewAcquisitionID()
	next := wantClaim(t, h, b, second, gen, 0)
	wantHeld(t, h, b, first)
	wantClaim(t, h, b, second, 0, next)
	if err := b.Renew(context.Background(), gen, h.LeaseTTL); !errors.Is(err, groupstorage.ErrSuperseded) {
		t.Fatalf("superseded Renew = %v", err)
	}
}

func claimDelayedDuplicate(t *testing.T, h Harness) {
	b := open(t, h)
	acq := groupstorage.NewAcquisitionID()
	first := wantClaim(t, h, b, acq, 0, 0)
	h.Advance(past(h.LeaseTTL))
	second := wantClaim(t, h, b, acq, first, 0)
	if err := b.Release(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	third := wantClaim(t, h, b, acq, second, 0)
	wantClaim(t, h, b, acq, 0, third)
	for _, stale := range []groupstorage.Generation{first, second} {
		if err := b.Renew(context.Background(), stale, h.LeaseTTL); !errors.Is(err, groupstorage.ErrSuperseded) {
			t.Fatalf("revived generation %d: %v", stale, err)
		}
	}
}

func renew(t *testing.T, h Harness) {
	ctx := context.Background()
	b := open(t, h)
	if err := b.Renew(ctx, 1, h.LeaseTTL); !errors.Is(err, groupstorage.ErrInvalid) {
		t.Fatalf("Renew before any Claim = %v", err)
	}
	gen := claim(t, h, b)
	h.Advance(most(h.LeaseTTL))
	if err := b.Renew(ctx, gen, h.LeaseTTL); err != nil {
		t.Fatalf("active Renew = %v", err)
	}
	h.Advance(most(h.LeaseTTL))
	wantHeld(t, h, b, groupstorage.NewAcquisitionID())
	// Uncontested renewal after expiry restores the lease.
	h.Advance(past(h.LeaseTTL))
	if err := b.Renew(ctx, gen, h.LeaseTTL); err != nil {
		t.Fatalf("post-expiry Renew = %v", err)
	}
	wantHeld(t, h, b, groupstorage.NewAcquisitionID())
	h.Advance(most(h.LeaseTTL))
	wantHeld(t, h, b, groupstorage.NewAcquisitionID())
	h.Advance(most(h.LeaseTTL))
	next := wantClaim(t, h, b, groupstorage.NewAcquisitionID(), gen, 0)
	if err := b.Renew(ctx, gen, h.LeaseTTL); !errors.Is(err, groupstorage.ErrSuperseded) {
		t.Fatalf("superseded Renew = %v", err)
	}
	for _, test := range []struct {
		name string
		gen  groupstorage.Generation
		ttl  time.Duration
	}{
		{"zero generation", 0, h.LeaseTTL},
		{"future generation", next + 1, h.LeaseTTL},
		{"zero ttl", next, 0},
		{"negative ttl", next, -time.Second},
	} {
		if err := b.Renew(ctx, test.gen, test.ttl); !errors.Is(err, groupstorage.ErrInvalid) {
			t.Fatalf("%s Renew = %v; want ErrInvalid", test.name, err)
		}
	}
	if err := b.Renew(canceledContext(), next, h.LeaseTTL); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Renew = %v", err)
	}
	if err := b.Release(ctx, next); err != nil {
		t.Fatal(err)
	}
	if err := b.Renew(ctx, next, h.LeaseTTL); !errors.Is(err, groupstorage.ErrReleased) {
		t.Fatalf("released Renew = %v", err)
	}
	// Renewal never revives a released generation.
	wantClaim(t, h, b, groupstorage.NewAcquisitionID(), next, 0)
}

func release(t *testing.T, h Harness) {
	ctx := context.Background()
	b := open(t, h)
	if err := b.Release(ctx, 1); !errors.Is(err, groupstorage.ErrInvalid) {
		t.Fatalf("Release before any Claim = %v", err)
	}
	gen := claim(t, h, b)
	if err := b.Release(canceledContext(), gen); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Release = %v", err)
	}
	wantHeld(t, h, b, groupstorage.NewAcquisitionID())
	for range 2 {
		if err := b.Release(ctx, gen); err != nil {
			t.Fatalf("Release = %v", err)
		}
	}
	successor := groupstorage.NewAcquisitionID()
	next := wantClaim(t, h, b, successor, gen, 0)
	// Stale cleanup of the predecessor neither errors nor disturbs the successor.
	if err := b.Release(ctx, gen); err != nil {
		t.Fatalf("superseded Release = %v", err)
	}
	wantHeld(t, h, b, groupstorage.NewAcquisitionID())
	wantClaim(t, h, b, successor, 0, next)
	if err := b.Renew(ctx, next, h.LeaseTTL); err != nil {
		t.Fatalf("successor Renew = %v", err)
	}
	id := resourceid.New("SES")
	appendRoot(t, b, next, id)
	if got, err := b.Bind(gen, id).Append(ctx, id, ref(1, id.String()), history.ByteCommit{Ref: ref(2, "stale"), Bytes: []byte{2}}); !errors.Is(err, groupstorage.ErrSuperseded) || got != (history.Observation{}) {
		t.Fatalf("predecessor Append = %+v, %v", got, err)
	}
	for _, invalid := range []groupstorage.Generation{0, next + 1} {
		if err := b.Release(ctx, invalid); !errors.Is(err, groupstorage.ErrInvalid) {
			t.Fatalf("Release(%d) = %v; want ErrInvalid", invalid, err)
		}
	}
	wantHeld(t, h, b, groupstorage.NewAcquisitionID())
}

func concurrentClaim(t *testing.T, h Harness) {
	const workers = 16
	b := open(t, h)
	type result struct {
		gen groupstorage.Generation
		err error
	}
	results := make(chan result, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		acq := groupstorage.NewAcquisitionID()
		wg.Go(func() {
			<-start
			gen, err := b.Claim(context.Background(), acq, h.LeaseTTL)
			results <- result{gen, err}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	granted := 0
	for r := range results {
		switch {
		case r.err == nil && r.gen > 0:
			granted++
		case errors.Is(r.err, groupstorage.ErrHeld) && r.gen == 0:
		default:
			t.Fatalf("concurrent Claim = %d, %v", r.gen, r.err)
		}
	}
	if granted != 1 {
		t.Fatalf("%d concurrent claims granted; want exactly 1", granted)
	}
}

// --- File-private helpers ---

// most is 60% of ttl: two steps pass one expiry but not a refreshed one.
func most(ttl time.Duration) time.Duration { return ttl * 6 / 10 }

// wantClaim requires Claim to return want, or a strictly higher generation than
// above when want is zero.
func wantClaim(t *testing.T, h Harness, b groupstorage.Backend, acq groupstorage.AcquisitionID, above, want groupstorage.Generation) groupstorage.Generation {
	t.Helper()
	got, err := b.Claim(context.Background(), acq, h.LeaseTTL)
	if err != nil || got == 0 || (want != 0 && got != want) || (want == 0 && got <= above) {
		t.Fatalf("Claim = %d, %v; want %d or above %d", got, err, want, above)
	}
	return got
}

// wantHeld requires a competing Claim to fail with ErrHeld.
func wantHeld(t *testing.T, h Harness, b groupstorage.Backend, acq groupstorage.AcquisitionID) {
	t.Helper()
	if got, err := b.Claim(context.Background(), acq, h.LeaseTTL); !errors.Is(err, groupstorage.ErrHeld) || got != 0 {
		t.Fatalf("competing Claim = %d, %v; want ErrHeld", got, err)
	}
}
