package kernel

import (
	"strings"
	"unicode/utf8"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/respjson"

	"github.com/stacklok/mecatl/engine/adapter/kernel/providerhttp"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// --- Package-internal caller surface ---

// streamTranslator folds one Anthropic Messages SSE event stream into
// display-only modelexec.Progress updates and one detached canonical
// modelexec.Outcome. It is call-local and not safe for concurrent use.
type streamTranslator struct {
	model string

	// done is set by message_stop; abortFail is set when the stream violates a
	// bound or the protocol. Either ends event processing.
	done      bool
	abortFail *session.InvocationFailure
	abortMeta *modelexec.FailureMetadata

	messageID  string
	stopReason string
	usage      usageState
	transforms inputTransformations

	blocks  []*wireBlock // arrival order; at most maxWireIndex entries
	byIndex map[int64]*wireBlock
	callIDs map[string]struct{}
}

// blockKind discriminates the content block types this adapter retains.
type blockKind int

const (
	blockIgnored blockKind = iota
	blockText
	blockThinking
	blockRedactedThinking
	blockToolUse
)

// wireBlock accumulates one content block. content holds the text, thinking
// text, redacted data, or tool-call arguments; signature only the thinking
// signature, which is never emitted as Progress.
type wireBlock struct {
	index     int
	kind      blockKind
	closed    bool
	content   []byte
	signature []byte
	callID    string
	name      string
}

func newStreamTranslator(model string) *streamTranslator {
	return &streamTranslator{model: model}
}

// processEvent handles one decoded SSE event, emitting optional provisional
// Progress via emit (which may be nil). Events after message_stop or an abort,
// and unknown event types, are ignored.
func (t *streamTranslator) processEvent(ev sdk.MessageStreamEventUnion, emit func(modelexec.Progress)) {
	if t.done || t.abortFail != nil {
		return
	}
	switch ev.Type {
	case "message_start":
		t.handleMessageStart(ev.AsMessageStart(), emit)
	case "content_block_start":
		t.handleBlockStart(ev, emit)
	case "content_block_delta":
		t.handleBlockDelta(ev, emit)
	case "content_block_stop":
		if b := t.startedBlock(ev); b != nil {
			b.closed = true
		}
	case "message_delta":
		t.handleMessageDelta(ev.AsMessageDelta(), emit)
	case "message_stop":
		t.done = true
	}
}

// usageReport returns the usage observed so far, or nil when no counter is known.
func (t *streamTranslator) usageReport() *session.UsageReport {
	return t.usage.report(t.model)
}

// finish builds the terminal Outcome after message_stop.
func (t *streamTranslator) finish() modelexec.Outcome {
	usage := t.usageReport()
	resp, fail := buildModelResponse(t.blocks, t.stopReason, t.messageID, t.transforms)
	if fail != nil {
		return modelexec.Outcome{
			Failure:         fail,
			FailureMetadata: &modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown},
			Usage:           usage,
		}
	}
	return modelexec.Outcome{Response: resp, Usage: usage}
}

// --- File-private state and helpers ---

const (
	// maxWireIndex bounds content block indices, and so the block count.
	maxWireIndex = 4096
	// maxBlockBufBytes bounds each accumulated per-block buffer.
	maxBlockBufBytes = 8 << 20
)

func (t *streamTranslator) handleMessageStart(e sdk.MessageStartEvent, emit func(modelexec.Progress)) {
	t.messageID = strings.Clone(e.Message.ID)
	t.usage.applyStart(e.Message.Usage)
	t.observeTransforms(e.Message.JSON.ExtraFields)
	t.emitUsage(emit)
}

func (t *streamTranslator) handleMessageDelta(e sdk.MessageDeltaEvent, emit func(modelexec.Progress)) {
	if e.Delta.JSON.StopReason.Valid() {
		t.stopReason = strings.Clone(string(e.Delta.StopReason))
	}
	t.usage.applyDelta(e.Usage)
	// A later value replaces message_start's (for example after server-side
	// model fallback); null or malformed values keep the earlier one.
	t.observeTransforms(e.JSON.ExtraFields)
	t.emitUsage(emit)
}

func (t *streamTranslator) observeTransforms(extra map[string]respjson.Field) {
	if f, ok := extra["input_transformations"]; ok {
		if x, ok := parseInputTransformations(f.Raw()); ok {
			t.transforms = x
		}
	}
}

