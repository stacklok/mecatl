package kernel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	oai "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/packages/ssestream"
	"github.com/openai/openai-go/v4/responses"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

func translateSSEFixture(r io.Reader, model string, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	tr := newStreamTranslator(model)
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
	out, err := translateSSEFixture(loadFixture(t, "completed_text.sse"), "gpt-4.1-mini", func(p modelexec.Progress) {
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
	for i, item := range resp.Items {
		if item.Private != nil {
			t.Errorf("Items[%d].Private = %+v, want nil", i, item.Private)
		}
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
	if b.SelectedRoute != nil {
		t.Errorf("SelectedRoute = %q, want nil", *b.SelectedRoute)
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
	out, err := translateSSEFixture(loadFixture(t, "completed_reasoning_and_call.sse"), "o4-mini", func(p modelexec.Progress) {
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
	for i, item := range resp.Items {
		if item.Private != nil {
			t.Errorf("Items[%d].Private = %+v, want nil (encrypted_content not captured yet)", i, item.Private)
		}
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
	out, err := translateSSEFixture(loadFixture(t, "completed_refusal.sse"), "gpt-4.1-mini", func(p modelexec.Progress) {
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
		out, err := translateSSEFixture(loadFixture(t, "incomplete_limit.sse"), "gpt-4.1-mini", nil)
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
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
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
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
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
		out, err := translateSSEFixture(loadFixture(t, "failed_stream.sse"), "gpt-4.1-mini", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Failure == nil || out.Response != nil {
			t.Fatalf("expected Failure, got %+v", out)
		}
		if out.Failure.Class != session.InvocationFailureInvalidRequest {
			t.Errorf("Class = %q, want invalid-request", out.Failure.Class)
		}
		if out.FailureMetadata == nil || *out.FailureMetadata != (modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}) {
			t.Errorf("FailureMetadata = %+v, want permanent/healthy", out.FailureMetadata)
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
		out, err := translateSSEFixture(loadFixture(t, "sse_error.sse"), "gpt-4.1-mini", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureRateLimit {
			t.Fatalf("expected InvocationFailureRateLimit, got %+v", out)
		}
		wantMeta := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}
		if out.FailureMetadata == nil || *out.FailureMetadata != wantMeta {
			t.Errorf("FailureMetadata = %+v, want %+v", out.FailureMetadata, wantMeta)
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
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureOther || *out.Failure.Explanation != "openai-responses stream error" {
			t.Errorf("Failure = %+v, want other + sanitized closed string", out.Failure)
		}
		if out.FailureMetadata == nil || *out.FailureMetadata != (modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}) {
			t.Errorf("FailureMetadata = %+v, want unknown/healthy", out.FailureMetadata)
		}
	})

	t.Run("truncated_eof", func(t *testing.T) {
		out, err := translateSSEFixture(loadFixture(t, "truncated_eof.sse"), "gpt-4.1-mini", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureTransport {
			t.Fatalf("expected InvocationFailureTransport, got %+v", out)
		}
		wantMeta := modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			TransportKind:     modelexec.TransportFailureUnexpectedEOF,
		}
		if out.FailureMetadata == nil || *out.FailureMetadata != wantMeta {
			t.Errorf("FailureMetadata = %+v, want %+v", out.FailureMetadata, wantMeta)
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
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Response != nil || out.Failure == nil || out.Failure.Class != session.InvocationFailureOther {
			t.Fatalf("expected InvocationFailureOther on duplicate call IDs, got %+v", out)
		}
		if out.FailureMetadata == nil || *out.FailureMetadata != (modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}) {
			t.Errorf("FailureMetadata = %+v, want unknown/healthy", out.FailureMetadata)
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
				out, err := translateSSEFixture(strings.NewReader(tc.sse), "gpt-4.1-mini", nil)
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
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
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
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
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
	tr := newStreamTranslator("gpt-4.1-mini")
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
		if got := mapUsage(resp, "m"); got != nil {
			t.Errorf("got %+v, want nil", got)
		}
	})

	t.Run("empty_usage_object_preserves_unknown_nil", func(t *testing.T) {
		var resp responses.Response
		if err := json.Unmarshal([]byte(`{"id":"r1","usage":{}}`), &resp); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		got := mapUsage(resp, "m")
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
		got := mapUsage(resp, "m")
		if got == nil {
			t.Fatal("expected non-nil UsageReport")
		}
		if got.Buckets[0].SelectedRoute != nil {
			t.Errorf("SelectedRoute = %q, want nil", *got.Buckets[0].SelectedRoute)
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
		got := mapUsage(resp, "m")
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
		wantMeta  modelexec.FailureMetadata
	}{
		{
			name:      "byte_limit",
			err:       &http.MaxBytesError{Limit: 128},
			respID:    "resp_lim",
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses response exceeded byte limit",
			wantCorr:  "resp_lim",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent},
		},
		{
			name:      "redirect_refused",
			err:       &url.Error{Op: "Post", URL: "https://example.test?token=leak", Err: errRedirectRefused},
			respID:    "resp_redir",
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses redirect refused",
			wantCorr:  "resp_redir",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent},
		},
		{
			name:      "http_401",
			err:       mkAPI(http.StatusUnauthorized, "req_401"),
			wantClass: session.InvocationFailureAuth,
			wantExpl:  "openai-responses HTTP 401",
			wantCorr:  "req_401",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent, HTTPStatus: 401},
		},
		{
			name:      "http_429_rate_limit",
			err:       mkAPI(http.StatusTooManyRequests, "req_429"),
			wantClass: session.InvocationFailureRateLimit,
			wantExpl:  "openai-responses HTTP 429",
			wantCorr:  "req_429",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, HTTPStatus: 429},
		},
		{
			name:      "http_500_invalid_req_id_dropped",
			err:       mkAPI(http.StatusInternalServerError, "bad\nreq id"),
			wantClass: session.InvocationFailureUpstream,
			wantExpl:  "openai-responses HTTP 500",
			wantCorr:  "",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, HTTPStatus: 500},
		},
		{
			name: "sdk_stream_error_known_code",
			err: &ssestream.StreamError{
				Event: ssestream.Event{Data: []byte(`{"error":{"code":"server_error","message":"sk-sentinel-leak"}}`)},
			},
			respID:    "resp_se",
			wantClass: session.InvocationFailureUpstream,
			wantExpl:  "openai-responses stream error (code: server_error)",
			wantCorr:  "resp_se",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true},
		},
		{
			name: "sdk_stream_error_context_overflow_overrides_server_error",
			err: &ssestream.StreamError{
				Event: ssestream.Event{Data: []byte(`{"error":{"code":"server_error","message":"prompt exceeds the token limit sk-sentinel-leak"}}`)},
			},
			respID:    "resp_ovf",
			wantClass: session.InvocationFailureContextOverflow,
			wantExpl:  "openai-responses stream error (code: server_error)",
			wantCorr:  "resp_ovf",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent},
		},
		{
			name:      "deadline_exceeded",
			err:       context.DeadlineExceeded,
			wantClass: session.InvocationFailureTimeout,
			wantExpl:  "openai-responses request timed out",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true},
		},
		{
			name:      "net_timeout",
			err:       fakeTimeoutErr{timeout: true},
			wantClass: session.InvocationFailureTimeout,
			wantExpl:  "openai-responses request timed out",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true},
		},
		{
			name:      "dial_timeout_prefers_timeout_over_connect",
			err:       &url.Error{Op: "Post", URL: "https://api.example", Err: &net.OpError{Op: "dial", Net: "tcp", Err: fakeTimeoutErr{timeout: true}}},
			wantClass: session.InvocationFailureTimeout,
			wantExpl:  "openai-responses request timed out",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true},
		},
		{
			name:      "json_syntax_error",
			err:       &json.SyntaxError{Offset: 12},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream JSON decode failed",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureDecode},
		},
		{
			name:      "json_type_error",
			err:       &json.UnmarshalTypeError{Value: "string"},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream JSON decode failed",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown, TransportKind: modelexec.TransportFailureDecode},
		},
		{
			name:      "unexpected_eof",
			err:       fmt.Errorf("stream read: %w", io.ErrUnexpectedEOF),
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureUnexpectedEOF},
		},
		{
			name:      "io_eof",
			err:       fmt.Errorf("stream read: %w", io.EOF),
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureUnexpectedEOF},
		},
		{
			name:      "dns_error",
			err:       &url.Error{Op: "Post", URL: "https://api.example", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "api.example"}}},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureDNS},
		},
		{
			name:      "tls_record_header_error",
			err:       &url.Error{Op: "Post", URL: "https://api.example", Err: tls.RecordHeaderError{Msg: "bad record"}},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureTLS},
		},
		{
			name:      "tls_certificate_verification_error",
			err:       &url.Error{Op: "Post", URL: "https://api.example", Err: &tls.CertificateVerificationError{Err: errors.New("verify failed")}},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureTLS},
		},
		{
			name:      "x509_certificate_invalid",
			err:       x509.CertificateInvalidError{Reason: x509.Expired},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureTLS},
		},
		{
			name:      "tls_certificate_verification_wrapping_certificate_invalid",
			err:       &url.Error{Op: "Post", URL: "https://api.example", Err: &tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Reason: x509.Expired}}},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureTLS},
		},
		{
			name:      "conn_reset",
			err:       &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureConnectionReset},
		},
		{
			name:      "epipe",
			err:       fmt.Errorf("write: %w", syscall.EPIPE),
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureConnectionReset},
		},
		{
			name:      "econnaborted",
			err:       fmt.Errorf("read: %w", syscall.ECONNABORTED),
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureConnectionReset},
		},
		{
			name:      "dial_connect_error",
			err:       &url.Error{Op: "Post", URL: "https://api.example", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true, TransportKind: modelexec.TransportFailureConnect},
		},
		{
			name:      "net_non_timeout",
			err:       fakeTimeoutErr{timeout: false},
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true},
		},
		{
			name:      "generic_error_sanitized",
			err:       errors.New("dial tcp 1.2.3.4:443?api_key=sk-sentinel-leak"),
			wantClass: session.InvocationFailureTransport,
			wantExpl:  "openai-responses stream transport error",
			wantMeta:  modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, meta := classifyStreamError(tc.err, tc.respID, nil)
			if f.Class != tc.wantClass {
				t.Errorf("Class = %q, want %q", f.Class, tc.wantClass)
			}
			if meta == nil || *meta != tc.wantMeta {
				t.Errorf("FailureMetadata = %+v, want %+v", meta, tc.wantMeta)
			}
			if meta != nil {
				if err := meta.Validate(); err != nil {
					t.Errorf("FailureMetadata.Validate() = %v", err)
				}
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

func TestClassifyStreamErrorLocalTLSMisconfigurationIsPermanentAndBreakerNeutral(t *testing.T) {
	const leakHost = "leak-host.example"
	leakCert := func() *x509.Certificate {
		return &x509.Certificate{Subject: pkix.Name{CommonName: leakHost}}
	}
	locals := []struct {
		name string
		err  error
	}{
		{"system_roots", x509.SystemRootsError{Err: errors.New("sk-sentinel-leak roots")}},
		{"unknown_authority", x509.UnknownAuthorityError{Cert: leakCert()}},
		{"hostname", x509.HostnameError{Certificate: leakCert(), Host: leakHost}},
	}
	for _, lc := range locals {
		wrappers := []struct {
			name string
			err  error
		}{
			{"bare", lc.err},
			{"url_error", &url.Error{Op: "Post", URL: "https://" + leakHost + "?token=leak", Err: lc.err}},
			{"tls_verification", &tls.CertificateVerificationError{Err: lc.err}},
			{"fmt_wrapped_tls_verification", fmt.Errorf("handshake: %w", &tls.CertificateVerificationError{Err: lc.err})},
			{"url_error_tls_verification", &url.Error{Op: "Post", URL: "https://" + leakHost, Err: &tls.CertificateVerificationError{Err: lc.err}}},
		}
		for _, w := range wrappers {
			t.Run(lc.name+"/"+w.name, func(t *testing.T) {
				f, meta := classifyStreamError(w.err, "resp_tls", nil)
				if f.Class != session.InvocationFailureTransport {
					t.Errorf("Class = %q, want transport", f.Class)
				}
				want := modelexec.FailureMetadata{
					RetryDisposition:  modelexec.RetryDispositionPermanent,
					ProviderUnhealthy: false,
					TransportKind:     modelexec.TransportFailureTLS,
				}
				if meta == nil || *meta != want {
					t.Errorf("FailureMetadata = %+v, want %+v", meta, want)
				}
				if meta != nil {
					if err := meta.Validate(); err != nil {
						t.Errorf("FailureMetadata.Validate() = %v", err)
					}
				}
				if f.Explanation == nil || *f.Explanation != explanationLocalTLS {
					t.Fatalf("Explanation = %v, want %q", f.Explanation, explanationLocalTLS)
				}
				for _, leak := range []string{leakHost, "sk-sentinel-leak", "token=leak"} {
					if strings.Contains(*f.Explanation, leak) {
						t.Errorf("Explanation leaked %q", leak)
					}
				}
			})
		}
	}
}

func TestClassifyStreamErrorTransientTLSStaysRetryableAndUnhealthy(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"record_header", tls.RecordHeaderError{Msg: "bad record"}},
		{"certificate_invalid", x509.CertificateInvalidError{Reason: x509.Expired}},
		{"verification_wrapping_certificate_invalid", &tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Reason: x509.Expired}}},
		{"verification_wrapping_arbitrary", &tls.CertificateVerificationError{Err: errors.New("verify failed")}},
		{"url_wrapped_verification_certificate_invalid", &url.Error{Op: "Post", URL: "https://api.example", Err: fmt.Errorf("handshake: %w", &tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Reason: x509.Expired}})}},
	}
	want := modelexec.FailureMetadata{
		RetryDisposition:  modelexec.RetryDispositionRetryable,
		ProviderUnhealthy: true,
		TransportKind:     modelexec.TransportFailureTLS,
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, meta := classifyStreamError(tc.err, "", nil)
			if f.Class != session.InvocationFailureTransport {
				t.Errorf("Class = %q, want transport", f.Class)
			}
			if meta == nil || *meta != want {
				t.Errorf("FailureMetadata = %+v, want %+v", meta, want)
			}
			if f.Explanation == nil || *f.Explanation != "openai-responses stream transport error" {
				t.Errorf("Explanation = %v", f.Explanation)
			}
		})
	}
}

