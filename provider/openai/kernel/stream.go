package kernel

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/openai/openai-go/v4/responses"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// --- Package-internal caller surface ---

// streamTranslator folds one OpenAI Responses SSE event stream into display-only
// modelexec.Progress updates and one detached canonical modelexec.Outcome.
type streamTranslator struct {
	model         string
	selectedRoute string

	done              bool
	outcome           modelexec.Outcome
	responseID        string
	reasoningParts    map[reasoningPartKey]int
	nextReasoningPart map[int]int
}

func newStreamTranslator(model, selectedRoute string) *streamTranslator {
	return &streamTranslator{
		model:         model,
		selectedRoute: selectedRoute,
	}
}

// processEvent handles one decoded Responses SSE event, emitting optional
// provisional Progress via emit and recording the canonical terminal Outcome
// when a terminal event arrives. Unknown event types are ignored.
func (t *streamTranslator) processEvent(ev responses.ResponseStreamEventUnion, emit func(modelexec.Progress)) {
	if id := observedResponseID(ev); id != "" {
		t.responseID = id
	}
	if t.done {
		return
	}

	switch ev.Type {
	case "response.output_text.delta":
		emitContentDelta(ev.OutputIndex, ev.ContentIndex, session.ResponseContentOutput, ev.Delta, emit)

	case "response.refusal.delta":
		emitContentDelta(ev.OutputIndex, ev.ContentIndex, session.ResponseContentRefusal, ev.Delta, emit)

	case "response.reasoning_summary_text.delta":
		t.emitReasoningDelta(ev.OutputIndex, false, ev.SummaryIndex, ev.Delta, emit)

	case "response.reasoning_text.delta":
		t.emitReasoningDelta(ev.OutputIndex, true, ev.ContentIndex, ev.Delta, emit)

	case "response.output_item.added":
		emitCallItemAdded(ev, emit)

	case "response.function_call_arguments.delta":
		emitCallArgsDelta(ev, emit)

	case "response.completed":
		t.handleTerminalResponse(ev.Response, false, emit)

	case "response.incomplete":
		t.handleTerminalResponse(ev.Response, true, emit)

	case "response.failed":
		t.handleFailedEvent(ev)

	case "error":
		t.handleErrorEvent(ev)
	}
}

// finish returns the terminal Outcome after the SSE stream ends cleanly (EOF).
// If no terminal event was observed, it fails closed with InvocationFailureTransport.
func (t *streamTranslator) finish() modelexec.Outcome {
	if t.done {
		return t.outcome
	}
	t.done = true
	t.outcome = modelexec.Outcome{
		Failure: newObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses stream ended without terminal event",
			t.responseID,
		),
		FailureMetadata: &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			TransportKind:     modelexec.TransportFailureUnexpectedEOF,
		},
	}
	return t.outcome
}

// --- File-private state and helpers ---

const (
	// maxWireIndex bounds untrusted provisional display coordinates from SSE events.
	maxWireIndex = 4096
	// maxReasoningPartKeys bounds per-invocation reasoning part coordinate tracking.
	maxReasoningPartKeys = 1024
)

type reasoningPartKey struct {
	outputIndex int
	isText      bool
	subIndex    int
}

func (t *streamTranslator) handleErrorEvent(ev responses.ResponseStreamEventUnion) {
	t.done = true
	fields := providerErrorFields{
		code:    ev.Code,
		message: ev.Message,
		param:   ev.Param,
	}
	if (fields.code == "" || fields.message == "" || fields.param == "") && ev.RawJSON() != "" {
		fields = fillErrorFields(fields, extractErrorEnvelope([]byte(ev.RawJSON())))
	}
	class, meta := classifyInBandProviderError(fields)
	t.outcome = modelexec.Outcome{
		Failure: newObservedFailure(
			class,
			failedStreamExplanation("openai-responses stream error", fields.code),
			t.responseID,
		),
		FailureMetadata: &meta,
	}
}

func emitCallItemAdded(ev responses.ResponseStreamEventUnion, emit func(modelexec.Progress)) {
	if ev.Item.Type != "function_call" {
		return
	}
	itemIdx, ok := validWireIndex(ev.OutputIndex)
	if !ok {
		return
	}
	if (ev.Item.CallID == "" && ev.Item.Name == "") || !utf8.ValidString(ev.Item.CallID) || !utf8.ValidString(ev.Item.Name) {
		return
	}
	emitProgress(emit, modelexec.Progress{
		CallDelta: &modelexec.RequestedCallDelta{
			ItemIndex:      itemIdx,
			ProviderCallID: strings.Clone(ev.Item.CallID),
			Name:           strings.Clone(ev.Item.Name),
		},
	})
}

