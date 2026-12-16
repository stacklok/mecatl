package groupstorage

import (
	"context"
	"time"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/history"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// Store is one storage authority for many groups and the global resource index.
// A resource belongs to at most one group in a Store. Implementations are safe
// for concurrent calls.
type Store interface {
	// OpenGroup returns a backend for gid without I/O-visible side effects. Groups
	// are created lazily by their first Claim; there is no separate create call. A
	// zero gid returns ErrInvalid.
	OpenGroup(ctx context.Context, gid groupid.GroupID) (Backend, error)

	// LookupGroup returns the group whose accepted root commit made id a permanent
	// member. An unindexed id returns ErrNotFound and a zero id ErrInvalid.
	LookupGroup(ctx context.Context, id resourceid.ID) (groupid.GroupID, error)
}

// Backend is the sole group-scoped authority for lease claims and fenced history
// appends. Implementations are safe for concurrent calls. Errors return zero
// results; mutation errors other than validation and lease verdicts can leave
// acceptance unknown. A known success is not masked by late cancellation.
//
// The backend clock only decides takeover eligibility. Append fencing depends on
// the current unreleased generation, never on expiry: callers derive conservative
// local validity from their own clock sampled before each Claim or Renew.
type Backend interface {
	// GroupID returns this backend's nonzero resource-group identity.
	GroupID() groupid.GroupID

	// Claim acquires or reconciles the group lease. A zero acq or ttl <= 0 returns
	// ErrInvalid. While a lease is active (unexpired and unreleased), repeating
	// Claim with its acq returns the same Generation and refreshes server-side
	// expiry to now + ttl; a different acq returns ErrHeld. After expiry or
	// release, Claim mints a strictly higher Generation, even for a previously
	// used acq, so delayed duplicates never revive an old token. The first Claim
	// lazily creates the group.
	Claim(ctx context.Context, acq AcquisitionID, ttl time.Duration) (Generation, error)

	// Renew sets the expiry of current generation gen to now + ttl. It succeeds
	// after expiry if no successor has claimed; renewal and takeover serialize.
	// A lower generation returns ErrSuperseded, a released current generation
	// ErrReleased, and zero or unknown future gen or ttl <= 0 ErrInvalid.
	Renew(ctx context.Context, gen Generation, ttl time.Duration) error

	// Release immediately retires current generation gen, making the group
	// claimable. It is exact-generation scoped and idempotent: an already
	// released or superseded gen returns nil without affecting a successor. Zero
	// or unknown future gen returns ErrInvalid.
	Release(ctx context.Context, gen Generation) error

	// Members returns one owned, bounded page of permanent members of kind. It is
	// read-only and requires no active lease: it succeeds on unclaimed, expired,
	// released, and externally held groups. The request must validate for kind.
	// There is no cross-page snapshot: concurrent additions behind the cursor may
	// be omitted until a rescan. Errors return a zero MemberPage.
	Members(ctx context.Context, kind resourceid.Kind, req MemberPageRequest) (MemberPage, error)

	// Bind returns a cheap, non-I/O history.Backend restricted to id and fenced by
	// gen; binding does no I/O and requires no lease. Operations on any other ID, or
	// with a zero bound id, return ErrInvalid. Operations on an id indexed to
	// another group return ErrNotMember. Observe and Read are read-only and require
	// no active lease (including with zero gen or on unclaimed, expired, released,
	// or externally held groups), and an absent unindexed id observes zero and
	// reads ErrNotFound. Append requires gen to be the current unreleased
	// generation (ErrSuperseded, ErrReleased, or ErrInvalid for zero or unknown
	// future gen) but not unexpired. A nonroot append to an absent unindexed id
	// fails expected-head CAS with a zero Observation and creates no membership.
	// Root commit acceptance atomically records permanent membership and the
	// LookupGroup index; failed root appends record neither. Otherwise Bind
	// satisfies the full history.Backend contract and exposes no unfenced storage.
	Bind(gen Generation, id resourceid.ID) history.Backend
}
