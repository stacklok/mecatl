package anthropic

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/session"
)

const testModel = "claude-sonnet-5"

func newTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(raw)
}

// invokeSSE serves body as one SSE response and runs a real Invoker against it.
func invokeSSE(t *testing.T, body string, emit func(modelexec.Progress)) modelexec.Outcome {
	t.Helper()
	srv := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	})
	inv := mustNew(t, WithAPIKey("sk-test"), WithBaseURL(srv.URL), WithHTTPClient(srv.Client()))
	out, err := inv.Invoke(context.Background(), buildTestRequest(t, requestFixtureConfig{model: testModel}), emit)
	if err != nil {
		t.Fatalf("Invoke err = %v", err)
	}
	return out
}

// decodeEvents parses the data lines of an SSE body into stream events,
// skipping ping and error frames as ssestream does.
func decodeEvents(t *testing.T, body string) []sdk.MessageStreamEventUnion {
	t.Helper()
	var out []sdk.MessageStreamEventUnion
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(nil, 32<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok || strings.Contains(data, `"type":"ping"`) {
			continue
		}
		var ev sdk.MessageStreamEventUnion
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatalf("decode %q: %v", data, err)
		}
		out = append(out, ev)
	}
	return out
}

func frame(event, data string) string { return "event: " + event + "\ndata: " + data + "\n\n" }

func jsonString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

func msgStart(id, usage string) string {
	return frame("message_start", `{"type":"message_start","message":{"id":"`+id+`","type":"message","role":"assistant","model":"served","content":[],"stop_reason":null,"usage":`+usage+`}}`)
}

func msgStartExtra(id, usage, extra string) string {
	return frame("message_start", `{"type":"message_start","message":{"id":"`+id+`","type":"message","role":"assistant","model":"served","content":[],"stop_reason":null,"usage":`+usage+`,`+extra+`}}`)
}

func blockStart(idx int, block string) string {
	return frame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, idx, block))
}

