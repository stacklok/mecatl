package session

import (
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/views"
)

// EffectiveInput is the canonical ordered incremental contribution, not a request
// or replacement. AddEffectiveInput takes its destination separately and requires
// RunID zero. References are destination-run-relative, without origin provenance.
// Assignment shares nested storage; Clone detaches it.
type EffectiveInput = sessionformat.EffectiveInput

// EffectiveInputView retains immutable accepted or proposed backing storage, including its
// record. Capture and navigation cost O(1); zero has no run or items.
//
//dtogen:include
type EffectiveInputView struct {
	scope sessionid.SessionID
	value *sessionformat.EffectiveInput
}

// RunID returns the admitting run, or zero for zero.
func (v EffectiveInputView) RunID() RunID {
	if v.value == nil {
		return RunID{}
	}
	return RunID{sessionID: v.scope, ordinal: v.value.RunID}
}

// InputItemList is an immutable slice view over InputItemView elements.
type InputItemList = views.SliceView[sessionformat.InputItem, InputItemView]

// Inputs returns ordered immutable items, preserving duplicates; zero is empty.
// The collection and derived items retain accepted or proposed backing. Its adapter captures
// only the enclosing run identity; escaping the collection may allocate a closure.
// Construction and indexed navigation take O(1) time without copying payloads.
func (v EffectiveInputView) Inputs() InputItemList {
	if v.value == nil {
		return InputItemList{}
	}
	run := v.RunID()
	return views.BorrowSliceView(v.value.Inputs, func(item *sessionformat.InputItem) InputItemView {
		return InputItemView{run: run, value: item}
	})
}

// --- Package-internal caller surface ---

// newEffectiveInputRecord sizes before populating the local copy and encoding.
// Destination and zero authoring fields have been checked by the caller.
func newEffectiveInputRecord(v EffectiveInput, run RunID, limits codec.Limits) (*materializedRecord, error) {
	b := newValueBudget(limits)
	b.collection(len(v.Inputs))
	if b.err == nil {
		for _, in := range v.Inputs {
			checkInputItemSize(in, &b)
		}
	}
	if b.err != nil {
		return nil, b.err
	}
	v.RunID = run.ordinal
	payload, err := codec.Encode(v, limits)
	if err != nil {
		return nil, err
	}
	return decodeMaterialized(format.Record{Kind: sessionformat.KindEffectiveInput, KindVersion: sessionformat.Version, Payload: payload}, limits)
}
