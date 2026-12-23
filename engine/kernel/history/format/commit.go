package format

import (
	"errors"
	"fmt"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
)

// Commit is a mutable persistence DTO for an atomic, nonempty ordered group of
// records. It is not an accepted-state aggregate or an immutable snapshot.
// Assignment shares pointers, record and payload storage; Clone detaches them.
// Construction, cloning, and equality do not validate the format contract.
//
//dtogen:validate validateCBOR
//dtogen:include
type Commit struct {
	// FormatVersion is the commit/record envelope version, currently 1.
	FormatVersion int64 `cbor:"v"`
	// Timestamp is the signed Unix nanoseconds when this commit was prepared.
	// Every int64 value is valid, including zero (the Unix epoch) and negatives.
	Timestamp int64 `cbor:"t"`
	// InstanceID identifies the diagnostic writer instance that prepared this
	// commit. It is required and nonzero; it uses the full DRISL unsigned 64-bit
	// integer range and does not establish authority or global uniqueness.
	InstanceID uint64 `cbor:"i"`
	// HistoryID is the owning resource's generic ID, present only for a root
	// commit. Present-zero is invalid. Its kind is not restricted by History;
	// acceptance checks exact agreement with the supplied storage key.
	HistoryID *resourceid.ID `cbor:"h,omitempty"`
	// Parent is present only for a successor. Present-zero is invalid.
	Parent *contentid.CID `cbor:"p,omitempty"`
	// Sequence is the one-based commit ordinal. Roots are exactly 1; successors
	// are greater than 1. Parent+1 is checked by acceptance or reconstruction
	// with the parent available, guarding overflow, not by this DTO.
	Sequence int64 `cbor:"s"`
	// Records is the nonempty group in authoritative order.
	Records []Record `cbor:"r"`
}

// Validate checks the v1 envelope, present identities and every record without
// mutation or resource budgets. Keep the input stable during the call. It proves
// neither ancestry, membership, acceptance, authorization nor payload validity.
func (c Commit) Validate() error {
	if err := c.validateCBOR(); err != nil {
		return err
	}
	if c.HistoryID != nil {
		if _, err := resourceid.Parse(c.HistoryID.String()); err != nil {
			return errors.New("invalid history ID")
		}
	}
	if c.Parent != nil {
		binary := c.Parent.Binary()
		if _, err := contentid.ParseBinary(binary[:]); err != nil {
			return errors.New("invalid parent CID")
		}
	}
	for i, r := range c.Records {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("record %d: %w", i, err)
		}
	}
	return nil
}

// --- Package-internal caller surface ---

// validateCBOR checks only local envelope invariants; generated traversal owns
// child validation and resource accounting.
func (c Commit) validateCBOR() error {
	if c.FormatVersion != 1 {
		return errors.New("unsupported commit format version")
	}
	if c.InstanceID == 0 {
		return errors.New("commit instance ID must be nonzero")
	}
	if (c.Parent == nil) == (c.HistoryID == nil) {
		return errors.New("commit requires exactly one of history ID or parent")
	}
	if c.Parent == nil {
		if c.Sequence != 1 {
			return errors.New("root commit sequence must be 1")
		}
	} else if c.Sequence <= 1 {
		return errors.New("successor commit sequence must be greater than 1")
	}
	if len(c.Records) == 0 {
		return errors.New("commit requires records")
	}
	return nil
}
