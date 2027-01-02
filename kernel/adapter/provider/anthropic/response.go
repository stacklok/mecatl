package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/respjson"

	"github.com/stacklok/mecatl/kernel/adapter/provider/providerhttp"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/session"
)

// --- Package-internal caller surface ---

// buildModelResponse converts the accumulated blocks of a stream that reached
// message_stop into a detached canonical ModelResponse, in wire block order.
// On a limit terminal, blocks cut off before completion are dropped; on any
// other terminal they fail closed because they cannot be replayed.
func buildModelResponse(blocks []*wireBlock, stopReason, messageID string, transforms inputTransformations) (*session.ModelResponse, *session.InvocationFailure) {
	terminal := terminalClass(stopReason)
	limit := terminal == session.ResponseTerminalLimit

	ordered := slices.SortedFunc(slices.Values(blocks), func(a, b *wireBlock) int { return a.index - b.index })
	items := make([]session.ResponseItem, 0, len(ordered))
	for _, b := range ordered {
		item, keep, fail := buildResponseItem(b, limit, messageID)
		if fail != nil {
			return nil, fail
		}
		if keep {
			items = append(items, item)
		}
	}

	evidence := providerhttp.CorrelationEvidence(messageID)
	if detail := transforms.detail(); detail != "" {
		if evidence == nil {
			evidence = &session.ObservedEvidence{}
		}
		evidence.Detail = &detail
	}
	return &session.ModelResponse{
		Terminal:           terminal,
		ProviderStopReason: new(strings.Clone(stopReason)),
		Items:              items,
		Evidence:           evidence,
	}, nil
}

// usageState tracks the latest wire usage counters. Nil is unknown; explicit
// zero is known. Anthropic reports cumulative values, so each present field
// replaces the earlier one and omitted fields keep it.
type usageState struct {
	input, cacheRead, cacheWrite, output, reasoning *int64
}

// applyStart seeds counters from message_start.
func (s *usageState) applyStart(u sdk.Usage) {
	setCounter(&s.input, u.InputTokens, u.JSON.InputTokens)
	setCounter(&s.cacheRead, u.CacheReadInputTokens, u.JSON.CacheReadInputTokens)
	setCounter(&s.cacheWrite, u.CacheCreationInputTokens, u.JSON.CacheCreationInputTokens)
	setCounter(&s.output, u.OutputTokens, u.JSON.OutputTokens)
	if u.JSON.OutputTokensDetails.Valid() {
		setCounter(&s.reasoning, u.OutputTokensDetails.ThinkingTokens, u.OutputTokensDetails.JSON.ThinkingTokens)
	}
}

// applyDelta updates counters from message_delta.
func (s *usageState) applyDelta(u sdk.MessageDeltaUsage) {
	setCounter(&s.input, u.InputTokens, u.JSON.InputTokens)
	setCounter(&s.cacheRead, u.CacheReadInputTokens, u.JSON.CacheReadInputTokens)
	setCounter(&s.cacheWrite, u.CacheCreationInputTokens, u.JSON.CacheCreationInputTokens)
	setCounter(&s.output, u.OutputTokens, u.JSON.OutputTokens)
	if u.JSON.OutputTokensDetails.Valid() {
		setCounter(&s.reasoning, u.OutputTokensDetails.ThinkingTokens, u.OutputTokensDetails.JSON.ThinkingTokens)
	}
}

// report returns a detached active usage report for the selected model, or
// nil when no counter is known. Anthropic's input_tokens excludes cached
// tokens, so the inclusive Input adds both cache components (absent ones as
// zero); Input stays unknown when input_tokens itself is unknown.
func (s usageState) report(model string) *session.UsageReport {
	var c session.UsageCounters
	if s.input != nil {
		total := *s.input
		ok := true
		for _, p := range []*int64{s.cacheRead, s.cacheWrite} {
			if p == nil {
				continue
			}
			if *p > math.MaxInt64-total {
				ok = false
				break
			}
			total += *p
		}
		if ok {
			c.Input = &total
		}
	}
	c.CacheRead = cloneCounter(s.cacheRead)
	c.CacheWrite = cloneCounter(s.cacheWrite)
	c.Output = cloneCounter(s.output)
	c.Reasoning = cloneCounter(s.reasoning)
	if c == (session.UsageCounters{}) {
		return nil
	}
	bucket := session.UsageBucket{Counters: c}
	if model != "" && utf8.ValidString(model) {
		bucket.SelectedModel = new(strings.Clone(model))
	}
	return modelexec.NewActiveUsageReport(bucket)
}

// inputTransformations counts the entries of Anthropic's
// input_transformations array by type.
type inputTransformations struct {
	thinkingDropped, thinkingMismatchAllowed, other int
}

