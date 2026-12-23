package conformance

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// Harness is one isolated store under test and its clock control.
type Harness struct {
	// Store is a fresh store sharing no state with other harnesses.
	Store groupstorage.Store
	// Advance moves the store's lease clock forward by at least d. Fake-clock
	// adapters advance exactly; real stores may sleep.
	Advance func(d time.Duration)
	// LeaseTTL is the lease duration used by tests; it defaults to 10s if <= 0.
	// Real stores should choose a TTL that their clock resolution makes exact
	// to within a tenth of its value.
	LeaseTTL time.Duration
}

// Factory creates a fresh Harness for each child test. Register cleanup with
// t.Cleanup.
type Factory func(t *testing.T) Harness

// BackendFactory creates a fresh standalone history.Backend for each child
// test. Register cleanup with t.Cleanup.
type BackendFactory func(t *testing.T) history.Backend

// Run exercises the complete groupstorage.Store contract and the real
// history.History protocol over bound backends.
func Run(t *testing.T, factory Factory) {
	t.Helper()
	for _, test := range []struct {
		name string
		run  func(*testing.T, Harness)
	}{
		{"OpenGroup", openGroup},
		{"ClaimValidation", claimValidation},
		{"ClaimIdempotentRefresh", claimIdempotentRefresh},
		{"ClaimHeldAndTakeover", claimHeldAndTakeover},
		{"ClaimDelayedDuplicate", claimDelayedDuplicate},
		{"Renew", renew},
		{"Release", release},
		{"ConcurrentClaim", concurrentClaim},
		{"LookupGroup", lookupGroup},
		{"BoundScope", boundScope},
		{"AbsentUnindexed", absentUnindexed},
		{"RootMembership", rootMembership},
		{"FailedRootCreatesNoMembership", failedRootCreatesNoMembership},
		{"CrossGroupIsolation", crossGroupIsolation},
		{"ConcurrentCrossGroupRoot", concurrentCrossGroupRoot},
		{"AppendFencing", appendFencing},
		{"PassiveReadsSurviveRetirement", passiveReadsSurviveRetirement},
		{"MembersEmpty", membersEmpty},
		{"MembersKindIsolation", membersKindIsolation},
		{"MembersPagination", membersPagination},
		{"MembersValidation", membersValidation},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.run(t, newHarness(t, factory))
		})
	}
	runHistoryTests(t, storeSpaces(factory))
}

// RunBackend exercises the standalone history.Backend contract and the real
// history.History protocol without group leases or membership indexing.
func RunBackend(t *testing.T, factory BackendFactory) {
	t.Helper()
	runHistoryTests(t, backendSpaces(factory))
}

// RunAllocationChecks measures operation allocations in a quiescent process.
// It supplements Run for in-process adapters; unrelated background allocations
// would contaminate runtime.MemStats.TotalAlloc and must be excluded from this check.
func RunAllocationChecks(t *testing.T, factory Factory) {
	t.Helper()
	runAllocationChecks(t, storeSpaces(factory))
}

// RunBackendAllocationChecks measures operation allocations for a standalone
// history.Backend in a quiescent process.
func RunBackendAllocationChecks(t *testing.T, factory BackendFactory) {
	t.Helper()
	runAllocationChecks(t, backendSpaces(factory))
}

// --- Package-internal caller surface ---

// backendSpace is one isolated history-backend namespace for a test. For a
// groupstorage.Store, bind delegates to a claimed group's Bind and
// checkMembership verifies group indexing; for a standalone history.Backend,
// bind returns that backend directly and checkMembership is a no-op.
type backendSpace struct {
	bind            func(id resourceid.ID) history.Backend
	checkMembership func(t *testing.T, id resourceid.ID)
}