func (t *streamTranslator) handleBlockStart(ev sdk.MessageStreamEventUnion, emit func(modelexec.Progress)) {
	idx, ok := t.wireIndex(ev)
	if !ok {
		return
	}
	if _, dup := t.byIndex[idx]; dup {
		t.abortProtocol()
		return
	}
	cb := ev.ContentBlock
	b := &wireBlock{index: int(idx)}
	switch cb.Type {
	case "text":
		b.kind = blockText
		if !t.appendCapped(&b.content, cb.Text) {
			return
		}
		emitContent(emit, b.index, session.ResponseContentOutput, cb.Text)
	case "thinking":
		b.kind = blockThinking
		if !t.appendCapped(&b.content, cb.Thinking) || !t.appendCapped(&b.signature, cb.Signature) {
			return
		}
		emitContent(emit, b.index, session.ResponseContentReasoning, cb.Thinking)
	case "redacted_thinking":
		b.kind = blockRedactedThinking
		if !t.appendCapped(&b.content, cb.Data) {
			return
		}
	case "tool_use":
		// content_block_start carries an empty input placeholder; the
		// arguments arrive only through input_json_delta.
		if cb.ID == "" || cb.Name == "" || !utf8.ValidString(cb.ID) || !utf8.ValidString(cb.Name) {
			t.abort(session.InvocationFailureUpstream, "anthropic-messages response contained invalid tool call", modelexec.RetryDispositionUnknown)
			return
		}
		if _, dup := t.callIDs[cb.ID]; dup {
			t.abort(session.InvocationFailureUpstream, "anthropic-messages response contained duplicate tool call ID", modelexec.RetryDispositionUnknown)
			return
		}
		if t.callIDs == nil {
			t.callIDs = make(map[string]struct{})
		}
		b.kind = blockToolUse
		b.callID = strings.Clone(cb.ID)
		b.name = strings.Clone(cb.Name)
		t.callIDs[b.callID] = struct{}{}
		emitProgress(emit, modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{
			ItemIndex:      b.index,
			ProviderCallID: b.callID,
			Name:           b.name,
		}})
	default:
		// Future block types (server tools, results, ...) are ignored, along
		// with their deltas and stop.
		b.kind = blockIgnored
	}
	if t.byIndex == nil {
		t.byIndex = make(map[int64]*wireBlock)
	}
	t.byIndex[idx] = b
	t.blocks = append(t.blocks, b)
}

func (t *streamTranslator) handleBlockDelta(ev sdk.MessageStreamEventUnion, emit func(modelexec.Progress)) {
	b := t.startedBlock(ev)
	if b == nil || b.kind == blockIgnored {
		return
	}
	if b.closed {
		t.abortProtocol()
		return
	}
	d := ev.Delta
	switch d.Type {
	case "text_delta":
		if b.kind != blockText {
			t.abortProtocol()
			return
		}
		if t.appendCapped(&b.content, d.Text) {
			emitContent(emit, b.index, session.ResponseContentOutput, d.Text)
		}
	case "thinking_delta":
		if b.kind != blockThinking {
			t.abortProtocol()
			return
		}
		if t.appendCapped(&b.content, d.Thinking) {
			emitContent(emit, b.index, session.ResponseContentReasoning, d.Thinking)
		}
	case "signature_delta":
		if b.kind != blockThinking {
			t.abortProtocol()
			return
		}
		t.appendCapped(&b.signature, d.Signature)
	case "input_json_delta":
		if b.kind != blockToolUse {
			t.abortProtocol()
			return
		}
		if t.appendCapped(&b.content, d.PartialJSON) && d.PartialJSON != "" {
			emitProgress(emit, modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{
				ItemIndex: b.index,
				Arguments: []byte(d.PartialJSON),
			}})
		}
	}
	// citations_delta and future delta types carry nothing this adapter keeps.
}

// wireIndex validates the event's block index, aborting when it is missing
// or out of bounds.
func (t *streamTranslator) wireIndex(ev sdk.MessageStreamEventUnion) (int64, bool) {
	if !ev.JSON.Index.Valid() {
		t.abortProtocol()
		return 0, false
	}
	if ev.Index < 0 || ev.Index >= maxWireIndex {
		t.abort(session.InvocationFailureTransport, "anthropic-messages content block index exceeded limit", modelexec.RetryDispositionPermanent)
		return 0, false
	}
	return ev.Index, true
}

// startedBlock returns the block a delta or stop event targets, aborting when
// the index is invalid or was never started.
func (t *streamTranslator) startedBlock(ev sdk.MessageStreamEventUnion) *wireBlock {
	idx, ok := t.wireIndex(ev)
	if !ok {
		return nil
	}
	b, ok := t.byIndex[idx]
	if !ok {
		t.abortProtocol()
		return nil
	}
	return b
}

// appendCapped appends delta to buf, or aborts without appending when the
// result would exceed maxBlockBufBytes.
func (t *streamTranslator) appendCapped(buf *[]byte, delta string) bool {
	if len(delta) > maxBlockBufBytes-len(*buf) {
		t.abort(session.InvocationFailureTransport, "anthropic-messages content block exceeded size limit", modelexec.RetryDispositionPermanent)
		return false
	}
	*buf = append(*buf, delta...)
	return true
}

func (t *streamTranslator) abortProtocol() {
	t.abort(session.InvocationFailureUpstream, "anthropic-messages stream protocol violation", modelexec.RetryDispositionUnknown)
}

func (t *streamTranslator) abort(class session.InvocationFailureClass, explanation string, disposition modelexec.RetryDisposition) {
	t.abortFail = providerhttp.NewObservedFailure(class, explanation, t.messageID)
	t.abortMeta = &modelexec.FailureMetadata{RetryDisposition: disposition}
}

func (t *streamTranslator) emitUsage(emit func(modelexec.Progress)) {
	if r := t.usageReport(); r != nil {
		emitProgress(emit, modelexec.Progress{UsageSnapshot: r})
	}
}

func emitContent(emit func(modelexec.Progress), itemIndex int, kind session.ResponseContentKind, text string) {
	if text == "" {
		return
	}
	emitProgress(emit, modelexec.Progress{ContentDelta: &modelexec.ContentDelta{
		ItemIndex: itemIndex,
		Kind:      kind,
		Text:      strings.Clone(text),
	}})
}

func emitProgress(emit func(modelexec.Progress), p modelexec.Progress) {
	if emit != nil {
		emit(p)
	}
}
