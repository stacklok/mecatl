package session

import (
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// InvocationFailureClass is a closed classification of locally observed invocation
// or delivery failure. Empty and unknown values are rejected.
//
// See format.InvocationFailureClass for classification precedence across
// overlapping conditions.
type InvocationFailureClass = sessionformat.InvocationFailureClass

const (
	// InvocationFailureRateLimit identifies provider or gateway throttling.
	InvocationFailureRateLimit InvocationFailureClass = sessionformat.InvocationFailureRateLimit
	// InvocationFailureQuota identifies billing, credit, or quota exhaustion.
	InvocationFailureQuota InvocationFailureClass = sessionformat.InvocationFailureQuota
	// InvocationFailureUpstream identifies a provider or gateway internal fault or overload.
	InvocationFailureUpstream InvocationFailureClass = sessionformat.InvocationFailureUpstream
	// InvocationFailureContextOverflow identifies prompt or input exceeding the context window.
	InvocationFailureContextOverflow InvocationFailureClass = sessionformat.InvocationFailureContextOverflow
	// InvocationFailureAuth identifies authentication, authorization, or credential rejection.
	InvocationFailureAuth InvocationFailureClass = sessionformat.InvocationFailureAuth
	// InvocationFailureInvalidRequest identifies rejected request parameters or payload.
	InvocationFailureInvalidRequest InvocationFailureClass = sessionformat.InvocationFailureInvalidRequest
	// InvocationFailureNotFound identifies a missing model, endpoint, or resource.
	InvocationFailureNotFound InvocationFailureClass = sessionformat.InvocationFailureNotFound
	// InvocationFailureContentPolicy identifies a provider moderation or policy error event.
	InvocationFailureContentPolicy InvocationFailureClass = sessionformat.InvocationFailureContentPolicy
	// InvocationFailureTransport identifies an observed wire, network, framing, or decode failure.
	InvocationFailureTransport InvocationFailureClass = sessionformat.InvocationFailureTransport
	// InvocationFailureTimeout identifies an observed request, transport, or gateway timeout.
	InvocationFailureTimeout InvocationFailureClass = sessionformat.InvocationFailureTimeout
	// InvocationFailureLocal identifies a local pre-wire invocation failure.
	InvocationFailureLocal InvocationFailureClass = sessionformat.InvocationFailureLocal
	// InvocationFailureOther identifies an unclassified or other observed failure.
	InvocationFailureOther InvocationFailureClass = sessionformat.InvocationFailureOther
)

// InvocationFailure is canonical observed failure evidence, not a fabricated
// response. AddInvocationFailure supplies the destination request separately;
// incoming RunID and RequestID must be zero. Clone detaches mutable storage.
type InvocationFailure = sessionformat.InvocationFailure

// InvocationFailureView is an immutable observed outcome. Zero has zero request
// and empty class. Structured-child access is O(1); nested byte views borrow
// retained backing, and Copy detaches only their selected leaf.
//
//dtogen:include
type InvocationFailureView struct {
	scope sessionid.SessionID
	value *sessionformat.InvocationFailure
}

// RequestID returns the full accepted request reference, or zero for zero.
func (v InvocationFailureView) RequestID() ModelRequestID {
	if v.value == nil {
		return ModelRequestID{}
	}
	return requestID(v.scope, v.value.RunID, v.value.RequestID)
}

// --- Package-internal caller surface ---

// newInvocationFailureRecord owns one observed terminal invocation failure.
// Sizing precedes bounded encoding. Failure returns nil; admission resolves membership.
func newInvocationFailureRecord(v InvocationFailure, request ModelRequestID, limits codec.Limits) (*materializedRecord, error) {
	b := newValueBudget(limits)
	checkInvocationFailureSize(v, &b)
	if b.err != nil {
		return nil, b.err
	}
	v.RunID, v.RequestID = request.runID.ordinal, request.requestOrdinal
	payload, err := codec.Encode(v, limits)
	if err != nil {
		return nil, err
	}
	return decodeMaterialized(format.Record{Kind: sessionformat.KindInvocationFailure, KindVersion: sessionformat.Version, Payload: payload}, limits)
}

// --- File-private helpers ---

func checkInvocationFailureSize(v InvocationFailure, b *valueBudget) {
	b.text(string(v.Class))
	checkEvidenceSize(v.Evidence, b)
	if v.Explanation != nil {
		b.pointer()
		b.text(*v.Explanation)
	}
}