func (s backendSpace) history(t *testing.T, id resourceid.ID, p history.Policy) *history.History {
	t.Helper()
	h, err := history.New(s.bind(id), p)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

type spaceFactory func(t *testing.T) backendSpace

// canceledContext returns an already canceled context.
func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// past is a margin beyond ttl that is unambiguously after expiry.
func past(ttl time.Duration) time.Duration { return ttl + ttl/5 }

// open returns the backend of a fresh group in h.
func open(t *testing.T, h Harness) groupstorage.Backend {
	t.Helper()
	gid := groupid.NewGroupID()
	b, err := h.Store.OpenGroup(context.Background(), gid)
	if err != nil || b == nil || b.GroupID() != gid {
		t.Fatalf("OpenGroup = %v, %v", b, err)
	}
	return b
}

// claim acquires b's lease with a fresh acquisition.
func claim(t *testing.T, h Harness, b groupstorage.Backend) groupstorage.Generation {
	t.Helper()
	gen, err := b.Claim(context.Background(), groupstorage.NewAcquisitionID(), h.LeaseTTL)
	if err != nil || gen == 0 {
		t.Fatalf("Claim = %v, %v", gen, err)
	}
	return gen
}

// claimed opens a fresh group and claims its lease.
func claimed(t *testing.T, h Harness) (groupstorage.Backend, groupstorage.Generation) {
	t.Helper()
	b := open(t, h)
	return b, claim(t, h, b)
}

// ref returns a syntactically valid reference; bound backends treat the bytes
// and CIDs as opaque.
func ref(sequence int64, label string) history.CommitRef {
	return history.CommitRef{Sequence: sequence, CID: contentid.Sum([]byte(label))}
}

// appendOK appends commit after expected and requires acceptance.
func appendOK(t *testing.T, b history.Backend, id resourceid.ID, expected history.CommitRef, commit history.ByteCommit) {
	t.Helper()
	got, err := b.Append(context.Background(), id, expected, commit)
	if err != nil || got != (history.Observation{Head: commit.Ref, Commit: commit.Ref}) {
		t.Fatalf("Append(%+v) = %+v, %v", commit.Ref, got, err)
	}
}

// appendRoot creates id's history in b's group with a one-byte opaque root.
func appendRoot(t *testing.T, b groupstorage.Backend, gen groupstorage.Generation, id resourceid.ID) history.CommitRef {
	t.Helper()
	root := ref(1, id.String())
	appendOK(t, b.Bind(gen, id), id, history.CommitRef{}, history.ByteCommit{Ref: root, Bytes: []byte{1}})
	return root
}

// wantLookup requires id to be indexed to want, or absent when want is zero.
func wantLookup(t *testing.T, s groupstorage.Store, id resourceid.ID, want groupid.GroupID) {
	t.Helper()
	got, err := s.LookupGroup(context.Background(), id)
	if want == (groupid.GroupID{}) {
		if got != want || !errors.Is(err, groupstorage.ErrNotFound) {
			t.Fatalf("LookupGroup = %v, %v; want ErrNotFound", got, err)
		}
		return
	}
	if err != nil || got != want {
		t.Fatalf("LookupGroup = %v, %v; want %v", got, err, want)
	}
}

// wantMembers requires the complete member set of kind in b, in text order.
func wantMembers(t *testing.T, b groupstorage.Backend, kind resourceid.Kind, want ...resourceid.ID) {
	t.Helper()
	page, err := b.Members(context.Background(), kind, groupstorage.MemberPageRequest{Limit: len(want) + 1})
	if err != nil || len(page.Members) != len(want) || page.Next != (resourceid.ID{}) {
		t.Fatalf("Members(%s) = %+v, %v; want %v", kind, page, err, want)
	}
	for _, id := range want {
		if !slices.Contains(page.Members, id) {
			t.Fatalf("Members(%s) = %v; missing %v", kind, page.Members, id)
		}
	}
}

// --- File-private state and helpers ---

// defaultLeaseTTL is used when Harness.LeaseTTL is not positive.
const defaultLeaseTTL = 10 * time.Second

func storeSpaces(factory Factory) spaceFactory {
	return func(t *testing.T) backendSpace {
		t.Helper()
		h := newHarness(t, factory)
		g, gen := claimed(t, h)
		return backendSpace{
			bind: func(id resourceid.ID) history.Backend { return g.Bind(gen, id) },
			checkMembership: func(t *testing.T, id resourceid.ID) {
				t.Helper()
				wantLookup(t, h.Store, id, g.GroupID())
				wantMembers(t, g, id.Kind(), id)
			},
		}
	}
}

func backendSpaces(factory BackendFactory) spaceFactory {
	return func(t *testing.T) backendSpace {
		t.Helper()
		b := factory(t)
		return backendSpace{
			bind:            func(resourceid.ID) history.Backend { return b },
			checkMembership: func(*testing.T, resourceid.ID) {},
		}
	}
}

// newHarness calls factory and normalizes default LeaseTTL.
func newHarness(t *testing.T, factory Factory) Harness {
	t.Helper()
	h := factory(t)
	if h.LeaseTTL <= 0 {
		h.LeaseTTL = defaultLeaseTTL
	}
	return h
}

func runHistoryTests(t *testing.T, spaces spaceFactory) {
	t.Helper()
	for _, test := range []struct {
		name string
		run  func(*testing.T, backendSpace)
	}{
		{"ResourceIdentityKinds", resourceIdentityKinds},
		{"BackendContract", backendContract},
		{"ReadBoundaries", readBoundaries},
		{"LostAcknowledgement", lostAcknowledgement},
		{"IndependentInstancePolicies", independentInstancePolicies},
		{"IdentifyAndMutation", identifyAndMutation},
		{"AppendResolveAndRetryWindow", appendResolveAndRetryWindow},
		{"InvalidInputsAndMissingHistory", invalidInputsAndMissingHistory},
		{"CanceledOperations", canceledOperations},
		{"ConcurrentReadAndResolutionDuringAppend", concurrentReadAndResolutionDuringAppend},
		{"ConcurrentRootAndDuplicateAppends", concurrentRootAndDuplicateAppends},
		{"ConcurrentSuccessorAndDuplicateAppends", concurrentSuccessorAndDuplicateAppends},
		{"ScopeIsolation", scopeIsolation},
		{"StablePagination", stablePagination},
		{"DelayedRequest", delayedRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.run(t, spaces(t))
		})
	}
	for _, test := range []struct {
		name string
		run  func(*testing.T, spaceFactory)
	}{
		{"BackendAppendSequences", backendAppendSequences},
		{"MisalignedReadPolicy", misalignedReadPolicy},
		{"ReadBoundsAndOwnership", readBoundsAndOwnership},
		{"AppendLimits", appendLimits},
		{"AdvancingRetryWindows", advancingRetryWindows},
		{"PageHintDoesNotRaisePolicy", pageHintDoesNotRaisePolicy},
	} {
		t.Run(test.name, func(t *testing.T) { test.run(t, spaces) })
	}
}

func runAllocationChecks(t *testing.T, spaces spaceFactory) {
	t.Helper()
	t.Run("BoundedByteRead", func(t *testing.T) { boundedByteReadAllocation(t, spaces(t)) })
	t.Run("RejectedCommits", func(t *testing.T) { appendLargeLimitRejections(t, spaces) })
	t.Run("TinyRead", func(t *testing.T) { hugePolicyTinyResult(t, spaces(t)) })
}
