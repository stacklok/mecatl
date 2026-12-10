package sessionruntime_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

// environment is an unrelated test-only resource kind. It becomes a permanent
// group member by committing a root history record, and counts its shutdowns.
type environment struct {
	id        engineid.ID
	shutdowns atomic.Int32
}

func (e *environment) Shutdown(context.Context) error {
	e.shutdowns.Add(1)
	return nil
}

// createEnvironment creates an ENV resource in g with the same generic
// resourcegroup.Create that SessionRuntime uses; neither kind is registered.
func createEnvironment(ctx context.Context, g *resourcegroup.Group) (*environment, error) {
	id := engineid.New("ENV")
	return resourcegroup.Create(ctx, g, id, func(initCtx context.Context, h *resourcegroup.Handle) (*environment, error) {
		ref := history.CommitRef{Sequence: 1, CID: contentid.Sum([]byte(id.String()))}
		if _, err := h.Backend().Append(initCtx, id, history.CommitRef{}, history.ByteCommit{Ref: ref, Bytes: []byte{1}}); err != nil {
			return nil, err
		}
		return &environment{id: id}, nil
	})
}

// memberCount returns how many permanent members of kind g has.
func memberCount(ctx context.Context, g *resourcegroup.Group, kind engineid.Kind) (int, error) {
	page, err := g.Members(ctx, kind, groupstorage.MemberPageRequest{Limit: 10})
	return len(page.Members), err
}

// Example_twoResourceKinds hosts a Session and an unrelated resource kind in one
// Group, recovers the Group from the SessionID, and tears both down together.
func Example_twoResourceKinds() {
	ctx := context.Background()
	h := newHost()
	manager, err := h.newManager()
	if err != nil {
		fmt.Println(err)
		return
	}
	group, err := manager.Load(ctx, groupid.NewGroupID())
	if err != nil {
		fmt.Println(err)
		return
	}
	rt, sid, err := sessionruntime.Create(ctx, group, h.config())
	if err != nil {
		fmt.Println(err)
		return
	}
	env, err := createEnvironment(ctx, group)
	if err != nil {
		fmt.Println(err)
		return
	}
	snap, err := rt.Snapshot(ctx)
	if err != nil {
		fmt.Println(err)
		return
	}
	gid, err := h.store.LookupGroup(ctx, sid.ResourceID())
	if err != nil {
		fmt.Println(err)
		return
	}
	sessions, _ := memberCount(ctx, group, "SES")
	environments, _ := memberCount(ctx, group, "ENV")
	fmt.Println("created:", snap.Created(), "recovered group:", gid == group.GroupID())
	fmt.Println("SES members:", sessions, "ENV members:", environments)

	if err := manager.Shutdown(ctx); err != nil {
		fmt.Println(err)
		return
	}
	_, snapErr := rt.Snapshot(ctx)
	fmt.Println("environment shutdowns:", env.shutdowns.Load(), "session retired:", errors.Is(snapErr, resourcegroup.ErrGroupShuttingDown))
	// Output:
	// created: true recovered group: true
	// SES members: 1 ENV members: 1
	// environment shutdowns: 1 session retired: true
}

func TestTwoKindsCoexistAndShutDownTogether(t *testing.T) {
	h := newHost()
	ctx := context.Background()
	_, g := h.group(t)
	rt, sid := mustCreate(t, h, g)
	env, err := createEnvironment(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	page, err := g.Members(ctx, "SES", groupstorage.MemberPageRequest{Limit: 10})
	if err != nil || len(page.Members) != 1 || page.Members[0] != sid.ResourceID() {
		t.Fatalf("SES members = %v, %v", page.Members, err)
	}
	page, err = g.Members(ctx, "ENV", groupstorage.MemberPageRequest{Limit: 10})
	if err != nil || len(page.Members) != 1 || page.Members[0] != env.id {
		t.Fatalf("ENV members = %v, %v", page.Members, err)
	}
	// Each kind resolves through its own typed Load, to its own resident.
	again, err := resourcegroup.Load(ctx, g, env.id, func(context.Context, *resourcegroup.Handle) (*environment, error) {
		return nil, errors.New("resident environment must not be reconstructed")
	})
	if err != nil || again != env {
		t.Fatalf("environment Load() = %p, %v", again, err)
	}
	if _, err := resourcegroup.Load(ctx, g, sid.ResourceID(), func(context.Context, *resourcegroup.Handle) (*environment, error) {
		return nil, errors.New("unreachable")
	}); !errors.Is(err, resourcegroup.ErrResourceTypeMismatch) {
		t.Fatalf("wrong-kind Load() = %v", err)
	}

	if err := g.Shutdown(ctx); err != nil {
		t.Fatalf("Group Shutdown() = %v", err)
	}
	if env.shutdowns.Load() != 1 {
		t.Fatalf("environment shutdowns = %d, want 1", env.shutdowns.Load())
	}
	if _, err := rt.Snapshot(ctx); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Snapshot() = %v", err)
	}
}
