package kernel

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	oai "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/packages/ssestream"
	"github.com/openai/openai-go/v4/responses"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

const (
	// maxWireIndex bounds untrusted provisional display coordinates from SSE events.
	maxWireIndex = 4096
	// maxReasoningPartKeys bounds per-invocation reasoning part coordinate tracking.
	maxReasoningPartKeys = 1024
	// maxCorrelationIDBytes is this adapter's safe ASCII token bound for ObservedEvidence.Correlation.
	maxCorrelationIDBytes = 200
	// maxStopReasonTokenBytes bounds provider stop-reason detail suffixes.
	maxStopReasonTokenBytes = 64
	// maxResponseOutputItems bounds canonical items extracted from one terminal response.
	maxResponseOutputItems = 4096
	// maxResponseContentParts bounds content parts extracted from one output item.
	maxResponseContentParts = 4096
)

// errRedirectRefused signals that the default HTTP client refused an HTTP redirect.
var errRedirectRefused = errors.New("openai-responses redirects are not allowed")

type reasoningPartKey struct {
	outputIndex int
	isText      bool
	subIndex    int
}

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

func buildModelResponse(resp responses.Response, respID string, incomplete bool) (*session.ModelResponse, *session.InvocationFailure) {
	if len(resp.Output) > maxResponseOutputItems {
		return nil, newObservedFailure(
			session.InvocationFailureOther,
			"openai-responses response exceeded output item limit",
			respID,
		)
	}

	items := make([]session.ResponseItem, 0, len(resp.Output))
	var seenCallIDs map[string]struct{}
	hasOutput := false
	hasRefusal := false
	hasCalls := false

	for _, outItem := range resp.Output {
		switch outItem.Type {
		case "message":
			msgItems, msgHasOutput, msgHasRefusal, fail := extractMessageItems(outItem, respID)
			if fail != nil {
				return nil, fail
			}
			hasOutput = hasOutput || msgHasOutput
			hasRefusal = hasRefusal || msgHasRefusal
			items = append(items, msgItems...)

		case "reasoning":
			rItem, ok, fail := extractReasoningItem(outItem, respID)
			if fail != nil {
				return nil, fail
			}
			if ok {
				items = append(items, rItem)
			}

		case "function_call":
			callItem, ok, fail := extractFunctionCallItem(outItem, respID, incomplete, &seenCallIDs)
			if fail != nil {
				return nil, fail
			}
			if ok {
				items = append(items, callItem)
				hasCalls = true
			}
		}
	}

	terminal, stopReason := responseTerminal(resp, incomplete, hasOutput, hasRefusal, hasCalls)
	mr := &session.ModelResponse{
		Terminal:           terminal,
		ProviderStopReason: &stopReason,
		Items:              items,
		Evidence:           correlationEvidence(respID),
	}
	return mr, nil
}

func extractFunctionCallItem(outItem responses.ResponseOutputItemUnion, respID string, incomplete bool, seenCallIDs *map[string]struct{}) (session.ResponseItem, bool, *session.InvocationFailure) {
	// Wire-completeness and replay hygiene: on response.incomplete, a
	// function_call that did not reach status=="completed" was cut off by the
	// provider and may lack call_id/name (which would wrongly turn the incomplete
	// response into an InvocationFailure) or carry truncated, invalid JSON
	// arguments that would poison replay on later turns. Omit those items.
	// Wire-complete calls are retained in ModelResponse.Items; sessionruntime
	// never executes them because ModelResponse.Terminal is not normal, and it
	// bulk-closes the run instead.
	if incomplete && outItem.Status != "completed" {
		return session.ResponseItem{}, false, nil
	}
	if !utf8.ValidString(outItem.CallID) || !utf8.ValidString(outItem.Name) {
		return session.ResponseItem{}, false, newObservedFailure(
			session.InvocationFailureOther,
			"openai-responses response contained invalid tool call UTF-8",
			respID,
		)
	}
	// Reject empty call_id or name on ingress: OpenAI Responses requires both to
	// correlate and replay function_call / function_call_output on subsequent
	// turns, so accepting them would commit an un-replayable turn to history.
	if outItem.CallID == "" || outItem.Name == "" {
		return session.ResponseItem{}, false, newObservedFailure(
			session.InvocationFailureOther,
			"openai-responses response contained tool call without call ID or name",
			respID,
		)
	}
	if *seenCallIDs == nil {
		*seenCallIDs = make(map[string]struct{})
	}
	if _, dup := (*seenCallIDs)[outItem.CallID]; dup {
		return session.ResponseItem{}, false, newObservedFailure(
			session.InvocationFailureOther,
			"openai-responses response contained duplicate tool call ID",
			respID,
		)
	}
	(*seenCallIDs)[outItem.CallID] = struct{}{}

	var args []byte
	if outItem.Arguments.OfString != "" {
		args = bytes.Clone([]byte(outItem.Arguments.OfString))
	}
	return session.ResponseItem{
		Call: &session.RequestedCall{
			ProviderCallID: strings.Clone(outItem.CallID),
			Name:           strings.Clone(outItem.Name),
			Arguments:      args,
		},
	}, true, nil
}