// parseInputTransformations decodes a raw input_transformations value in
// bounded memory. It reports false for an absent, null, oversized, or
// non-array value so callers keep any earlier observation; entries without a
// known type count as other.
func parseInputTransformations(raw string) (inputTransformations, bool) {
	if raw == "" || raw == "null" || len(raw) > maxInputTransformationsBytes {
		return inputTransformations{}, false
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return inputTransformations{}, false
	}
	var x inputTransformations
	for dec.More() {
		var entry struct {
			Type string `json:"type"`
		}
		if err := dec.Decode(&entry); err != nil {
			var typeErr *json.UnmarshalTypeError
			if !errors.As(err, &typeErr) {
				return inputTransformations{}, false
			}
			x.other++
			continue
		}
		switch entry.Type {
		case "thinking_dropped":
			x.thinkingDropped++
		case "thinking_mismatch_allowed":
			x.thinkingMismatchAllowed++
		default:
			x.other++
		}
	}
	tok, err = dec.Token()
	if err != nil || tok != json.Delim(']') {
		return inputTransformations{}, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return inputTransformations{}, false
	}
	return x, true
}

// detail renders non-zero counts in a fixed order, or "" when all are zero.
// It never includes paths, message text, or provider prose.
func (x inputTransformations) detail() string {
	var parts []string
	for _, c := range []struct {
		name string
		n    int
	}{
		{"thinking_dropped", x.thinkingDropped},
		{"thinking_mismatch_allowed", x.thinkingMismatchAllowed},
		{"other", x.other},
	} {
		if c.n > 0 {
			parts = append(parts, c.name+"="+strconv.Itoa(c.n))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "anthropic-messages input_transformations: " + strings.Join(parts, ", ")
}

// --- File-private helpers ---

// maxInputTransformationsBytes bounds raw input_transformations parsing so an
// oversized wire array cannot amplify allocations.
const maxInputTransformationsBytes = 64 << 10

func buildResponseItem(b *wireBlock, limit bool, messageID string) (session.ResponseItem, bool, *session.InvocationFailure) {
	dropOrFail := func(explanation string) (session.ResponseItem, bool, *session.InvocationFailure) {
		if limit {
			return session.ResponseItem{}, false, nil
		}
		return session.ResponseItem{}, false, providerhttp.NewObservedFailure(session.InvocationFailureUpstream, explanation, messageID)
	}
	switch b.kind {
	case blockText:
		if len(b.content) == 0 {
			return session.ResponseItem{}, false, nil
		}
		return session.ResponseItem{Content: &session.ResponseContent{
			Kind:  session.ResponseContentOutput,
			Parts: []session.ContentPart{{Text: new(string(b.content))}},
		}}, true, nil

	case blockThinking:
		if !b.closed || !utf8.Valid(b.signature) {
			return dropOrFail("anthropic-messages response contained incomplete thinking block")
		}
		if len(b.signature) == 0 {
			// Unsigned thinking is display-only: without a Private envelope it
			// is never replayed.
			if len(b.content) == 0 {
				return session.ResponseItem{}, false, nil
			}
			return session.ResponseItem{Content: &session.ResponseContent{
				Kind:  session.ResponseContentReasoning,
				Parts: []session.ContentPart{{Text: new(string(b.content))}},
			}}, true, nil
		}
		var parts []session.ContentPart
		if len(b.content) > 0 {
			parts = []session.ContentPart{{Text: new(string(b.content))}}
		}
		return reasoningItem(parts, PrivateKindThinking, b.signature), true, nil

	case blockRedactedThinking:
		if !b.closed || len(b.content) == 0 || !utf8.Valid(b.content) {
			return dropOrFail("anthropic-messages response contained incomplete redacted thinking block")
		}
		return reasoningItem(nil, PrivateKindRedactedThinking, b.content), true, nil

	case blockToolUse:
		if !b.closed {
			return dropOrFail("anthropic-messages response contained incomplete tool call")
		}
		args := []byte("{}")
		if len(b.content) > 0 {
			if _, ok := compactJSONObject(b.content); !ok {
				return dropOrFail("anthropic-messages response contained invalid tool call arguments")
			}
			args = bytes.Clone(b.content)
		}
		item := session.ResponseItem{Call: &session.RequestedCall{Name: b.name, Arguments: args}}
		// An ID that upstream would reject on replay (for example from a gateway)
		// is not captured; replay synthesizes a valid one instead.
		if validWireCallID(b.callID) {
			item.Private = &session.OpaqueProviderData{
				Adapter: Adapter,
				Kind:    PrivateKindToolUse,
				Version: PrivateVersion,
				Data:    []byte(b.callID),
			}
		}
		return item, true, nil

	default:
		return session.ResponseItem{}, false, nil
	}
}

func terminalClass(stopReason string) session.ResponseTerminalClass {
	switch stopReason {
	case "end_turn", "stop_sequence", "tool_use":
		return session.ResponseTerminalNormal
	case "max_tokens", "model_context_window_exceeded":
		return session.ResponseTerminalLimit
	case "refusal":
		return session.ResponseTerminalRefusal
	default:
		return session.ResponseTerminalOther
	}
}

func reasoningItem(parts []session.ContentPart, kind string, data []byte) session.ResponseItem {
	return session.ResponseItem{
		Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: parts},
		Private: &session.OpaqueProviderData{
			Adapter: Adapter,
			Kind:    kind,
			Version: PrivateVersion,
			Data:    bytes.Clone(data),
		},
	}
}

func setCounter(dst **int64, v int64, f respjson.Field) {
	if f.Valid() && v >= 0 {
		*dst = &v
	}
}

func cloneCounter(p *int64) *int64 {
	if p == nil {
		return nil
	}
	return new(*p)
}
