package kernel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	oai "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/packages/ssestream"
	"github.com/openai/openai-go/v4/responses"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

func translateSSEFixture(r io.Reader, model, selectedRoute string, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	tr := newStreamTranslator(model, selectedRoute)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev responses.ResponseStreamEventUnion
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return modelexec.Outcome{}, err
		}
		tr.processEvent(ev, emit)
	}
	if err := sc.Err(); err != nil {
		return modelexec.Outcome{}, err
	}
	return tr.finish(), nil
}

func loadFixture(t *testing.T, name string) *bytes.Reader {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return bytes.NewReader(raw)
}

func TestTranslateCompletedText(t *testing.T) {
	var progress []modelexec.Progress
	out, err := translateSSEFixture(loadFixture(t, "completed_text.sse"), "gpt-4.1-mini", "openrouter", func(p modelexec.Progress) {
		progress = append(progress, p)
	})
	if err != nil {
		t.Fatalf("translateSSEFixture: %v", err)
	}
	if out.Failure != nil || out.Response == nil {
		t.Fatalf("expected Response, got %+v", out)
	}
	if len(progress) != 3 {
		t.Fatalf("len(progress) = %d, want 3 (2 text deltas + 1 usage snapshot)", len(progress))
	}
	if progress[0].ContentDelta == nil || progress[0].ContentDelta.Text != "Hello, " || progress[0].ContentDelta.Kind != session.ResponseContentOutput {
		t.Errorf("progress[0] = %+v", progress[0])
	}
	if progress[1].ContentDelta == nil || progress[1].ContentDelta.Text != "kernel!" {
		t.Errorf("progress[1] = %+v", progress[1])
	}
	if progress[2].UsageSnapshot == nil {
		t.Fatalf("expected UsageSnapshot as final progress event, got %+v", progress[2])
	}

	resp := out.Response
	if resp.RunID != 0 || resp.RequestID != 0 {
		t.Errorf("RunID/RequestID = %d/%d, want 0/0", resp.RunID, resp.RequestID)
	}
	if resp.Terminal != session.ResponseTerminalNormal {
		t.Errorf("Terminal = %q, want %q", resp.Terminal, session.ResponseTerminalNormal)
	}
	if resp.ProviderStopReason == nil || *resp.ProviderStopReason != "completed" {
		t.Errorf("ProviderStopReason = %v, want completed", resp.ProviderStopReason)
	}
	if resp.Private != nil {
		t.Errorf("Private = %+v, want nil", resp.Private)
	}
	if resp.Evidence == nil || resp.Evidence.Correlation == nil || *resp.Evidence.Correlation != "resp_text_001" {
		t.Errorf("Evidence = %+v, want correlation resp_text_001", resp.Evidence)
	}
	if len(resp.Items) != 1 || resp.Items[0].Content == nil || len(resp.Items[0].Content.Parts) != 1 || *resp.Items[0].Content.Parts[0].Text != "Hello, kernel!" {
		t.Errorf("Items = %+v", resp.Items)
	}

	if out.Usage == nil || len(out.Usage.Buckets) != 1 {
		t.Fatalf("Usage = %+v", out.Usage)
	}
	b := out.Usage.Buckets[0]
	if b.SelectedModel == nil || *b.SelectedModel != "gpt-4.1-mini" {
		t.Errorf("SelectedModel = %v, want gpt-4.1-mini", b.SelectedModel)
	}
	if b.SelectedRoute == nil || *b.SelectedRoute != "openrouter" {
		t.Errorf("SelectedRoute = %v, want openrouter", b.SelectedRoute)
	}
	assertInt64Ptr(t, "Input", b.Counters.Input, 42)
	assertInt64Ptr(t, "Output", b.Counters.Output, 7)
	assertInt64Ptr(t, "CacheRead", b.Counters.CacheRead, 10)
	assertInt64Ptr(t, "CacheWrite", b.Counters.CacheWrite, 5)
	assertInt64Ptr(t, "Reasoning", b.Counters.Reasoning, 0)

	// Verify UsageSnapshot is detached from Outcome.Usage.
	*progress[2].UsageSnapshot.Buckets[0].Counters.Input = 999
	assertInt64Ptr(t, "Outcome.Usage.Input after snapshot mutation", out.Usage.Buckets[0].Counters.Input, 42)
}