// responseTerminal computes the normalized terminal class and adapter-authored
// ProviderStopReason ("completed", "incomplete:<safe-token>", or bare
// "incomplete" when an incomplete reason is absent or fails safe-token checks).
func responseTerminal(resp responses.Response, incomplete, hasOutput, hasRefusal, hasCalls bool) (session.ResponseTerminalClass, string) {
	if !incomplete {
		if hasRefusal && !hasOutput && !hasCalls {
			return session.ResponseTerminalRefusal, "completed"
		}
		return session.ResponseTerminalNormal, "completed"
	}
	reason := resp.IncompleteDetails.Reason
	var terminal session.ResponseTerminalClass
	switch reason {
	case "max_output_tokens":
		terminal = session.ResponseTerminalLimit
	case "content_filter":
		terminal = session.ResponseTerminalRefusal
	default:
		terminal = session.ResponseTerminalOther
	}
	if safeReason := sanitizeStopReasonToken(reason); safeReason != "" {
		return terminal, "incomplete:" + safeReason
	}
	return terminal, "incomplete"
}

func extractMessageItems(item responses.ResponseOutputItemUnion, respID string) ([]session.ResponseItem, bool, bool, *session.InvocationFailure) {
	if len(item.Content) > maxResponseContentParts {
		return nil, false, false, newObservedFailure(
			session.InvocationFailureOther,
			"openai-responses response exceeded content part limit",
			respID,
		)
	}
	var result []session.ResponseItem
	hasOutput := false
	hasRefusal := false

	var curKind session.ResponseContentKind
	var curParts []session.ContentPart
	flush := func() {
		if len(curParts) == 0 {
			return
		}
		result = append(result, session.ResponseItem{
			Content: &session.ResponseContent{
				Kind:  curKind,
				Parts: curParts,
			},
		})
		curParts = nil
	}

	for _, c := range item.Content {
		switch c.Type {
		case "output_text":
			if !utf8.ValidString(c.Text) {
				return nil, false, false, newObservedFailure(
					session.InvocationFailureOther,
					"openai-responses response contained invalid text UTF-8",
					respID,
				)
			}
			if curKind != session.ResponseContentOutput {
				flush()
				curKind = session.ResponseContentOutput
			}
			text := strings.Clone(c.Text)
			curParts = append(curParts, session.ContentPart{Text: &text})
			hasOutput = true

		case "refusal":
			if !utf8.ValidString(c.Refusal) {
				return nil, false, false, newObservedFailure(
					session.InvocationFailureOther,
					"openai-responses response contained invalid refusal UTF-8",
					respID,
				)
			}
			if curKind != session.ResponseContentRefusal {
				flush()
				curKind = session.ResponseContentRefusal
			}
			text := strings.Clone(c.Refusal)
			curParts = append(curParts, session.ContentPart{Text: &text})
			hasRefusal = true
		}
	}
	flush()
	return result, hasOutput, hasRefusal, nil
}

func extractReasoningItem(item responses.ResponseOutputItemUnion, respID string) (session.ResponseItem, bool, *session.InvocationFailure) {
	r := item.AsReasoning()
	total := len(r.Summary) + len(r.Content)
	if total > maxResponseContentParts {
		return session.ResponseItem{}, false, newObservedFailure(
			session.InvocationFailureOther,
			"openai-responses response exceeded reasoning part limit",
			respID,
		)
	}
	rawTexts := make([]string, 0, total)
	for _, s := range r.Summary {
		rawTexts = append(rawTexts, s.Text)
	}
	for _, c := range r.Content {
		rawTexts = append(rawTexts, c.Text)
	}
	parts := make([]session.ContentPart, 0, len(rawTexts))
	for _, raw := range rawTexts {
		if raw == "" {
			continue
		}
		if !utf8.ValidString(raw) {
			return session.ResponseItem{}, false, newObservedFailure(
				session.InvocationFailureOther,
				"openai-responses response contained invalid reasoning UTF-8",
				respID,
			)
		}
		text := strings.Clone(raw)
		parts = append(parts, session.ContentPart{Text: &text})
	}
	if len(parts) == 0 {
		return session.ResponseItem{}, false, nil
	}
	return session.ResponseItem{
		Content: &session.ResponseContent{
			Kind:  session.ResponseContentReasoning,
			Parts: parts,
		},
	}, true, nil
}