func blockDelta(idx int, delta string) string {
	return frame("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, idx, delta))
}

func blockStop(idx int) string {
	return frame("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, idx))
}

func textDelta(s string) string { return `{"type":"text_delta","text":` + jsonString(s) + `}` }

func textBlock(idx int, s string) string {
	return blockStart(idx, `{"type":"text","text":""}`) + blockDelta(idx, textDelta(s)) + blockStop(idx)
}

// msgDelta takes stop as raw JSON (a quoted string or null).
func msgDelta(stop, usage string) string {
	return frame("message_delta", `{"type":"message_delta","delta":{"stop_reason":`+stop+`,"stop_sequence":null},"usage":`+usage+`}`)
}

const msgStopFrame = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func endTurn() string { return msgDelta(`"end_turn"`, `{"output_tokens":3}`) + msgStopFrame }

func assertCounter(t *testing.T, name string, got, want *int64) {
	t.Helper()
	switch {
	case got == nil && want == nil:
	case got == nil || want == nil:
		t.Errorf("%s = %v, want %v", name, fmtCounter(got), fmtCounter(want))
	case *got != *want:
		t.Errorf("%s = %d, want %d", name, *got, *want)
	}
}

func fmtCounter(p *int64) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprint(*p)
}

func n(v int64) *int64 { return &v }

func singleBucket(t *testing.T, u *session.UsageReport) session.UsageBucket {
	t.Helper()
	if u == nil || u.State != session.UsageReportActive || len(u.Buckets) != 1 {
		t.Fatalf("Usage = %+v, want one active bucket", u)
	}
	b := u.Buckets[0]
	if b.SelectedRoute != nil {
		t.Errorf("SelectedRoute = %q, want nil", *b.SelectedRoute)
	}
	if b.SelectedModel == nil || *b.SelectedModel != testModel {
		t.Errorf("SelectedModel = %v, want %q (the request model)", b.SelectedModel, testModel)
	}
	return b
}

func assertFailure(t *testing.T, out modelexec.Outcome, class session.InvocationFailureClass, disposition modelexec.RetryDisposition, explanation string) {
	t.Helper()
	if out.Response != nil || out.Failure == nil {
		t.Fatalf("Outcome = %+v, want Failure", out)
	}
	if out.Failure.Class != class {
		t.Errorf("Class = %q, want %q", out.Failure.Class, class)
	}
	if out.FailureMetadata == nil || out.FailureMetadata.RetryDisposition != disposition {
		t.Errorf("FailureMetadata = %+v, want disposition %v", out.FailureMetadata, disposition)
	}
	if out.FailureMetadata != nil {
		if err := out.FailureMetadata.Validate(); err != nil {
			t.Errorf("FailureMetadata.Validate: %v", err)
		}
	}
	if explanation != "" && (out.Failure.Explanation == nil || *out.Failure.Explanation != explanation) {
		t.Errorf("Explanation = %v, want %q", deref(out.Failure.Explanation), explanation)
	}
}

func assertCorrelation(t *testing.T, ev *session.ObservedEvidence, want string) {
	t.Helper()
	if ev == nil || ev.Correlation == nil || *ev.Correlation != want {
		t.Errorf("Evidence = %+v, want correlation %q", ev, want)
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func partText(t *testing.T, item session.ResponseItem) string {
	t.Helper()
	if item.Content == nil {
		t.Fatalf("item %+v has no content", item)
	}
	var b strings.Builder
	for _, p := range item.Content.Parts {
		b.WriteString(*p.Text)
	}
	return b.String()
}

func assertPrivate(t *testing.T, item session.ResponseItem, kind, data string) {
	t.Helper()
	p := item.Private
	if p == nil || p.Adapter != Adapter || p.Kind != kind || p.Version != PrivateVersion || string(p.Data) != data {
		t.Errorf("Private = %+v, want %s/%s/v%d %q", p, Adapter, kind, PrivateVersion, data)
	}
}

func assertDisplayOnlyReasoning(t *testing.T, item session.ResponseItem, text string) {
	t.Helper()
	if item.Content == nil || item.Content.Kind != session.ResponseContentReasoning {
		t.Fatalf("item = %+v, want reasoning content", item)
	}
	if got := partText(t, item); got != text {
		t.Errorf("reasoning text = %q, want %q", got, text)
	}
	if item.Private != nil {
		t.Errorf("Private = %+v, want nil (display-only)", item.Private)
	}
}

func TestStreamFullTurnFixture(t *testing.T) {
	var progress []modelexec.Progress
	out := invokeSSE(t, loadFixture(t, "full_turn.sse"), func(p modelexec.Progress) { progress = append(progress, p) })
	if out.Failure != nil || out.Response == nil {
		t.Fatalf("Outcome = %+v (failure %v), want Response", out, out.Failure)
	}
	resp := out.Response
	if resp.Terminal != session.ResponseTerminalNormal || deref(resp.ProviderStopReason) != "tool_use" {
		t.Errorf("terminal = %q / %q, want normal / tool_use", resp.Terminal, deref(resp.ProviderStopReason))
	}
	if len(resp.Items) != 6 {
		t.Fatalf("Items = %d, want 6: %+v", len(resp.Items), resp.Items)
	}
	for i, item := range resp.Items {
		if err := item.Validate(); err != nil {
			t.Errorf("item %d Validate: %v", i, err)
		}
	}

	if k := resp.Items[0].Content.Kind; k != session.ResponseContentReasoning || partText(t, resp.Items[0]) != "Let me think." {
		t.Errorf("item 0 = %s %q", k, partText(t, resp.Items[0]))
	}
	assertPrivate(t, resp.Items[0], PrivateKindThinking, "SIG-SECRET-ONE")
	if c := resp.Items[1].Content; c.Kind != session.ResponseContentReasoning || len(c.Parts) != 0 {
		t.Errorf("item 1 (display omitted) content = %+v, want reasoning with no parts", c)
	}
	assertPrivate(t, resp.Items[1], PrivateKindThinking, "SIG-SECRET-OMITTED")
	if c := resp.Items[2].Content; c.Kind != session.ResponseContentReasoning || c.Parts != nil {
		t.Errorf("item 2 (redacted) content = %+v, want reasoning with nil parts", c)
	}
	assertPrivate(t, resp.Items[2], PrivateKindRedactedThinking, "REDACTED-SECRET-DATA")
	if k := resp.Items[3].Content.Kind; k != session.ResponseContentOutput || partText(t, resp.Items[3]) != "Hello world" || resp.Items[3].Private != nil {
		t.Errorf("item 3 = %s %q private=%v", k, partText(t, resp.Items[3]), resp.Items[3].Private)
	}
	wantCalls := []session.RequestedCall{
		{Name: "get_weather", Arguments: []byte(`{"city":"Paris"}`)},
		{Name: "noop", Arguments: []byte(`{}`)},
	}
	for i, want := range wantCalls {
		got := resp.Items[4+i].Call
		if got == nil || !reflect.DeepEqual(*got, want) {
			t.Errorf("item %d call = %+v, want %+v", 4+i, got, want)
		}
	}
	assertPrivate(t, resp.Items[4], PrivateKindToolUse, "toolu_01Weather")
	assertPrivate(t, resp.Items[5], PrivateKindToolUse, "toolu_02Noop")

	if resp.Evidence == nil || deref(resp.Evidence.Detail) != "anthropic-messages input_transformations: thinking_dropped=1, thinking_mismatch_allowed=2" {
		t.Errorf("Evidence.Detail = %v", resp.Evidence)
	}
	assertCorrelation(t, resp.Evidence, "msg_01FullTurn")

	b := singleBucket(t, out.Usage)
	assertCounter(t, "Input", b.Counters.Input, n(115))
	assertCounter(t, "CacheRead", b.Counters.CacheRead, n(100))
	assertCounter(t, "CacheWrite", b.Counters.CacheWrite, n(5))
	assertCounter(t, "Output", b.Counters.Output, n(50))
	assertCounter(t, "Reasoning", b.Counters.Reasoning, n(30))

	// Progress: reasoning and output deltas, call deltas, usage snapshots;
	// signatures and redacted data never appear.
	var reasoning, output []string
	var callArgs string
	var calls []modelexec.RequestedCallDelta
	var snaps []*session.UsageReport
	for _, p := range progress {
		switch {
		case p.ContentDelta != nil:
			d := p.ContentDelta
			if d.PartIndex != 0 {
				t.Errorf("PartIndex = %d, want 0", d.PartIndex)
			}
			switch d.Kind {
			case session.ResponseContentReasoning:
				if d.ItemIndex != 0 {
					t.Errorf("reasoning ItemIndex = %d, want 0", d.ItemIndex)
				}
				reasoning = append(reasoning, d.Text)
			case session.ResponseContentOutput:
				if d.ItemIndex != 3 {
					t.Errorf("output ItemIndex = %d, want 3", d.ItemIndex)
				}
				output = append(output, d.Text)
			}
			if strings.Contains(d.Text, "SECRET") {
				t.Errorf("ContentDelta leaked %q", d.Text)
			}
		case p.CallDelta != nil:
			calls = append(calls, *p.CallDelta)
			if p.CallDelta.ItemIndex == 4 {
				callArgs += string(p.CallDelta.Arguments)
			}
			if p.CallDelta.ItemIndex == 6 {
				t.Errorf("ignored server_tool_use block emitted %+v", p.CallDelta)
			}
		case p.UsageSnapshot != nil:
			snaps = append(snaps, p.UsageSnapshot)
		}
	}
	if strings.Join(reasoning, "|") != "Let me |think." {
		t.Errorf("reasoning deltas = %q", reasoning)
	}
	if strings.Join(output, "|") != "Hello| world" {
		t.Errorf("output deltas = %q", output)
	}
	if callArgs != `{"city":"Paris"}` {
		t.Errorf("call arg deltas = %q", callArgs)
	}
	if len(calls) < 2 || calls[0].ItemIndex != 4 || calls[0].Name != "get_weather" {
		t.Errorf("first call delta = %+v", calls)
	}
	if len(snaps) != 2 {
		t.Fatalf("usage snapshots = %d, want 2 (message_start, message_delta)", len(snaps))
	}
	first := singleBucket(t, snaps[0])
	assertCounter(t, "snapshot[0].Input", first.Counters.Input, n(115))
	assertCounter(t, "snapshot[0].Output", first.Counters.Output, n(1))
	assertCounter(t, "snapshot[0].Reasoning", first.Counters.Reasoning, nil)
	if !reflect.DeepEqual(*snaps[1], *out.Usage) {
		t.Errorf("final snapshot = %+v, want Outcome.Usage %+v", snaps[1], out.Usage)
	}
}

func TestStreamLimitTruncationFixture(t *testing.T) {
	out := invokeSSE(t, loadFixture(t, "limit_truncation.sse"), nil)
	if out.Failure != nil || out.Response == nil {
		t.Fatalf("Outcome = %+v (failure %v), want Response", out, out.Failure)
	}
	resp := out.Response
	if resp.Terminal != session.ResponseTerminalLimit || deref(resp.ProviderStopReason) != "max_tokens" {
		t.Errorf("terminal = %q / %q", resp.Terminal, deref(resp.ProviderStopReason))
	}
	if len(resp.Items) != 3 {
		t.Fatalf("Items = %+v, want signed thinking + text + display-only thinking", resp.Items)
	}
	if partText(t, resp.Items[0]) != "done " {
		t.Errorf("item 0 text = %q", partText(t, resp.Items[0]))
	}
	assertPrivate(t, resp.Items[0], PrivateKindThinking, "SIG-COMPLETE")
	if partText(t, resp.Items[1]) != "kept" {
		t.Errorf("item 1 text = %q", partText(t, resp.Items[1]))
	}
	assertDisplayOnlyReasoning(t, resp.Items[2], "unsigned")
	b := singleBucket(t, out.Usage)
	assertCounter(t, "Input", b.Counters.Input, n(7))
	assertCounter(t, "Output", b.Counters.Output, n(64))
}

func TestStreamStopReasonMapping(t *testing.T) {
	cases := []struct {
		stop     string // raw JSON
		terminal session.ResponseTerminalClass
		provider string
	}{
		{`"end_turn"`, session.ResponseTerminalNormal, "end_turn"},
		{`"stop_sequence"`, session.ResponseTerminalNormal, "stop_sequence"},
		{`"tool_use"`, session.ResponseTerminalNormal, "tool_use"},
		{`"max_tokens"`, session.ResponseTerminalLimit, "max_tokens"},
		{`"model_context_window_exceeded"`, session.ResponseTerminalLimit, "model_context_window_exceeded"},
		{`"refusal"`, session.ResponseTerminalRefusal, "refusal"},
		{`"pause_turn"`, session.ResponseTerminalOther, "pause_turn"},
		{`"some_future_reason"`, session.ResponseTerminalOther, "some_future_reason"},
		{`null`, session.ResponseTerminalOther, ""},
	}
	for _, tc := range cases {
		t.Run(tc.stop, func(t *testing.T) {
			body := msgStart("msg_stop", `{"input_tokens":1}`) + textBlock(0, "hi") + msgDelta(tc.stop, `{"output_tokens":1}`) + msgStopFrame
			out := invokeSSE(t, body, nil)
			if out.Response == nil {
				t.Fatalf("failure = %v", deref(out.Failure.Explanation))
			}
			if out.Response.Terminal != tc.terminal {
				t.Errorf("Terminal = %q, want %q", out.Response.Terminal, tc.terminal)
			}
			if out.Response.ProviderStopReason == nil || *out.Response.ProviderStopReason != tc.provider {
				t.Errorf("ProviderStopReason = %v, want non-nil %q", out.Response.ProviderStopReason, tc.provider)
			}
		})
	}
	t.Run("bare_refusal_without_content", func(t *testing.T) {
		out := invokeSSE(t, msgStart("msg_r", `{}`)+msgDelta(`"refusal"`, `{}`)+msgStopFrame, nil)
		if out.Response == nil || out.Response.Terminal != session.ResponseTerminalRefusal || len(out.Response.Items) != 0 {
			t.Fatalf("Outcome = %+v", out)
		}
		if out.Usage != nil {
			t.Errorf("Usage = %+v, want nil when no counter is known", out.Usage)
		}
	})
	t.Run("empty_text_block_dropped", func(t *testing.T) {
		out := invokeSSE(t, msgStart("msg_e", `{}`)+blockStart(0, `{"type":"text","text":""}`)+blockStop(0)+textBlock(1, "x")+endTurn(), nil)
		if out.Response == nil || len(out.Response.Items) != 1 || partText(t, out.Response.Items[0]) != "x" {
			t.Fatalf("Outcome = %+v", out)
		}
	})
}

func TestStreamIncompleteBlocksFailClosedOnNonLimit(t *testing.T) {
	cases := map[string]string{
		"unclosed_thinking":          blockStart(0, `{"type":"thinking","thinking":"x","signature":"sig"}`),
		"unclosed_unsigned_thinking": blockStart(0, `{"type":"thinking","thinking":"x","signature":""}`),
		"unclosed_redacted":          blockStart(0, `{"type":"redacted_thinking","data":"d"}`),
		"empty_redacted":             blockStart(0, `{"type":"redacted_thinking","data":""}`) + blockStop(0),
		"unclosed_tool_use":          blockStart(0, `{"type":"tool_use","id":"toolu_x","name":"x","input":{}}`),
	}
	for name, blocks := range cases {
		for _, stop := range []string{`"end_turn"`, `"refusal"`, `"pause_turn"`} {
			t.Run(name+"_"+stop, func(t *testing.T) {
				body := msgStart("msg_incomplete", `{"input_tokens":4}`) + blocks + msgDelta(stop, `{"output_tokens":2}`) + msgStopFrame
				out := invokeSSE(t, body, nil)
				assertFailure(t, out, session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "")
				if !strings.HasPrefix(deref(out.Failure.Explanation), "anthropic-messages response contained incomplete ") {
					t.Errorf("Explanation = %q", deref(out.Failure.Explanation))
				}
				assertCorrelation(t, out.Failure.Evidence, "msg_incomplete")
				assertCounter(t, "Usage.Output", singleBucket(t, out.Usage).Counters.Output, n(2))
			})
		}
	}
}

func TestStreamUnsignedThinking(t *testing.T) {
	t.Run("closed_with_text_kept_display_only", func(t *testing.T) {
		body := msgStart("msg_u1", `{"input_tokens":4}`) +
			blockStart(0, `{"type":"thinking","thinking":"","signature":""}`) +
			blockDelta(0, `{"type":"thinking_delta","thinking":"musing"}`) + blockStop(0) +
			textBlock(1, "answer") + endTurn()
		out := invokeSSE(t, body, nil)
		if out.Response == nil || out.Response.Terminal != session.ResponseTerminalNormal || len(out.Response.Items) != 2 {
			t.Fatalf("Outcome = %+v", out)
		}
		assertDisplayOnlyReasoning(t, out.Response.Items[0], "musing")
		if partText(t, out.Response.Items[1]) != "answer" {
			t.Errorf("item 1 text = %q", partText(t, out.Response.Items[1]))
		}
	})
	t.Run("closed_empty_omitted", func(t *testing.T) {
		body := msgStart("msg_u2", `{"input_tokens":4}`) +
			blockStart(0, `{"type":"thinking","thinking":"","signature":""}`) + blockStop(0) +
			textBlock(1, "answer") + endTurn()
		out := invokeSSE(t, body, nil)
		if out.Response == nil || len(out.Response.Items) != 1 || partText(t, out.Response.Items[0]) != "answer" {
			t.Fatalf("Outcome = %+v, want only the text item", out)
		}
	})
	t.Run("unclosed_on_max_tokens_dropped", func(t *testing.T) {
		body := msgStart("msg_u3", `{"input_tokens":4}`) +
			textBlock(0, "answer") +
			blockStart(1, `{"type":"thinking","thinking":"cut","signature":""}`) +
			msgDelta(`"max_tokens"`, `{"output_tokens":3}`) + msgStopFrame
		out := invokeSSE(t, body, nil)
		if out.Response == nil || out.Response.Terminal != session.ResponseTerminalLimit ||
			len(out.Response.Items) != 1 || partText(t, out.Response.Items[0]) != "answer" {
			t.Fatalf("Outcome = %+v, want limit response with only the text item", out)
		}
	})
	t.Run("unclosed_on_end_turn_fails_closed", func(t *testing.T) {
		body := msgStart("msg_u4", `{"input_tokens":4}`) +
			blockStart(0, `{"type":"thinking","thinking":"cut","signature":""}`) + endTurn()
		out := invokeSSE(t, body, nil)
		assertFailure(t, out, session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "")
	})
}

func TestStreamUsageAccounting(t *testing.T) {
	type counters struct{ input, cacheRead, cacheWrite, output, reasoning *int64 }
	cases := []struct {
		name         string
		start, delta string
		want         *counters // nil means Usage nil
	}{
		{"omitted_cache_stays_unknown", `{"input_tokens":10,"output_tokens":1}`, `{"output_tokens":5}`,
			&counters{input: n(10), output: n(5)}},
		{"explicit_zeros_known", `{"input_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":0}`, `{"output_tokens":0}`,
			&counters{input: n(0), cacheRead: n(0), cacheWrite: n(0), output: n(0)}},
		{"delta_omitting_input_keeps_start", `{"input_tokens":10,"cache_creation_input_tokens":2}`, `{"output_tokens":3}`,
			&counters{input: n(12), cacheWrite: n(2), output: n(3)}},
		{"delta_explicit_zero_overwrites", `{"input_tokens":10,"cache_read_input_tokens":4}`, `{"input_tokens":0,"output_tokens":3}`,
			&counters{input: n(4), cacheRead: n(4), output: n(3)}},
		{"delta_updates_cache", `{"input_tokens":1}`, `{"cache_read_input_tokens":8,"cache_creation_input_tokens":9,"output_tokens":3}`,
			&counters{input: n(18), cacheRead: n(8), cacheWrite: n(9), output: n(3)}},
		{"reasoning_from_thinking_tokens", `{"input_tokens":1,"output_tokens_details":{"thinking_tokens":2}}`, `{"output_tokens":3,"output_tokens_details":{"thinking_tokens":0}}`,
			&counters{input: n(1), output: n(3), reasoning: n(0)}},
		{"cache_without_input_keeps_input_unknown", `{"cache_read_input_tokens":9}`, `{}`,
			&counters{cacheRead: n(9)}},
		{"null_and_negative_ignored", `{"input_tokens":null,"output_tokens":-1}`, `{"output_tokens":4}`,
			&counters{output: n(4)}},
		{"input_overflow_stays_unknown", fmt.Sprintf(`{"input_tokens":%d,"cache_read_input_tokens":1}`, int64(math.MaxInt64)), `{}`,
			&counters{cacheRead: n(1)}},
		{"no_counters", `{}`, `{}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := invokeSSE(t, msgStart("msg_u", tc.start)+textBlock(0, "x")+msgDelta(`"end_turn"`, tc.delta)+msgStopFrame, nil)
			if out.Response == nil {
				t.Fatalf("failure = %v", deref(out.Failure.Explanation))
			}
			if tc.want == nil {
				if out.Usage != nil {
					t.Fatalf("Usage = %+v, want nil", out.Usage)
				}
				return
			}
			c := singleBucket(t, out.Usage).Counters
			assertCounter(t, "Input", c.Input, tc.want.input)
			assertCounter(t, "CacheRead", c.CacheRead, tc.want.cacheRead)
			assertCounter(t, "CacheWrite", c.CacheWrite, tc.want.cacheWrite)
			assertCounter(t, "Output", c.Output, tc.want.output)
			assertCounter(t, "Reasoning", c.Reasoning, tc.want.reasoning)
		})
	}
}

func TestStreamInputTransformations(t *testing.T) {
	const prefix = "anthropic-messages input_transformations: "
	cases := []struct {
		name, start, delta string // raw JSON values; "" omits the key
		want               string // "" means no Detail
	}{
		{"start_only", `[{"type":"thinking_dropped","path":"messages.1.content.0","reason":"SECRET"}]`, "", prefix + "thinking_dropped=1"},
		{"delta_replaces", `[{"type":"thinking_dropped"}]`, `[{"type":"thinking_mismatch_allowed"}]`, prefix + "thinking_mismatch_allowed=1"},
		{"delta_null_keeps", `[{"type":"thinking_dropped"}]`, `null`, prefix + "thinking_dropped=1"},
		{"delta_malformed_keeps", `[{"type":"thinking_dropped"}]`, `"bogus"`, prefix + "thinking_dropped=1"},
		{"delta_empty_clears", `[{"type":"thinking_dropped"}]`, `[]`, ""},
		{"unknown_entries_count_other", `[{"type":"future"},5,{"x":1},{"type":"thinking_dropped"}]`, "", prefix + "thinking_dropped=1, other=3"},
		{"start_malformed_ignored", `{"not":"array"}`, "", ""},
		{"start_null", `null`, "", ""},
		{"start_oversized_ignored", `[` + strings.Repeat(`{"type":"thinking_dropped"},`, maxInputTransformationsBytes/20) + `{}]`, "", ""},
		{"delta_oversized_keeps", `[{"type":"thinking_dropped"}]`, `[` + strings.Repeat(`{},`, maxInputTransformationsBytes/2) + `{}]`, prefix + "thinking_dropped=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := msgStartExtra("msg_it", `{"input_tokens":1}`, `"input_transformations":`+tc.start) + textBlock(0, "x")
			delta := `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}`
			if tc.delta != "" {
				delta += `,"input_transformations":` + tc.delta
			}
			body += frame("message_delta", delta+"}") + msgStopFrame
			out := invokeSSE(t, body, nil)
			if out.Response == nil {
				t.Fatalf("failure = %v", deref(out.Failure.Explanation))
			}
			ev := out.Response.Evidence
			assertCorrelation(t, ev, "msg_it")
			if tc.want == "" {
				if ev.Detail != nil {
					t.Errorf("Detail = %q, want nil", *ev.Detail)
				}
				return
			}
			if deref(ev.Detail) != tc.want {
				t.Errorf("Detail = %q, want %q", deref(ev.Detail), tc.want)
			}
		})
	}
	t.Run("no_evidence_without_id_or_transformations", func(t *testing.T) {
		out := invokeSSE(t, msgStart("", `{}`)+textBlock(0, "x")+endTurn(), nil)
		if out.Response == nil || out.Response.Evidence != nil {
			t.Fatalf("Outcome = %+v, want Response with nil Evidence", out)
		}
	})
}

func TestStreamBlockOverflowAbortsBeforeProgress(t *testing.T) {
	const explanation = "anthropic-messages content block exceeded size limit"
	big := strings.Repeat("a", maxBlockBufBytes+1)
	cases := []struct {
		name   string
		blocks string
		// wantBytes is the total progress payload bytes emitted before abort.
		wantBytes int
	}{
		{"single_text_delta", blockStart(0, `{"type":"text","text":""}`) + blockDelta(0, textDelta("ok")) + blockDelta(0, textDelta(big)), 2},
		{"cumulative_text_at_boundary", blockStart(0, `{"type":"text","text":"ok"}`) +
			blockDelta(0, textDelta(strings.Repeat("b", maxBlockBufBytes-2))) + blockDelta(0, textDelta("x")), maxBlockBufBytes},
		{"text_start", blockStart(0, `{"type":"text","text":`+jsonString(big)+`}`), 0},
		{"thinking_start", blockStart(0, `{"type":"thinking","thinking":`+jsonString(big)+`,"signature":""}`), 0},
		{"thinking_signature_start", blockStart(0, `{"type":"thinking","thinking":"t","signature":`+jsonString(big)+`}`), 0},
		{"thinking_delta", blockStart(0, `{"type":"thinking","thinking":"","signature":""}`) +
			blockDelta(0, `{"type":"thinking_delta","thinking":`+jsonString(big)+`}`), 0},
		{"signature_delta", blockStart(0, `{"type":"thinking","thinking":"t","signature":""}`) +
			blockDelta(0, `{"type":"signature_delta","signature":`+jsonString(big)+`}`), 1},
		{"redacted_start", blockStart(0, `{"type":"redacted_thinking","data":`+jsonString(big)+`}`), 0},
		{"input_json_delta", blockStart(0, `{"type":"tool_use","id":"toolu_big","name":"big","input":{}}`) +
			blockDelta(0, `{"type":"input_json_delta","partial_json":`+jsonString(big)+`}`), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			emitted := 0
			out := invokeSSE(t, msgStart("msg_big", `{"input_tokens":3}`)+tc.blocks+blockStop(0)+endTurn(), func(p modelexec.Progress) {
				switch {
				case p.ContentDelta != nil:
					emitted += len(p.ContentDelta.Text)
				case p.CallDelta != nil:
					emitted += len(p.CallDelta.Arguments)
				}
			})
			assertFailure(t, out, session.InvocationFailureTransport, modelexec.RetryDispositionPermanent, explanation)
			assertCorrelation(t, out.Failure.Evidence, "msg_big")
			assertCounter(t, "Usage.Input", singleBucket(t, out.Usage).Counters.Input, n(3))
			if emitted != tc.wantBytes {
				t.Errorf("emitted %d progress bytes, want %d", emitted, tc.wantBytes)
			}
		})
	}
}

func TestStreamProtocolViolations(t *testing.T) {
	const protocol = "anthropic-messages stream protocol violation"
	const indexLimit = "anthropic-messages content block index exceeded limit"
	tool := func(idx int, id, name string) string {
		return blockStart(idx, fmt.Sprintf(`{"type":"tool_use","id":%s,"name":%s,"input":{}}`, jsonString(id), jsonString(name)))
	}
	cases := []struct {
		name        string
		blocks      string
		class       session.InvocationFailureClass
		disposition modelexec.RetryDisposition
		explanation string
	}{
		{"duplicate_start", textBlock(0, "a") + blockStart(0, `{"type":"text","text":""}`), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, protocol},
		{"delta_unstarted", blockDelta(1, textDelta("a")), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, protocol},
		{"stop_unstarted", blockStop(2), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, protocol},
		{"delta_after_stop", textBlock(0, "a") + blockDelta(0, textDelta("b")), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, protocol},
		{"delta_kind_mismatch", tool(0, "toolu_a", "a") + blockDelta(0, textDelta("b")), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, protocol},
		{"signature_into_text", blockStart(0, `{"type":"text","text":""}`) + blockDelta(0, `{"type":"signature_delta","signature":"s"}`), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, protocol},
		{"missing_index", frame("content_block_delta", `{"type":"content_block_delta","delta":`+textDelta("a")+`}`), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, protocol},
		{"index_at_limit", blockStart(maxWireIndex, `{"type":"text","text":""}`), session.InvocationFailureTransport, modelexec.RetryDispositionPermanent, indexLimit},
		{"negative_index", blockStart(-1, `{"type":"text","text":""}`), session.InvocationFailureTransport, modelexec.RetryDispositionPermanent, indexLimit},
		{"tool_empty_name", tool(0, "toolu_a", ""), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "anthropic-messages response contained invalid tool call"},
		{"tool_empty_id", tool(0, "", "a"), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "anthropic-messages response contained invalid tool call"},
		{"tool_duplicate_id", tool(0, "toolu_a", "a") + blockStop(0) + tool(1, "toolu_a", "b"), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "anthropic-messages response contained duplicate tool call ID"},
		{"tool_args_malformed_json", tool(0, "toolu_a", "a") + blockDelta(0, `{"type":"input_json_delta","partial_json":"{\"a\":"}`) + blockStop(0), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "anthropic-messages response contained invalid tool call arguments"},
		{"tool_args_array", tool(0, "toolu_a", "a") + blockDelta(0, `{"type":"input_json_delta","partial_json":"[]"}`) + blockStop(0), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "anthropic-messages response contained invalid tool call arguments"},
		{"tool_args_null", tool(0, "toolu_a", "a") + blockDelta(0, `{"type":"input_json_delta","partial_json":"null"}`) + blockStop(0), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "anthropic-messages response contained invalid tool call arguments"},
		{"tool_args_trailing", tool(0, "toolu_a", "a") + blockDelta(0, `{"type":"input_json_delta","partial_json":"{} x"}`) + blockStop(0), session.InvocationFailureUpstream, modelexec.RetryDispositionUnknown, "anthropic-messages response contained invalid tool call arguments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := invokeSSE(t, msgStart("msg_bad", `{"input_tokens":2}`)+tc.blocks+endTurn(), nil)
			assertFailure(t, out, tc.class, tc.disposition, tc.explanation)
			assertCorrelation(t, out.Failure.Evidence, "msg_bad")
			if out.Usage == nil {
				t.Error("Usage = nil, want partial usage preserved")
			}
		})
	}
	t.Run("max_index_accepted", func(t *testing.T) {
		out := invokeSSE(t, msgStart("msg_ok", `{}`)+textBlock(maxWireIndex-1, "edge")+textBlock(0, "first")+endTurn(), nil)
		if out.Response == nil || len(out.Response.Items) != 2 || partText(t, out.Response.Items[0]) != "first" {
			t.Fatalf("Outcome = %+v, want two items in wire index order", out)
		}
	})
	t.Run("limit_drops_invalid_tool_args", func(t *testing.T) {
		sse := msgStart("msg_lim", `{"input_tokens":1}`) +
			textBlock(0, "kept") +
			tool(1, "toolu_bad", "a") +
			blockDelta(1, `{"type":"input_json_delta","partial_json":"{\"a\":"}`) +
			blockStop(1) +
			msgDelta(`"max_tokens"`, `{"output_tokens":2}`) +
			msgStopFrame
		out := invokeSSE(t, sse, nil)
		if out.Response == nil || out.Response.Terminal != session.ResponseTerminalLimit || len(out.Response.Items) != 1 || partText(t, out.Response.Items[0]) != "kept" {
			t.Fatalf("Outcome = %+v, want limit response keeping only text block", out)
		}
	})
}

// TestStreamToolUseIDCapture pins which wire IDs ingress stamps into the
// tool_use envelope: only IDs Anthropic would accept back on replay. A
// non-conforming gateway ID is not captured (replay synthesizes one) so it
// cannot brick the session.
func TestStreamToolUseIDCapture(t *testing.T) {
	cases := []struct {
		name, id string
		captured bool
	}{
		{"anthropic_style", "toolu_01Weather", true},
		{"charset_edges", "aZ09_-", true},
		{"max_length", strings.Repeat("a", 64), true},
		{"over_max_length", strings.Repeat("a", 65), false},
		{"dot", "call.1", false},
		{"space", "call 1", false},
		{"colon", "call:1", false},
		{"non_ascii", "toolu_é", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sse := msgStart("msg_id", `{}`) +
				blockStart(0, fmt.Sprintf(`{"type":"tool_use","id":%s,"name":"a","input":{}}`, jsonString(tc.id))) +
				blockStop(0) + endTurn()
			out := invokeSSE(t, sse, nil)
			if out.Failure != nil || out.Response == nil || len(out.Response.Items) != 1 || out.Response.Items[0].Call == nil {
				t.Fatalf("Outcome = %+v, want one call item", out)
			}
			item := out.Response.Items[0]
			if err := item.Validate(); err != nil {
				t.Errorf("Validate: %v", err)
			}
			if tc.captured {
				assertPrivate(t, item, PrivateKindToolUse, tc.id)
			} else if item.Private != nil {
				t.Errorf("Private = %+v, want nil for non-conforming wire ID", item.Private)
			}
		})
	}
}

// TestTranslatorDetachment proves emitted Progress and returned Outcomes share
// no mutable backing with the translator or each other.
func TestTranslatorDetachment(t *testing.T) {
	tr := newStreamTranslator(testModel)
	for _, ev := range decodeEvents(t, loadFixture(t, "full_turn.sse")) {
		tr.processEvent(ev, func(p modelexec.Progress) {
			if p.CallDelta != nil {
				for i := range p.CallDelta.Arguments {
					p.CallDelta.Arguments[i] = 'X'
				}
			}
			if p.UsageSnapshot != nil {
				c := &p.UsageSnapshot.Buckets[0].Counters
				*c.Input, *c.Output = -1, -1
				*p.UsageSnapshot.Buckets[0].SelectedModel = "mutated"
			}
		})
	}
	if !tr.done {
		t.Fatal("translator did not reach message_stop")
	}
	first := tr.finish()
	want := tr.finish()
	if first.Response == nil || !reflect.DeepEqual(first, want) {
		t.Fatalf("finish not repeatable: %+v vs %+v", first, want)
	}

	for _, item := range first.Response.Items {
		if item.Private != nil {
			item.Private.Data[0] = 'X'
		}
		if item.Call != nil {
			item.Call.Arguments[0] = 'X'
		}
		if item.Content != nil && len(item.Content.Parts) > 0 {
			*item.Content.Parts[0].Text = "mutated"
		}
	}
	*first.Response.ProviderStopReason = "mutated"
	*first.Response.Evidence.Detail = "mutated"
	*first.Response.Evidence.Correlation = "mutated"
	*first.Usage.Buckets[0].Counters.Input = -1
	*first.Usage.Buckets[0].SelectedModel = "mutated"

	again := tr.finish()
	if !reflect.DeepEqual(again, want) {
		t.Fatalf("Outcome shares backing with translator:\n got %+v\nwant %+v", again, want)
	}
	if args := string(again.Response.Items[4].Call.Arguments); args != `{"city":"Paris"}` {
		t.Errorf("arguments = %q, corrupted by Progress mutation", args)
	}
	if in := *again.Usage.Buckets[0].Counters.Input; in != 115 {
		t.Errorf("Input = %d, corrupted by snapshot mutation", in)
	}
}