func TestTranslateCompletedReasoningAndCall(t *testing.T) {
	var progress []modelexec.Progress
	out, err := translateSSEFixture(loadFixture(t, "completed_reasoning_and_call.sse"), "o4-mini", "", func(p modelexec.Progress) {
		progress = append(progress, p)
	})
	if err != nil {
		t.Fatalf("translateSSEFixture: %v", err)
	}
	if out.Failure != nil || out.Response == nil {
		t.Fatalf("expected Response, got %+v", out)
	}

	// Verify reasoning summary_index=0 and reasoning content_index=0 under output_index=0
	// receive distinct PartIndex values and reuse them across subsequent deltas.
	if len(progress) < 7 {
		t.Fatalf("len(progress) = %d, want >= 7", len(progress))
	}
	summaryFirst := progress[0].ContentDelta
	textFirst := progress[1].ContentDelta
	summarySecond := progress[2].ContentDelta
	if summaryFirst == nil || textFirst == nil || summarySecond == nil {
		t.Fatalf("expected 3 reasoning deltas first, got %+v", progress[:3])
	}
	if summaryFirst.Kind != session.ResponseContentReasoning || textFirst.Kind != session.ResponseContentReasoning {
		t.Errorf("unexpected reasoning kinds: %+v, %+v", summaryFirst, textFirst)
	}
	if summaryFirst.ItemIndex != 0 || textFirst.ItemIndex != 0 || summarySecond.ItemIndex != 0 {
		t.Errorf("unexpected ItemIndex: %d, %d, %d", summaryFirst.ItemIndex, textFirst.ItemIndex, summarySecond.ItemIndex)
	}
	if summaryFirst.PartIndex == textFirst.PartIndex {
		t.Errorf("reasoning summary and text collided on PartIndex %d", summaryFirst.PartIndex)
	}
	if summarySecond.PartIndex != summaryFirst.PartIndex {
		t.Errorf("second summary delta PartIndex = %d, want %d", summarySecond.PartIndex, summaryFirst.PartIndex)
	}

	// Verify call deltas.
	if progress[4].CallDelta == nil || progress[4].CallDelta.ItemIndex != 2 || progress[4].CallDelta.ProviderCallID != "call_abc" || progress[4].CallDelta.Name != "lookup_codeword" {
		t.Errorf("progress[4] = %+v", progress[4])
	}
	if progress[5].CallDelta == nil || string(progress[5].CallDelta.Arguments) != `{"topic":` {
		t.Errorf("progress[5] = %+v", progress[5])
	}
	if progress[6].CallDelta == nil || string(progress[6].CallDelta.Arguments) != `"kernel-smoke"}` {
		t.Errorf("progress[6] = %+v", progress[6])
	}

	resp := out.Response
	if resp.Private != nil {
		t.Errorf("Private = %+v, want nil (encrypted_content ignored in #2896)", resp.Private)
	}
	if len(resp.Items) != 3 {
		t.Fatalf("len(Items) = %d, want 3", len(resp.Items))
	}
	// Item 0: reasoning (summary followed by content).
	rItem := resp.Items[0].Content
	if rItem == nil || rItem.Kind != session.ResponseContentReasoning || len(rItem.Parts) != 2 {
		t.Fatalf("Items[0] = %+v", resp.Items[0])
	}
	if *rItem.Parts[0].Text != "Plan: call tool." || *rItem.Parts[1].Text != "Need codeword." {
		t.Errorf("reasoning parts = %q, %q", *rItem.Parts[0].Text, *rItem.Parts[1].Text)
	}
	// Item 1: output text.
	if resp.Items[1].Content == nil || resp.Items[1].Content.Kind != session.ResponseContentOutput || *resp.Items[1].Content.Parts[0].Text != "Looking up " {
		t.Errorf("Items[1] = %+v", resp.Items[1])
	}
	// Item 2: function_call.
	call := resp.Items[2].Call
	if call == nil || call.ProviderCallID != "call_abc" || call.Name != "lookup_codeword" || string(call.Arguments) != `{"topic":"kernel-smoke"}` {
		t.Errorf("Items[2] = %+v", resp.Items[2])
	}

	// SelectedRoute omitted when empty.
	if out.Usage == nil || out.Usage.Buckets[0].SelectedRoute != nil {
		t.Errorf("expected nil SelectedRoute, got %+v", out.Usage)
	}
	assertInt64Ptr(t, "Reasoning", out.Usage.Buckets[0].Counters.Reasoning, 12)
	if out.Usage.Buckets[0].Counters.CacheWrite != nil {
		t.Errorf("expected nil CacheWrite when absent, got %d", *out.Usage.Buckets[0].Counters.CacheWrite)
	}
}

