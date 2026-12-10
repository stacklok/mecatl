package conformance

import (
	"bytes"
	"context"
	"errors"
	"math"
	"testing"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// readAll is a generous byte read request through endpoint.
func readAll(through history.CommitRef) history.ByteReadRequest {
	return history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: through, MaxCommits: 16}, MaxBytes: 1 << 16, MaxCommitBytes: 1 << 16}
}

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
	if got, err := bound.Append(ctx, id, ref(1, "root"), history.ByteCommit{Ref: ref(2, "next"), Bytes: []byte{2}}); !errors.Is(err, groupstorage.ErrNotMember) || got != (history.Observation{}) {
		t.Fatalf("nonroot Append to nonmember = %+v, %v", got, err)
	}
	wantLookup(t, h.Store, id, groupid.GroupID{})
	wantMembers(t, b, "SES")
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
	// A fenced-out root is rejected without membership too.
	next := claimAfterRelease(t, h, b, gen)
	if got, err := bound.Append(context.Background(), id, history.CommitRef{}, history.ByteCommit{Ref: ref(1, "root"), Bytes: []byte{1}}); !errors.Is(err, groupstorage.ErrSuperseded) || got != (history.Observation{}) {
		t.Fatalf("superseded root Append = %+v, %v", got, err)
	}
	wantLookup(t, h.Store, id, groupid.GroupID{})
	wantMembers(t, b, "SES")
	appendRoot(t, b, next, id)
	wantLookup(t, h.Store, id, b.GroupID())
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

// boundByteContract checks opaque bytes, slice ownership, CAS evidence, and
// read caps through Bind, mirroring the history.Backend byte contract.
func boundByteContract(t *testing.T, h Harness) {
	ctx := context.Background()
	g, gen := claimed(t, h)
	id := resourceid.New("SES")
	b := g.Bind(gen, id)
	root, second, competing := ref(1, "root"), ref(2, "second"), ref(1, "competing")
	input := []byte{0xff, 1, 2, 3}
	original := bytes.Clone(input)
	appendOK(t, b, id, history.CommitRef{}, history.ByteCommit{Ref: root, Bytes: input})
	input[0] ^= 0xff
	appendOK(t, b, id, root, history.ByteCommit{Ref: second, Bytes: []byte{4, 5, 6}})
	for _, test := range []struct {
		ordinal int64
		ref     history.CommitRef
	}{{0, history.CommitRef{}}, {1, root}, {2, second}, {3, history.CommitRef{}}, {math.MaxInt64, history.CommitRef{}}} {
		if got, err := b.Observe(ctx, id, test.ordinal); err != nil || got != (history.Observation{Head: second, Commit: test.ref}) {
			t.Fatalf("ordinal %d = %+v, %v", test.ordinal, got, err)
		}
	}
	// Failed root CAS reports the current head and occupied ordinal.
	for _, r := range []history.CommitRef{root, competing} {
		if got, err := b.Append(ctx, id, history.CommitRef{}, history.ByteCommit{Ref: r, Bytes: []byte{8}}); err != nil || got != (history.Observation{Head: second, Commit: root}) {
			t.Fatalf("failed root CAS = %+v, %v", got, err)
		}
	}
	if got, err := b.Append(ctx, id, root, history.ByteCommit{Ref: ref(2, "stale"), Bytes: []byte{8}}); err != nil || got != (history.Observation{Head: second, Commit: second}) {
		t.Fatalf("failed successor CAS = %+v, %v", got, err)
	}
	wantLookup(t, h.Store, id, g.GroupID())
	wantMembers(t, g, "SES", id)

	r := history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: second, MaxCommits: 2}, MaxBytes: 7, MaxCommitBytes: 4}
	page, err := b.Read(ctx, id, r)
	if err != nil || len(page) != 2 || page[0].Ref != root || page[1].Ref != second ||
		!bytes.Equal(page[0].Bytes, original) || !bytes.Equal(page[1].Bytes, []byte{4, 5, 6}) {
		t.Fatalf("byte read = %+v, %v", page, err)
	}
	page[0].Bytes[0] ^= 0xff
	page[0] = history.ByteCommit{}
	if page, err = b.Read(ctx, id, r); err != nil || len(page) != 2 || !bytes.Equal(page[0].Bytes, original) {
		t.Fatalf("read alias = %+v, %v", page, err)
	}
	r.MaxCommits = 1
	if page, err = b.Read(ctx, id, r); err != nil || len(page) != 1 || page[0].Ref != root {
		t.Fatalf("count cap = %+v, %v", page, err)
	}
	r.MaxCommits, r.MaxBytes = 2, 6
	if page, err = b.Read(ctx, id, r); err != nil || len(page) != 1 || page[0].Ref != root {
		t.Fatalf("total byte cap = %+v, %v", page, err)
	}
	r.MaxBytes = 3
	page, err = b.Read(ctx, id, r)
	var hint history.PageTooSmallError
	if !errors.As(err, &hint) || hint.RequiredBytes != 4 || page != nil {
		t.Fatalf("first commit budget = %+v, %v", page, err)
	}
	r.MaxBytes, r.MaxCommitBytes = 7, 3
	if page, err = b.Read(ctx, id, r); !errors.Is(err, groupstorage.ErrInvalid) || page != nil {
		t.Fatalf("per-commit cap = %+v, %v", page, err)
	}
	r.MaxCommitBytes, r.After = 4, root
	if page, err = b.Read(ctx, id, r); err != nil || len(page) != 1 || page[0].Ref != second {
		t.Fatalf("after root = %+v, %v", page, err)
	}
	r.After = second
	if page, err = b.Read(ctx, id, r); err != nil || len(page) != 0 {
		t.Fatalf("byte EOF = %+v, %v", page, err)
	}
}

