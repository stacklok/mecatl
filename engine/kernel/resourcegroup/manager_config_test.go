package resourcegroup_test

import (
	"context"
	"errors"
	"testing"
	"time"

	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

type poisonClock struct{}

func (poisonClock) Now() time.Time                        { panic("unexpected Clock.Now") }
func (poisonClock) Wait(context.Context, time.Time) error { panic("unexpected Clock.Wait") }

func validConfig() resourcegroup.ManagerConfig {
	return resourcegroup.ManagerConfig{
		ResolveStorage: func(context.Context, groupid.GroupID) (groupstorage.Backend, error) {
			panic("unexpected ResolveStorage")
		},
		Clock:           poisonClock{},
		LeaseDuration:   2 * time.Nanosecond,
		RenewInterval:   time.Nanosecond,
		AttemptTimeout:  time.Hour,
		RetryInterval:   time.Hour,
		ShutdownTimeout: time.Nanosecond,
	}
}

func TestManagerConfigValidate(t *testing.T) {
	// Attempt and retry bounds deliberately exceed the lease: only
	// RenewInterval < LeaseDuration is a validated relationship.
	if err := validConfig().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*resourcegroup.ManagerConfig){
		"nil resolver":   func(c *resourcegroup.ManagerConfig) { c.ResolveStorage = nil },
		"nil clock":      func(c *resourcegroup.ManagerConfig) { c.Clock = nil },
		"equal renewal":  func(c *resourcegroup.ManagerConfig) { c.RenewInterval = c.LeaseDuration },
		"longer renewal": func(c *resourcegroup.ManagerConfig) { c.RenewInterval = c.LeaseDuration + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			c := validConfig()
			mutate(&c)
			if err := c.Validate(); err != resourcegroup.ErrInvalidConfig {
				t.Fatalf("Validate() = %v, want ErrInvalidConfig", err)
			}
		})
	}
	for name, field := range map[string]func(*resourcegroup.ManagerConfig) *time.Duration{
		"lease":    func(c *resourcegroup.ManagerConfig) *time.Duration { return &c.LeaseDuration },
		"renew":    func(c *resourcegroup.ManagerConfig) *time.Duration { return &c.RenewInterval },
		"attempt":  func(c *resourcegroup.ManagerConfig) *time.Duration { return &c.AttemptTimeout },
		"retry":    func(c *resourcegroup.ManagerConfig) *time.Duration { return &c.RetryInterval },
		"shutdown": func(c *resourcegroup.ManagerConfig) *time.Duration { return &c.ShutdownTimeout },
	} {
		t.Run(name, func(t *testing.T) {
			for _, value := range []time.Duration{0, -1} {
				c := validConfig()
				*field(&c) = value
				if err := c.Validate(); err != resourcegroup.ErrInvalidConfig {
					t.Fatalf("Validate() with %v = %v, want ErrInvalidConfig", value, err)
				}
			}
		})
	}
	if err := (resourcegroup.ManagerConfig{}).Validate(); err != resourcegroup.ErrInvalidConfig {
		t.Fatalf("zero Validate() = %v", err)
	}
}

func TestNewManagerValidatesConfig(t *testing.T) {
	if m, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{}); m != nil || err != resourcegroup.ErrInvalidConfig {
		t.Fatalf("NewManager(zero) = %v, %v", m, err)
	}
	m, err := resourcegroup.NewManager(validConfig())
	if m == nil || err != nil {
		t.Fatalf("NewManager(valid) = %v, %v", m, err)
	}
	// Neither a zero group ID nor Shutdown of an idle Manager touches
	// dependencies (the poison clock would panic).
	if g, err := m.Load(context.Background(), groupid.GroupID{}); g != nil || err != resourcegroup.ErrInvalid {
		t.Fatalf("Load(zero) = %v, %v", g, err)
	}
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestZeroReceivers(t *testing.T) {
	ctx := context.Background()
	gid := groupid.NewGroupID()
	for _, m := range []*resourcegroup.Manager{nil, {}} {
		if g, err := m.Load(ctx, gid); g != nil || err != resourcegroup.ErrInvalid {
			t.Fatalf("Manager.Load() = %v, %v", g, err)
		}
		if err := m.Shutdown(ctx); err != nil {
			t.Fatalf("Manager.Shutdown() = %v", err)
		}
	}
	id := engineid.New(testKind)
	for _, g := range []*resourcegroup.Group{nil, {}} {
		if got := g.GroupID(); got != (groupid.GroupID{}) {
			t.Fatalf("GroupID() = %v", got)
		}
		if page, err := g.Members(ctx, testKind, groupstorage.MemberPageRequest{Limit: 1}); err != resourcegroup.ErrInvalid || page.Members != nil || page.Next != (engineid.ID{}) {
			t.Fatalf("Members() = %+v, %v", page, err)
		}
		if err := g.Shutdown(ctx); err != nil {
			t.Fatalf("Group.Shutdown() = %v", err)
		}
		select {
		case <-g.Done():
		default:
			t.Fatal("Done() is not closed")
		}
		if err := g.Err(); err != nil {
			t.Fatalf("Err() = %v", err)
		}
		if r, err := resourcegroup.Load(ctx, g, id, construct); r != nil || err != resourcegroup.ErrInvalid {
			t.Fatalf("Load() = %v, %v", r, err)
		}
		if r, err := resourcegroup.Create(ctx, g, id, construct); r != nil || err != resourcegroup.ErrInvalid {
			t.Fatalf("Create() = %v, %v", r, err)
		}
	}
	for _, h := range []*resourcegroup.Handle{nil, {}} {
		if h.GroupID() != (groupid.GroupID{}) || h.ResourceID() != (engineid.ID{}) || h.Backend() != nil {
			t.Fatalf("Handle accessors = %v, %v, %v", h.GroupID(), h.ResourceID(), h.Backend())
		}
		if err := h.Context().Err(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Handle.Context().Err() = %v", err)
		}
	}
}
