//go:generate go -C ../../../.. run ./internal/dtogen/cmd/dtogen -dir engine/kernel/resourcegroup/id -emit cbor,clone,equal -out zz_cbor_generated.go

package id

import (
	"errors"

	resourceid "github.com/stacklok/mecatl/engine/id"
)

// GroupID identifies a resource group independently of its members and hosts.
// Its zero value is unset and invalid. GroupIDs are comparable map keys with no
// mutable storage. CBOR is the resource ID text without wrapping.
// Reconstruction proves neither existence, membership, nor hosting authority.
// A group keeps its identity across residency and lease-incarnation changes.
//
//dtogen:validate validateCBOR
//dtogen:include
type GroupID struct {
	value resourceid.ID `cbor:",value"` //nolint:revive // dtogen's explicit transparent representation, not a standard CBOR tag option.
}

// NewGroupID generates a group identity, panicking if secure randomness is
// unavailable. It reserves nothing: groups are created lazily on their first
// groupstorage.Backend.Claim, storage must prevent reuse of a deleted GroupID,
// and monotonic lease generations prevent reuse of an older claim token.
func NewGroupID() GroupID {
	return GroupID{value: resourceid.New(groupKind)}
}

// ParseGroupID validates exact group-kind text without normalization.
// Failure returns the zero identity.
func ParseGroupID(s string) (GroupID, error) {
	v, err := resourceid.Parse(s)
	if err != nil {
		return GroupID{}, err
	}
	id := GroupID{value: v}
	if err := id.validateCBOR(); err != nil {
		return GroupID{}, err
	}
	return id, nil
}

// ResourceID returns the same generic resource identity, or zero for unset.
// A group is not a Session and does not imply a group history exists.
func (v GroupID) ResourceID() resourceid.ID { return v.value }

// String returns the full identity, or an empty string for zero.
func (v GroupID) String() string { return v.value.String() }

// Valid reports whether v is a well-formed group-kind identity. It is false for
// the zero GroupID and does not allocate.
func (v GroupID) Valid() bool {
	return v.value.Valid() && v.value.Kind() == groupKind
}

// --- Package-internal caller surface ---

// validateCBOR checks the domain kind after the child validates resource syntax.
func (v GroupID) validateCBOR() error {
	if v.value.Kind() != groupKind {
		return errors.New("expected resource group ID")
	}
	return nil
}

// --- File-private state and helpers ---

// groupKind belongs to resource group, not the generic resource identity utility.
const groupKind resourceid.Kind = "GRP"
