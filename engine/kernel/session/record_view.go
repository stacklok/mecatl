package session

import (
	"strconv"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history/format"
	"github.com/stacklok/mecatl/engine/kernel/internal/summaryfmt"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// RecordView is an immutable accepted or proposed fact, not acceptance proof.
// Its backing remains readable for the view's lifetime regardless of batch closure.
// Zero has no kind; all typed accesses return false. Wrong-kind access is distinct
// from a valid zero-field Created DTO.
type RecordView struct {
	scope  sessionid.SessionID
	record *materializedRecord
}

// Kind returns the record kind, or empty for zero.
func (v RecordView) Kind() string {
	if v.record == nil {
		return ""
	}
	return v.record.value.Kind
}

// KindVersion returns the payload version, or zero for zero.
func (v RecordView) KindVersion() int64 {
	if v.record == nil {
		return 0
	}
	return v.record.value.KindVersion
}

// Timestamp returns the UTC record-admission time in O(1), without copying
// payloads. Zero views return the zero time, false; a present timestamp at the
// Unix epoch is distinct from absence. Negative values and backwards clock jumps
// are valid. This is diagnostic recording time, not action timing or an ordering
// guarantee.
func (v RecordView) Timestamp() (time.Time, bool) {
	if v.record == nil {
		return time.Time{}, false
	}
	return time.Unix(0, v.record.value.Timestamp).UTC(), true
}

// Commit returns the enclosing accepted commit's immutable metadata in O(1),
// without copying payloads. Zero and proposed records return zero, false. Captured
// proposed views remain absent even after their batch is accepted; fresh accepted
// views obtained through Submit or Load expose the metadata.
func (v RecordView) Commit() (CommitMetadata, bool) {
	if v.record == nil || v.record.commit == nil {
		return CommitMetadata{}, false
	}
	return *v.record.commit, true
}

// MutableClone returns a deeply detached mutable copy of the record DTO, retaining
// its timestamp but not enclosing Session scope or accepted commit metadata.
// A zero view returns a zero DTO. Mutating the result cannot change accepted
// backing or other clones.
func (v RecordView) MutableClone() format.Record {
	if v.record == nil {
		return format.Record{}
	}
	return v.record.value.Clone()
}

// Summary returns one line of bounded diagnostic text: the kind without its
// "session." prefix followed by "key=value" metadata. It is metadata-only: scoped
// IDs, closed-vocabulary reasons/classes/statuses, counts, tool names, model
// binding labels and usage counters. It never includes user, model, reasoning or
// instruction text, tool arguments or outputs, media, opaque provider data, or
// free-form explanations, diagnostics and evidence. Free-form labels are quoted
// and cut to 64 bytes and name lists to eight entries. A zero view summarizes as
// "record(unset)". The text is neither a wire nor a parseable format. RecordView
// deliberately has no String method, so fmt never renders its payloads implicitly.
func (v RecordView) Summary() string {
	if v.record == nil {
		return "record(unset)"
	}
	var w summaryfmt.Writer
	switch v.record.value.Kind {
	case sessionformat.KindCreated:
		created, _ := v.Created()
		w.Write("created")
		w.Field("session", created.SessionID().String())
	case sessionformat.KindUserInput:
		input, _ := v.UserInput()
		w.Write("user-input")
		w.Field("id", input.ID().String())
		w.Count("parts", input.Parts().Len())
	case sessionformat.KindRunStarted:
		started, _ := v.RunStarted()
		w.Write("run-started")
		w.Field("id", started.ID().String())
	case sessionformat.KindRunEnded:
		ended, _ := v.RunEnded()
		summarizeRunEnded(&w, ended)
	case sessionformat.KindModelRequest:
		request, _ := v.ModelRequest()
		summarizeModelRequest(&w, request)
	case sessionformat.KindModelResponse:
		response, _ := v.ModelResponse()
		summarizeModelResponse(&w, response)
	case sessionformat.KindToolInvocation:
		invocation, _ := v.ToolInvocation()
		w.Write("tool-invocation")
		w.Field("call", invocation.CallID().String())
		w.Label("name", invocation.Name())
		if n := invocation.Prerequisites().Len(); n > 0 {
			w.Count("prerequisites", n)
		}
	case sessionformat.KindToolDisposition:
		disposition, _ := v.ToolDisposition()
		summarizeToolDisposition(&w, disposition)
	case sessionformat.KindUsage:
		usage, _ := v.Usage()
		summarizeUsage(&w, usage)
	case sessionformat.KindInvocationFailure:
		failure, _ := v.InvocationFailure()
		w.Write("invocation-failure")
		w.Field("request", failure.RequestID().String())
		w.Field("class", string(failure.Class()))
	case sessionformat.KindUserInstructions:
		instructions, _ := v.UserInstructions()
		w.Write("user-instructions")
		w.Field("session", instructions.SessionID().String())
		w.Count("blocks", instructions.Blocks().Len())
	case sessionformat.KindRootInstructions:
		instructions, _ := v.RootInstructions()
		w.Write("root-instructions")
		w.Field("session", instructions.SessionID().String())
		w.Count("blocks", instructions.Blocks().Len())
	case sessionformat.KindToolCatalog:
		catalog, _ := v.ToolCatalog()
		w.Write("tool-catalog")
		w.Field("session", catalog.SessionID().String())
		tools := catalog.Tools()
		w.Count("tools", tools.Len())
		writeSummaryNames(&w, "names", tools.Len(), func(i int) string { return tools.At(i).Name() })
	case sessionformat.KindModelBinding:
		binding, _ := v.ModelBinding()
		w.Write("model-binding")
		w.Field("session", binding.SessionID().String())
		w.Label("route", binding.Route())
		w.Label("api-flavor", binding.APIFlavor())
		w.Label("model", binding.Model())
	case sessionformat.KindEffectiveInput:
		effective, _ := v.EffectiveInput()
		w.Write("effective-input")
		w.Field("run", effective.RunID().String())
		w.Count("inputs", effective.Inputs().Len())
	default:
		w.Write("record(unknown")
		w.Label("kind", v.record.value.Kind)
		w.Byte(')')
	}
	return w.String()
}

// Created returns the scoped creation fact only for the creation kind.
func (v RecordView) Created() (CreatedView, bool) {
	if v.Kind() != sessionformat.KindCreated {
		return CreatedView{}, false
	}
	return CreatedView{scope: v.scope, value: &v.record.created}, true
}

// UserInput returns an immutable user-submission handle only for that kind.
func (v RecordView) UserInput() (UserInputView, bool) {
	if v.Kind() != sessionformat.KindUserInput {
		return UserInputView{}, false
	}
	return UserInputView{scope: v.scope, value: &v.record.input}, true
}

// RunStarted returns the scoped start fact only for the start kind.
func (v RecordView) RunStarted() (RunStartedView, bool) {
	if v.Kind() != sessionformat.KindRunStarted {
		return RunStartedView{}, false
	}
	return RunStartedView{scope: v.scope, value: &v.record.started}, true
}

// RunEnded returns an immutable ending handle only for the ending kind.
func (v RecordView) RunEnded() (RunEndedView, bool) {
	if v.record == nil || v.record.value.Kind != sessionformat.KindRunEnded {
		return RunEndedView{}, false
	}
	return RunEndedView{scope: v.scope, value: &v.record.ended}, true
}

// ModelRequest returns an immutable invocation commitment handle for that kind.
func (v RecordView) ModelRequest() (ModelRequestView, bool) {
	if v.record == nil || v.record.value.Kind != sessionformat.KindModelRequest {
		return ModelRequestView{}, false
	}
	return ModelRequestView{scope: v.scope, value: &v.record.request}, true
}

// ModelResponse returns an immutable complete-response handle for that kind.
func (v RecordView) ModelResponse() (ModelResponseView, bool) {
	if v.record == nil || v.record.value.Kind != sessionformat.KindModelResponse {
		return ModelResponseView{}, false
	}
	return ModelResponseView{scope: v.scope, value: &v.record.response}, true
}

// ToolInvocation returns an immutable scoped intent handle only for that kind.
func (v RecordView) ToolInvocation() (ToolInvocationView, bool) {
	if v.Kind() != sessionformat.KindToolInvocation {
		return ToolInvocationView{}, false
	}
	return ToolInvocationView{scope: v.scope, value: &v.record.toolInvocation}, true
}

// ToolDisposition returns an immutable scoped outcome handle only for that kind.
func (v RecordView) ToolDisposition() (ToolDispositionView, bool) {
	if v.Kind() != sessionformat.KindToolDisposition {
		return ToolDispositionView{}, false
	}
	return ToolDispositionView{scope: v.scope, value: &v.record.toolDisposition}, true
}

// Usage returns a scoped immutable accounting record only for the usage kind.
// A replacement has no Definition; this accessor performs no historical join.
func (v RecordView) Usage() (UsageView, bool) {
	if v.Kind() != sessionformat.KindUsage {
		return UsageView{}, false
	}
	return UsageView{scope: v.scope, value: &v.record.usage}, true
}

// InvocationFailure returns an immutable observed-failure handle for that kind.
func (v RecordView) InvocationFailure() (InvocationFailureView, bool) {
	if v.record == nil || v.record.value.Kind != sessionformat.KindInvocationFailure {
		return InvocationFailureView{}, false
	}
	return InvocationFailureView{scope: v.scope, value: &v.record.failure}, true
}

// UserInstructions returns a prepared user-guidance replacement handle only for
// the user-instructions kind.
func (v RecordView) UserInstructions() (UserInstructionsView, bool) {
	if v.Kind() != sessionformat.KindUserInstructions {
		return UserInstructionsView{}, false
	}
	return UserInstructionsView{scope: v.scope, value: &v.record.userInstructions}, true
}

// RootInstructions returns a harness root-contract replacement handle only for
// the root-instructions kind.
func (v RecordView) RootInstructions() (RootInstructionsView, bool) {
	if v.Kind() != sessionformat.KindRootInstructions {
		return RootInstructionsView{}, false
	}
	return RootInstructionsView{scope: v.scope, value: &v.record.rootInstructions}, true
}

// ToolCatalog returns a replacement handle only for the catalog kind.
func (v RecordView) ToolCatalog() (ToolCatalogView, bool) {
	if v.Kind() != sessionformat.KindToolCatalog {
		return ToolCatalogView{}, false
	}
	return ToolCatalogView{scope: v.scope, value: &v.record.catalog}, true
}

// ModelBinding returns a replacement handle only for the binding kind.
func (v RecordView) ModelBinding() (ModelBindingView, bool) {
	if v.Kind() != sessionformat.KindModelBinding {
		return ModelBindingView{}, false
	}
	return ModelBindingView{scope: v.scope, value: &v.record.binding}, true
}

// EffectiveInput returns an incremental-input handle only for that kind.
func (v RecordView) EffectiveInput() (EffectiveInputView, bool) {
	if v.Kind() != sessionformat.KindEffectiveInput {
		return EffectiveInputView{}, false
	}
	return EffectiveInputView{scope: v.scope, value: &v.record.effective}, true
}

// --- Package-internal caller surface ---

const maxSummaryListed = 8

// --- File-private helpers ---

// writeSummaryNames appends " key=[\"a\" \"b\" +N]" for n names produced by at,
// listing at most maxSummaryListed entries.
func writeSummaryNames(w *summaryfmt.Writer, key string, n int, at func(int) string) {
	w.Byte(' ')
	w.Write(key)
	w.Write("=[")
	for i := 0; i < n && i < maxSummaryListed; i++ {
		if i > 0 {
			w.Byte(' ')
		}
		w.Quoted(at(i))
	}
	if n > maxSummaryListed {
		w.Write(" +")
		w.Write(strconv.Itoa(n - maxSummaryListed))
	}
	w.Byte(']')
}

func summarizeRunEnded(w *summaryfmt.Writer, ended RunEndedView) {
	w.Write("run-ended")
	w.Field("run", ended.RunID().String())
	w.Field("reason", string(ended.Reason()))
	if ended.BulkToolCloseout() {
		w.Field("bulk-tool-closeout", "true")
	}
	if capture, ok := ended.Capture(); ok {
		w.Field("capture-request", capture.RequestID().String())
	}
}

func summarizeModelRequest(w *summaryfmt.Writer, request ModelRequestView) {
	w.Write("model-request")
	w.Field("id", request.ID().String())
	if retry, ok := request.RetryOf(); ok {
		w.Field("retry-of", retry.String())
	}
}

func summarizeUsage(w *summaryfmt.Writer, usage UsageView) {
	w.Write("usage")
	w.Field("id", usage.ID().String())
	if def, ok := usage.Definition(); ok {
		w.Label("purpose", def.Purpose())
		if request, ok := def.RequestID(); ok {
			if run, ok := def.RunID(); ok && !run.Equal(request.RunID()) {
				w.Field("run", run.String())
			}
			w.Field("request", request.String())
		} else if run, ok := def.RunID(); ok {
			w.Field("run", run.String())
		}
	}
	w.Byte(' ')
	w.Write(usage.Report().Summary())
}

// summarizeModelResponse writes response metadata: terminal class, quoted
// provider stop reason, non-zero part/call counts and requested tool names.
// Content text, call arguments, evidence and opaque provider data are never read.
func summarizeModelResponse(w *summaryfmt.Writer, response ModelResponseView) {
	w.Write("model-response")
	w.Field("request", response.RequestID().String())
	w.Field("terminal", string(response.Terminal()))
	if reason, ok := response.ProviderStopReason(); ok {
		w.Label("stop-reason", reason)
	}
	items := response.Items()
	parts := 0
	for _, item := range items.All() {
		if content, ok := item.Content(); ok {
			parts += content.Parts().Len()
		}
	}
	calls := response.CallCount()
	if parts == 0 && calls == 0 {
		w.Count("items", 0)
		return
	}
	if parts > 0 {
		w.Count("parts", parts)
	}
	if calls > 0 {
		w.Count("calls", calls)
		writeSummaryNames(w, "tools", calls, func(i int) string { return response.CallAt(i).Name() })
	}
}

// summarizeToolDisposition writes the outcome branch with its closed-vocabulary
// status or reason and output part count. Output parts and the free-form
// diagnostic are never read.
func summarizeToolDisposition(w *summaryfmt.Writer, disposition ToolDispositionView) {
	w.Write("tool-disposition")
	w.Field("call", disposition.CallID().String())
	switch {
	case disposition.value.Returned != nil:
		returned, _ := disposition.Returned()
		w.Field("outcome", "returned")
		w.Field("status", string(returned.Status()))
		w.Field("capture", string(returned.Output().Capture()))
		w.Count("parts", returned.Output().Parts().Len())
	case disposition.value.NotInvoked != nil:
		notInvoked, _ := disposition.NotInvoked()
		w.Field("outcome", "not-invoked")
		w.Field("reason", string(notInvoked.Reason()))
	case disposition.value.Indeterminate != nil:
		indeterminate, _ := disposition.Indeterminate()
		w.Field("outcome", "indeterminate")
		w.Field("reason", string(indeterminate.Reason()))
		w.Field("capture", string(indeterminate.Output().Capture()))
		w.Count("parts", indeterminate.Output().Parts().Len())
	}
}
