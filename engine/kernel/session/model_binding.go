package session

import (
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// ModelBinding retains declared logical preparation choices, not observed upstream
// identity. ReplaceModelBinding takes Session scope separately. Assignment shares
// Settings pointers; Clone detaches them. Zero is invalid.
type ModelBinding = sessionformat.ModelBinding

// ModelBindingView retains immutable accepted or proposed backing storage, including its
// record. Capture and navigation cost O(1); zero has empty fields. Settings
// borrows retained backing without cloning sibling payloads.
//
//dtogen:include
type ModelBindingView struct {
	scope sessionid.SessionID
	value *sessionformat.ModelBinding
}

// SessionID returns retained scope, or zero for zero.
func (v ModelBindingView) SessionID() sessionid.SessionID { return v.scope }

// --- Package-internal caller surface ---

// newModelBindingRecord encodes an owned replacement under explicit limits.
// Failure returns nil. Construction proves no lifecycle admission.
func newModelBindingRecord(v ModelBinding, limits codec.Limits) (*materializedRecord, error) {
	b := newValueBudget(limits)
	b.text(v.Route)
	b.text(v.API)
	b.text(v.Model)
	if v.Settings.ReasoningEffort != nil {
		b.pointer()
		b.text(*v.Settings.ReasoningEffort)
	}
	if v.Settings.MaxOutputTokens != nil {
		b.pointer()
	}
	if b.err != nil {
		return nil, b.err
	}
	payload, err := codec.Encode(v, limits)
	if err != nil {
		return nil, err
	}
	return decodeMaterialized(format.Record{Kind: sessionformat.KindModelBinding, KindVersion: sessionformat.Version, Payload: payload}, limits)
}