// mapUsage maps an authoritative Responses usage block into a detached
// session.UsageReport. Absent usage returns nil; absent individual counters stay
// nil (unknown != zero).
func mapUsage(resp responses.Response, model, selectedRoute string) *session.UsageReport {
	if !resp.JSON.Usage.Valid() {
		return nil
	}
	u := resp.Usage
	var counters session.UsageCounters
	if u.JSON.InputTokens.Valid() && u.InputTokens >= 0 {
		v := u.InputTokens
		counters.Input = &v
	}
	if u.JSON.OutputTokens.Valid() && u.OutputTokens >= 0 {
		v := u.OutputTokens
		counters.Output = &v
	}
	if u.JSON.InputTokensDetails.Valid() {
		if u.InputTokensDetails.JSON.CachedTokens.Valid() && u.InputTokensDetails.CachedTokens >= 0 {
			v := u.InputTokensDetails.CachedTokens
			counters.CacheRead = &v
		}
		if counters.Input != nil && u.InputTokensDetails.JSON.CacheWriteTokens.Valid() && u.InputTokensDetails.CacheWriteTokens >= 0 {
			v := min(u.InputTokensDetails.CacheWriteTokens, *counters.Input)
			counters.CacheWrite = &v
		}
	}
	if u.JSON.OutputTokensDetails.Valid() {
		if u.OutputTokensDetails.JSON.ReasoningTokens.Valid() && u.OutputTokensDetails.ReasoningTokens >= 0 {
			v := u.OutputTokensDetails.ReasoningTokens
			counters.Reasoning = &v
		}
	}

	bucket := session.UsageBucket{Counters: counters}
	if model != "" && utf8.ValidString(model) {
		m := strings.Clone(model)
		bucket.SelectedModel = &m
	}
	if selectedRoute != "" && utf8.ValidString(selectedRoute) {
		r := strings.Clone(selectedRoute)
		bucket.SelectedRoute = &r
	}
	return &session.UsageReport{
		State:   session.UsageReportActive,
		Buckets: []session.UsageBucket{bucket},
	}
}

// providerErrorFields carries private, disclosure-sensitive error metadata
// extracted from provider HTTP or SSE payloads. message and param are inspected
// solely by private classification predicates and never enter Explanation,
// ObservedEvidence, or FailureMetadata.
type providerErrorFields struct {
	code    string
	errType string
	message string
	param   string
}

// classifyStreamError converts a non-cancellation SDK/HTTP/stream error into a
// sanitized session.InvocationFailure and transient modelexec.FailureMetadata
// without embedding raw response bodies, headers, URLs, or transport error strings.
func classifyStreamError(err error, responseID string, now func() time.Time) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return newObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses response exceeded byte limit",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	}
	if errors.Is(err, errRedirectRefused) {
		return newObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses redirect refused",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	}

	var streamErr *ssestream.StreamError
	if errors.As(err, &streamErr) {
		fields := extractErrorEnvelope(streamErr.Event.Data)
		class, meta := classifyInBandProviderError(fields)
		return newObservedFailure(
			class,
			failedStreamExplanation("openai-responses stream error", fields.code),
			responseID,
		), &meta
	}

	var apiErr *oai.Error
	if errors.As(err, &apiErr) {
		return classifyAPIError(apiErr, responseID, now)
	}

	return classifyTransportError(err, responseID)
}