func emitCallArgsDelta(ev responses.ResponseStreamEventUnion, emit func(modelexec.Progress)) {
	itemIdx, ok := validWireIndex(ev.OutputIndex)
	if !ok || ev.Delta == "" {
		return
	}
	emitProgress(emit, modelexec.Progress{
		CallDelta: &modelexec.RequestedCallDelta{
			ItemIndex: itemIdx,
			Arguments: bytes.Clone([]byte(ev.Delta)),
		},
	})
}

func (t *streamTranslator) handleFailedEvent(ev responses.ResponseStreamEventUnion) {
	t.done = true
	usage := mapUsage(ev.Response, t.model, t.selectedRoute)
	respID := ev.Response.ID
	if respID == "" {
		respID = t.responseID
	}
	fields := providerErrorFields{
		code:    string(ev.Response.Error.Code),
		errType: ev.Response.Error.Type,
		message: ev.Response.Error.Message,
		param:   ev.Response.Error.Param,
	}
	class, meta := classifyInBandProviderError(fields)
	t.outcome = modelexec.Outcome{
		Failure: newObservedFailure(
			class,
			failedStreamExplanation("openai-responses stream failed", fields.code),
			respID,
		),
		FailureMetadata: &meta,
		Usage:           usage,
	}
}

func emitContentDelta(rawOutputIdx, rawContentIdx int64, kind session.ResponseContentKind, delta string, emit func(modelexec.Progress)) {
	if delta == "" || !utf8.ValidString(delta) {
		return
	}
	itemIdx, ok := validWireIndex(rawOutputIdx)
	if !ok {
		return
	}
	partIdx, ok := validWireIndex(rawContentIdx)
	if !ok {
		return
	}
	emitProgress(emit, modelexec.Progress{
		ContentDelta: &modelexec.ContentDelta{
			ItemIndex: itemIdx,
			PartIndex: partIdx,
			Kind:      kind,
			Text:      strings.Clone(delta),
		},
	})
}

func (t *streamTranslator) emitReasoningDelta(rawOutputIdx int64, isText bool, rawSubIdx int64, delta string, emit func(modelexec.Progress)) {
	if delta == "" || !utf8.ValidString(delta) {
		return
	}
	itemIdx, ok := validWireIndex(rawOutputIdx)
	if !ok {
		return
	}
	subIdx, ok := validWireIndex(rawSubIdx)
	if !ok {
		return
	}
	key := reasoningPartKey{outputIndex: itemIdx, isText: isText, subIndex: subIdx}
	partIdx, exists := t.reasoningParts[key]
	if !exists {
		if len(t.reasoningParts) >= maxReasoningPartKeys {
			return
		}
		if t.reasoningParts == nil {
			t.reasoningParts = make(map[reasoningPartKey]int)
			t.nextReasoningPart = make(map[int]int)
		}
		partIdx = t.nextReasoningPart[itemIdx]
		t.nextReasoningPart[itemIdx] = partIdx + 1
		t.reasoningParts[key] = partIdx
	}
	emitProgress(emit, modelexec.Progress{
		ContentDelta: &modelexec.ContentDelta{
			ItemIndex: itemIdx,
			PartIndex: partIdx,
			Kind:      session.ResponseContentReasoning,
			Text:      strings.Clone(delta),
		},
	})
}

func (t *streamTranslator) handleTerminalResponse(resp responses.Response, incomplete bool, emit func(modelexec.Progress)) {
	t.done = true
	respID := resp.ID
	if respID == "" {
		respID = t.responseID
	}
	usage := mapUsage(resp, t.model, t.selectedRoute)
	modelResp, fail := buildModelResponse(resp, respID, incomplete)
	if fail != nil {
		t.outcome = modelexec.Outcome{
			Failure: fail,
			FailureMetadata: &modelexec.FailureMetadata{
				RetryDisposition: modelexec.RetryDispositionUnknown,
			},
			Usage: usage,
		}
		return
	}
	if usage != nil {
		snap := usage.Clone()
		emitProgress(emit, modelexec.Progress{UsageSnapshot: &snap})
	}
	t.outcome = modelexec.Outcome{
		Response: modelResp,
		Usage:    usage,
	}
}

func observedResponseID(ev responses.ResponseStreamEventUnion) string {
	switch ev.Type {
	case "response.created", "response.in_progress", "response.completed", "response.incomplete", "response.failed", "response.queued":
		return ev.Response.ID
	default:
		return ""
	}
}

func validWireIndex(idx int64) (int, bool) {
	if idx < 0 || idx > maxWireIndex {
		return 0, false
	}
	return int(idx), true
}

func emitProgress(emit func(modelexec.Progress), p modelexec.Progress) {
	if emit != nil {
		emit(p)
	}
}