func TestInBandProviderErrorClassificationAndOverflowPhrases(t *testing.T) {
	codeCases := []struct {
		code      string
		wantClass session.InvocationFailureClass
		wantMeta  modelexec.FailureMetadata
	}{
		{"rate_limit_exceeded", session.InvocationFailureRateLimit, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}},
		{"rate_limit_error", session.InvocationFailureRateLimit, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}},
		{"insufficient_quota", session.InvocationFailureQuota, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}},
		{"server_error", session.InvocationFailureUpstream, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}},
		{"engine_overloaded", session.InvocationFailureUpstream, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}},
		{"service_unavailable", session.InvocationFailureUpstream, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}},
		{"gateway_timeout", session.InvocationFailureTimeout, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}},
		{"timeout", session.InvocationFailureTimeout, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionRetryable, ProviderUnhealthy: true}},
		{"access_denied", session.InvocationFailureAuth, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}},
		{"model_not_found", session.InvocationFailureNotFound, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}},
		{"invalid_request_error", session.InvocationFailureInvalidRequest, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}},
		{"invalid_prompt", session.InvocationFailureInvalidRequest, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}},
		{"invalid_encrypted_content", session.InvocationFailureInvalidRequest, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}},
		{"content_filter", session.InvocationFailureContentPolicy, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}},
		{"content_policy_violation", session.InvocationFailureContentPolicy, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}},
		{"context_length_exceeded", session.InvocationFailureContextOverflow, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}},
		{"unrecognized_code", session.InvocationFailureOther, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}},
		{"", session.InvocationFailureOther, modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionUnknown}},
	}
	for _, tc := range codeCases {
		t.Run("sse_error/"+tc.code, func(t *testing.T) {
			sse := fmt.Sprintf("data: {\"type\":\"error\",\"code\":%q,\"message\":\"secret-msg-canary\"}\n\n", tc.code)
			out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
			if err != nil {
				t.Fatalf("translateSSEFixture: %v", err)
			}
			if out.Failure == nil || out.Failure.Class != tc.wantClass {
				t.Fatalf("Class = %+v, want %q", out.Failure, tc.wantClass)
			}
			if out.FailureMetadata == nil || *out.FailureMetadata != tc.wantMeta {
				t.Fatalf("FailureMetadata = %+v, want %+v", out.FailureMetadata, tc.wantMeta)
			}
			blob, _ := json.Marshal(out)
			if strings.Contains(string(blob), "secret-msg-canary") || strings.Contains(string(blob), "unrecognized_code") {
				t.Fatalf("Outcome leaked raw text: %s", string(blob))
			}
		})
		t.Run("response_failed/"+tc.code, func(t *testing.T) {
			sse := fmt.Sprintf("data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_f\",\"status\":\"failed\",\"error\":{\"code\":%q,\"message\":\"secret-msg-canary\"}}}\n\n", tc.code)
			out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
			if err != nil {
				t.Fatalf("translateSSEFixture: %v", err)
			}
			if out.Failure == nil || out.Failure.Class != tc.wantClass {
				t.Fatalf("Class = %+v, want %q", out.Failure, tc.wantClass)
			}
			if out.FailureMetadata == nil || *out.FailureMetadata != tc.wantMeta {
				t.Fatalf("FailureMetadata = %+v, want %+v", out.FailureMetadata, tc.wantMeta)
			}
			blob, _ := json.Marshal(out)
			if strings.Contains(string(blob), "secret-msg-canary") || strings.Contains(string(blob), "unrecognized_code") {
				t.Fatalf("Outcome leaked raw text: %s", string(blob))
			}
		})
	}

	overflowPhrases := []string{
		"Input exceeds the CONTEXT WINDOW for this model",
		"Maximum Context Length is 128000",
		"reached maximum context size",
		"request exceeds the token limit of 200k",
		"prompt exceeded the token limit",
	}
	for i, phrase := range overflowPhrases {
		t.Run(fmt.Sprintf("overflow_message_%d", i), func(t *testing.T) {
			sse := fmt.Sprintf("data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_ovf\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":%q}}}\n\n", phrase+" secret-canary")
			out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
			if err != nil {
				t.Fatalf("translateSSEFixture: %v", err)
			}
			if out.Failure == nil || out.Failure.Class != session.InvocationFailureContextOverflow {
				t.Fatalf("Class = %+v, want context-overflow", out.Failure)
			}
			wantMeta := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}
			if out.FailureMetadata == nil || *out.FailureMetadata != wantMeta {
				t.Fatalf("FailureMetadata = %+v, want %+v", out.FailureMetadata, wantMeta)
			}
			blob, _ := json.Marshal(out)
			if strings.Contains(string(blob), "secret-canary") {
				t.Fatalf("Outcome leaked canary: %s", string(blob))
			}
		})
	}
	t.Run("overflow_in_param", func(t *testing.T) {
		sse := `data: {"type":"error","code":"invalid_request_error","message":"rejected","param":"context_length exceeds the token limit"}` + "\n\n"
		out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
		if err != nil {
			t.Fatalf("translateSSEFixture: %v", err)
		}
		if out.Failure == nil || out.Failure.Class != session.InvocationFailureContextOverflow {
			t.Fatalf("Class = %+v, want context-overflow", out.Failure)
		}
	})
	t.Run("overflow_negative_near_miss_anchored", func(t *testing.T) {
		nearMisses := []struct {
			code      string
			message   string
			wantClass session.InvocationFailureClass
		}{
			{"rate_limit_exceeded", "You hit your per-minute token limit; retry shortly", session.InvocationFailureRateLimit},
			{"rate_limit_exceeded", "Too many tokens in request context; slow down", session.InvocationFailureRateLimit},
			{"server_error", "Transient context store failure while serving request", session.InvocationFailureUpstream},
			{"server_error", "Backend token limit tracker unavailable", session.InvocationFailureUpstream},
		}
		for i, nm := range nearMisses {
			t.Run(fmt.Sprintf("near_miss_%d", i), func(t *testing.T) {
				sse := fmt.Sprintf("data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_nm\",\"status\":\"failed\",\"error\":{\"code\":%q,\"message\":%q}}}\n\n", nm.code, nm.message)
				out, err := translateSSEFixture(strings.NewReader(sse), "gpt-4.1-mini", nil)
				if err != nil {
					t.Fatalf("translateSSEFixture: %v", err)
				}
				if out.Failure == nil || out.Failure.Class != nm.wantClass {
					t.Fatalf("Class = %+v, want %q (must not false-positive as context-overflow)", out.Failure, nm.wantClass)
				}
				if out.FailureMetadata == nil || out.FailureMetadata.RetryDisposition != modelexec.RetryDispositionRetryable || !out.FailureMetadata.ProviderUnhealthy {
					t.Fatalf("FailureMetadata = %+v, want retryable/unhealthy", out.FailureMetadata)
				}
			})
		}
	})
}

