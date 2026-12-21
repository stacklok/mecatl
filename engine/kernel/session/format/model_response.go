package format

import (
	"errors"
	"unicode/utf8"
)

// ResponseContentKind selects one canonical content meaning. Empty and unknown
// values are rejected.
type ResponseContentKind string

// ResponseContent.Kind values form a closed vocabulary; empty and unknown kinds
// are rejected.
const (
	// ResponseContentOutput encodes ordinary model output.
	ResponseContentOutput ResponseContentKind = "output"
	// ResponseContentReasoning encodes readable model reasoning.
	ResponseContentReasoning ResponseContentKind = "reasoning"
	// ResponseContentRefusal encodes a model refusal.
	ResponseContentRefusal ResponseContentKind = "refusal"
)

// ResponseTerminalClass is the closed normalized terminal provider class. Empty
// and unknown values are rejected, unlike the provider-owned stop reason.
type ResponseTerminalClass string

// Normalized ModelResponse.Terminal classes form a closed vocabulary. Empty and
// unknown classes are rejected; ProviderStopReason remains provider-owned.
const (
	// ResponseTerminalNormal encodes a normal terminal response.
	ResponseTerminalNormal ResponseTerminalClass = "normal"
	// ResponseTerminalLimit encodes a provider limit terminal response.
	ResponseTerminalLimit ResponseTerminalClass = "limit"
	// ResponseTerminalRefusal encodes a provider refusal terminal response.
	ResponseTerminalRefusal ResponseTerminalClass = "refusal"
	// ResponseTerminalError encodes a provider error terminal response.
	ResponseTerminalError ResponseTerminalClass = "error"
	// ResponseTerminalCancelled encodes a provider cancellation terminal response.
	ResponseTerminalCancelled ResponseTerminalClass = "cancelled"
	// ResponseTerminalOther encodes another terminal response.
	ResponseTerminalOther ResponseTerminalClass = "other"
)

// RequestedCall retains one complete requested-call occurrence in response order.
// ProviderCallID, Name and Arguments are exact adapter output. Name must be
// nonempty; empty provider IDs and invalid or empty JSON arguments are valid
// retained observations, while duplicate nonempty ProviderCallIDs within one
// ModelResponse are rejected as malformed provider output. Arguments may be nil
// or empty, which are equivalent empty bytes. Assignment shares Arguments; Clone
// detaches them.
//
//dtogen:validate Validate
//dtogen:include
type RequestedCall struct {
	// ProviderCallID is exact UTF-8 adapter output. Empty is allowed (for
	// providers without call IDs); duplicate nonempty IDs within one ModelResponse
	// are rejected as malformed provider output, while cross-response reuse remains
	// valid. It is independent of the kernel requested-call occurrence identity.
	ProviderCallID string `cbor:"i"`
	// Name is required nonempty UTF-8 adapter output. It may be unknown to the
	// session.
	Name string `cbor:"n"`
	// Arguments are opaque adapter output and are not required to be JSON. Nil and
	// empty are equivalent empty bytes; validation does not interpret them.
	Arguments []byte `cbor:"a"`
}

// Validate checks UTF-8 identifiers and a nonempty Name, not ProviderCallID
// presence or uniqueness.
func (v RequestedCall) Validate() error {
	if len(v.Name) == 0 {
		return errors.New("call name must be nonempty")
	}
	if !utf8.ValidString(v.ProviderCallID) || !utf8.ValidString(v.Name) {
		return errors.New("call identifiers must be UTF-8")
	}
	return nil
}

// ResponseContent is one ordered content branch. Kind selects a closed content
// meaning; Parts preserves order, duplicates, and boundaries. Parts may be nil or
// empty, which are equivalent explicitly empty content. Assignment shares parts;
// Clone detaches them.
//
//dtogen:validate validateLocal
//dtogen:include
type ResponseContent struct {
	// Kind is required and must be a ResponseContent closed-vocabulary value.
	Kind ResponseContentKind `cbor:"k"`
	// Parts are ordered content parts for Kind. Nil and empty are equivalent empty
	// content; codec traversal validates each part.
	Parts []ContentPart `cbor:"p"`
}