func classifyAPIError(apiErr *oai.Error, responseID string, now func() time.Time) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	corrID := responseID
	if apiErr.Response != nil {
		if reqID := apiErr.Response.Header.Get("X-Request-ID"); reqID != "" {
			corrID = reqID
		}
	}
	fields := extractAPIErrorFields(apiErr)
	class, meta := classifyHTTPError(apiErr.StatusCode, fields)
	if apiErr.StatusCode >= 100 && apiErr.StatusCode <= 599 {
		meta.HTTPStatus = apiErr.StatusCode
	}
	if meta.RetryDisposition == modelexec.RetryDispositionRetryable && apiErr.Response != nil {
		meta.RetryAfter = parseRetryAfter(apiErr.Response.Header, now)
	}
	explanation := "openai-responses HTTP error"
	if apiErr.StatusCode >= 100 && apiErr.StatusCode <= 599 {
		explanation = fmt.Sprintf("openai-responses HTTP %d", apiErr.StatusCode)
	}
	return newObservedFailure(class, explanation, corrID), &meta
}

const explanationLocalTLS = "openai-responses TLS trust or hostname verification failed"

// classifyTransportError classifies non-HTTP wire, timeout, decode, and socket errors.
func classifyTransportError(err error, responseID string) (*session.InvocationFailure, *modelexec.FailureMetadata) {
	// Check timeouts before *net.OpError so dial/connect/read timeouts classify
	// as InvocationFailureTimeout rather than TransportFailureConnect.
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return newObservedFailure(
			session.InvocationFailureTimeout,
			"openai-responses request timed out",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		}
	}

	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return newObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses stream JSON decode failed",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			TransportKind:     modelexec.TransportFailureDecode,
		}
	}

	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return newObservedFailure(
			session.InvocationFailureTransport,
			"openai-responses stream JSON decode failed",
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionUnknown,
			TransportKind:    modelexec.TransportFailureDecode,
		}
	}

	if isLocalTLSMisconfiguration(err) {
		// Fixed text: x509 error strings embed hostnames and certificate subjects.
		return newObservedFailure(
			session.InvocationFailureTransport,
			explanationLocalTLS,
			responseID,
		), &modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
			TransportKind:    modelexec.TransportFailureTLS,
		}
	}

	meta := transportMetadata(err)
	return newObservedFailure(
		session.InvocationFailureTransport,
		"openai-responses stream transport error",
		responseID,
	), &meta
}

func transportMetadata(err error) modelexec.FailureMetadata {
	if kind, ok := transportFailureKind(err); ok {
		return modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			TransportKind:     kind,
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		}
	}
	return modelexec.FailureMetadata{
		RetryDisposition: modelexec.RetryDispositionUnknown,
	}
}

func transportFailureKind(err error) (modelexec.TransportFailureKind, bool) {
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return modelexec.TransportFailureUnexpectedEOF, true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return modelexec.TransportFailureDNS, true
	}
	if isTLSError(err) {
		return modelexec.TransportFailureTLS, true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) {
		return modelexec.TransportFailureConnectionReset, true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "connect") {
		return modelexec.TransportFailureConnect, true
	}
	return modelexec.TransportFailureNone, false
}

// isLocalTLSMisconfiguration reports x509 failures that indicate a local
// trust-store, CA, or hostname misconfiguration rather than a transient edge
// fault: they stay permanent and breaker-neutral because retrying cannot fix
// them and they say nothing about provider health. It must be checked before
// the generic isTLSError set, since *tls.CertificateVerificationError wraps
// these x509 errors via Unwrap.
func isLocalTLSMisconfiguration(err error) bool {
	var systemRoots x509.SystemRootsError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	return errors.As(err, &systemRoots) ||
		errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostname)
}

// isTLSError reports TLS handshake and x509 verification errors. Local
// misconfigurations are split off by isLocalTLSMisconfiguration first; the
// remainder classify as retryable and provider-unhealthy (matching legacy
// llmresilience) because an unhealthy CDN/LB edge node can transiently serve
// bad records or stale certificates.
func isTLSError(err error) bool {
	var recordHeader tls.RecordHeaderError
	var certVerify *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var certificateInvalid x509.CertificateInvalidError
	var systemRoots x509.SystemRootsError
	return errors.As(err, &recordHeader) ||
		errors.As(err, &certVerify) ||
		errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostname) ||
		errors.As(err, &certificateInvalid) ||
		errors.As(err, &systemRoots)
}

func extractAPIErrorFields(apiErr *oai.Error) providerErrorFields {
	fields := providerErrorFields{
		code:    apiErr.Code,
		errType: apiErr.Type,
		message: apiErr.Message,
		param:   apiErr.Param,
	}
	if apiErr.RawJSON() != "" {
		fields = fillErrorFields(fields, extractErrorEnvelope([]byte(apiErr.RawJSON())))
	}
	return fields
}

