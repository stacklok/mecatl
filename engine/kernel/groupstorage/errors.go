package groupstorage

import (
	"errors"

	"github.com/stacklok/mecatl/engine/kernel/history"
)

var (
	// ErrHeld reports that a different acquisition holds an active lease.
	ErrHeld = errors.New("group lease held by another owner")
	// ErrReleased reports that this exact generation was released. Release is
	// immediate, idempotent, and exact-generation scoped, so stale cleanup cannot
	// harm a successor.
	ErrReleased = errors.New("group generation released")
	// ErrSuperseded reports that a strictly higher generation took over the group.
	ErrSuperseded = errors.New("group generation superseded")
	// ErrNotMember means a well-formed resource is indexed to another group and
	// is definitively not a permanent member of this group. It is not an
	// infrastructure or identity error.
	ErrNotMember = errors.New("resource is not a group member")
	// ErrInvalid aliases history.ErrInvalid so group operations and bound history
	// backends share one malformed-input sentinel, including zero or unknown
	// future generations.
	ErrInvalid = history.ErrInvalid
	// ErrNotFound aliases history.ErrNotFound; LookupGroup returns it for an
	// unindexed resource.
	ErrNotFound = history.ErrNotFound
)