// boundAppendSequences rejects invalid index metadata before any CAS verdict.
func boundAppendSequences(t *testing.T, h Harness) {
	for _, test := range []struct {
		name                     string
		seed, expected, proposal int64
	}{
		{"non-1-root", 0, 0, 2},
		{"skipped-successor", 1, 1, 3},
		{"repeated-successor", 1, 1, 1},
		{"overflow-expected", 1, math.MaxInt64, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			g, gen := claimed(t, h)
			id := resourceid.New("SES")
			b := g.Bind(gen, id)
			at := func(sequence int64) history.CommitRef {
				if sequence == 0 {
					return history.CommitRef{}
				}
				return ref(sequence, "commit")
			}
			opaque := []byte{0xff, 1}
			if test.seed != 0 {
				appendOK(t, b, id, history.CommitRef{}, history.ByteCommit{Ref: at(1), Bytes: opaque})
			}
			if got, err := b.Append(ctx, id, at(test.expected), history.ByteCommit{Ref: at(test.proposal), Bytes: opaque}); !errors.Is(err, groupstorage.ErrInvalid) || got != (history.Observation{}) {
				t.Fatalf("invalid sequence = %+v, %v", got, err)
			}
			wantHead(t, b, id, at(test.seed))
			next := at(test.seed + 1)
			appendOK(t, b, id, at(test.seed), history.ByteCommit{Ref: next, Bytes: opaque})
			wantHead(t, b, id, next)
		})
	}
	t.Run("invalid-refs", func(t *testing.T) {
		ctx := context.Background()
		g, gen := claimed(t, h)
		id := resourceid.New("SES")
		b := g.Bind(gen, id)
		root := appendRoot(t, g, gen, id)
		for _, test := range []struct {
			name     string
			expected history.CommitRef
			commit   history.ByteCommit
		}{
			{"zero-CID expected", history.CommitRef{Sequence: 1}, history.ByteCommit{Ref: ref(2, "x"), Bytes: []byte{1}}},
			{"negative expected", history.CommitRef{Sequence: -1, CID: root.CID}, history.ByteCommit{Ref: history.CommitRef{CID: root.CID}, Bytes: []byte{1}}},
			{"zero-CID commit", root, history.ByteCommit{Ref: history.CommitRef{Sequence: 2}, Bytes: []byte{1}}},
			{"empty bytes", root, history.ByteCommit{Ref: ref(2, "x"), Bytes: []byte{}}},
		} {
			if got, err := b.Append(ctx, id, test.expected, test.commit); !errors.Is(err, groupstorage.ErrInvalid) || got != (history.Observation{}) {
				t.Fatalf("%s = %+v, %v", test.name, got, err)
			}
		}
		wantHead(t, b, id, root)
	})
}

// boundReadBoundaries rejects unaccepted or inconsistent boundaries and
// nonpositive caps.
func boundReadBoundaries(t *testing.T, h Harness) {
	ctx := context.Background()
	g, gen := claimed(t, h)
	id := resourceid.New("SES")
	b := g.Bind(gen, id)
	root := appendRoot(t, g, gen, id)
	second := history.ByteCommit{Ref: ref(2, "second"), Bytes: []byte{2}}
	appendOK(t, b, id, root, second)
	for name, mutate := range map[string]func(*history.ByteReadRequest){
		"unaccepted through":  func(r *history.ByteReadRequest) { r.Through = ref(2, "foreign") },
		"future through":      func(r *history.ByteReadRequest) { r.Through = ref(3, "future") },
		"unaccepted after":    func(r *history.ByteReadRequest) { r.After = ref(1, "foreign") },
		"zero through":        func(r *history.ByteReadRequest) { r.Through = history.CommitRef{} },
		"after above through": func(r *history.ByteReadRequest) { r.After, r.Through = second.Ref, root },
		"same-ordinal after":  func(r *history.ByteReadRequest) { r.After = ref(2, "foreign") },
		"zero max bytes":      func(r *history.ByteReadRequest) { r.MaxBytes = 0 },
		"negative max bytes":  func(r *history.ByteReadRequest) { r.MaxBytes = -1 },
		"zero max commits":    func(r *history.ByteReadRequest) { r.MaxCommits = 0 },
		"zero commit bytes":   func(r *history.ByteReadRequest) { r.MaxCommitBytes = 0 },
		"negative commit cap": func(r *history.ByteReadRequest) { r.MaxCommitBytes = -1 },
	} {
		r := readAll(second.Ref)
		mutate(&r)
		if page, err := b.Read(ctx, id, r); !errors.Is(err, groupstorage.ErrInvalid) || page != nil {
			t.Fatalf("%s Read = %+v, %v", name, page, err)
		}
	}
	r := readAll(second.Ref)
	r.After = second.Ref
	if page, err := b.Read(ctx, id, r); err != nil || len(page) != 0 {
		t.Fatalf("EOF Read = %+v, %v", page, err)
	}
}