func fillErrorFields(primary, fallback providerErrorFields) providerErrorFields {
	return providerErrorFields{
		code:    cmp.Or(primary.code, fallback.code),
		errType: cmp.Or(primary.errType, fallback.errType),
		message: cmp.Or(primary.message, fallback.message),
		param:   cmp.Or(primary.param, fallback.param),
	}
}

type rawErrorFields struct {
	Code    string `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
	Param   string `json:"param"`
}

func (r rawErrorFields) toProviderFields() providerErrorFields {
	return providerErrorFields{
		code:    r.Code,
		errType: r.Type,
		message: r.Message,
		param:   r.Param,
	}
}

func extractErrorEnvelope(data []byte) providerErrorFields {
	var env struct {
		rawErrorFields
		Error *rawErrorFields `json:"error"`
	}
	if json.Unmarshal(data, &env) != nil {
		return providerErrorFields{}
	}
	top := env.toProviderFields()
	if env.Error == nil {
		return top
	}
	return fillErrorFields(env.Error.toProviderFields(), top)
}

// isContextOverflowMessage reports whether private upstream error text matches
// one of the five anchored context-window overflow signatures. It is strictly a
// private classification predicate; matched text never enters persisted fields.
func isContextOverflowMessage(s string) bool {
	if s == "" {
		return false
	}
	m := strings.ToLower(s)
	return strings.Contains(m, "context window") ||
		strings.Contains(m, "context length") ||
		strings.Contains(m, "maximum context") ||
		strings.Contains(m, "exceeds the token limit") ||
		strings.Contains(m, "exceeded the token limit")
}

func isContextOverflow(fields providerErrorFields) bool {
	return fields.code == "context_length_exceeded" ||
		isContextOverflowMessage(fields.message) ||
		isContextOverflowMessage(fields.param)
}

// defaultFailureMetadata maps a provider-reported durable failure class to its
// default operational retry and circuit-breaker metadata. Callers with an
// orthogonal signal (such as HTTP 409 conflict) override explicitly.
func defaultFailureMetadata(class session.InvocationFailureClass) modelexec.FailureMetadata {
	switch class {
	case session.InvocationFailureRateLimit,
		session.InvocationFailureUpstream,
		session.InvocationFailureTimeout:
		return modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
		}
	case session.InvocationFailureContextOverflow,
		session.InvocationFailureQuota,
		session.InvocationFailureAuth,
		session.InvocationFailureNotFound,
		session.InvocationFailureInvalidRequest,
		session.InvocationFailureContentPolicy:
		return modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionPermanent,
		}
	default:
		return modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionUnknown,
		}
	}
}

// classifyProviderCode maps known OpenAI/Responses provider error codes to
// their durable InvocationFailureClass.
func classifyProviderCode(code string) (session.InvocationFailureClass, bool) {
	switch code {
	case "context_length_exceeded":
		return session.InvocationFailureContextOverflow, true
	case "rate_limit_exceeded", "rate_limit_error":
		return session.InvocationFailureRateLimit, true
	case "insufficient_quota":
		return session.InvocationFailureQuota, true
	case "server_error", "engine_overloaded", "service_unavailable":
		return session.InvocationFailureUpstream, true
	case "gateway_timeout", "timeout":
		return session.InvocationFailureTimeout, true
	case "access_denied":
		return session.InvocationFailureAuth, true
	case "model_not_found":
		return session.InvocationFailureNotFound, true
	case "invalid_request_error", "invalid_prompt", "invalid_encrypted_content":
		return session.InvocationFailureInvalidRequest, true
	case "content_filter", "content_policy_violation":
		return session.InvocationFailureContentPolicy, true
	default:
		return "", false
	}
}

func classifyInBandProviderError(fields providerErrorFields) (session.InvocationFailureClass, modelexec.FailureMetadata) {
	if isContextOverflow(fields) {
		return session.InvocationFailureContextOverflow, defaultFailureMetadata(session.InvocationFailureContextOverflow)
	}
	if class, ok := classifyProviderCode(fields.code); ok {
		return class, defaultFailureMetadata(class)
	}
	return session.InvocationFailureOther, defaultFailureMetadata(session.InvocationFailureOther)
}

func classifyHTTPError(status int, fields providerErrorFields) (session.InvocationFailureClass, modelexec.FailureMetadata) {
	if isContextOverflow(fields) {
		return session.InvocationFailureContextOverflow, defaultFailureMetadata(session.InvocationFailureContextOverflow)
	}
	if class, ok := classifyProviderCode(fields.code); ok {
		return class, defaultFailureMetadata(class)
	}
	// When code is omitted on HTTP 429, OpenAI may still identify quota exhaustion in type.
	if fields.code == "" && fields.errType == "insufficient_quota" {
		return session.InvocationFailureQuota, defaultFailureMetadata(session.InvocationFailureQuota)
	}
	if status == http.StatusConflict {
		return session.InvocationFailureOther, modelexec.FailureMetadata{
			RetryDisposition: modelexec.RetryDispositionRetryable,
		}
	}
	class := classifyHTTPStatus(status)
	return class, defaultFailureMetadata(class)
}

func classifyHTTPStatus(status int) session.InvocationFailureClass {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return session.InvocationFailureAuth
	case status == http.StatusNotFound:
		return session.InvocationFailureNotFound
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return session.InvocationFailureTimeout
	case status == http.StatusTooManyRequests:
		return session.InvocationFailureRateLimit
	case status >= 500 && status <= 599:
		return session.InvocationFailureUpstream
	case status >= 400 && status <= 499:
		return session.InvocationFailureInvalidRequest
	default:
		return session.InvocationFailureOther
	}
}

// parseRetryAfter parses a single standard RFC 9110 Retry-After header value
// (either delay-seconds or HTTP-date). Multiple headers, empty/malformed values,
// zero delays, and past dates return 0. Positive values exceeding time.Duration
// range saturate at math.MaxInt64.
func parseRetryAfter(header http.Header, now func() time.Time) time.Duration {
	values := header.Values("Retry-After")
	if len(values) != 1 {
		return 0
	}
	raw := strings.TrimSpace(values[0])
	if raw == "" {
		return 0
	}
	if seconds, err := strconv.ParseUint(raw, 10, 64); err == nil {
		if seconds == 0 {
			return 0
		}
		const maxSeconds = uint64(math.MaxInt64) / uint64(time.Second)
		if seconds > maxSeconds {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(seconds) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && strings.IndexFunc(raw, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
		return time.Duration(math.MaxInt64)
	}
	at, err := http.ParseTime(raw)
	if err != nil {
		return 0
	}
	ref := time.Now()
	if now != nil {
		ref = now()
	}
	if !at.After(ref) {
		return 0
	}
	return at.Sub(ref)
}

// knownProviderErrorCode filters provider error codes through a closed
// allowlist so arbitrary upstream strings never reach persisted Explanation text.
func knownProviderErrorCode(code string) string {
	switch code {
	case "invalid_request_error",
		"invalid_prompt",
		"invalid_encrypted_content",
		"context_length_exceeded",
		"rate_limit_exceeded",
		"rate_limit_error",
		"server_error",
		"engine_overloaded",
		"service_unavailable",
		"gateway_timeout",
		"timeout",
		"content_filter",
		"content_policy_violation",
		"model_not_found",
		"insufficient_quota",
		"access_denied":
		return code
	default:
		return ""
	}
}

func failedStreamExplanation(prefix, rawCode string) string {
	if code := knownProviderErrorCode(rawCode); code != "" {
		return prefix + " (code: " + code + ")"
	}
	return prefix
}

func newObservedFailure(class session.InvocationFailureClass, explanation, rawCorrelation string) *session.InvocationFailure {
	return &session.InvocationFailure{
		Class:       class,
		Explanation: &explanation,
		Evidence:    correlationEvidence(rawCorrelation),
	}
}

func correlationEvidence(rawID string) *session.ObservedEvidence {
	safe := sanitizeCorrelationID(rawID)
	if safe == "" {
		return nil
	}
	id := strings.Clone(safe)
	return &session.ObservedEvidence{Correlation: &id}
}

// sanitizeCorrelationID validates an opaque provider correlation identifier
// against the safe ASCII token grammar ([A-Za-z0-9._-], 1..200 bytes).
func sanitizeCorrelationID(id string) string {
	return safeToken(id, maxCorrelationIDBytes)
}

func sanitizeStopReasonToken(s string) string {
	return safeToken(s, maxStopReasonTokenBytes)
}

func safeToken(s string, maxLen int) string {
	if s == "" || len(s) > maxLen {
		return ""
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') &&
			(c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
			return ""
		}
	}
	return s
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
