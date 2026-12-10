package mem

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	historymem "github.com/stacklok/mecatl/engine/adapter/history/mem"
	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// Store is a concurrent in-memory groupstorage.Store. Construct it with New; its
// zero value is not usable and it must not be copied after use.
//
// mu guards groups and resourceToGroup and is held across every delegated
// histories call, so lease, membership, index, and history changes are atomic.
// Lock order is always mu before the history backend's internal lock.
type Store struct {
	now       func() time.Time
	mu        sync.RWMutex
	histories *historymem.Backend
	// groups holds lease and membership state, created lazily on first Claim.
	groups map[groupid.GroupID]*group
	// resourceToGroup is the permanent index written by accepted root commits.
	resourceToGroup map[resourceid.ID]groupid.GroupID
}

var _ groupstorage.Store = (*Store)(nil)

// New returns an empty store whose lease expiry uses now, or time.Now when nil.
func New(now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{
		now:             now,
		histories:       historymem.New(),
		groups:          make(map[groupid.GroupID]*group),
		resourceToGroup: make(map[resourceid.ID]groupid.GroupID),
	}
}

// OpenGroup returns a backend for gid without allocating group state.
func (s *Store) OpenGroup(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if gid == (groupid.GroupID{}) {
		return nil, invalid("group ID must be set")
	}
	return &groupBackend{s: s, gid: gid}, nil
}

// LookupGroup returns the group indexed by an accepted root commit of id.
func (s *Store) LookupGroup(ctx context.Context, id resourceid.ID) (groupid.GroupID, error) {
	if err := ctx.Err(); err != nil {
		return groupid.GroupID{}, err
	}
	if id == (resourceid.ID{}) {
		return groupid.GroupID{}, invalid("resource ID must be set")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return groupid.GroupID{}, err
	}
	gid, ok := s.resourceToGroup[id]
	if !ok {
		return groupid.GroupID{}, groupstorage.ErrNotFound
	}
	return gid, nil
}

// group is one group's lease and membership state, guarded by Store.mu.
// currentGen only increases; zero means never claimed.
type group struct {
	currentGen groupstorage.Generation
	currentAcq groupstorage.AcquisitionID
	expiresAt  time.Time
	released   bool
	members    map[resourceid.Kind]map[resourceid.ID]struct{}
}

// active reports whether a lease currently blocks other acquisitions.
func (g *group) active(now time.Time) bool {
	return g.currentGen > 0 && !g.released && now.Before(g.expiresAt)
}

// fence classifies gen against the current generation for mutation. g may be nil.
func (g *group) fence(gen groupstorage.Generation) error {
	switch {
	case g == nil || gen > g.currentGen:
		return invalid("unknown generation")
	case gen < g.currentGen:
		return groupstorage.ErrSuperseded
	case g.released:
		return groupstorage.ErrReleased
	}
	return nil
}

// groupBackend is the groupstorage.Backend view of one group in a Store.
type groupBackend struct {
	s   *Store
	gid groupid.GroupID
}

func (b *groupBackend) GroupID() groupid.GroupID { return b.gid }

func (b *groupBackend) Claim(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if acq == (groupstorage.AcquisitionID{}) || ttl <= 0 {
		return 0, invalid("claim requires an acquisition and positive ttl")
	}
	s := b.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	g := s.groups[b.gid]
	if g == nil {
		g = &group{members: make(map[resourceid.Kind]map[resourceid.ID]struct{})}
		s.groups[b.gid] = g
	}
	now := s.now()
	if g.active(now) {
		if g.currentAcq != acq {
			return 0, groupstorage.ErrHeld
		}
		g.expiresAt = now.Add(ttl)
		return g.currentGen, nil
	}
	g.currentGen++
	g.currentAcq, g.expiresAt, g.released = acq, now.Add(ttl), false
	return g.currentGen, nil
}

func (b *groupBackend) Renew(ctx context.Context, gen groupstorage.Generation, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if gen == 0 || ttl <= 0 {
		return invalid("renew requires a generation and positive ttl")
	}
	s := b.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	g := s.groups[b.gid]
	if err := g.fence(gen); err != nil {
		return err
	}
	g.expiresAt = s.now().Add(ttl)
	return nil
}

func (b *groupBackend) Release(ctx context.Context, gen groupstorage.Generation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if gen == 0 {
		return invalid("release requires a generation")
	}
	s := b.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	g := s.groups[b.gid]
	if g == nil || gen > g.currentGen {
		return invalid("unknown generation")
	}
	if gen == g.currentGen {
		g.released = true
	}
	return nil
}