func TestTranslateCompletedRefusal(t *testing.T) {
	var progress []modelexec.Progress
	out, err := translateSSEFixture(loadFixture(t, "completed_refusal.sse"), "gpt-4.1-mini", "", func(p modelexec.Progress) {
		progress = append(progress, p)
	})
	if err != nil {
		t.Fatalf("translateSSEFixture: %v", err)
	}
	if out.Response == nil {
		t.Fatalf("expected Response, got %+v", out)
	}
	if out.Response.Terminal != session.ResponseTerminalRefusal {
		t.Errorf("Terminal = %q, want %q", out.Response.Terminal, session.ResponseTerminalRefusal)
	}
	if out.Usage != nil {
		t.Errorf("expected nil Usage when absent, got %+v", out.Usage)
	}
	if len(progress) != 1 || progress[0].ContentDelta == nil || progress[0].ContentDelta.Kind != session.ResponseContentRefusal {
		t.Errorf("progress = %+v", progress)
	}
}

func TestTranslateIncomplete(t *testing.T) {
	t.Run("max_output_tokens_omits_incomplete_call", func(t *testing.T) {
		out, err := translateSSEFixture(loadFixture(t, "incomplete_limit.sse"), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Response == nil || out.Failure != nil {
			t.Fatalf("expected Response, got %+v", out)
		}
		resp := out.Response
		if resp.Terminal != session.ResponseTerminalLimit {
			t.Errorf("Terminal = %q, want %q", resp.Terminal, session.ResponseTerminalLimit)
		}
		if resp.ProviderStopReason == nil || *resp.ProviderStopReason != "incomplete:max_output_tokens" {
			t.Errorf("ProviderStopReason = %v, want incomplete:max_output_tokens", resp.ProviderStopReason)
		}
		if len(resp.Items) != 2 {
			t.Fatalf("len(Items) = %d, want 2 (output + completed call; truncated call omitted)", len(resp.Items))
		}
		if resp.Items[1].Call == nil || resp.Items[1].Call.ProviderCallID != "call_done" {
			t.Errorf("Items[1] = %+v, want call_done", resp.Items[1])
		}
		if out.Usage == nil {
			t.Fatal("expected Usage on incomplete response")
		}
		assertInt64Ptr(t, "Output", out.Usage.Buckets[0].Counters.Output, 256)
	})

	t.Run("content_filter", func(t *testing.T) {
		sse := "data: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_cf\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"content_filter\"},\"output\":[]}}\n\n"
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Response == nil || out.Response.Terminal != session.ResponseTerminalRefusal {
			t.Fatalf("Terminal = %+v, want refusal", out.Response)
		}
		if *out.Response.ProviderStopReason != "incomplete:content_filter" {
			t.Errorf("ProviderStopReason = %q", *out.Response.ProviderStopReason)
		}
	})

	t.Run("unknown_or_unsafe_reason", func(t *testing.T) {
		sse := "data: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_oth\",\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"bad reason with space\\nsecret\"},\"output\":[]}}\n\n"
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Response == nil || out.Response.Terminal != session.ResponseTerminalOther {
			t.Fatalf("Terminal = %+v, want other", out.Response)
		}
		if *out.Response.ProviderStopReason != "incomplete" {
			t.Errorf("ProviderStopReason = %q, want %q", *out.Response.ProviderStopReason, "incomplete")
		}
	})
}

func TestTranslateFailuresAndSanitization(t *testing.T) {
	t.Run("response_failed", func(t *testing.T) {
		out, err := translateSSEFixture(loadFixture(t, "failed_stream.sse"), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Failure == nil || out.Response != nil {
			t.Fatalf("expected Failure, got %+v", out)
		}
		if out.Failure.Class != session.InvocationFailureOther {
			t.Errorf("Class = %q, want other", out.Failure.Class)
		}
		if out.Failure.Explanation == nil || *out.Failure.Explanation != "openai-responses stream failed (code: invalid_request_error)" {
			t.Errorf("Explanation = %v", out.Failure.Explanation)
		}
		if strings.Contains(*out.Failure.Explanation, "sk-never-echo-me") {
			t.Fatal("secret leaked into Explanation")
		}
		if out.Failure.Evidence == nil || out.Failure.Evidence.Correlation == nil || *out.Failure.Evidence.Correlation != "resp_fail_005" {
			t.Errorf("Evidence = %+v", out.Failure.Evidence)
		}
	})

	t.Run("sse_error", func(t *testing.T) {
		out, err := translateSSEFixture(loadFixture(t, "sse_error.sse"), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureOther {
			t.Fatalf("expected InvocationFailureOther, got %+v", out)
		}
		if out.Failure.Explanation == nil || *out.Failure.Explanation != "openai-responses stream error (code: rate_limit_exceeded)" {
			t.Errorf("Explanation = %v", out.Failure.Explanation)
		}
		if strings.Contains(*out.Failure.Explanation, "sk-never-echo-me") {
			t.Fatal("secret leaked into Explanation")
		}
	})

	t.Run("unknown_error_code_not_echoed", func(t *testing.T) {
		sse := "data: {\"type\":\"error\",\"code\":\"sk-secret-code\",\"message\":\"boom\"}\n\n"
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Failure == nil || *out.Failure.Explanation != "openai-responses stream error" {
			t.Errorf("Explanation = %+v, want sanitized closed string", out.Failure)
		}
	})

	t.Run("truncated_eof", func(t *testing.T) {
		out, err := translateSSEFixture(loadFixture(t, "truncated_eof.sse"), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureTransport {
			t.Fatalf("expected InvocationFailureTransport, got %+v", out)
		}
		if *out.Failure.Explanation != "openai-responses stream ended without terminal event" {
			t.Errorf("Explanation = %q", *out.Failure.Explanation)
		}
		if out.Failure.Evidence == nil || *out.Failure.Evidence.Correlation != "resp_eof_007" {
			t.Errorf("Evidence = %+v", out.Failure.Evidence)
		}
	})

	t.Run("duplicate_call_ids_fail_closed", func(t *testing.T) {
		sse := `data: {"type":"response.completed","response":{"id":"resp_dup","status":"completed","output":[{"id":"fc1","type":"function_call","status":"completed","call_id":"call_dup","name":"a","arguments":"{}"},{"id":"fc2","type":"function_call","status":"completed","call_id":"call_dup","name":"b","arguments":"{}"}],"usage":{"input_tokens":7,"output_tokens":3}}}` + "\n\n"
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Response != nil || out.Failure == nil || out.Failure.Class != session.InvocationFailureOther {
			t.Fatalf("expected InvocationFailureOther on duplicate call IDs, got %+v", out)
		}
		if out.Usage == nil {
			t.Fatal("expected Usage preserved when buildModelResponse fails")
		}
	})

	t.Run("empty_call_id_or_name_fails_closed", func(t *testing.T) {
		cases := []struct {
			name string
			sse  string
		}{
			{
				name: "empty_call_id",
				sse:  `data: {"type":"response.completed","response":{"id":"resp_empty_id","status":"completed","output":[{"id":"fc1","type":"function_call","status":"completed","call_id":"","name":"lookup","arguments":"{}"}]}}` + "\n\n",
			},
			{
				name: "empty_name",
				sse:  `data: {"type":"response.completed","response":{"id":"resp_empty_name","status":"completed","output":[{"id":"fc1","type":"function_call","status":"completed","call_id":"call_1","name":"","arguments":"{}"}]}}` + "\n\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out, err := translateSSEFixture(strings.NewReader(tc.sse), "gpt-4.1-mini", "", nil)
				if err != nil {
					t.Fatalf("translateSSEFixture: %v", err)
				}
				if out.Response != nil || out.Failure == nil || out.Failure.Class != session.InvocationFailureOther {
					t.Fatalf("expected InvocationFailureOther, got %+v", out)
				}
			})
		}
	})
}

func TestTranslateTerminalRefusalVsMixedNormal(t *testing.T) {
	t.Run("refusal_plus_output_is_normal_and_preserves_order", func(t *testing.T) {
		sse := `data: {"type":"response.completed","response":{"id":"resp_mix_1","status":"completed","output":[{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"part a"},{"type":"refusal","refusal":"cannot do b"},{"type":"output_text","text":"part c"}]}]}}` + "\n\n"
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Response == nil || out.Response.Terminal != session.ResponseTerminalNormal {
			t.Fatalf("Terminal = %+v, want normal", out.Response)
		}
		if len(out.Response.Items) != 3 {
			t.Fatalf("len(Items) = %d, want 3 (output, refusal, output)", len(out.Response.Items))
		}
		if out.Response.Items[0].Content.Kind != session.ResponseContentOutput ||
			out.Response.Items[1].Content.Kind != session.ResponseContentRefusal ||
			out.Response.Items[2].Content.Kind != session.ResponseContentOutput {
			t.Errorf("unexpected item kinds: %+v", out.Response.Items)
		}
	})

	t.Run("refusal_plus_tool_call_is_normal", func(t *testing.T) {
		sse := `data: {"type":"response.completed","response":{"id":"resp_mix_2","status":"completed","output":[{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":"partial refusal"}]},{"id":"fc1","type":"function_call","status":"completed","call_id":"call_1","name":"lookup","arguments":"{}"}]}}` + "\n\n"
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", "", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Response == nil || out.Response.Terminal != session.ResponseTerminalNormal {
			t.Fatalf("Terminal = %+v, want normal", out.Response)
		}
	})
}

func mustUnmarshalResponse(t *testing.T, raw string) responses.Response {
	t.Helper()
	var resp responses.Response
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("json.Unmarshal(Response): %v", err)
	}
	return resp
}

func TestTranslateResponseBoundsAndUTF8FailClosed(t *testing.T) {
	badUTF8 := string([]byte{0xff, 0xfe})

	var bigSummary strings.Builder
	bigSummary.WriteString(`{"id":"r_reason_lim","status":"completed","output":[{"id":"rs_1","type":"reasoning","status":"completed","summary":[`)
	for i := range maxResponseContentParts + 1 {
		if i > 0 {
			bigSummary.WriteByte(',')
		}
		bigSummary.WriteString(`{"type":"summary_text","text":"x"}`)
	}
	bigSummary.WriteString(`]}]}`)

	cases := []struct {
		name     string
		resp     responses.Response
		wantExpl string
	}{
		{
			name:     "output_item_limit",
			resp:     responses.Response{ID: "r_lim", Output: make([]responses.ResponseOutputItemUnion, maxResponseOutputItems+1)},
			wantExpl: "openai-responses response exceeded output item limit",
		},
		{
			name: "content_part_limit",
			resp: responses.Response{
				ID: "r_parts",
				Output: []responses.ResponseOutputItemUnion{{
					Type:    "message",
					Content: make([]responses.ResponseOutputMessageContentUnion, maxResponseContentParts+1),
				}},
			},
			wantExpl: "openai-responses response exceeded content part limit",
		},
		{
			name:     "reasoning_part_limit",
			resp:     mustUnmarshalResponse(t, bigSummary.String()),
			wantExpl: "openai-responses response exceeded reasoning part limit",
		},
		{
			name: "invalid_output_text_utf8",
			resp: responses.Response{
				ID: "r_bad_txt",
				Output: []responses.ResponseOutputItemUnion{{
					Type:    "message",
					Content: []responses.ResponseOutputMessageContentUnion{{Type: "output_text", Text: badUTF8}},
				}},
			},
			wantExpl: "openai-responses response contained invalid text UTF-8",
		},
		{
			name: "invalid_refusal_utf8",
			resp: responses.Response{
				ID: "r_bad_ref",
				Output: []responses.ResponseOutputItemUnion{{
					Type:    "message",
					Content: []responses.ResponseOutputMessageContentUnion{{Type: "refusal", Refusal: badUTF8}},
				}},
			},
			wantExpl: "openai-responses response contained invalid refusal UTF-8",
		},
		{
			name: "invalid_call_utf8",
			resp: responses.Response{
				ID: "r_bad_call",
				Output: []responses.ResponseOutputItemUnion{{
					Type:   "function_call",
					Status: "completed",
					CallID: badUTF8,
					Name:   "tool",
				}},
			},
			wantExpl: "openai-responses response contained invalid tool call UTF-8",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mr, fail := buildModelResponse(tc.resp, tc.resp.ID, false)
			if mr != nil || fail == nil {
				t.Fatalf("expected failure, got mr=%+v fail=%+v", mr, fail)
			}
			if fail.Class != session.InvocationFailureOther {
				t.Errorf("Class = %q, want other", fail.Class)
			}
			if fail.Explanation == nil || *fail.Explanation != tc.wantExpl {
				t.Errorf("Explanation = %v, want %q", fail.Explanation, tc.wantExpl)
			}
		})
	}
}

