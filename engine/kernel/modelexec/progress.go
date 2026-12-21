package modelexec

import (
	"bytes"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Progress is one provisional, display-only update streamed by an Invoker
// while Invoke is active. It is a union: exactly one branch must be non-nil;
// zero and multi-branch values are invalid and dropped. Progress is never
// persisted and never alters the canonical Outcome; consumers must reconcile
// to the committed ModelResponse and usage once the outcome commit resolves.
//
// Status updates may arrive before response emission (retry backoff, retry
// attempts, circuit-breaker waits) or mid-stream (such as WaitingUpstream on a
// silent stall), while retries themselves remain pre-emission because
// provisional response items are append-only with no attempt-reset primitive.
// Receiving any ContentDelta, CallDelta, or explicit InvocationStatusCleared
// clears any active trouble status; UsageSnapshot does not.
//
// Provisional: the branch set and coordinate model are settled for #3262 and
// #3289 but still need provider and resilience-wrapper usage experience;
// revisit when real streaming adapters, resilience wrappers, or
// partial-response capture (#2664) land.
type Progress struct {
	// ContentDelta appends text to one provisional content part.
	ContentDelta *ContentDelta
	// CallDelta appends to one provisional requested call.
	CallDelta *RequestedCallDelta
	// UsageSnapshot is the complete latest-replacement provisional usage
	// observed so far for this single invocation (not the whole session). Each
	// snapshot replaces the previous one (never summed) and is superseded by
	// the Outcome's Usage. It must be active.
	UsageSnapshot *session.UsageReport
	// Status reports transient retry, circuit-breaker, or slow-upstream trouble
	// status, or explicitly clears it via InvocationStatusCleared. Each update
	// replaces any earlier status (never accumulated) and is never persisted.
	Status *InvocationStatus
}

// Clone returns a deep copy of p that shares no mutable backing with it. The
// zero Progress clones to itself.
func (p Progress) Clone() Progress {
	if p.ContentDelta != nil {
		c := *p.ContentDelta
		p.ContentDelta = &c
	}
	if p.CallDelta != nil {
		c := *p.CallDelta
		c.Arguments = bytes.Clone(c.Arguments)
		p.CallDelta = &c
	}
	if p.UsageSnapshot != nil {
		c := p.UsageSnapshot.Clone()
		p.UsageSnapshot = &c
	}
	if p.Status != nil {
		c := p.Status.Clone()
		p.Status = &c
	}
	return p
}

// Summary returns one line of bounded diagnostic text naming p's branch and its
// metadata only: item/part indices, response content kind, byte counts, quoted
// provider call ID and tool name (each cut to 64 bytes), a usage report summary
// (see session.SummarizeUsageReport), or a status's structured fields (phase,
// attempt, max, class, HTTP status, transport kind and next-attempt time). It
// never includes ContentDelta.Text, RequestedCallDelta.Arguments, or
// InvocationStatus.Summary (Invoker-supplied display text, so not trusted as
// metadata; use InvocationStatus.DefaultSummary for classified-field prose).
// Zero p summarizes as "progress(unset)" and a multi-branch p as
// "progress(invalid ...)". The text is diagnostic-only, neither a wire nor a
// parseable format. Progress deliberately has no String method, so fmt never
// renders its payloads implicitly.
func (p Progress) Summary() string {
	branches := p.branchCount()
	var b strings.Builder
	switch {
	case branches == 0:
		return "progress(unset)"
	case branches > 1:
		return "progress(invalid branches=" + strconv.Itoa(branches) + ")"
	case p.ContentDelta != nil:
		d := p.ContentDelta
		b.WriteString("content-delta item=" + strconv.Itoa(d.ItemIndex) + " part=" + strconv.Itoa(d.PartIndex))
		kind := string(d.Kind)
		switch d.Kind {
		case session.ResponseContentOutput, session.ResponseContentReasoning, session.ResponseContentRefusal:
		default:
			kind = summaryLabel(kind)
		}
		b.WriteString(" kind=" + kind)
		b.WriteString(" bytes=" + strconv.Itoa(len(d.Text)))
	case p.CallDelta != nil:
		d := p.CallDelta
		b.WriteString("call-delta item=" + strconv.Itoa(d.ItemIndex))
		if d.ProviderCallID != "" {
			b.WriteString(" provider-call-id=" + summaryLabel(d.ProviderCallID))
		}
		if d.Name != "" {
			b.WriteString(" name=" + summaryLabel(d.Name))
		}
		b.WriteString(" arg-bytes=" + strconv.Itoa(len(d.Arguments)))
	case p.UsageSnapshot != nil:
		b.WriteString("usage-snapshot " + session.SummarizeUsageReport(*p.UsageSnapshot))
	default:
		s := p.Status
		b.WriteString("status phase=" + s.Phase.String())
		if s.Attempt != 0 {
			b.WriteString(" attempt=" + strconv.Itoa(s.Attempt))
		}
		if s.MaxAttempts != 0 {
			b.WriteString(" max-attempts=" + strconv.Itoa(s.MaxAttempts))
		}
		if s.FailureClass != "" {
			class := string(s.FailureClass)
			if !s.FailureClass.Valid() {
				class = summaryLabel(class)
			}
			b.WriteString(" class=" + class)
		}
		if s.HTTPStatus != 0 {
			b.WriteString(" http=" + strconv.Itoa(s.HTTPStatus))
		}
		if s.TransportKind != TransportFailureNone {
			b.WriteString(" transport=" + s.TransportKind.String())
		}
		if !s.NextAttemptAt.IsZero() {
			b.WriteString(" next=" + s.NextAttemptAt.UTC().Format(time.RFC3339Nano))
		}
	}
	return b.String()
}

// ContentDelta is an incremental text fragment of provisional response
// content.
type ContentDelta struct {
	// ItemIndex is a non-negative provisional display coordinate of the
	// content item. It need not match the committed ModelResponse.Items index.
	ItemIndex int
	// PartIndex is a non-negative provisional display coordinate of the text
	// part within the item.
	PartIndex int
	// Kind is session.ResponseContentOutput, ResponseContentReasoning, or
	// ResponseContentRefusal.
	Kind session.ResponseContentKind
	// Text is valid UTF-8 to append to the part. Empty is allowed.
	Text string
}

// RequestedCallDelta is an incremental fragment of a provisional requested
// call, keyed solely by ItemIndex (a call is one response item).
//
// It is strictly display-only: it grants no tool-execution authority,
// establishes no session.RequestedCallID, and need not match the committed
// response. Only the accepted outcome commit yields requested calls.
type RequestedCallDelta struct {
	// ItemIndex is a non-negative provisional display coordinate of the call
	// item. It need not match the committed ModelResponse.Items index.
	ItemIndex int
	// ProviderCallID sets or updates the provider's call identifier when
	// non-empty (valid UTF-8). Empty leaves any earlier value unchanged.
	ProviderCallID string
	// Name sets or updates the tool name when non-empty (valid UTF-8). Empty
	// leaves any earlier value unchanged.
	Name string
	// Arguments are raw argument bytes to append; their schema is uninterpreted.
	Arguments []byte
}

// Observer receives an Interaction's synchronous notifications. The zero
// Observer observes nothing. Callbacks must not call back into the same
// Interaction.
type Observer struct {
	// OnStage is optional. It is called on the Execute or RetryCommit goroutine
	// whenever the Interaction enters StageRequestCommit, StageAdmission,
	// StageInvoke, StageOutcomeCommit, StageCaptureFailed, or StageCompleted,
	// including when RetryCommit re-enters a commit stage before resubmitting.
	OnStage func(Stage)
	// OnProgress is optional. It is called on the goroutine that called emit,
	// possibly an Invoker-owned one, with a validated Progress it owns. Calls
	// are serialized, and none runs after Invoke returns. It must not block.
	OnProgress func(Progress)
}

// branchCount returns how many union branches of p are set.
func (p Progress) branchCount() int {
	n := 0
	for _, set := range []bool{p.ContentDelta != nil, p.CallDelta != nil, p.UsageSnapshot != nil, p.Status != nil} {
		if set {
			n++
		}
	}
	return n
}

// validateAndDetachProgress checks one Progress update against limits and
// returns a detached copy, or false if the update must be dropped. Bounds
// apply per update; cumulative assembly budgets belong to the consumer.
// Non-zero Status.NextAttemptAt values are normalized to UTC with any
// monotonic clock reading stripped.
func validateAndDetachProgress(p Progress, limits codec.Limits) (Progress, bool) {
	if p.branchCount() != 1 {
		return Progress{}, false
	}
	var ok bool
	switch {
	case p.ContentDelta != nil:
		ok = validContentDelta(*p.ContentDelta, limits)
	case p.CallDelta != nil:
		ok = validCallDelta(*p.CallDelta, limits)
	case p.UsageSnapshot != nil:
		ok = p.UsageSnapshot.State == session.UsageReportActive && codec.Check(*p.UsageSnapshot, limits) == nil
	default:
		ok = validInvocationStatus(*p.Status, limits)
	}
	if !ok {
		return Progress{}, false
	}
	out := p.Clone()
	if out.Status != nil && !out.Status.NextAttemptAt.IsZero() {
		out.Status.NextAttemptAt = out.Status.NextAttemptAt.UTC().Round(0)
	}
	return out, true
}

// validContentDelta validates one ContentDelta against per-update bounds.
func validContentDelta(d ContentDelta, limits codec.Limits) bool {
	switch d.Kind {
	case session.ResponseContentOutput, session.ResponseContentReasoning, session.ResponseContentRefusal:
	default:
		return false
	}
	return d.ItemIndex >= 0 && d.PartIndex >= 0 &&
		len(d.Text) <= limits.MaxStringBytes && len(d.Text) <= limits.MaxBytes &&
		utf8.ValidString(d.Text)
}

// validCallDelta validates one RequestedCallDelta against per-update bounds.
func validCallDelta(d RequestedCallDelta, limits codec.Limits) bool {
	if d.ItemIndex < 0 || len(d.ProviderCallID) > limits.MaxStringBytes || len(d.Name) > limits.MaxStringBytes || len(d.Arguments) > limits.MaxByteStringBytes {
		return false
	}
	// Overflow-safe aggregate bound: each subtraction stays non-negative.
	if len(d.ProviderCallID) > limits.MaxBytes || len(d.Name) > limits.MaxBytes-len(d.ProviderCallID) || len(d.Arguments) > limits.MaxBytes-len(d.ProviderCallID)-len(d.Name) {
		return false
	}
	return utf8.ValidString(d.ProviderCallID) && utf8.ValidString(d.Name)
}

// maxSummaryLabelBytes bounds each free-form label in a Progress summary.
const maxSummaryLabelBytes = 64

// summaryLabel quotes s with strconv.Quote, which escapes newlines and every
// other non-printable rune, after cutting it to maxSummaryLabelBytes on a rune
// boundary. A cut label gains a trailing "..." outside its quotes.
func summaryLabel(s string) string {
	cut := len(s) > maxSummaryLabelBytes
	if cut {
		n := maxSummaryLabelBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	q := strconv.Quote(s)
	if cut {
		q += "..."
	}
	return q
}
