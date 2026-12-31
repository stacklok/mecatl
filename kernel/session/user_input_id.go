package session

import (
	"errors"
	"strconv"
)

// UserInputID identifies a user-input occurrence within one run, not its content.
// It is comparable, contains no mutable storage, and has an invalid zero value.
// Allocation and inspection return scoped identities; [NewUserInputID] can
// reconstruct an identity value without allocating or establishing membership.
type UserInputID struct {
	// runID is the owning run, including its Session scope.
	runID RunID
	// ordinal is the one-based input ordinal within that run.
	ordinal uint64
}

// RunID returns the enclosing run identity, or zero for zero.
func (v UserInputID) RunID() RunID { return v.runID }

// RunRelative returns this input's nonzero component within its enclosing run,
// or zero for a zero UserInputID. The component alone does not prove the input
// belongs to any run or was allocated there.
func (v UserInputID) RunRelative() uint64 { return v.ordinal }

// NewUserInputID reconstructs a structurally valid input identity from its
// enclosing run and nonzero local component. It does not allocate an input,
// establish run membership, or imply an allocation order.
func NewUserInputID(runID RunID, component uint64) (UserInputID, error) {
	id := UserInputID{runID: runID, ordinal: component}
	if err := id.Validate(); err != nil {
		return UserInputID{}, err
	}
	return id, nil
}

// Validate checks local identity validity without mutation or Session lookup.
// It does not establish acceptance or monotonic allocation.
func (v UserInputID) Validate() error {
	if err := v.runID.Validate(); err != nil {
		return errors.New("invalid input run ID")
	}
	return v.validateOrdinal()
}

// Equal reports whether both run-scoped occurrences are identical.
func (v UserInputID) Equal(other UserInputID) bool { return v == other }

// String returns "<session>:run:<n>:input:<k>" for diagnostics and logs, or ""
// for a zero or invalid UserInputID. The text is neither a wire or persistence
// format nor parseable back into an ID, and it implies no allocation,
// membership, or authority.
func (v UserInputID) String() string {
	if v.Validate() != nil {
		return ""
	}
	return v.runID.String() + ":input:" + strconv.FormatUint(v.ordinal, 10)
}

// --- File-private helpers ---

// validateOrdinal checks the local occurrence ordinal.
func (v UserInputID) validateOrdinal() error {
	if v.ordinal == 0 {
		return errors.New("input ordinal must be positive")
	}
	return nil
}