func TestTranslateOutOfRangeWireIndices(t *testing.T) {
	tr := newStreamTranslator("gpt-4.1-mini", "")
	var emitted int
	emit := func(modelexec.Progress) { emitted++ }

	events := []responses.ResponseStreamEventUnion{
		{Type: "response.output_text.delta", OutputIndex: -1, ContentIndex: 0, Delta: "neg"},
		{Type: "response.output_text.delta", OutputIndex: maxWireIndex + 1, ContentIndex: 0, Delta: "huge"},
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: maxWireIndex + 1, Delta: "huge-part"},
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: ""},
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: string([]byte{0xff})},
		{Type: "response.function_call_arguments.delta", OutputIndex: -5, Delta: "{}"},
		{Type: "response.output_item.added", OutputIndex: maxWireIndex + 10, Item: responses.ResponseOutputItemUnion{Type: "function_call", CallID: "c", Name: "n"}},
	}
	for _, ev := range events {
		tr.processEvent(ev, emit)
	}
	if emitted != 0 {
		t.Errorf("emitted = %d, want 0 for invalid/out-of-range deltas", emitted)
	}
}

func TestMapUsage(t *testing.T) {
	t.Run("absent_usage", func(t *testing.T) {
		var resp responses.Response
		if err := json.Unmarshal([]byte(`{"id":"r1","status":"completed"}`), &resp); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if got := mapUsage(resp, "m", "r"); got != nil {
			t.Errorf("got %+v, want nil", got)
		}
	})

	t.Run("empty_usage_object_preserves_unknown_nil", func(t *testing.T) {
		var resp responses.Response
		if err := json.Unmarshal([]byte(`{"id":"r1","usage":{}}`), &resp); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		got := mapUsage(resp, "m", "")
		if got == nil || len(got.Buckets) != 1 {
			t.Fatalf("got %+v", got)
		}
		c := got.Buckets[0].Counters
		if c.Input != nil || c.Output != nil || c.CacheRead != nil || c.CacheWrite != nil || c.Reasoning != nil {
			t.Errorf("expected all nil counters, got %+v", c)
		}
	})

	t.Run("explicit_zero_vs_negative_and_cache_write_clamp", func(t *testing.T) {
		var resp responses.Response
		raw := `{"id":"r1","usage":{"input_tokens":10,"output_tokens":0,"input_tokens_details":{"cached_tokens":-5,"cache_write_tokens":99},"output_tokens_details":{"reasoning_tokens":0}}}`
		if err := json.Unmarshal([]byte(raw), &resp); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		got := mapUsage(resp, "m", "route")
		if got == nil {
			t.Fatal("expected non-nil UsageReport")
		}
		c := got.Buckets[0].Counters
		assertInt64Ptr(t, "Input", c.Input, 10)
		assertInt64Ptr(t, "Output", c.Output, 0)
		if c.CacheRead != nil {
			t.Errorf("negative cached_tokens should be omitted, got %d", *c.CacheRead)
		}
		assertInt64Ptr(t, "CacheWrite clamped to Input", c.CacheWrite, 10)
		assertInt64Ptr(t, "Reasoning explicit zero", c.Reasoning, 0)
	})

	t.Run("cache_write_omitted_without_input_tokens", func(t *testing.T) {
		var resp responses.Response
		raw := `{"id":"r1","usage":{"output_tokens":5,"input_tokens_details":{"cache_write_tokens":3}}}`
		if err := json.Unmarshal([]byte(raw), &resp); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		got := mapUsage(resp, "m", "")
		if got.Buckets[0].Counters.CacheWrite != nil {
			t.Errorf("expected nil CacheWrite without Input, got %d", *got.Buckets[0].Counters.CacheWrite)
		}
	})
}

