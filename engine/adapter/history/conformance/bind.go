package conformance

import (
	"context"
	"errors"
	"math"
	"testing"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// --- Package-internal caller surface ---

// wantHead requires b to observe id at head.
func wantHead(t *testing.T, b history.Backend, id resourceid.ID, head history.CommitRef) {
	t.Helper()
	got, err := b.Observe(context.Background(), id, 0)
	if err != nil || got != (history.Observation{Head: head}) {
		t.Fatalf("Observe head = %+v, %v; want %+v", got, err, head)
	}
}

func lookupGroup(t *testing.T, h Harness) {
	wantLookup(t, h.Store, resourceid.New("SES"), groupid.GroupID{})
	if got, err := h.Store.LookupGroup(context.Background(), resourceid.ID{}); !errors.Is(err, groupstorage.ErrInvalid) || got != (groupid.GroupID{}) {
		t.Fatalf("zero LookupGroup = %v, %v", got, err)
	}
	b, gen := claimed(t, h)
	id := resourceid.New("SES")
	appendRoot(t, b, gen, id)
	wantLookup(t, h.Store, id, b.GroupID())
	if got, err := h.Store.LookupGroup(canceledContext(), id); !errors.Is(err, context.Canceled) || got != (groupid.GroupID{}) {
		t.Fatalf("canceled LookupGroup = %v, %v", got, err)
	}
}

func boundScope(t *testing.T, h Harness) {
	ctx := context.Background()
	b, gen := claimed(t, h)
	id, other := resourceid.New("SES"), resourceid.New("SES")
	root := history.ByteCommit{Ref: ref(1, "root"), Bytes: []byte{1}}
	for name, test := range map[string]struct {
		bound, used resourceid.ID
	}{
		"mismatch":   {id, other},
		"zero bound": {resourceid.ID{}, resourceid.ID{}},
		"zero used":  {id, resourceid.ID{}},
	} {
		bound := b.Bind(gen, test.bound)
		if got, err := bound.Observe(ctx, test.used, 0); !errors.Is(err, groupstorage.ErrInvalid) || got != (history.Observation{}) {
			t.Fatalf("%s Observe = %+v, %v", name, got, err)
		}
		if got, err := bound.Read(ctx, test.used, readAll(root.Ref)); !errors.Is(err, groupstorage.ErrInvalid) || got != nil {
			t.Fatalf("%s Read = %+v, %v", name, got, err)
		}
		if got, err := bound.Append(ctx, test.used, history.CommitRef{}, root); !errors.Is(err, groupstorage.ErrInvalid) || got != (history.Observation{}) {
			t.Fatalf("%s Append = %+v, %v", name, got, err)
		}
	}
	wantLookup(t, h.Store, other, groupid.GroupID{})
	wantMembers(t, b, "SES")
	wantHead(t, b.Bind(gen, other), other, history.CommitRef{})
}

func absentUnindexed(t *testing.T, h Harness) {
	ctx := context.Background()
	b, gen := claimed(t, h)
	id := resourceid.New("SES")
	bound := b.Bind(gen, id)
	for _, sequence := range []int64{0, 1, math.MaxInt64} {
		if got, err := bound.Observe(ctx, id, sequence); err != nil || got != (history.Observation{}) {
			t.Fatalf("absent Observe(%d) = %+v, %v", sequence, got, err)
		}
	}
	if got, err := bound.Read(ctx, id, readAll(ref(1, "root"))); !errors.Is(err, groupstorage.ErrNotFound) || got != nil {
		t.Fatalf("absent Read = %+v, %v", got, err)
	}
	if got, err := bound.Append(ctx, id, ref(1, "root"), history.ByteCommit{Ref: ref(2, "next"), Bytes: []byte{2}}); err != nil || got != (history.Observation{}) {
		t.Fatalf("nonroot Append to absent unindexed ID = %+v, %v; want zero CAS miss", got, err)
	}
	wantLookup(t, h.Store, id, groupid.GroupID{})
	wantMembers(t, b, "SES")
	wantHead(t, bound, id, history.CommitRef{})
}

func rootMembership(t *testing.T, h Harness) {
	b, gen := claimed(t, h)
	id := resourceid.New("SES")
	root := appendRoot(t, b, gen, id)
	wantLookup(t, h.Store, id, b.GroupID())
	wantMembers(t, b, "SES", id)
	wantHead(t, b.Bind(gen, id), id, root)
	next := history.ByteCommit{Ref: ref(2, "next"), Bytes: []byte{2}}
	appendOK(t, b.Bind(gen, id), id, root, next)
	wantMembers(t, b, "SES", id)
}

func failedRootCreatesNoMembership(t *testing.T, h Harness) {
	b, gen := claimed(t, h)
	id := resourceid.New("SES")
	bound := b.Bind(gen, id)
	for _, test := range []struct {
		name   string
		ctx    context.Context
		commit history.ByteCommit
		target error
	}{
		{"non-1 root", context.Background(), history.ByteCommit{Ref: ref(2, "root"), Bytes: []byte{1}}, groupstorage.ErrInvalid},
		{"empty bytes", context.Background(), history.ByteCommit{Ref: ref(1, "root")}, groupstorage.ErrInvalid},
		{"zero CID", context.Background(), history.ByteCommit{Ref: history.CommitRef{Sequence: 1}, Bytes: []byte{1}}, groupstorage.ErrInvalid},
		{"canceled", canceledContext(), history.ByteCommit{Ref: ref(1, "root"), Bytes: []byte{1}}, context.Canceled},
	} {
		if got, err := bound.Append(test.ctx, id, history.CommitRef{}, test.commit); !errors.Is(err, test.target) || got != (history.Observation{}) {
			t.Fatalf("%s root Append = %+v, %v", test.name, got, err)
		}
		wantLookup(t, h.Store, id, groupid.GroupID{})
		wantMembers(t, b, "SES")
		wantHead(t, bound, id, history.CommitRef{})
	}
	// Unclaimed group and fenced-out roots (superseded, released, zero, future)
	// are rejected without membership too.
	unclaimed := open(t, h)
	if got, err := unclaimed.Bind(1, id).Append(context.Background(), id, history.CommitRef{}, history.ByteCommit{Ref: ref(1, "root"), Bytes: []byte{1}}); !errors.Is(err, groupstorage.ErrInvalid) || got != (history.Observation{}) {
		t.Fatalf("unclaimed root Append = %+v, %v", got, err)
	}
	wantLookup(t, h.Store, id, groupid.GroupID{})
	wantMembers(t, unclaimed, "SES")

	if err := b.Release(context.Background(), gen); err != nil {
		t.Fatal(err)
	}
	if got, err := bound.Append(context.Background(), id, history.CommitRef{}, history.ByteCommit{Ref: ref(1, "root"), Bytes: []byte{1}}); !errors.Is(err, groupstorage.ErrReleased) || got != (history.Observation{}) {
		t.Fatalf("released root Append = %+v, %v", got, err)
	}
	wantLookup(t, h.Store, id, groupid.GroupID{})
	wantMembers(t, b, "SES")

	next := claim(t, h, b)
	if next <= gen {
		t.Fatalf("successor generation %d not above %d", next, gen)
	}
	if got, err := bound.Append(context.Background(), id, history.CommitRef{}, history.ByteCommit{Ref: ref(1, "root"), Bytes: []byte{1}}); !errors.Is(err, groupstorage.ErrSuperseded) || got != (history.Observation{}) {
		t.Fatalf("superseded root Append = %+v, %v", got, err)
	}
	for _, invalidGen := range []groupstorage.Generation{0, next + 1} {
		if got, err := b.Bind(invalidGen, id).Append(context.Background(), id, history.CommitRef{}, history.ByteCommit{Ref: ref(1, "root"), Bytes: []byte{1}}); !errors.Is(err, groupstorage.ErrInvalid) || got != (history.Observation{}) {
			t.Fatalf("generation %d root Append = %+v, %v", invalidGen, got, err)
		}
	}
	wantLookup(t, h.Store, id, groupid.GroupID{})
	wantMembers(t, b, "SES")
	appendRoot(t, b, next, id)
	wantLookup(t, h.Store, id, b.GroupID())
}

func crossGroupIsolation(t *testing.T, h Harness) {
	ctx := context.Background()
	a, genA := claimed(t, h)
	b, genB := claimed(t, h)
	id := resourceid.New("SES")
	root := appendRoot(t, a, genA, id)
	foreign := b.Bind(genB, id)
	if got, err := foreign.Observe(ctx, id, 1); !errors.Is(err, groupstorage.ErrNotMember) || got != (history.Observation{}) {
		t.Fatalf("foreign Observe = %+v, %v", got, err)
	}
	if got, err := foreign.Read(ctx, id, readAll(root)); !errors.Is(err, groupstorage.ErrNotMember) || got != nil {
		t.Fatalf("foreign Read = %+v, %v", got, err)
	}
	for _, test := range []struct {
		expected history.CommitRef
		commit   history.ByteCommit
	}{
		{history.CommitRef{}, history.ByteCommit{Ref: ref(1, "other root"), Bytes: []byte{9}}},
		{root, history.ByteCommit{Ref: ref(2, "next"), Bytes: []byte{9}}},
	} {
		if got, err := foreign.Append(ctx, id, test.expected, test.commit); !errors.Is(err, groupstorage.ErrNotMember) || got != (history.Observation{}) {
			t.Fatalf("foreign Append after %+v = %+v, %v", test.expected, got, err)
		}
	}
	wantLookup(t, h.Store, id, a.GroupID())
	wantMembers(t, a, "SES", id)
	wantMembers(t, b, "SES")
	wantHead(t, a.Bind(genA, id), id, root)
}

func concurrentCrossGroupRoot(t *testing.T, h Harness) {
	const contenders = 16
	ctx := context.Background()
	type contender struct {
		backend groupstorage.Backend
		gen     groupstorage.Generation
	}
	groups := make([]contender, contenders)
	for i := range groups {
		b, gen := claimed(t, h)
		groups[i] = contender{backend: b, gen: gen}
	}
	id := resourceid.New("SES")
	type outcome struct {
		c      contender
		commit history.ByteCommit
		obs    history.Observation
		err    error
	}
	start := make(chan struct{})
	results := make(chan outcome, contenders)
	for i, c := range groups {
		go func(i int, c contender) {
			<-start
			label := "group-" + string(rune('a'+i))
			commit := history.ByteCommit{Ref: ref(1, label), Bytes: []byte(label)}
			obs, err := c.backend.Bind(c.gen, id).Append(ctx, id, history.CommitRef{}, commit)
			results <- outcome{c: c, commit: commit, obs: obs, err: err}
		}(i, c)
	}
	close(start)

	var winners, losers []outcome
	for range contenders {
		r := <-results
		if r.err == nil && r.obs == (history.Observation{Head: r.commit.Ref, Commit: r.commit.Ref}) {
			winners = append(winners, r)
		} else {
			losers = append(losers, r)
		}
	}
	if len(winners) != 1 || len(losers) != contenders-1 {
		t.Fatalf("concurrent cross-group roots: %d winners, %d losers; want 1 and %d", len(winners), len(losers), contenders-1)
	}
	for _, l := range losers {
		if !errors.Is(l.err, groupstorage.ErrNotMember) || l.obs != (history.Observation{}) {
			t.Fatalf("loser outcome = %+v, %v; want ErrNotMember and zero Observation", l.obs, l.err)
		}
		wantMembers(t, l.c.backend, "SES")
	}
	wantLookup(t, h.Store, id, winners[0].c.backend.GroupID())
	wantMembers(t, winners[0].c.backend, "SES", id)
	wantHead(t, winners[0].c.backend.Bind(winners[0].c.gen, id), id, winners[0].commit.Ref)
}

func appendFencing(t *testing.T, h Harness) {
	ctx := context.Background()
	b, gen := claimed(t, h)
	id := resourceid.New("SES")
	root := appendRoot(t, b, gen, id)
	// Fencing is generation-based: an expired, unsuperseded generation appends.
	h.Advance(past(h.LeaseTTL))
	second := history.ByteCommit{Ref: ref(2, "second"), Bytes: []byte{2}}
	appendOK(t, b.Bind(gen, id), id, root, second)
	next := claim(t, h, b)
	if next <= gen {
		t.Fatalf("takeover generation %d not above %d", next, gen)
	}
	third := history.ByteCommit{Ref: ref(3, "third"), Bytes: []byte{3}}
	if got, err := b.Bind(gen, id).Append(ctx, id, second.Ref, third); !errors.Is(err, groupstorage.ErrSuperseded) || got != (history.Observation{}) {
		t.Fatalf("superseded Append = %+v, %v", got, err)
	}
	for _, invalid := range []groupstorage.Generation{0, next + 1} {
		if got, err := b.Bind(invalid, id).Append(ctx, id, second.Ref, third); !errors.Is(err, groupstorage.ErrInvalid) || got != (history.Observation{}) {
			t.Fatalf("Append with generation %d = %+v, %v", invalid, got, err)
		}
	}
	wantHead(t, b.Bind(next, id), id, second.Ref)
	appendOK(t, b.Bind(next, id), id, second.Ref, third)
	if err := b.Release(ctx, next); err != nil {
		t.Fatal(err)
	}
	fourth := history.ByteCommit{Ref: ref(4, "fourth"), Bytes: []byte{4}}
	if got, err := b.Bind(next, id).Append(ctx, id, third.Ref, fourth); !errors.Is(err, groupstorage.ErrReleased) || got != (history.Observation{}) {
		t.Fatalf("released Append = %+v, %v", got, err)
	}
	wantHead(t, b.Bind(next, id), id, third.Ref)
}

func passiveReadsSurviveRetirement(t *testing.T, h Harness) {
	ctx := context.Background()
	b, gen := claimed(t, h)
	id := resourceid.New("SES")
	root := appendRoot(t, b, gen, id)
	check := func(stage string, bound history.Backend) {
		t.Helper()
		if got, err := bound.Observe(ctx, id, 1); err != nil || got != (history.Observation{Head: root, Commit: root}) {
			t.Fatalf("%s Observe = %+v, %v", stage, got, err)
		}
		if got, err := bound.Read(ctx, id, readAll(root)); err != nil || len(got) != 1 || got[0].Ref != root {
			t.Fatalf("%s Read = %+v, %v", stage, got, err)
		}
	}
	next := claimAfterRelease(t, h, b, gen)
	check("superseded", b.Bind(gen, id))
	if err := b.Release(ctx, next); err != nil {
		t.Fatal(err)
	}
	check("released", b.Bind(next, id))
	check("zero generation", b.Bind(0, id))
}

// --- File-private helpers ---

// readAll is a generous byte read request through endpoint.
func readAll(through history.CommitRef) history.ByteReadRequest {
	return history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: through, MaxCommits: 16}, MaxBytes: 1 << 16, MaxCommitBytes: 1 << 16}
}

// claimAfterRelease releases gen and claims a successor generation.
func claimAfterRelease(t *testing.T, h Harness, b groupstorage.Backend, gen groupstorage.Generation) groupstorage.Generation {
	t.Helper()
	if err := b.Release(context.Background(), gen); err != nil {
		t.Fatal(err)
	}
	next := claim(t, h, b)
	if next <= gen {
		t.Fatalf("successor generation %d not above %d", next, gen)
	}
	return next
}
