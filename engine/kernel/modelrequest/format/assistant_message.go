package format

import (
	"errors"

	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
)

// AssistantMessage preserves one response's interleaved items. Zero is valid
// empty content. Assignment shares storage; Clone detaches it. Nonempty provider
// call IDs must be unique within this message; multiple empty IDs are allowed.
//
//dtogen:validate validateLocal
type AssistantMessage struct {
	// Items preserves reasoning/output/refusal/call order. Nil and empty are equivalent.
	Items []AssistantItem `cbor:"i"`
}

// Validate checks children and response-local nonempty provider-ID uniqueness.
func (v AssistantMessage) Validate() error {
	for _, item := range v.Items {
		if err := item.Validate(); err != nil {
			return err
		}
	}
	return v.validateLocal()
}

// AssistantItem requires exactly one typed output, reasoning, refusal, or
// requested call, with an optional per-item private envelope. Assignment shares
// children; Clone detaches them. Refusal is explicit, not inferred.
//
//dtogen:validate validateLocal
type AssistantItem struct {
	// Output is optional ordinary output, exclusive with the other branches.
	Output *ContentBlock `cbor:"o,omitempty"`
	// Reasoning is optional reasoning content, exclusive with the other branches.
	// Construct emits it only with a matching PrivateReplay envelope; Parts keep
	// provider boundaries and empty parts verbatim.
	Reasoning *ContentBlock `cbor:"t,omitempty"`
	// Refusal is optional provider-typed refusal content, exclusive with other branches.
	Refusal *ContentBlock `cbor:"r,omitempty"`
	// Call is an optional original requested call, exclusive with content branches.
	Call *ToolCall `cbor:"c,omitempty"`
	// Private is an optional opaque envelope for this item. Nil omits it; a present
	// envelope with empty Data is distinct. Its metadata does not prove replay
	// compatibility.
	Private *sessionformat.OpaqueProviderData `cbor:"p,omitempty"`
}

// Validate checks exclusivity, the selected branch, and any private envelope.
func (v AssistantItem) Validate() error {
	if err := v.validateLocal(); err != nil {
		return err
	}
	var err error
	switch {
	case v.Output != nil:
		err = v.Output.Validate()
	case v.Reasoning != nil:
		err = v.Reasoning.Validate()
	case v.Refusal != nil:
		err = v.Refusal.Validate()
	default:
		err = v.Call.Validate()
	}
	if err != nil {
		return err
	}
	if v.Private != nil {
		return v.Private.Validate()
	}
	return nil
}

// --- Package-internal caller surface ---

// validateLocal allocates the response-local set only after bounded child checks.
func (v AssistantMessage) validateLocal() error {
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

// validateLocal checks the union after bounded child traversal.
func (v AssistantItem) validateLocal() error {
	n := 0
	if v.Output != nil {
		n++
	}
	if v.Reasoning != nil {
		n++
	}
	if v.Refusal != nil {
		n++
	}
	if v.Call != nil {
		n++
	}
	if n != 1 {
		return errors.New("assistant item requires exactly one branch")
	}
	return nil
}
