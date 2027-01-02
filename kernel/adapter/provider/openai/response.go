package openai

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/openai/openai-go/v4/responses"

	"github.com/stacklok/mecatl/kernel/adapter/provider/providerhttp"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/session"
)

// --- Package-internal caller surface ---

func buildModelResponse(resp responses.Response, respID string, incomplete bool) (*session.ModelResponse, *session.InvocationFailure) {
	if len(resp.Output) > maxResponseOutputItems {
		return nil, providerhttp.NewObservedFailure(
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
		Evidence:           providerhttp.CorrelationEvidence(respID),
	}
	return mr, nil
}

// mapUsage maps an authoritative Responses usage block into a detached
// session.UsageReport. Absent usage returns nil; absent individual counters stay
// nil (unknown != zero).
func mapUsage(resp responses.Response, model string) *session.UsageReport {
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
	return modelexec.NewActiveUsageReport(bucket)
}

// --- File-private state and helpers ---

const (
	// maxResponseOutputItems bounds canonical items extracted from one terminal response.
	maxResponseOutputItems = 4096
	// maxResponseContentParts bounds content parts extracted from one output item.
	maxResponseContentParts = 4096
)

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
		return session.ResponseItem{}, false, providerhttp.NewObservedFailure(
			session.InvocationFailureOther,
			"openai-responses response contained invalid tool call UTF-8",
			respID,
		)
	}
	// Reject empty call_id or name on ingress: OpenAI Responses requires both to
	// correlate and replay function_call / function_call_output on subsequent
	// turns, so accepting them would commit an un-replayable turn to history.
	if outItem.CallID == "" || outItem.Name == "" {
		return session.ResponseItem{}, false, providerhttp.NewObservedFailure(
			session.InvocationFailureOther,
			"openai-responses response contained tool call without call ID or name",
			respID,
		)
	}
	if *seenCallIDs == nil {
		*seenCallIDs = make(map[string]struct{})
	}
	if _, dup := (*seenCallIDs)[outItem.CallID]; dup {
		return session.ResponseItem{}, false, providerhttp.NewObservedFailure(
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
			Name:      strings.Clone(outItem.Name),
			Arguments: args,
		},
		// Only call_id is captured; fc_* item IDs are unnecessary under Store:false.
		Private: &session.OpaqueProviderData{
			Adapter: Adapter,
			Kind:    PrivateKindFunctionCall,
			Version: PrivateVersion,
			Data:    []byte(strings.Clone(outItem.CallID)),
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
		return nil, false, false, providerhttp.NewObservedFailure(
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
				return nil, false, false, providerhttp.NewObservedFailure(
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
				return nil, false, false, providerhttp.NewObservedFailure(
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
		return session.ResponseItem{}, false, providerhttp.NewObservedFailure(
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
			return session.ResponseItem{}, false, providerhttp.NewObservedFailure(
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
