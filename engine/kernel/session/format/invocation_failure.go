package format

import (
	"errors"
	"unicode/utf8"
)

// InvocationFailureClass is a closed classification of observed invocation failure.
// Empty and unknown values are rejected.
//
// When an observed failure matches multiple categories, producers classify in
// this precedence order so multi-provider histories stay consistent:
//  1. InvocationFailureLocal: pre-wire local rejection (no remote call attempted).
//  2. Provider-reported semantic cause: InvocationFailureContextOverflow,
//     InvocationFailureQuota, InvocationFailureRateLimit,
//     InvocationFailureContentPolicy, InvocationFailureAuth,
//     InvocationFailureNotFound, InvocationFailureInvalidRequest,
//     InvocationFailureUpstream, or provider-reported InvocationFailureTimeout.
//  3. Local/transport InvocationFailureTimeout: deadline exceeded or socket timeout.
//  4. InvocationFailureTransport: wire, network, framing, EOF, decode, redirect,
//     or response-size failure.
//  5. InvocationFailureOther: fallback for unrecognized or unclassified observed failures.
//
// Historical records written before this vocabulary expanded may store
// InvocationFailureTransport or InvocationFailureOther for conditions newer
// producers classify more specifically; readers of historical records must not
// assume older transport or other records exclude those causes. Conversely,
// readers built before this expansion reject the added labels as unknown.
//
// Provisional: this 12-value vocabulary is shaped for multi-provider kernel
// adapters (#3374, #2667); revisit only if multi-provider usage proves a
// durable distinction that cannot be expressed cleanly here.
type InvocationFailureClass string

// InvocationFailure.Class values form a closed vocabulary; empty and unknown
// classes are rejected.
const (
	// InvocationFailureRateLimit encodes provider or gateway request throttling.
	InvocationFailureRateLimit InvocationFailureClass = "rate-limit"
	// InvocationFailureQuota encodes billing, credit, or quota exhaustion.
	InvocationFailureQuota InvocationFailureClass = "quota"
	// InvocationFailureUpstream encodes a provider or gateway internal fault or
	// capacity overload.
	InvocationFailureUpstream InvocationFailureClass = "upstream"
	// InvocationFailureContextOverflow encodes a prompt or input exceeding the
	// model context window.
	InvocationFailureContextOverflow InvocationFailureClass = "context-overflow"
	// InvocationFailureAuth encodes authentication, authorization, or credential
	// rejection.
	InvocationFailureAuth InvocationFailureClass = "auth"
	// InvocationFailureInvalidRequest encodes rejected request parameters or
	// payload.
	InvocationFailureInvalidRequest InvocationFailureClass = "invalid-request"
	// InvocationFailureNotFound encodes a missing model, endpoint, or resource.
	InvocationFailureNotFound InvocationFailureClass = "not-found"
	// InvocationFailureContentPolicy encodes a provider moderation or policy
	// error event with no ModelResponse.
	InvocationFailureContentPolicy InvocationFailureClass = "content-policy"
	// InvocationFailureTransport encodes an observed wire, network, framing,
	// decode, redirect, or response-size failure.
	InvocationFailureTransport InvocationFailureClass = "transport"
	// InvocationFailureTimeout encodes a request, transport, or gateway timeout.
	InvocationFailureTimeout InvocationFailureClass = "timeout"
	// InvocationFailureLocal encodes a local pre-wire validation or translation
	// failure with zero remote spend.
	InvocationFailureLocal InvocationFailureClass = "local"
	// InvocationFailureOther encodes an unclassified or other observed failure
	// fallback.
	InvocationFailureOther InvocationFailureClass = "other"
)

// InvocationFailure records an observed invocation or delivery failure without
// constructing a provider response or asserting no remote processing. Assignment
// shares nested storage; Clone detaches it. Session authoring supplies the full
// destination request separately and requires RunID and RequestID zero. Validate
// requires the fully populated persisted shape.
//
//dtogen:validate validateLocal
//dtogen:include
type InvocationFailure struct {
	// RunID is the required positive Session-relative run component; the root
	// history envelope supplies Session scope.
	RunID uint64 `cbor:"r" view:"-"`
	// RequestID is the required positive numeric request component within RunID.
	// Payload validation checks positivity, not accepted request membership.
	RequestID uint64 `cbor:"q" view:"manual"`
	// Class is required and must be an InvocationFailure closed-vocabulary value.
	Class InvocationFailureClass `cbor:"c"`
	// Explanation is optional UTF-8 owner-provided human-readable failure detail.
	// Nil omits it; non-nil empty is retained. It is distinct from Evidence.Detail.
	Explanation *string `cbor:"e,omitempty"`
	// Evidence is optional diagnostic observation. Nil omits it; codec traversal
	// validates its local UTF-8 shape, not disclosure safety or remote effects.
	Evidence *ObservedEvidence `cbor:"v,omitempty"`
}

// Validate checks persisted identity, closed class and all retained evidence.
// It does not establish acceptance, disclosure safety or remote effects.
func (v InvocationFailure) Validate() error {
	if err := v.validateLocal(); err != nil {
		return err
	}
	if v.Evidence != nil {
		if err := v.Evidence.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// validateLocal checks immediate fields after bounded traversal validates children.
func (v InvocationFailure) validateLocal() error {
	if v.RunID == 0 || v.RequestID == 0 {
		return errors.New("invocation failure requires positive run and request ordinals")
	}
	switch v.Class {
	case InvocationFailureRateLimit,
		InvocationFailureQuota,
		InvocationFailureUpstream,
		InvocationFailureContextOverflow,
		InvocationFailureAuth,
		InvocationFailureInvalidRequest,
		InvocationFailureNotFound,
		InvocationFailureContentPolicy,
		InvocationFailureTransport,
		InvocationFailureTimeout,
		InvocationFailureLocal,
		InvocationFailureOther:
	default:
		return errors.New("unknown invocation failure class")
	}
	if v.Explanation != nil && !utf8.ValidString(*v.Explanation) {
		return errors.New("failure explanation must be UTF-8")
	}
	return nil
}
