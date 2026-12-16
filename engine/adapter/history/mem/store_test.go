package mem_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/conformance"
	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// fakeClock is a race-free manual clock shared by a store and its harness.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newHarness(*testing.T) conformance.Harness {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	return conformance.Harness{Store: mem.New(clock.Now), Advance: clock.Advance}
}

func TestConformance(t *testing.T) { conformance.Run(t, newHarness) }

func TestAllocationChecks(t *testing.T) { conformance.RunAllocationChecks(t, newHarness) }

func TestNewDefaultClock(t *testing.T) {
	ctx := context.Background()
	b, err := mem.New(nil).OpenGroup(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatal(err)
	}
	gen, err := b.Claim(ctx, groupstorage.NewAcquisitionID(), time.Hour)
	if err != nil || gen != 1 {
		t.Fatalf("Claim = %d, %v", gen, err)
	}
	if _, err := b.Claim(ctx, groupstorage.NewAcquisitionID(), time.Hour); err != groupstorage.ErrHeld {
		t.Fatalf("competing Claim with wall clock = %v; want ErrHeld", err)
	}
}

func TestBoundDoesNotExposeGroupBackend(t *testing.T) {
	ctx := context.Background()
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	b, err := mem.New(clock.Now).OpenGroup(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatal(err)
	}
	gen, err := b.Claim(ctx, groupstorage.NewAcquisitionID(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bound := b.Bind(gen, resourceid.New("SES"))
	if _, ok := bound.(groupstorage.Backend); ok {
		t.Fatal("Bind returned a value implementing groupstorage.Backend")
	}
}
