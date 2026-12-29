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
	// PrivateReplay selects item envelopes by exact originating ModelBinding
	// route/API flavor/model and envelope metadata. Order cannot reorder
	// conversation; duplicate matches do not duplicate envelopes. Nil and empty
	// both select none, never ambient defaults.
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

// PrivateReplaySelector matches one originating ModelBinding target and
// OpaqueProviderData metadata tuple. Zero is invalid; all strings are exact,
// without wildcards. Kind and Version are meaningful only for a specific
// Adapter. Its compatibility significance is provisional as documented on
// ParametersV1.
//
//dtogen:validate Validate
type PrivateReplaySelector struct {
	// SourceRoute is the required nonempty UTF-8 originating ModelBinding.Route,
	// not the current route.
	SourceRoute string `cbor:"r"`
	// SourceAPIFlavor is the required nonempty UTF-8 originating
	// ModelBinding.APIFlavor, not the current API flavor.
	SourceAPIFlavor string `cbor:"a"`
	// SourceModel is the required nonempty UTF-8 originating ModelBinding.Model,
	// not the current model.
	SourceModel string `cbor:"m"`
	// Adapter is the required nonempty UTF-8 local adapter identifier that owns
	// the matched envelope's Data.
	Adapter string `cbor:"d"`
	// Kind is the required nonempty UTF-8 adapter-owned payload discriminator.
	Kind string `cbor:"k"`
	// Version is the required positive adapter-owned revision of Kind.
	Version int64 `cbor:"v"`
}

// Validate checks exact-match metadata syntax, not compatibility or authority.
func (v PrivateReplaySelector) Validate() error {
	for _, s := range []string{v.SourceRoute, v.SourceAPIFlavor, v.SourceModel, v.Adapter, v.Kind} {
		if s == "" || !utf8.ValidString(s) {
			return errors.New("private replay selector requires nonempty UTF-8 labels")
		}
	}
	if v.Version <= 0 {
		return errors.New("private replay selector requires positive version")
	}
	return nil
}