func boundCanceled(t *testing.T, h Harness) {
	g, gen := claimed(t, h)
	id := resourceid.New("SES")
	b := g.Bind(gen, id)
	root := appendRoot(t, g, gen, id)
	ctx := canceledContext()
	if got, err := b.Observe(ctx, id, 1); !errors.Is(err, context.Canceled) || got != (history.Observation{}) {
		t.Fatalf("canceled Observe = %+v, %v", got, err)
	}
	if got, err := b.Read(ctx, id, readAll(root)); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("canceled Read = %+v, %v", got, err)
	}
	next := history.ByteCommit{Ref: ref(2, "next"), Bytes: []byte{2}}
	if got, err := b.Append(ctx, id, root, next); !errors.Is(err, context.Canceled) || got != (history.Observation{}) {
		t.Fatalf("canceled Append = %+v, %v", got, err)
	}
	wantHead(t, b, id, root)
}

// historyPolicy bounds the end-to-end History fixture.
func historyPolicy() history.Policy {
	return history.Policy{
		CommitLimits: codec.Limits{MaxBytes: 4096, MaxArrayElements: 4, MaxStringBytes: 32, MaxByteStringBytes: 2048, MaxMapPairs: 8, MaxDepth: 8, MaxNodes: 128, MaxCollectionElements: 64},
		RetryWindow:  2, MaxPageBytes: 16384, MaxPageCommits: 16,
	}
}

// commit returns a canonical one-record commit after parent and its reference.
func commit(t *testing.T, id resourceid.ID, parent history.CommitRef, payload string) (format.Commit, history.CommitRef) {
	t.Helper()
	c := format.Commit{FormatVersion: 1, InstanceID: 1, Sequence: parent.Sequence + 1,
		Records: []format.Record{{Kind: "opaque", KindVersion: 1, Payload: []byte(payload)}},
	}
	if parent.Sequence == 0 {
		c.HistoryID = &id
	} else {
		c.Parent = new(parent.CID)
	}
	data, err := codec.Encode(c, historyPolicy().CommitLimits)
	if err != nil {
		t.Fatal(err)
	}
	return c, history.CommitRef{Sequence: c.Sequence, CID: contentid.Sum(data)}
}

func historyRoundTrip(t *testing.T, h Harness) {
	ctx := context.Background()
	g, gen := claimed(t, h)
	id := resourceid.New("SES")
	client, err := history.New(g.Bind(gen, id), historyPolicy())
	if err != nil {
		t.Fatal(err)
	}
	root, r1 := commit(t, id, history.CommitRef{}, "root")
	child, r2 := commit(t, id, r1, "child")
	for _, test := range []struct {
		c   format.Commit
		ref history.CommitRef
	}{{root, r1}, {child, r2}} {
		got, err := client.Append(ctx, id, test.c)
		if err != nil || got != (history.Resolution{Status: history.StatusAccepted, Proposal: test.ref, Head: test.ref}) {
			t.Fatalf("History Append = %+v, %v", got, err)
		}
	}
	wantLookup(t, h.Store, id, g.GroupID())
	if head, err := client.Head(ctx, id); err != nil || head != r2 {
		t.Fatalf("Head = %+v, %v", head, err)
	}
	page, err := client.Read(ctx, id, history.ReadRequest{Through: r2, MaxCommits: 1})
	if err != nil || page.Next != r1 || len(page.Commits) != 1 || !page.Commits[0].Commit.Equal(root) {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	page, err = client.Read(ctx, id, history.ReadRequest{After: page.Next, Through: r2, MaxCommits: 1})
	if err != nil || page.Next != r2 || len(page.Commits) != 1 || !page.Commits[0].Commit.Equal(child) {
		t.Fatalf("second page = %+v, %v", page, err)
	}
	if got, err := client.Resolve(ctx, id, r1); err != nil || got != (history.Resolution{Status: history.StatusAccepted, Proposal: r1, Head: r2}) {
		t.Fatalf("Resolve = %+v, %v", got, err)
	}
}