func TestSanitizeCorrelationID(t *testing.T) {
	valid := []string{"resp_123", "req-abc.def_01", strings.Repeat("a", maxCorrelationIDBytes)}
	for _, id := range valid {
		if got := sanitizeCorrelationID(id); got != id {
			t.Errorf("sanitizeCorrelationID(%q) = %q, want unchanged", id, got)
		}
	}
	invalid := []string{
		"",
		strings.Repeat("a", maxCorrelationIDBytes+1),
		"resp with space",
		"resp\ninjection",
		"resp\x00null",
		"resp/slash",
		"resp:colon",
		"resp_日本語",
	}
	for _, id := range invalid {
		if got := sanitizeCorrelationID(id); got != "" {
			t.Errorf("sanitizeCorrelationID(%q) = %q, want empty", id, got)
		}
	}
}

type fakeTimeoutErr struct{ timeout bool }

func (fakeTimeoutErr) Error() string   { return "secret-url https://example.com/?token=leak" }
func (e fakeTimeoutErr) Timeout() bool { return e.timeout }
func (fakeTimeoutErr) Temporary() bool { return false }

func TestClassifyStreamError(t *testing.T) {
	mkAPI := func(status int, reqID string) error {
		hdr := make(http.Header)
		if reqID != "" {
			hdr.Set("X-Request-ID", reqID)
		}
		return &oai.Error{
			StatusCode: status,
			Message:    "secret sk-sentinel-leak",
			Response:   &http.Response{StatusCode: status, Header: hdr},
		}
	}

	cases := []struct {
		name      string
		err       error
		respID    string
		wantClass session.InvocationFailureClass
		wantExpl  string
		wantCorr  string
	}{
		{
			name:      "byte_limit",
			err:       &http.MaxBytesError{Limit: 128},
			respID:    "resp_lim",
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses response exceeded byte limit",
			wantCorr:  "resp_lim",
		},
		{
			name:      "http_401",
			err:       mkAPI(http.StatusUnauthorized, "req_401"),
			wantClass: session.InvocationFailureOther,
			wantExpl:  "openai-responses HTTP 401",
			wantCorr:  "req_401",
		},
		{
			name:      "http_429_transport",
			err:       mkAPI(http.StatusTooManyRequests, "req_429"),
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses HTTP 429",
			wantCorr:  "req_429",
		},
		{
			name:      "http_500_invalid_req_id_dropped",
			err:       mkAPI(http.StatusInternalServerError, "bad\nreq id"),
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses HTTP 500",
			wantCorr:  "",
		},
		{
			name: "sdk_stream_error_known_code",
			err: &ssestream.StreamError{
				Event: ssestream.Event{Data: []byte(`{"error":{"code":"server_error","message":"sk-sentinel-leak"}}`)},
			},
			respID:    "resp_se",
			wantClass: session.InvocationFailureOther,
			wantExpl:  "openai-responses stream error (code: server_error)",
			wantCorr:  "resp_se",
		},
		{
			name:      "deadline_exceeded",
			err:       context.DeadlineExceeded,
			wantClass: session.InvocationFailureTimeout,
			wantExpl:  "openai-responses request timed out",
		},
		{
			name:      "net_timeout",
			err:       fakeTimeoutErr{timeout: true},
			wantClass: session.InvocationFailureTimeout,
			wantExpl:  "openai-responses request timed out",
		},
		{
			name:      "net_non_timeout",
			err:       fakeTimeoutErr{timeout: false},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
		},
		{
			name:      "generic_error_sanitized",
			err:       errors.New("dial tcp 1.2.3.4:443?api_key=sk-sentinel-leak"),
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := classifyStreamError(tc.err, tc.respID)
			if f.Class != tc.wantClass {
				t.Errorf("Class = %q, want %q", f.Class, tc.wantClass)
			}
			if f.Explanation == nil || *f.Explanation != tc.wantExpl {
				t.Errorf("Explanation = %v, want %q", f.Explanation, tc.wantExpl)
			}
			if strings.Contains(*f.Explanation, "sk-sentinel-leak") || strings.Contains(*f.Explanation, "token=leak") {
				t.Fatal("secret leaked into Explanation")
			}
			gotCorr := ""
			if f.Evidence != nil && f.Evidence.Correlation != nil {
				gotCorr = *f.Evidence.Correlation
			}
			if gotCorr != tc.wantCorr {
				t.Errorf("Correlation = %q, want %q", gotCorr, tc.wantCorr)
			}
		})
	}
}

func assertInt64Ptr(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil {
		t.Errorf("%s = nil, want %d", name, want)
		return
	}
	if *got != want {
		t.Errorf("%s = %d, want %d", name, *got, want)
	}
}
