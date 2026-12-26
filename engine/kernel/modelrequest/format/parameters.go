package format

import (
	"errors"
	"unicode/utf8"
)

// ParametersV1 contains chronological-v1 construction choices, not request data.
// Zero selects no private envelopes and fails closed if history contains any
// retained ResponseItem.Private envelope; set OmitUnmatchedPrivate to omit
// unmatched envelopes explicitly (for example, on an intentional cross-provider
// switch). Nil and empty selector lists encode alike. Assignment shares
// selectors; Clone detaches them.
//
// Provisional: this exact allow-list is best-effort authorization, not proof of
// adapter replay compatibility. Reassess with actual adapter policy discovery;
// it never permits wildcard matching or reinterpretation of opaque bytes.
//
//dtogen:include
type ParametersV1 struct {
	// OmitUnmatchedPrivate explicitly authorizes omitting retained
	// ResponseItem.Private envelopes that match no PrivateReplay selector.
	// When false (the default), an unmatched Private envelope fails construction
	// with modelrequest.ErrIncompatiblePrivateReplay instead of being dropped
	// silently.
	OmitUnmatchedPrivate bool `cbor:"o,omitempty"`
	// PrivateReplay selects item envelopes by exact source route/API/model and
	// envelope metadata. Order cannot reorder conversation; duplicate matches do not
	// duplicate envelopes. Nil and empty both select none, never ambient defaults.
	PrivateReplay []PrivateReplaySelector `cbor:"p"`
}

// Validate checks each exact selector's syntax without resource policy.
func (v ParametersV1) Validate() error {
	for _, s := range v.PrivateReplay {
		if err := s.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// PrivateReplaySelector matches one originating request target and item private
// envelope metadata tuple. Zero is invalid; all strings are exact, without wildcards.
// Its compatibility significance is provisional as documented on ParametersV1.
//
//dtogen:validate Validate
type PrivateReplaySelector struct {
	// SourceRoute is the required nonempty UTF-8 originating ModelBinding route,
	// not the current route.
	SourceRoute string `cbor:"r"`
	// SourceAPI is the required nonempty UTF-8 originating request API, not current API.
	SourceAPI string `cbor:"a"`
	// SourceModel is the required nonempty UTF-8 originating request model.
	SourceModel string `cbor:"m"`
	// Producer is the required nonempty UTF-8 envelope producer identifier.
	Producer string `cbor:"p"`
	// Format is the required nonempty UTF-8 producer-owned format label.
	Format string `cbor:"f"`
	// Version is the required positive producer-owned format revision.
	Version int64 `cbor:"v"`
}

// Validate checks exact-match metadata syntax, not compatibility or authority.
func (v PrivateReplaySelector) Validate() error {
	for _, s := range []string{v.SourceRoute, v.SourceAPI, v.SourceModel, v.Producer, v.Format} {
		if s == "" || !utf8.ValidString(s) {
			return errors.New("private replay selector requires nonempty UTF-8 labels")
		}
	}
	if v.Version <= 0 {
		return errors.New("private replay selector requires positive version")
	}
	return nil
}