// Validate checks the closed content kind and every ordered part.
func (v ResponseContent) Validate() error {
	if err := v.validateLocal(); err != nil {
		return err
	}
	for _, part := range v.Parts {
		if err := part.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// validateLocal checks kind after bounded codec traversal validates Parts.
func (v ResponseContent) validateLocal() error {
	switch v.Kind {
	case ResponseContentOutput, ResponseContentReasoning, ResponseContentRefusal:
		return nil
	default:
		return errors.New("unknown response content kind")
	}
}

// ResponseItem preserves one ordered response occurrence. Exactly one branch is
// required; assignment shares its selected child and Clone detaches it.
//
//dtogen:validate validateLocal
//dtogen:include
type ResponseItem struct {
	// Content is the optional content branch. It is mutually exclusive with Call;
	// codec traversal validates it when present.
	Content *ResponseContent `cbor:"c,omitempty"`
	// Call is the optional requested-call branch. It is mutually exclusive with
	// Content; codec traversal validates it when present.
	Call *RequestedCall `cbor:"a,omitempty"`
}

// Validate checks branch exclusivity and the selected branch.
func (v ResponseItem) Validate() error {
	if err := v.validateLocal(); err != nil {
		return err
	}
	if v.Content != nil {
		return v.Content.Validate()
	}
	return v.Call.Validate()
}

// validateLocal checks the union after bounded codec traversal validates children.
func (v ResponseItem) validateLocal() error {
	if (v.Content == nil) == (v.Call == nil) {
		return errors.New("response item requires exactly one branch")
	}
	return nil
}

// ModelResponse is an atomic terminal provider response. Private is one
// response-wide envelope, not per-item provider identity. Assignment shares nested
// storage; Clone detaches it. Session authoring supplies the destination request
// separately and requires RunID and RequestID zero. Validate checks persisted IDs.
//
//dtogen:validate validateLocal
//dtogen:include
type ModelResponse struct {
	// RunID is the required positive Session-relative run component; the root
	// history envelope supplies Session scope.
	RunID uint64 `cbor:"r" view:"-"`
	// RequestID is the required positive numeric request component within RunID.
	// Payload validation checks positivity, not accepted request membership.
	RequestID uint64 `cbor:"q" view:"manual"`
	// Terminal is a required normalized ResponseTerminal class; empty and unknown
	// classes are rejected independently of the original provider stop reason.
	Terminal ResponseTerminalClass `cbor:"t"`
	// ProviderStopReason retains the provider's original stop/finish reason, not
	// reasoning content or a reasoning summary. The vocabulary is provider-owned
	// and open; any UTF-8 string is allowed. Nil omits key p; non-nil empty is retained.
	ProviderStopReason *string `cbor:"p,omitempty"`
	// Items preserve complete response order, including content/call interleaving.
	// Nil and empty are equivalent empty responses; codec traversal validates items
	// and rejects duplicate nonempty RequestedCall.ProviderCallIDs within this response.
	Items []ResponseItem `cbor:"i"`
	// Evidence is optional diagnostic observation. Nil omits it; traversal validates
	// only its local UTF-8 contract, not disclosure safety or remote effects.
	Evidence *ObservedEvidence `cbor:"e,omitempty"`
	// Private is optional response-wide opaque provider data, not per-item identity.
	// Nil omits it; traversal validates metadata but does not interpret its bytes.
	Private *OpaqueProviderData `cbor:"x,omitempty"`
}

// Validate checks persisted identity, terminal shape, response-local nonempty
// provider call ID uniqueness, and all retained children. It does not establish
// acceptance or disclosure safety.
func (v ModelResponse) Validate() error {
	for _, item := range v.Items {
		if err := item.Validate(); err != nil {
			return err
		}
	}
	if v.Evidence != nil {
		if err := v.Evidence.Validate(); err != nil {
			return err
		}
	}
	if v.Private != nil {
		if err := v.Private.Validate(); err != nil {
			return err
		}
	}
	return v.validateLocal()
}

// validateLocal checks immediate fields and response-local nonempty provider
// call ID uniqueness after bounded traversal validates children.
func (v ModelResponse) validateLocal() error {
	if v.RunID == 0 || v.RequestID == 0 {
		return errors.New("response requires positive run and request ordinals")
	}
	switch v.Terminal {
	case ResponseTerminalNormal, ResponseTerminalLimit, ResponseTerminalRefusal, ResponseTerminalError, ResponseTerminalCancelled, ResponseTerminalOther:
	default:
		return errors.New("unknown response terminal class")
	}
	if v.ProviderStopReason != nil && !utf8.ValidString(*v.ProviderStopReason) {
		return errors.New("provider stop reason must be UTF-8")
	}
	var seen map[string]struct{}
	for _, item := range v.Items {
		if item.Call == nil || item.Call.ProviderCallID == "" {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		if _, ok := seen[item.Call.ProviderCallID]; ok {
			return errors.New("duplicate response provider call ID")
		}
		seen[item.Call.ProviderCallID] = struct{}{}
	}
	return nil
}