func TestParseRetryAfter(t *testing.T) {
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return fixedNow }

	cases := []struct {
		name   string
		values []string
		want   time.Duration
	}{
		{"absent", nil, 0},
		{"empty", []string{""}, 0},
		{"whitespace", []string{"   "}, 0},
		{"zero_seconds", []string{"0"}, 0},
		{"delay_seconds", []string{" 120 "}, 120 * time.Second},
		{"signed_plus_rejected", []string{"+5"}, 0},
		{"negative_rejected", []string{"-5"}, 0},
		{"float_rejected", []string{"1.5"}, 0},
		{"duration_overflow_saturates", []string{"9223372037"}, time.Duration(math.MaxInt64)},
		{"uint64_overflow_saturates", []string{"999999999999999999999999999"}, time.Duration(math.MaxInt64)},
		{"overflow_digits_with_trailing_junk_rejected", []string{"999999999999999999999999999abc"}, 0},
		{"http_date_future", []string{fixedNow.Add(90 * time.Second).Format(http.TimeFormat)}, 90 * time.Second},
		{"http_date_equal", []string{fixedNow.Format(http.TimeFormat)}, 0},
		{"http_date_past", []string{fixedNow.Add(-10 * time.Second).Format(http.TimeFormat)}, 0},
		{"http_date_far_future_saturates", []string{"Fri, 18 Dec 2500 12:00:00 GMT"}, time.Duration(math.MaxInt64)},
		{"malformed", []string{"soon"}, 0},
		{"multiple_headers_ignored", []string{"5", "10"}, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for _, v := range tc.values {
				h.Add("Retry-After", v)
			}
			if got := parseRetryAfter(h, nowFn); got != tc.want {
				t.Errorf("parseRetryAfter(%v) = %v, want %v", tc.values, got, tc.want)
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
