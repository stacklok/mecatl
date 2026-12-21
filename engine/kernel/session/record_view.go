package session

import (
	"time"

	"github.com/stacklok/mecatl/engine/kernel/history/format"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// RecordView is an immutable accepted or proposed fact, not acceptance proof.
// Its backing remains readable for the view's lifetime regardless of batch closure.
// Zero has no kind; all typed accesses
// return false. Wrong-kind access is distinct from a valid zero-field Created DTO.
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
	var w summaryWriter
	switch v.record.value.Kind {
	case sessionformat.KindCreated:
		created, _ := v.Created()
		w.write("created")
		w.field("session", created.SessionID().String())
	case sessionformat.KindUserInput:
		input, _ := v.UserInput()
		w.write("user-input")
		w.field("id", input.ID().String())
		w.count("parts", input.Parts().Len())
	case sessionformat.KindRunStarted:
		started, _ := v.RunStarted()
		w.write("run-started")
		w.field("id", started.ID().String())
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
		w.write("tool-invocation")
		w.field("call", invocation.CallID().String())
		w.label("name", invocation.Name())
		w.count("prerequisites", invocation.Prerequisites().Len())
	case sessionformat.KindToolDisposition:
		disposition, _ := v.ToolDisposition()
		summarizeToolDisposition(&w, disposition)
	case sessionformat.KindUsage:
		usage, _ := v.Usage()
		summarizeUsage(&w, usage)
	case sessionformat.KindInvocationFailure:
		failure, _ := v.InvocationFailure()
		w.write("invocation-failure")
		w.field("request", failure.RequestID().String())
		w.field("class", string(failure.Class()))
	case sessionformat.KindUserInstructions:
		instructions, _ := v.UserInstructions()
		w.write("user-instructions")
		w.field("session", instructions.SessionID().String())
		w.count("blocks", instructions.Blocks().Len())
	case sessionformat.KindRootInstructions:
		instructions, _ := v.RootInstructions()
		w.write("root-instructions")
		w.field("session", instructions.SessionID().String())
		w.count("blocks", instructions.Blocks().Len())
	case sessionformat.KindToolCatalog:
		catalog, _ := v.ToolCatalog()
		w.write("tool-catalog")
		w.field("session", catalog.SessionID().String())
		tools := catalog.Tools()
		w.count("tools", tools.Len())
		w.names("names", tools.Len(), func(i int) string { return tools.At(i).Name() })
	case sessionformat.KindModelBinding:
		binding, _ := v.ModelBinding()
		w.write("model-binding")
		w.field("session", binding.SessionID().String())
		w.label("route", binding.Route())
		w.label("api", binding.API())
		w.label("model", binding.Model())
	case sessionformat.KindEffectiveInput:
		effective, _ := v.EffectiveInput()
		w.write("effective-input")
		w.field("run", effective.RunID().String())
		w.count("inputs", effective.Inputs().Len())
	default:
		w.write("record(unknown")
		w.label("kind", v.record.value.Kind)
		w.writeByte(')')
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

func summarizeRunEnded(w *summaryWriter, ended RunEndedView) {
	w.write("run-ended")
	w.field("run", ended.RunID().String())
	w.field("reason", string(ended.Reason()))
	if ended.BulkToolCloseout() {
		w.field("bulk-tool-closeout", "true")
	}
	if capture, ok := ended.Capture(); ok {
		w.field("capture-request", capture.RequestID().String())
	}
}

func summarizeModelRequest(w *summaryWriter, request ModelRequestView) {
	w.write("model-request")
	w.field("id", request.ID().String())
	if retry, ok := request.RetryOf(); ok {
		w.field("retry-of", retry.String())
	}
}

func summarizeUsage(w *summaryWriter, usage UsageView) {
	w.write("usage")
	w.field("id", usage.ID().String())
	if def, ok := usage.Definition(); ok {
		w.label("purpose", def.Purpose())
		if run, ok := def.RunID(); ok {
			w.field("run", run.String())
		}
		if request, ok := def.RequestID(); ok {
			w.field("request", request.String())
		}
	}
	w.writeByte(' ')
	w.write(usage.Report().Summary())
}

// summarizeModelResponse writes response metadata: terminal class, quoted
// provider stop reason, item/part/call counts and requested tool names. Content
// text, call arguments, evidence and opaque provider data are never read.
func summarizeModelResponse(w *summaryWriter, response ModelResponseView) {
	w.write("model-response")
	w.field("request", response.RequestID().String())
	w.field("terminal", string(response.Terminal()))
	if reason, ok := response.ProviderStopReason(); ok {
		w.label("stop-reason", reason)
	}
	items := response.Items()
	parts := 0
	for _, item := range items.All() {
		if content, ok := item.Content(); ok {
			parts += content.Parts().Len()
		}
	}
	w.count("items", items.Len())
	w.count("parts", parts)
	calls := response.CallCount()
	w.count("calls", calls)
	if calls > 0 {
		w.names("tools", calls, func(i int) string { return response.CallAt(i).Name() })
	}
}

// summarizeToolDisposition writes the outcome branch with its closed-vocabulary
// status or reason and output part count. Output parts and the free-form
// diagnostic are never read.
func summarizeToolDisposition(w *summaryWriter, disposition ToolDispositionView) {
	w.write("tool-disposition")
	w.field("call", disposition.CallID().String())
	switch {
	case disposition.value.Returned != nil:
		returned, _ := disposition.Returned()
		w.field("outcome", "returned")
		w.field("status", string(returned.Status()))
		w.field("capture", string(returned.Output().Capture()))
		w.count("parts", returned.Output().Parts().Len())
	case disposition.value.NotInvoked != nil:
		notInvoked, _ := disposition.NotInvoked()
		w.field("outcome", "not-invoked")
		w.field("reason", string(notInvoked.Reason()))
	case disposition.value.Indeterminate != nil:
		indeterminate, _ := disposition.Indeterminate()
		w.field("outcome", "indeterminate")
		w.field("reason", string(indeterminate.Reason()))
		w.field("capture", string(indeterminate.Output().Capture()))
		w.count("parts", indeterminate.Output().Parts().Len())
	}
}
