package session

import (
	"iter"

	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// RunView is an immutable run handle pinned to its originating snapshot bounds.
// Zero has no identity or records. Copying and positional record access cost O(1).
type RunView struct {
	id      RunID
	scope   sessionid.SessionID
	records []*materializedRecord
	ended   *materializedRecord
}

// ID returns the scoped run identity, or zero for a zero handle.
func (v RunView) ID() RunID { return v.id }

// Ended returns this run's accepted terminal fact within the originating snapshot's
// bounds in O(1), without scanning trailing idle context records. The returned
// view borrows retained backing and stays pinned across later appends. It returns
// zero, false for a zero handle or a run that is still active at this snapshot's
// head.
func (v RunView) Ended() (RunEndedView, bool) {
	if v.ended == nil {
		return RunEndedView{}, false
	}
	return RunEndedView{scope: v.scope, value: &v.ended.ended}, true
}

// RecordCount includes the start, ending, and any following idle context in this
// snapshot's chronological span, until the next run starts.
func (v RunView) RecordCount() int { return len(v.records) }

// Records returns a repeatable sequence of immutable records in chronological order.
// Zero yields nothing. The sequence stays pinned to this run view's snapshot bounds.
func (v RunView) Records() iter.Seq[RecordView] {
	return func(yield func(RecordView) bool) {
		for i := 0; i < v.RecordCount(); i++ {
			if !yield(v.RecordAt(i)) {
				return
			}
		}
	}
}

// ToolCalls constructs a caller-retained join of all requested calls within the
// pinned run bounds, in response order then requested-call order. Each call's raw
// facts borrow immutable payloads; no payload is cloned. Construction takes
// expected O(records + response items + calls) time and O(calls) locator storage
// under the admitted session limits. Repeated traversal reuses these locators;
// another ToolCalls invocation rebuilds them. There is no hidden cache.
func (v RunView) ToolCalls() ToolCallsView {
	var result ToolCallsView
	for record := range v.Records() {
		switch record.Kind() {
		case sessionformat.KindModelResponse:
			response, _ := record.ModelResponse()
			for call := range response.Calls() {
				if result.byID == nil {
					result.byID = make(map[RequestedCallID]int)
				}
				result.byID[call.ID()] = len(result.calls)
				result.calls = append(result.calls, toolCallLocator{requested: call})
			}
		case sessionformat.KindToolInvocation:
			invocation, _ := record.ToolInvocation()
			i := result.byID[invocation.CallID()]
			result.calls[i].invocation = invocation
		case sessionformat.KindToolDisposition:
			disposition, _ := record.ToolDisposition()
			i := result.byID[disposition.CallID()]
			result.calls[i].disposition = disposition
		case sessionformat.KindRunEnded:
			ending, _ := record.RunEnded()
			if ending.BulkToolCloseout() {
				result.bulk = ending
			}
		}
	}
	return result
}

// RecordAt returns a fact in this run's chronological span, not an ownership
// filter: Session-scoped context can appear here and survive this run. Out-of-range
// indices panic.
func (v RunView) RecordAt(i int) RecordView { return RecordView{scope: v.scope, record: v.records[i]} }