// Members scans the kind's member set and sorts matches by full ID text, so a
// page costs O(m log m) for m members of kind after the cursor.
func (b *groupBackend) Members(ctx context.Context, kind resourceid.Kind, req groupstorage.MemberPageRequest) (groupstorage.MemberPage, error) {
	if err := ctx.Err(); err != nil {
		return groupstorage.MemberPage{}, err
	}
	if err := req.Validate(kind); err != nil {
		return groupstorage.MemberPage{}, err
	}
	s := b.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return groupstorage.MemberPage{}, err
	}
	var candidates []resourceid.ID
	if g := s.groups[b.gid]; g != nil {
		after := req.After.String()
		for id := range g.members[kind] {
			if id.String() > after {
				candidates = append(candidates, id)
			}
		}
	}
	slices.SortFunc(candidates, func(a, b resourceid.ID) int { return strings.Compare(a.String(), b.String()) })
	page := groupstorage.MemberPage{Members: slices.Clone(candidates[:min(len(candidates), req.Limit)])}
	if len(candidates) > req.Limit {
		page.Next = page.Members[len(page.Members)-1]
	}
	return page, nil
}

func (b *groupBackend) Bind(gen groupstorage.Generation, id resourceid.ID) history.Backend {
	return &boundBackend{groupBackend: b, gen: gen, id: id}
}

// boundBackend is a history.Backend restricted to one resource ID and fenced by
// one generation of its group. Reads ignore gen; appends enforce it.
type boundBackend struct {
	*groupBackend
	gen groupstorage.Generation
	id  resourceid.ID
}

// checkScope rejects canceled calls and any ID other than the nonzero bound ID.
func (b *boundBackend) checkScope(ctx context.Context, id resourceid.ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.id == (resourceid.ID{}) || id != b.id {
		return invalid("history ID does not match bound resource")
	}
	return nil
}

// foreign reports whether id is indexed to another group. Requires s.mu.
func (b *boundBackend) foreign(id resourceid.ID) bool {
	owner, ok := b.s.resourceToGroup[id]
	return ok && owner != b.gid
}

func (b *boundBackend) Observe(ctx context.Context, id resourceid.ID, sequence int64) (history.Observation, error) {
	if err := b.checkScope(ctx, id); err != nil {
		return history.Observation{}, err
	}
	s := b.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return history.Observation{}, err
	}
	if b.foreign(id) {
		return history.Observation{}, groupstorage.ErrNotMember
	}
	return s.histories.Observe(ctx, id, sequence)
}

func (b *boundBackend) Read(ctx context.Context, id resourceid.ID, request history.ByteReadRequest) ([]history.ByteCommit, error) {
	if err := b.checkScope(ctx, id); err != nil {
		return nil, err
	}
	s := b.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.foreign(id) {
		return nil, groupstorage.ErrNotMember
	}
	return s.histories.Read(ctx, id, request)
}

// Append validates metadata before fencing, then checks generation, membership,
// and the expected head under one write lock. An accepted root commit records
// membership and the index in the same critical section.
func (b *boundBackend) Append(ctx context.Context, id resourceid.ID, expected history.CommitRef, commit history.ByteCommit) (history.Observation, error) {
	if err := b.checkScope(ctx, id); err != nil {
		return history.Observation{}, err
	}
	if (expected != (history.CommitRef{}) && expected.Validate() != nil) || commit.Ref.Validate() != nil ||
		expected.Sequence == math.MaxInt64 || commit.Ref.Sequence != expected.Sequence+1 || len(commit.Bytes) == 0 {
		return history.Observation{}, invalid("invalid append metadata")
	}
	if b.gen == 0 {
		return history.Observation{}, invalid("generation must be set")
	}
	s := b.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return history.Observation{}, err
	}
	g := s.groups[b.gid]
	if err := g.fence(b.gen); err != nil {
		return history.Observation{}, err
	}
	owner, member := s.resourceToGroup[id]
	if (member && owner != b.gid) || (!member && expected != (history.CommitRef{})) {
		return history.Observation{}, groupstorage.ErrNotMember
	}
	o, err := s.histories.Append(ctx, id, expected, commit)
	if err == nil && !member && o.Head == commit.Ref && o.Commit == commit.Ref {
		s.resourceToGroup[id] = b.gid
		kind := id.Kind()
		if g.members[kind] == nil {
			g.members[kind] = make(map[resourceid.ID]struct{})
		}
		g.members[kind][id] = struct{}{}
	}
	return o, err
}

// invalid adds constant context without exposing caller-provided values.
func invalid(reason string) error { return fmt.Errorf("%w: %s", groupstorage.ErrInvalid, reason) }
