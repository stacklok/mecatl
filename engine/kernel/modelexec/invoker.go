package modelexec

import (
	"context"

	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Invoker executes one logical invocation of an immutable model request,
// optionally streaming provisional Progress before its canonical terminal
// result. A resilience decorator wrapping an Invoker may make several
// provider attempts within that one logical invocation, but only before any
// ContentDelta or CallDelta is emitted; its Outcome is the final attempt's,
// and the Interaction still calls Invoke at most once.
//
// Provisional: when Invoke returns err != nil, any Outcome and all streamed
// Progress are discarded and no ModelResponse is persisted, including after a
// transport or provider abort that streamed partial output. Revisit when
// partial-response capture on abort (#2664) is designed.
type Invoker interface {
	// Invoke executes req as one logical invocation and returns either a canonical Outcome
	// (with err == nil, carrying exactly one of Response or Failure) or an
	// unobserved abort/cancellation error (with zero Outcome; if err != nil,
	// any returned Outcome is ignored). Implementations must not mutate req,
	// must detach returned Response/Failure/Usage backing from reusable buffers,
	// and must not fabricate InvocationFailure solely from ctx cancellation or
	// lease loss.
	//
	// ctx is the gate Admission context, ended on operation cancellation, gate
	// Shutdown, or lease loss. Pass ctx to provider/HTTP calls (ctx.Err()
	// carries the standard context error) and inspect context.Cause(ctx) with
	// errors.Is when teardown differs by domain reason (for example user
	// cancellation vs. host shutdown or lease loss). ctx also carries the
	// invocation's ModelRequestID, readable through RequestIDFromContext as a
	// non-authoritative correlation hint. ctx must be propagated unchanged to
	// every attempt.
	//
	// Usage in Progress.UsageSnapshot and Outcome.Usage is attributed by the
	// Interaction to the request's selected ModelBinding.Route: the Interaction
	// fills each bucket whose SelectedRoute is nil with that route, on detached
	// copies, and keeps explicit non-nil labels verbatim. Adapters should leave
	// SelectedRoute nil unless attributing a different route explicitly. A
	// snapshot over Limits after defaulting is dropped; an over-limit
	// Outcome.Usage is lost as Result.UsageErr reports.
	//
	// emit is never nil when called by an Interaction. It reports display-only
	// Progress and returns after the update was delivered or dropped; it
	// copies what it keeps, so the Invoker may reuse the update's backing once
	// emit returns. Calls should be sequential; concurrent calls are safe but
	// their relative order is unspecified. Invalid or over-limit updates and
	// calls after Invoke returns are silently dropped and never fail the
	// invocation. WaitingRetry, Retrying, and WaitingBreaker statuses emitted
	// after an accepted ContentDelta or CallDelta are also dropped (see
	// InvocationStatus). Progress never substitutes for the Outcome.
	Invoke(ctx context.Context, req modelrequest.Request, emit func(Progress)) (Outcome, error)
}

// Outcome carries one canonical terminal model observation (exactly one of
// Response or Failure non-nil) plus optional best-effort Usage and optional
// transient FailureMetadata.
//
// FailureMetadata is valid only when Failure != nil (and Response == nil). When
// non-nil, FailureMetadata.Validate() is enforced strictly at capture: an
// invalid FailureMetadata or one paired with Response fails closed with
// ErrCaptureFailed and appends no durable outcome. Leaving FailureMetadata nil
// on a Failure outcome is valid: Result.FailureMetadata remains nil, and
// consumers should treat nil as conservative defaults (RetryDispositionUnknown,
// ProviderUnhealthy false).
//
// Payload RunID and RequestID fields must be zero; the Interaction supplies the
// request identity. The Interaction reads the pointed-to values only while
// authoring the outcome commit, during which the Session copies durable payloads
// into owned canonical bytes and the Interaction clones FailureMetadata, so
// later mutation by the Invoker cannot alter history or Result.
type Outcome struct {
	// Response is a complete model response, or nil.
	Response *session.ModelResponse
	// Failure is a normalized observed invocation failure, or nil.
	Failure *session.InvocationFailure
	// FailureMetadata carries optional transient retry, circuit-breaker, and
	// transport diagnostic signals for Failure. It is never persisted to Session
	// history and must be nil when Response != nil.
	FailureMetadata *FailureMetadata
	// Usage is an optional active usage report correlated to the request. Nil
	// records no usage. A non-active (withdrawn or unset) report is never
	// committed; Result.UsageErr reports codec.ErrInvalidData. Nil bucket
	// SelectedRoute values default to the request's route (see Invoker.Invoke).
	// See NewActiveUsageReport.
	Usage *session.UsageReport
}

// NewActiveUsageReport returns an active usage report over buckets, for
// Outcome.Usage. It is valid with zero buckets, which records present-empty
// unknown usage. The report shares the buckets backing array, as
// session.UsageReport assignment does: the caller must not mutate buckets
// after handing the report off, or must pass a clone if it reuses them.
func NewActiveUsageReport(buckets ...session.UsageBucket) *session.UsageReport {
	return &session.UsageReport{State: session.UsageReportActive, Buckets: buckets}
}
