package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	oai "github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/responses"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

func testAllowLoopbackHTTP() Option {
	return WithRequestOption(option.WithUnsafeAllowHTTP())
}

func decodeFixture(t *testing.T, name string) []port.Chunk {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	chunks, err := decodeSSE(f)
	if err != nil {
		t.Fatalf("decodeSSE: %v", err)
	}
	return chunks
}

// decodeFixtureErr decodes a fixture expecting a terminal error, returning the
// chunks emitted before the error and the error itself.
func decodeFixtureErr(t *testing.T, name string) ([]port.Chunk, error) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	return decodeSSE(f)
}

func TestTranslateTextTurn(t *testing.T) {
	got := decodeFixture(t, "text_turn.sse")
	want := []port.Chunk{
		{Kind: port.ChunkText, Text: "Hello"},
		{Kind: port.ChunkText, Text: ", world"},
		{Kind: port.ChunkUsage, Usage: &session.Usage{InputTokens: 12, OutputTokens: 4, CacheReadTokens: 0}},
		{Kind: port.ChunkDone, Stop: session.StopEndTurn},
	}
	assertChunks(t, got, want)
}

func TestTranslateFunctionCallTurn(t *testing.T) {
	got := decodeFixture(t, "function_call_turn.sse")
	want := []port.Chunk{
		{Kind: port.ChunkToolCall, ToolCall: &session.ToolCall{
			ID:     "call_abc",
			Name:   "read_file",
			Args:   json.RawMessage(`{"path":"main.go"}`),
			ItemID: "fc_1", // the provider-assigned item id from the fixture
		}},
		{Kind: port.ChunkUsage, Usage: &session.Usage{InputTokens: 40, OutputTokens: 9, CacheReadTokens: 32}},
		{Kind: port.ChunkDone, Stop: session.StopEndTurn},
	}
	assertChunks(t, got, want)
}

// TestTranslateUnknownMetadataEventIgnored pins the successful Responses
// translator's forward-compatible policy: an unknown metadata event emits no
// neutral chunk and does not prevent the terminal response from completing.
func TestTranslateUnknownMetadataEventIgnored(t *testing.T) {
	fixture := strings.NewReader(
		"event: response.synthetic_metadata.updated\n" +
			`data: {"type":"response.synthetic_metadata.updated","sequence_number":0,"metadata":{"opaque":true}}` + "\n\n" +
			"event: response.completed\n" +
			`data: {"type":"response.completed","sequence_number":1,"response":{"status":"completed","usage":{"input_tokens":1,"input_tokens_details":{},"output_tokens":1,"output_tokens_details":{},"total_tokens":2}}}` + "\n\n")
	got, err := decodeSSE(fixture)
	if err != nil {
		t.Fatalf("decodeSSE: %v", err)
	}
	want := []port.Chunk{
		{Kind: port.ChunkUsage, Usage: &session.Usage{InputTokens: 1, OutputTokens: 1}},
		{Kind: port.ChunkDone, Stop: session.StopEndTurn},
	}
	assertChunks(t, got, want)
}

// TestUsageCacheReadSubsetOfInput is the openai half of the cross-provider
// parity guard: every Usage chunk produced from the recorded fixtures must
// satisfy CacheReadTokens <= InputTokens (the engine/session contract that
// CacheReadTokens ⊂ InputTokens — OpenAI's input_tokens already INCLUDES cached
// tokens, so this pins the existing mapUsage behavior). The anthropic package
// carries the identical assertion over its own fixtures. Fixtures are globbed
// so a newly recorded turn is covered automatically.
func TestUsageCacheReadSubsetOfInput(t *testing.T) {
	// Deliberately malformed / error-path fixtures: decodeSSE returns a
	// terminal error for these (exercised via decodeFixtureErr elsewhere),
	// so the happy-path helper can't decode them.
	skip := map[string]bool{
		"error_event.sse":                true,
		"response_failed.sse":            true,
		"response_failed_rate_limit.sse": true,
	}
	paths, err := filepath.Glob(filepath.Join("testdata", "*.sse"))
	if err != nil {
		t.Fatalf("glob fixtures: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("no .sse fixtures found under testdata")
	}
	sawCacheRead := false
	for _, path := range paths {
		name := filepath.Base(path)
		if skip[name] {
			continue
		}
		chunks := decodeFixture(t, name)
		for _, c := range chunks {
			if c.Kind != port.ChunkUsage {
				continue
			}
			if c.Usage.CacheReadTokens > 0 {
				sawCacheRead = true
			}
			if c.Usage.CacheReadTokens > c.Usage.InputTokens {
				t.Errorf("%s: CacheReadTokens %d > InputTokens %d — cache reads must be a subset of the full prompt",
					name, c.Usage.CacheReadTokens, c.Usage.InputTokens)
			}
		}
	}
	// Vacuity guard: if a fixture refresh drops every cache-bearing turn, the
	// subset assertion above is trivially green — fail loudly instead.
	if !sawCacheRead {
		t.Error("no fixture yielded CacheReadTokens > 0 — the subset guard is vacuous; keep at least one cache-bearing fixture")
	}
}

// TestUsageCacheWriteSubsetOfInput mirrors TestUsageCacheReadSubsetOfInput for
// cache WRITES: every Usage chunk produced from the recorded
// fixtures must satisfy CacheWriteTokens <= InputTokens — the
// cacheWriteTokensFrom clamp's contract.
func TestUsageCacheWriteSubsetOfInput(t *testing.T) {
	skip := map[string]bool{
		"error_event.sse":                true,
		"response_failed.sse":            true,
		"response_failed_rate_limit.sse": true,
	}
	paths, err := filepath.Glob(filepath.Join("testdata", "*.sse"))
	if err != nil {
		t.Fatalf("glob fixtures: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("no .sse fixtures found under testdata")
	}
	sawCacheWrite := false
	for _, path := range paths {
		name := filepath.Base(path)
		if skip[name] {
			continue
		}
		chunks := decodeFixture(t, name)
		for _, c := range chunks {
			if c.Kind != port.ChunkUsage {
				continue
			}
			if c.Usage.CacheWriteTokens > 0 {
				sawCacheWrite = true
			}
			if c.Usage.CacheWriteTokens > c.Usage.InputTokens {
				t.Errorf("%s: CacheWriteTokens %d > InputTokens %d — cache writes must be a subset of the full prompt",
					name, c.Usage.CacheWriteTokens, c.Usage.InputTokens)
			}
		}
	}
	// Vacuity guard: if a fixture refresh drops every cache-bearing turn, the
	// subset assertion above is trivially green — fail loudly instead.
	if !sawCacheWrite {
		t.Error("no fixture yielded CacheWriteTokens > 0 — the subset guard is vacuous; keep at least one cache-bearing fixture")
	}
}

// TestMapUsageCacheWriteClampedToInput pins cacheWriteTokensFrom's clamp
// directly (not just via the fixture-driven subset guard above): a
// misreporting upstream that sends cache_write_tokens > input_tokens must not
// poison session.Usage — the clamp bounds it to inputTokens, and a negative
// value floors to 0.
func TestMapUsageCacheWriteClampedToInput(t *testing.T) {
	tests := []struct {
		name       string
		rawDetails string
		input      int64
		want       int
	}{
		{name: "within bounds", rawDetails: `{"cached_tokens":5,"cache_write_tokens":10}`, input: 40, want: 10},
		{name: "misreported over input clamps down", rawDetails: `{"cached_tokens":5,"cache_write_tokens":999}`, input: 40, want: 40},
		{name: "negative floors to zero", rawDetails: `{"cached_tokens":0,"cache_write_tokens":-3}`, input: 40, want: 0},
		{name: "absent key yields zero", rawDetails: `{"cached_tokens":5}`, input: 40, want: 0},
		{name: "empty raw yields zero", rawDetails: "", input: 40, want: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var details responses.ResponseUsageInputTokensDetails
			if tc.rawDetails != "" {
				if err := json.Unmarshal([]byte(tc.rawDetails), &details); err != nil {
					t.Fatalf("unmarshal fixture details: %v", err)
				}
			}
			if got := cacheWriteTokensFrom(details, int(tc.input)); got != tc.want {
				t.Errorf("cacheWriteTokensFrom() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestTranslateReasoningTurnWithCachedTokens(t *testing.T) {
	got := decodeFixture(t, "reasoning_turn.sse")
	want := []port.Chunk{
		// Human-readable summary deltas: DISPLAY-only.
		{Kind: port.ChunkReasoning, Text: "Let me think"},
		{Kind: port.ChunkReasoning, Text: " about this."},
		{Kind: port.ChunkText, Text: "Answer."},
		// The turn's reasoning items, packed into ONE replay blob at the terminal
		// event: each encrypted_content paired with the item id it is bound to
		// (see reasoning.go). ReasoningItemID is empty on the chunk — the ids
		// travel inside the envelope, because a turn may carry several.
		{Kind: port.ChunkReasoningItem, Text: packReasoningItems([]reasoningItem{{ID: "rs_1", Blob: "ENCRYPTED_BLOB"}})},
		{Kind: port.ChunkUsage, Usage: &session.Usage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 80, ReasoningTokens: 40}},
		{Kind: port.ChunkDone, Stop: session.StopEndTurn},
	}
	assertChunks(t, got, want)
	// Negative assertion: the fixture's reasoning_tokens (40) is a subset of
	// output_tokens (50) — providers bill reasoning as part of the inclusive
	// output total, so it must never exceed OutputTokens.
	for _, c := range got {
		if c.Kind != port.ChunkUsage {
			continue
		}
		if c.Usage.ReasoningTokens > c.Usage.OutputTokens {
			t.Errorf("ReasoningTokens %d > OutputTokens %d — reasoning must be a subset of output",
				c.Usage.ReasoningTokens, c.Usage.OutputTokens)
		}
	}
}

// TestUsageReasoningSubsetOfOutput is the reasoning half of the cross-provider
// parity guard: every Usage chunk produced from the recorded fixtures must
// satisfy ReasoningTokens <= OutputTokens (the engine/session contract that
// ReasoningTokens ⊂ OutputTokens — OpenAI's output_tokens already INCLUDES
// reasoning tokens, so this pins the existing mapUsage behavior). Mirrors the
// cache-read subset guard. Fixtures are globbed so a newly recorded turn is
// covered automatically.
func TestUsageReasoningSubsetOfOutput(t *testing.T) {
	// Deliberately malformed / error-path fixtures: decodeSSE returns a
	// terminal error for these, so the happy-path helper can't decode them.
	skip := map[string]bool{
		"error_event.sse":                true,
		"response_failed.sse":            true,
		"response_failed_rate_limit.sse": true,
	}
	paths, err := filepath.Glob(filepath.Join("testdata", "*.sse"))
	if err != nil {
		t.Fatalf("glob fixtures: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("no .sse fixtures found under testdata")
	}
	sawReasoning := false
	for _, path := range paths {
		name := filepath.Base(path)
		if skip[name] {
			continue
		}
		chunks := decodeFixture(t, name)
		for _, c := range chunks {
			if c.Kind != port.ChunkUsage {
				continue
			}
			if c.Usage.ReasoningTokens > 0 {
				sawReasoning = true
			}
			if c.Usage.ReasoningTokens > c.Usage.OutputTokens {
				t.Errorf("%s: ReasoningTokens %d > OutputTokens %d — reasoning must be a subset of the inclusive output total",
					name, c.Usage.ReasoningTokens, c.Usage.OutputTokens)
			}
		}
	}
	// Vacuity guard: if a fixture refresh drops every reasoning-bearing turn, the
	// subset assertion above is trivially green — fail loudly instead.
	if !sawReasoning {
		t.Error("no fixture yielded ReasoningTokens > 0 — the subset guard is vacuous; keep at least one reasoning-bearing fixture")
	}
}

// TestReasoningReplayUsesRealBlobNotSummary is the regression TRIPWIRE for the
// standing (now-disproven) "the adapter replays the reasoning summary text as
// encrypted_content, never the real blob" concern. It pins TWO load-bearing facts
// that, if either regresses, silently degrade reasoning replay to a no-op (quality
// loss / premature stops), never a loud 400:
//
//  1. The reasoning REPLAY item carries the opaque encrypted_content BLOB, NOT the
//     human-readable summary. The fixture's summary ("Let me think"/" about this.")
//     and its encrypted_content ("ENCRYPTED_BLOB") are deliberately DISTINCT, so an
//     assertion that the ChunkReasoningItem equals the blob (and the ChunkReasoning
//     deltas equal the summary) catches any swap of one for the other.
//  2. The request asks the API to RETURN that blob via
//     Include=[reasoning.encrypted_content] with Store=false. If a future provider
//     entry drops the Include flag, the API returns no encrypted_content, the blob
//     becomes "", and replay degrades to a no-op — this test fails first.
func TestReasoningReplayUsesRealBlobNotSummary(t *testing.T) {
	// Fact 1: the streamed reasoning item is the blob, the deltas are the summary.
	// The replay chunk carries the packed envelope, so the blob is read back out
	// of it (unpacking is the same path replay itself takes).
	got := decodeFixture(t, "reasoning_turn.sse")
	var summary, packed string
	for _, c := range got {
		switch c.Kind {
		case port.ChunkReasoning:
			summary += c.Text
		case port.ChunkReasoningItem:
			packed += c.Text
		}
	}
	items := unpackReasoningItems(packed)
	if len(items) != 1 {
		t.Fatalf("unpacked %d reasoning items, want 1; packed=%q", len(items), packed)
	}
	blob := items[0].Blob
	if blob != "ENCRYPTED_BLOB" {
		t.Errorf("reasoning REPLAY item = %q, want the encrypted_content blob %q", blob, "ENCRYPTED_BLOB")
	}
	if summary != "Let me think about this." {
		t.Errorf("reasoning DISPLAY summary = %q, want %q", summary, "Let me think about this.")
	}
	if blob == summary {
		t.Fatalf("replay blob must NOT equal the display summary (regression: summary replayed as encrypted_content)")
	}

	// Fact 2: the request enables Include=[reasoning.encrypted_content] + Store=false,
	// so the API returns the real blob. Without Include the blob would be "".
	req := port.LLMRequest{
		Model:    "gpt-5.2",
		System:   prompt.Layered{StablePrefix: "You are a coding agent."},
		Messages: []session.Message{session.NewUserMessage("hi")},
	}
	params, err := buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	if len(params.Include) != 1 || params.Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("Include = %v, want [reasoning.encrypted_content] (load-bearing: drops the blob if absent)", params.Include)
	}
	if params.Store.Value != false {
		t.Errorf("Store = %v, want false (stateless replay)", params.Store.Value)
	}
}

// TestPhaseCapturedAndReplayed pins the issue-#46 round-trip: the OpenAI Responses
// phase marker on an assistant message item is CAPTURED off response.output_item.done
// (without disturbing visible-text projection) and REPLAYED verbatim on the
// assistant message item, and an empty phase is wire-omitted (byte-stability).
func TestPhaseCapturedAndReplayed(t *testing.T) {
	// (1) Capture: the fixture's message item carries phase:"final_answer". A
	// ChunkPhase with that opaque value must appear, AND the "Done." text chunk must
	// still be present — phase capture must not perturb visible-text projection.
	got := decodeFixture(t, "phase_turn.sse")
	var phase, text string
	for _, c := range got {
		switch c.Kind {
		case port.ChunkPhase:
			phase += c.Text
		case port.ChunkText:
			text += c.Text
		}
	}
	if phase != "final_answer" {
		t.Errorf("captured phase = %q, want %q", phase, "final_answer")
	}
	if text != "Done." {
		t.Errorf("visible text = %q, want %q (single-text-part assembly must survive phase capture)", text, "Done.")
	}

	// (2) Replay: an assistant message carrying Phase:"final_answer" must marshal the
	// assistant message item with "phase":"final_answer".
	req := port.LLMRequest{
		Model: "gpt-5.5",
		Messages: []session.Message{
			session.NewUserMessage("hi"),
			func() session.Message {
				m := session.NewAssistantMessage("Done.", "", nil)
				m.ProviderPhase = "final_answer"
				return m
			}(),
		},
	}
	params, err := buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	raw, err := json.Marshal(params.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	if !strings.Contains(string(raw), `"phase":"final_answer"`) {
		t.Errorf("assistant item JSON missing replayed phase; got:\n%s", raw)
	}

	// (3) Byte-stability: the SAME message with NO phase must marshal with NO phase
	// key (EasyInputMessagePhase is json:"phase,omitzero", so empty is wire-omitted).
	reqNoPhase := port.LLMRequest{
		Model: "gpt-5.5",
		Messages: []session.Message{
			session.NewUserMessage("hi"),
			session.NewAssistantMessage("Done.", "", nil),
		},
	}
	paramsNoPhase, err := buildParams(reqNoPhase)
	if err != nil {
		t.Fatalf("buildParams (no phase): %v", err)
	}
	rawNoPhase, err := json.Marshal(paramsNoPhase.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input (no phase): %v", err)
	}
	if strings.Contains(string(rawNoPhase), `"phase"`) {
		t.Errorf("no-phase assistant item must omit the phase key; got:\n%s", rawNoPhase)
	}
}

// TestPhaseUnknownValueReplaysVerbatim locks the OPAQUE-pass-through guarantee at
// the heart of issue #46: an UNKNOWN, non-enum phase value (not "commentary" /
// "final_answer") must replay byte-for-byte through buildParams, never validated
// against the SDK enum nor branched on. If a future "tidy" narrows the cast to a
// validated enum set, this test fails instead of silently breaking forward-compat
// (a novel server-side phase would be dropped, re-triggering the GPT-5.x
// preamble-as-final-answer bug for any model that emits one).
func TestPhaseUnknownValueReplaysVerbatim(t *testing.T) {
	const novel = "some_future_phase_v2"
	req := port.LLMRequest{
		Model: "gpt-5.5",
		Messages: []session.Message{
			session.NewUserMessage("hi"),
			func() session.Message {
				m := session.NewAssistantMessage("Done.", "", nil)
				m.ProviderPhase = novel
				return m
			}(),
		},
	}
	params, err := buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	raw, err := json.Marshal(params.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	if !strings.Contains(string(raw), `"phase":"`+novel+`"`) {
		t.Errorf("assistant item JSON missing the VERBATIM novel phase %q (the cast must be a pass-through, not enum-validated); got:\n%s", novel, raw)
	}
}

// TestPhaseDroppedOnTextlessAssistantTurn pins the INTENDED modelling (not a bug):
// phase rides ONLY an emitted message item, behind `if m.Text != ""` in
// assistantItems. A tool-call-only / empty-text assistant turn has no message item,
// so a Phase set on such a message is correctly N/A on replay — phase is a
// message-item property and the function_call item has no phase field. This test
// guards the otherwise-untested branch: a Phase + Text=="" + tool-call message must
// emit a function_call item with NO leaked "phase" key.
func TestPhaseDroppedOnTextlessAssistantTurn(t *testing.T) {
	m := session.NewAssistantMessage("", "", []session.ToolCall{
		session.NewToolCall("call_1", "read_file", json.RawMessage(`{"path":"main.go"}`)),
	})
	m.ProviderPhase = "final_answer" // set, but there is no message item to carry it
	req := port.LLMRequest{
		Model:    "gpt-5.5",
		Messages: []session.Message{session.NewUserMessage("open main.go"), m},
	}
	params, err := buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	raw, err := json.Marshal(params.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}
	// The assistant turn must produce a function_call item and NO assistant message
	// item — so there is nowhere for phase to ride, and the wire must carry no phase.
	sawFunctionCall := false
	for _, it := range items {
		if it["type"] == "function_call" {
			sawFunctionCall = true
			if _, ok := it["phase"]; ok {
				t.Errorf("function_call item must not carry a phase key (phase is a message-item property); got: %v", it)
			}
		}
		if it["role"] == "assistant" {
			t.Errorf("text-less tool-call turn must not emit an assistant message item; got: %v", it)
		}
	}
	if !sawFunctionCall {
		t.Fatalf("expected a function_call item in:\n%s", raw)
	}
	if strings.Contains(string(raw), `"phase"`) {
		t.Errorf("a text-less assistant turn must drop phase entirely (intended modelling, not a bug); got:\n%s", raw)
	}
}

// TestTranslateErrorEvent verifies a top-level error surfaces a safe category
// rather than a bare StopError chunk that drops the reason.
func TestTranslateErrorEvent(t *testing.T) {
	chunks, err := decodeFixtureErr(t, "error_event.sse")
	if err == nil {
		t.Fatal("expected an error from the error event, got nil")
	}
	if len(chunks) != 0 {
		t.Errorf("expected no chunks before the error, got %+v", chunks)
	}
	if got, want := err.Error(), "provider request failed (429 Too Many Requests)"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestTranslateResponseFailed verifies a "response.failed" event surfaces the
// response.error code+message as a non-nil error.
func TestTranslateResponseFailed(t *testing.T) {
	chunks, err := decodeFixtureErr(t, "response_failed.sse")
	if err == nil {
		t.Fatal("expected an error from response.failed, got nil")
	}
	if len(chunks) != 0 {
		t.Errorf("expected no chunks before the error, got %+v", chunks)
	}
	if got, want := err.Error(), "provider request failed (503 Service Unavailable)"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

func TestResponseFailedErrorMetadata(t *testing.T) {
	_, err := decodeFixtureErr(t, "response_failed.sse")
	if err == nil {
		t.Fatal("expected error")
	}
	metadata := readProviderMetadata(t, err)
	want := providerMetadataSnapshot{
		inBandStatus:    http.StatusServiceUnavailable,
		code:            "server_error",
		correlationKind: "response",
		correlationID:   "resp_fail",
	}
	if metadata != want {
		t.Errorf("metadata = %+v, want %+v", metadata, want)
	}
}

func TestTopLevelErrorUsesObservedResponseIDForMetadata(t *testing.T) {
	_, err := decodeFixtureErr(t, "error_event.sse")
	if err == nil {
		t.Fatal("expected error")
	}
	metadata := readProviderMetadata(t, err)
	want := providerMetadataSnapshot{
		inBandStatus:    http.StatusTooManyRequests,
		code:            "rate_limit_exceeded",
		correlationKind: "response",
		correlationID:   "resp_err",
	}
	if metadata != want {
		t.Errorf("metadata = %+v, want %+v", metadata, want)
	}
}

func TestTopLevelErrorDoesNotUseResponseIDFromUnknownEvent(t *testing.T) {
	st := &streamState{}
	if _, err := translate(responses.ResponseStreamEventUnion{
		Type:     "response.synthetic_metadata.updated",
		Response: responses.Response{ID: "untrusted-response-id"},
	}, st); err != nil {
		t.Fatalf("translate unknown event: %v", err)
	}
	_, err := translate(responses.ResponseStreamEventUnion{
		Type: "error", Code: "rate_limit_exceeded", Message: "rate limited",
	}, st)
	if err == nil {
		t.Fatal("expected error")
	}
	metadata := readProviderMetadata(t, err)
	if metadata.correlationKind != "" || metadata.correlationID != "" {
		t.Errorf("metadata unexpectedly used unknown event response ID: %+v", metadata)
	}
}

func TestProviderErrorTextCategories(t *testing.T) {
	for _, tc := range []struct {
		status        int
		message, want string
	}{
		{400, "Bearer synthetic-canary", "provider request failed (400 Bad Request)"},
		{0, "Bearer synthetic-canary", "provider request failed"},
		{503, "context length exceeded: Bearer synthetic-canary", "provider request failed: context window exceeded"},
	} {
		if got := providerErrorText(tc.status, tc.message); got != tc.want {
			t.Errorf("providerErrorText() = %q, want %q", got, tc.want)
		}
	}
}

func TestInvalidEncryptedContentFallbackUsesUnwrapDiagnostic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"detail":"encrypted content could not be verified"}}`)
	}))
	defer srv.Close()

	err := collectStreamError(t, New(WithAPIKey("test-key"), WithBaseURL(srv.URL+"/v1"), WithRequestOption(option.WithMaxRetries(0)), testAllowLoopbackHTTP()),
		port.LLMRequest{Model: "gpt-test", Messages: []session.Message{session.NewUserMessage("hi")}})
	if got, want := err.Error(), "provider request failed (400 Bad Request) (target: "+srv.URL+"/v1/responses)"; got != want {
		t.Fatalf("safe display error = %q, want %q", got, want)
	}
	if !isInvalidEncryptedContent(err) {
		t.Fatal("raw SDK diagnostic did not retain the encrypted-content fallback")
	}
}

func TestHTTPErrorMetadataPreservesSDKError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "req_409")
		w.Header().Set("X-Unrelated-Header", "must-not-leak")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"invalid_request_error","message":"invalid input","raw_secret":"must-not-leak"}}`)
	}))
	defer srv.Close()

	err := collectStreamError(t, New(WithAPIKey("test-key"), WithBaseURL(srv.URL+"/private/../v1?token=must-not-leak#fragment"), WithRequestOption(option.WithMaxRetries(0)), testAllowLoopbackHTTP()),
		port.LLMRequest{Model: "gpt-test", Messages: []session.Message{session.NewUserMessage("prompt secret must-not-leak")}})
	if err == nil {
		t.Fatal("expected HTTP error")
	}
	var apiErr *oai.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("error %T does not preserve the SDK error", err)
	}
	if got, want := err.Error(), "provider request failed (400 Bad Request) (target: "+srv.URL+"/v1/responses; request ID: req_409)"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if strings.Contains(err.Error(), "must-not-leak") {
		t.Errorf("display error leaked request metadata or raw body: %q", err)
	}
	metadata := readProviderMetadata(t, err)
	want := providerMetadataSnapshot{
		httpStatus:      http.StatusBadRequest,
		code:            "invalid_request_error",
		correlationKind: "request",
		correlationID:   "req_409",
	}
	if metadata != want {
		t.Errorf("metadata = %+v, want %+v", metadata, want)
	}
}

func TestHTTPErrorDisplayOmitsInvalidRequestID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "invalid request id")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"invalid_request_error","message":"invalid input"}}`)
	}))
	defer srv.Close()

	err := collectStreamError(t, New(WithAPIKey("test-key"), WithBaseURL(srv.URL+"/v1"), WithRequestOption(option.WithMaxRetries(0)), testAllowLoopbackHTTP()),
		port.LLMRequest{Model: "gpt-test", Messages: []session.Message{session.NewUserMessage("hi")}})
	if err == nil {
		t.Fatal("expected SDK HTTP error")
	}
	if got, want := err.Error(), "provider request failed (400 Bad Request) (target: "+srv.URL+"/v1/responses)"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}

type providerMetadataCarrier interface {
	error
	ProviderHTTPStatus() int
	ProviderInBandStatus() int
	ProviderErrorCode() string
	ProviderErrorCorrelationKind() string
	ProviderErrorCorrelationID() string
}

type providerMetadataSnapshot struct {
	httpStatus, inBandStatus             int
	code, correlationKind, correlationID string
}

func readProviderMetadata(t *testing.T, err error) providerMetadataSnapshot {
	t.Helper()
	var carrier providerMetadataCarrier
	if !errors.As(err, &carrier) {
		t.Fatalf("error %T does not expose provider metadata", err)
	}
	return providerMetadataSnapshot{
		httpStatus: carrier.ProviderHTTPStatus(), inBandStatus: carrier.ProviderInBandStatus(),
		code: carrier.ProviderErrorCode(), correlationKind: carrier.ProviderErrorCorrelationKind(),
		correlationID: carrier.ProviderErrorCorrelationID(),
	}
}

// TestResponseFailedRateLimitIsRetryable verifies that a response.failed event
// carrying code "rate_limit_exceeded" returns a *responseStreamError whose
// StatusCode() is 429 (retryable by DefaultClassifier). This is the root cause
// of the "no retry on rate_limit_exceeded" bug: the old code discarded the code
// into an opaque fmt.Errorf string that the resilience classifier treated as
// non-retryable.
func TestResponseFailedRateLimitIsRetryable(t *testing.T) {
	chunks, err := decodeFixtureErr(t, "response_failed_rate_limit.sse")
	if err == nil {
		t.Fatal("expected an error from response.failed (rate_limit_exceeded), got nil")
	}
	if len(chunks) != 0 {
		t.Errorf("expected no chunks before the error, got %+v", chunks)
	}
	// The error must implement StatusCode() int with value 429.
	type statusCoder interface{ StatusCode() int }
	sc, ok := err.(statusCoder)
	if !ok {
		t.Fatalf("error %T does not implement StatusCode() int — the resilience classifier cannot classify it retryable", err)
	}
	if got := sc.StatusCode(); got != 429 {
		t.Errorf("StatusCode() = %d, want 429 (rate_limit_exceeded must map to HTTP 429)", got)
	}
	if got, want := err.Error(), "provider request failed (429 Too Many Requests)"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestResponseFailedNonTransientIsNotRetryable verifies that a response.failed
// event carrying a non-transient code (e.g. "server_error") returns a
// *responseStreamError that is STILL retryable (server_error → 503), while a
// permanent code (e.g. "content_filter") maps to status 0 / non-retryable.
func TestResponseFailedNonTransientIsNotRetryable(t *testing.T) {
	// "server_error" must be retryable (503).
	eventServerErr := responses.ResponseStreamEventUnion{
		Type: "response.failed",
		Response: responses.Response{
			Status: responses.ResponseStatusFailed,
			Error:  responses.ResponseError{Code: "server_error", Message: "The model produced an internal error"},
		},
	}
	_, err := translate(eventServerErr, &streamState{})
	if err == nil {
		t.Fatal("expected error for server_error response.failed")
	}
	type statusCoder interface{ StatusCode() int }
	sc, ok := err.(statusCoder)
	if !ok {
		t.Fatalf("server_error: error %T does not implement StatusCode()", err)
	}
	if got := sc.StatusCode(); got < 500 || got > 599 {
		t.Errorf("server_error: StatusCode() = %d, want a 5xx (retryable)", got)
	}

	// "content_filter" must NOT be retryable (maps to 0).
	eventContentFilter := responses.ResponseStreamEventUnion{
		Type: "response.failed",
		Response: responses.Response{
			Status: responses.ResponseStatusFailed,
			Error:  responses.ResponseError{Code: "content_filter", Message: "Content blocked"},
		},
	}
	_, err2 := translate(eventContentFilter, &streamState{})
	if err2 == nil {
		t.Fatal("expected error for content_filter response.failed")
	}
	sc2, ok2 := err2.(statusCoder)
	if !ok2 {
		t.Fatalf("content_filter: error %T does not implement StatusCode()", err2)
	}
	if got := sc2.StatusCode(); got != 0 {
		t.Errorf("content_filter: StatusCode() = %d, want 0 (non-retryable permanent code)", got)
	}
}

// TestErrorEventRateLimitIsRetryable verifies that a top-level "error" stream
// event with code "rate_limit_exceeded" also returns a StatusCode() == 429 error.
func TestErrorEventRateLimitIsRetryable(t *testing.T) {
	chunks, err := decodeFixtureErr(t, "error_event.sse")
	if err == nil {
		t.Fatal("expected an error from the error event, got nil")
	}
	if len(chunks) != 0 {
		t.Errorf("expected no chunks before the error, got %+v", chunks)
	}
	type statusCoder interface{ StatusCode() int }
	sc, ok := err.(statusCoder)
	if !ok {
		t.Fatalf("error %T does not implement StatusCode() int", err)
	}
	if got := sc.StatusCode(); got != 429 {
		t.Errorf("StatusCode() = %d, want 429 for rate_limit_exceeded error event", got)
	}
	if got, want := err.Error(), "provider request failed (429 Too Many Requests)"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// Both event forms expose a safe category, not the raw provider message.
func TestResponseStreamErrorSafeCategories(t *testing.T) {
	t.Run("response.failed server_error message", func(t *testing.T) {
		_, err := decodeFixtureErr(t, "response_failed.sse")
		if err == nil {
			t.Fatal("expected error")
		}
		want := "provider request failed (503 Service Unavailable)"
		if err.Error() != want {
			t.Errorf("Error() = %q, want %q", err.Error(), want)
		}
	})
	t.Run("error event rate_limit_exceeded message", func(t *testing.T) {
		_, err := decodeFixtureErr(t, "error_event.sse")
		if err == nil {
			t.Fatal("expected error")
		}
		want := "provider request failed (429 Too Many Requests)"
		if err.Error() != want {
			t.Errorf("Error() = %q, want %q", err.Error(), want)
		}
	})
}

// TestResponseFailedContextOverflowNotRetryable verifies that a response.failed
// event whose `server_error` code is reused for a context-window-overflow
// rejection (OpenRouter / OpenAI Responses) is demoted to status 0 — permanent,
// non-retryable, breaker-neutral — despite the otherwise-retryable code. The
// display retains the context-overflow category without the raw message.
func TestResponseFailedContextOverflowNotRetryable(t *testing.T) {
	event := responses.ResponseStreamEventUnion{
		Type: "response.failed",
		Response: responses.Response{
			Status: responses.ResponseStatusFailed,
			Error: responses.ResponseError{
				Code:    "server_error",
				Message: "Your input exceeds the context window of this model. Please adjust your input and try again.",
			},
		},
	}
	_, err := translate(event, &streamState{})
	if err == nil {
		t.Fatal("expected error for context-overflow response.failed")
	}
	type statusCoder interface{ StatusCode() int }
	sc, ok := err.(statusCoder)
	if !ok {
		t.Fatalf("error %T does not implement StatusCode()", err)
	}
	if got := sc.StatusCode(); got != 0 {
		t.Errorf("StatusCode() = %d, want 0 (context overflow is non-retryable despite server_error code)", got)
	}
	if got, want := err.Error(), "provider request failed: context window exceeded"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestErrorEventContextOverflowNotRetryable verifies the same demotion on the
// top-level "error" event path, exercising a different message signature
// ("context length") than the response.failed test.
func TestErrorEventContextOverflowNotRetryable(t *testing.T) {
	event := responses.ResponseStreamEventUnion{
		Type:    "error",
		Code:    "server_error",
		Message: "input exceeds the context length",
	}
	_, err := translate(event, &streamState{})
	if err == nil {
		t.Fatal("expected error for context-overflow error event")
	}
	type statusCoder interface{ StatusCode() int }
	sc, ok := err.(statusCoder)
	if !ok {
		t.Fatalf("error %T does not implement StatusCode()", err)
	}
	if got := sc.StatusCode(); got != 0 {
		t.Errorf("StatusCode() = %d, want 0 (context overflow is non-retryable despite server_error code)", got)
	}
	if got, want := err.Error(), "provider request failed: context window exceeded"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestIsContextOverflowMessage exercises the message discriminator directly:
// each of the five signatures positively, plus realistic transient-fault and
// empty/garbage messages that must NOT match, plus case-insensitivity. The
// negative cases are the core of the security review finding: transient
// rate-limit / capacity / overload messages that mention tokens or input
// exceeding something must NOT be demoted to status 0, or retry + breaker
// protection is silently stripped.
func TestIsContextOverflowMessage(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		// One positive per signature.
		{"Your input exceeds the context window of this model.", true}, // context window
		{"input exceeds the context length", true},                     // context length
		{"maximum context length exceeded", true},                      // maximum context
		{"prompt exceeds the token limit", true},                       // exceeds the token limit
		{"request exceeded the token limit for this model", true},      // exceeded the token limit
		{"YOUR INPUT EXCEEDS THE CONTEXT WINDOW.", true},               // case-insensitivity
		// Negatives: genuine transient / capacity / unrelated messages must not match.
		{"token limit reached for this minute, retry in 5s", false},       // transient rate-limit
		{"per-minute token limit exceeded, retry shortly", false},         // transient rate-limit
		{"input exceeds the current queue capacity, please retry", false}, // transient capacity
		{"The model produced an internal error", false},
		{"engine overloaded", false},
		{"service unavailable", false},
		{"", false},
		{"rate limit reached", false},
	}
	for _, tc := range cases {
		t.Run(tc.msg, func(t *testing.T) {
			if got := isContextOverflowMessage(tc.msg); got != tc.want {
				t.Errorf("isContextOverflowMessage(%q) = %v, want %v", tc.msg, got, tc.want)
			}
		})
	}
}

// TestProviderCodeToHTTPStatus exercises the mapping helper directly.
func TestProviderCodeToHTTPStatus(t *testing.T) {
	cases := []struct {
		code       string
		wantStatus int
		retryable  bool
	}{
		{"rate_limit_exceeded", 429, true},
		{"server_error", 503, true},
		{"engine_overloaded", 503, true},
		{"service_unavailable", 503, true},
		{"gateway_timeout", 504, true},
		{"timeout", 504, true},
		{"subscription_sharing_usage_unavailable", 503, true},
		{"subscription_sharing_user_unavailable", 503, true},
		// Permanent / unknown codes must be non-retryable.
		{"subscription_sharing_usage_limit_exceeded", 0, false},
		{"subscription_sharing_user_not_eligible", 0, false},
		{"subscription_sharing_unsupported_capability", 0, false},
		{"subscription_sharing_route_not_supported", 0, false},
		{"subscription_sharing_invalid_user", 0, false},
		{"chatpass_v2_scope_not_authorized", 0, false},
		{"chatpass_v2_invalid_authorization_context", 0, false},
		{"content_filter", 0, false},
		{"invalid_request_error", 0, false},
		{"model_not_found", 0, false},
		{"insufficient_quota", 0, false},
		{"access_denied", 0, false},
		{"", 0, false},
		{"some_future_unknown_code", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			got := providerCodeToHTTPStatus(tc.code)
			if got != tc.wantStatus {
				t.Errorf("providerCodeToHTTPStatus(%q) = %d, want %d", tc.code, got, tc.wantStatus)
			}
		})
	}
}

// TestTranslateIncompleteContentFilter verifies a response.incomplete event with
// a content_filter reason surfaces a human-readable, non-cryptic terminal error
// that (a) names the content filter / upstream moderation in plain terms, (b)
// still carries the raw "content_filter" token for diagnosability, and (c) hints
// the user can retry. The usage chunk is still emitted alongside the error.
// translate is driven directly (it is a pure function over a constructed event
// union, no real client needed).
func TestTranslateIncompleteContentFilter(t *testing.T) {
	event := responses.ResponseStreamEventUnion{
		Type: "response.incomplete",
		Response: responses.Response{
			Status: responses.ResponseStatusIncomplete,
			IncompleteDetails: responses.ResponseIncompleteDetails{
				Reason: "content_filter",
			},
			Usage: responses.ResponseUsage{InputTokens: 30, OutputTokens: 0},
		},
	}
	chunks, err := translate(event, &streamState{})
	if err == nil {
		t.Fatal("expected an error from response.incomplete (content_filter), got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "content filter") {
		t.Errorf("error %q does not name the content filter in human terms", msg)
	}
	if !strings.Contains(msg, "moderation") {
		t.Errorf("error %q does not mention upstream moderation", msg)
	}
	if !strings.Contains(msg, "content_filter") {
		t.Errorf("error %q dropped the raw reason token (diagnosability)", msg)
	}
	if !strings.Contains(msg, "Retype") && !strings.Contains(msg, "resend") && !strings.Contains(msg, "retry") {
		t.Errorf("error %q does not hint at retrying", msg)
	}
	// The usage chunk is still emitted before the error, exactly as before.
	if len(chunks) != 1 || chunks[0].Kind != port.ChunkUsage {
		t.Errorf("expected a single usage chunk before the error, got %+v", chunks)
	}
}

// TestTranslateIncompleteUnknownReason pins the forward-compatible fallback: an
// unknown / future incomplete reason renders as the plain
// "response incomplete: <reason>" form (the reason enum is never hard-coded
// exhaustively).
func TestTranslateIncompleteUnknownReason(t *testing.T) {
	event := responses.ResponseStreamEventUnion{
		Type: "response.incomplete",
		Response: responses.Response{
			Status: responses.ResponseStatusIncomplete,
			IncompleteDetails: responses.ResponseIncompleteDetails{
				Reason: "some_future_reason",
			},
		},
	}
	_, err := translate(event, &streamState{})
	if err == nil {
		t.Fatal("expected an error from response.incomplete (unknown reason), got nil")
	}
	if got, want := err.Error(), "response incomplete: unknown reason"; got != want {
		t.Errorf("unknown-reason message = %q, want %q", got, want)
	}
}

// TestTranslateMultipleReasoningSummariesNoError pins that multiple
// reasoning_summary_text.delta events with differing summary_index remain
// display-only ChunkReasoning values. Their identities are independent from the
// visible output-text projection and the deltas concatenate in arrival order.
func TestTranslateMultipleReasoningSummariesNoError(t *testing.T) {
	got := decodeFixture(t, "multi_reasoning_summary.sse")
	want := []port.Chunk{
		{Kind: port.ChunkReasoning, Text: "First summary."},
		{Kind: port.ChunkReasoning, Text: "Second summary."},
	}
	assertChunks(t, got, want)
}

func assertChunks(t *testing.T, got, want []port.Chunk) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d chunks, want %d:\n got=%+v\nwant=%+v", len(got), len(want), got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Kind != w.Kind {
			t.Errorf("chunk %d kind = %v, want %v", i, g.Kind, w.Kind)
		}
		if g.Text != w.Text {
			t.Errorf("chunk %d text = %q, want %q", i, g.Text, w.Text)
		}
		if g.Stop != w.Stop {
			t.Errorf("chunk %d stop = %q, want %q", i, g.Stop, w.Stop)
		}
		if (g.ToolCall == nil) != (w.ToolCall == nil) {
			t.Errorf("chunk %d tool-call presence mismatch: got %v want %v", i, g.ToolCall, w.ToolCall)
		} else if w.ToolCall != nil {
			if g.ToolCall.ID != w.ToolCall.ID || g.ToolCall.Name != w.ToolCall.Name ||
				string(g.ToolCall.Args) != string(w.ToolCall.Args) || g.ToolCall.ItemID != w.ToolCall.ItemID {
				t.Errorf("chunk %d tool call = %+v, want %+v", i, g.ToolCall, w.ToolCall)
			}
		}
		if (g.Usage == nil) != (w.Usage == nil) {
			t.Errorf("chunk %d usage presence mismatch", i)
		} else if w.Usage != nil && *g.Usage != *w.Usage {
			t.Errorf("chunk %d usage = %+v, want %+v", i, *g.Usage, *w.Usage)
		}
		if g.ReasoningItemID != w.ReasoningItemID {
			t.Errorf("chunk %d reasoning_item_id = %q, want %q", i, g.ReasoningItemID, w.ReasoningItemID)
		}
	}
}

func TestBuildParams(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`)
	req := port.LLMRequest{
		System: prompt.Layered{StablePrefix: "You are a coding agent.", VolatileSuffix: "<env>linux</env>"},
		Model:  "gpt-5.2",
		Tools: []tool.ToolSpec{
			{Name: "read_file", Description: "Read a file.", Schema: schema},
		},
		Messages: []session.Message{
			session.NewUserMessage("open main.go"),
			func() session.Message {
				return session.NewAssistantMessage("", packReasoningItems([]reasoningItem{{ID: "rs_1", Blob: "REASONING_BLOB"}}), []session.ToolCall{
					session.NewToolCall("call_1", "read_file", json.RawMessage(`{"path":"main.go"}`)),
				})
			}(),
			session.NewToolMessage(session.NewToolResult("call_1", "package main")),
			session.NewAssistantMessage("done", "", nil),
		},
	}
	params, err := buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}

	if params.Model != "gpt-5.2" {
		t.Errorf("Model = %q, want gpt-5.2", params.Model)
	}
	if got := params.Instructions.Value; got != "You are a coding agent.\n\n<env>linux</env>" {
		t.Errorf("Instructions = %q", got)
	}
	if v := params.Store.Value; v != false {
		t.Errorf("Store = %v, want false", v)
	}
	if len(params.Include) != 1 || params.Include[0] != "reasoning.encrypted_content" {
		t.Errorf("Include = %v, want [reasoning.encrypted_content]", params.Include)
	}
	if len(params.Tools) != 1 {
		t.Fatalf("Tools len = %d, want 1", len(params.Tools))
	}
	fn := params.Tools[0].OfFunction
	if fn == nil || fn.Name != "read_file" {
		t.Fatalf("tool 0 = %+v, want function read_file", params.Tools[0])
	}
	if fn.Parameters["type"] != "object" {
		t.Errorf("tool params type = %v, want object", fn.Parameters["type"])
	}

	// The input item list must round-trip via JSON to the expected wire shape:
	// user message, reasoning (encrypted), function_call, function_call_output,
	// assistant message.
	raw, err := json.Marshal(params.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}
	if len(items) != 5 {
		t.Fatalf("input items = %d, want 5:\n%s", len(items), raw)
	}
	wantTypesOrSentinels := []func(map[string]any) bool{
		func(m map[string]any) bool { return m["role"] == "user" },
		func(m map[string]any) bool {
			return m["type"] == "reasoning" && m["encrypted_content"] == "REASONING_BLOB"
		},
		func(m map[string]any) bool {
			// NewToolCall leaves ItemID empty → no "id" key must appear in wire JSON.
			_, hasID := m["id"]
			return m["type"] == "function_call" && m["call_id"] == "call_1" && !hasID
		},
		func(m map[string]any) bool { return m["type"] == "function_call_output" && m["call_id"] == "call_1" },
		func(m map[string]any) bool { return m["role"] == "assistant" },
	}
	for i, check := range wantTypesOrSentinels {
		if !check(items[i]) {
			t.Errorf("input item %d unexpected: %v", i, items[i])
		}
	}
}

// TestItemIDRoundTrip verifies that a ToolCall carrying a non-empty ItemID has
// its item id forwarded as the "id" field in the wire JSON, and that a ToolCall
// with an empty ItemID omits the "id" key entirely. This pins the fix for the
// "Duplicate item found with id fc_N" error from Azure GPT-5.x with store:false:
// without the ItemID round-trip, each replayed function_call item has no "id",
// causing the provider to auto-assign sequential fc_N values that can collide
// with items from the current response.
func TestItemIDRoundTrip(t *testing.T) {
	// Part 1: non-empty ItemID is forwarded as "id" in the wire JSON.
	req := port.LLMRequest{
		Model: "gpt-5.5",
		Messages: []session.Message{
			session.NewUserMessage("do stuff"),
			session.NewAssistantMessage("", "", []session.ToolCall{
				{ID: "call_abc", Name: "read_file",
					Args: json.RawMessage(`{"path":"a.go"}`), ItemID: "fc_3"},
			}),
			session.NewToolMessage(session.NewToolResult("call_abc", "content of a")),
			session.NewAssistantMessage("done", "", nil),
		},
	}
	params, err := buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	raw, err := json.Marshal(params.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}
	var fcItem map[string]any
	for _, it := range items {
		if it["type"] == "function_call" {
			fcItem = it
			break
		}
	}
	if fcItem == nil {
		t.Fatalf("no function_call item in:\n%s", raw)
	}
	if got, ok := fcItem["id"].(string); !ok || got != "fc_3" {
		t.Errorf("function_call item[id] = %v, want %q (ItemID must be forwarded as id)", fcItem["id"], "fc_3")
	}
	if got := fcItem["call_id"]; got != "call_abc" {
		t.Errorf("function_call item[call_id] = %v, want %q", got, "call_abc")
	}

	// Part 2: empty ItemID (via NewToolCall) omits the "id" key entirely.
	req2 := port.LLMRequest{
		Model: "gpt-5.5",
		Messages: []session.Message{
			session.NewUserMessage("do stuff"),
			session.NewAssistantMessage("", "", []session.ToolCall{
				session.NewToolCall("call_xyz", "write_file", json.RawMessage(`{"path":"b.go"}`)),
			}),
			session.NewToolMessage(session.NewToolResult("call_xyz", "ok")),
			session.NewAssistantMessage("done", "", nil),
		},
	}
	params2, err := buildParams(req2)
	if err != nil {
		t.Fatalf("buildParams (no ItemID): %v", err)
	}
	raw2, err := json.Marshal(params2.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input (no ItemID): %v", err)
	}
	var items2 []map[string]any
	if err := json.Unmarshal(raw2, &items2); err != nil {
		t.Fatalf("unmarshal input (no ItemID): %v", err)
	}
	for _, it := range items2 {
		if it["type"] == "function_call" {
			if _, hasID := it["id"]; hasID {
				t.Errorf("empty ItemID must not produce an id key; got item: %v", it)
			}
		}
	}
}

// TestItemIDMultiTurnRoundTrip verifies the production bug scenario: two assistant
// turns each carrying function_call items with the SAME ItemID value (e.g. both
// "fc_1" — the real Azure counter-reset-per-response bug). Both items must appear
// in the serialized stateless replay input with the correct "id" field forwarded.
//
// Without the ItemID fix the provider auto-assigns sequential fc_N values that
// collide across turns and produces "Duplicate item found with id fc_N" (Azure
// GPT-5.x). This test exercises the EXACT multi-turn assembly path through
// assistantItems in a two-turn conversation with distinct call_ids but the same
// provider-assigned item id.
func TestItemIDMultiTurnRoundTrip(t *testing.T) {
	req := port.LLMRequest{
		Model: "gpt-5.5",
		Messages: []session.Message{
			session.NewUserMessage("do two things"),
			// Turn 1: ItemID "fc_1" (e.g. first response, counter reset to 1)
			session.NewAssistantMessage("", "", []session.ToolCall{
				{ID: "call_t1", Name: "read_file",
					Args: json.RawMessage(`{"path":"a.go"}`), ItemID: "fc_1"},
			}),
			session.NewToolMessage(session.NewToolResult("call_t1", "content of a")),
			// Turn 2: ALSO ItemID "fc_1" — the Azure counter resets per response
			session.NewAssistantMessage("", "", []session.ToolCall{
				{ID: "call_t2", Name: "read_file",
					Args: json.RawMessage(`{"path":"b.go"}`), ItemID: "fc_1"},
			}),
			session.NewToolMessage(session.NewToolResult("call_t2", "content of b")),
			session.NewAssistantMessage("done", "", nil),
		},
	}
	params, err := buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	raw, err := json.Marshal(params.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}

	// Collect all function_call items.
	var fcItems []map[string]any
	for _, it := range items {
		if it["type"] == "function_call" {
			fcItems = append(fcItems, it)
		}
	}
	if len(fcItems) != 2 {
		t.Fatalf("expected 2 function_call items, got %d:\n%s", len(fcItems), raw)
	}

	// Both must carry id == "fc_1" (the preserved ItemID).
	for i, fc := range fcItems {
		if got, ok := fc["id"].(string); !ok || got != "fc_1" {
			t.Errorf("function_call item %d: id = %v, want %q", i, fc["id"], "fc_1")
		}
	}

	// The two items must have DISTINCT call_ids (they are different calls).
	if fcItems[0]["call_id"] == fcItems[1]["call_id"] {
		t.Errorf("function_call items have the same call_id %q; they should differ",
			fcItems[0]["call_id"])
	}
	if fcItems[0]["call_id"] != "call_t1" {
		t.Errorf("function_call item 0 call_id = %v, want call_t1", fcItems[0]["call_id"])
	}
	if fcItems[1]["call_id"] != "call_t2" {
		t.Errorf("function_call item 1 call_id = %v, want call_t2", fcItems[1]["call_id"])
	}
}

// TestBuildToolsStrictOff asserts that function tools are sent NON-STRICT: the
// FunctionToolParam.Strict field is left unset (the param.Opt zero value), so the
// SDK omits it and the upstream default (non-strict) applies. A Shell-shaped schema
// with an optional `timeout_ms` not listed in `required` would 400 under strict
// mode on a strict-enforcing OpenAI-compatible upstream; non-strict accepts it.
func TestBuildToolsStrictOff(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"},"timeout_ms":{"type":"integer"}},"required":["command"]}`)
	tools, err := buildTools([]tool.ToolSpec{
		{Name: "run_command", Description: "Run a command.", Schema: schema},
	})
	if err != nil {
		t.Fatalf("buildTools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("tools len = %d, want 1", len(tools))
	}
	fn := tools[0].OfFunction
	if fn == nil || fn.Name != "run_command" {
		t.Fatalf("tool 0 = %+v, want function run_command", tools[0])
	}
	// Strict must be the zero param.Opt (unset → SDK omits it → non-strict default).
	if fn.Strict.Valid() {
		t.Errorf("Strict is set (=%v); want unset/false (non-strict)", fn.Strict.Value)
	}
	if fn.Strict.Value {
		t.Errorf("Strict.Value = true, want false")
	}
}

// TestRequestNoOrphanedFunctionCallAfterInterrupt drives a session to a cancelled
// turn (assistant function_call with no output), recovers it via Interrupt (which
// closes out the orphan), and asserts the built request has a matching
// function_call_output for every function_call — no orphan that OpenAI would
// reject.
func TestRequestNoOrphanedFunctionCallAfterInterrupt(t *testing.T) {
	sess := &session.Session{ID: "s1", Mode: session.ModeDefault, State: session.StateIdle, Conversation: &session.Conversation{}}
	if err := sess.RecordUserPrompt("read the file", nil); err != nil {
		t.Fatalf("RecordUserPrompt: %v", err)
	}
	if err := sess.BeginTurn(); err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}
	calls := []session.ToolCall{session.NewToolCall("call_1", "read_file", json.RawMessage(`{"path":"x"}`))}
	if err := sess.RecordAssistant(session.NewAssistantMessage("", "", calls)); err != nil {
		t.Fatalf("RecordAssistant: %v", err)
	}
	if err := sess.Cancel(); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if err := sess.Interrupt(); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}

	params, err := buildParams(port.LLMRequest{
		Model:    "gpt-5.2",
		Messages: sess.Conversation.Messages,
	})
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	raw, err := json.Marshal(params.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}
	callIDs := map[string]bool{}
	outputIDs := map[string]bool{}
	for _, m := range items {
		switch m["type"] {
		case "function_call":
			if id, ok := m["call_id"].(string); ok {
				callIDs[id] = true
			}
		case "function_call_output":
			if id, ok := m["call_id"].(string); ok {
				outputIDs[id] = true
			}
		}
	}
	if len(callIDs) == 0 {
		t.Fatalf("precondition: expected at least one function_call:\n%s", raw)
	}
	for id := range callIDs {
		if !outputIDs[id] {
			t.Fatalf("function_call %q has no matching function_call_output (orphan)", id)
		}
	}
}

func TestBuildParamsInvalidSchema(t *testing.T) {
	req := port.LLMRequest{
		Model: "m",
		Tools: []tool.ToolSpec{{Name: "bad", Schema: json.RawMessage(`{not json`)}},
	}
	if _, err := buildParams(req); err == nil {
		t.Fatal("expected error for invalid tool schema, got nil")
	}
}

// TestStreamContextCancel drives the real Stream method against a stub SSE
// server that streams slowly, and cancels the context mid-stream. The iterator
// must stop yielding without reporting the cancellation as a stream error.
func TestStreamContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, ok := w.(http.Flusher)
		if !ok {
			t.Error("response writer is not a flusher")
			return
		}
		w.WriteHeader(http.StatusOK)
		// Emit a couple of deltas slowly so the client can cancel mid-stream.
		for i := 0; i < 50; i++ {
			_, _ = w.Write([]byte("event: response.output_text.delta\n"))
			_, _ = w.Write([]byte(`data: {"type":"response.output_text.delta","sequence_number":` +
				itoa(i) + `,"delta":"x"}` + "\n\n"))
			fl.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	defer srv.Close()

	p := New(WithAPIKey("test-key"), WithBaseURL(srv.URL+"/v1"), testAllowLoopbackHTTP())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seq, err := p.Stream(ctx, port.LLMRequest{Model: "m", Messages: []session.Message{session.NewUserMessage("hi")}})
	if err != nil {
		t.Fatalf("Stream returned outer error: %v", err)
	}

	var n int
	for c, err := range seq {
		if err != nil {
			t.Fatalf("iterator surfaced error on cancel: %v", err)
		}
		_ = c
		n++
		if n == 2 {
			cancel()
		}
	}
	if n < 1 {
		t.Fatal("expected at least one chunk before cancel")
	}
	if n >= 50 {
		t.Fatalf("got %d chunks; cancellation did not stop the stream", n)
	}
}

// TestStreamRecoversInvalidEncryptedContent pins the one-shot stateless replay
// recovery: a pre-commit 400 naming an invalid encrypted reasoning item causes one
// retry with only reasoning blobs removed. Its first response deliberately uses a
// non-standard envelope, so the safe display projection is generic while the
// unwrap-visible SDK diagnostic still activates the narrow compatibility fallback.
// Visible/tool history and provider-assigned
// function-call item IDs remain intact so recovery does not create a second replay bug.
func TestStreamRecoversInvalidEncryptedContent(t *testing.T) {
	var (
		bodies  [][]byte
		headers []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		bodies = append(bodies, body)
		headers = append(headers, r.Header.Get(sessionIDHeaderName))
		if len(bodies) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"detail":"The encrypted content for item rs_bad could not be verified. Reason: Encrypted content could not be decrypted or parsed"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(
			"event: response.output_text.delta\n" +
				`data: {"type":"response.output_text.delta","sequence_number":0,"delta":"recovered"}` + "\n\n" +
				"event: response.completed\n" +
				`data: {"type":"response.completed","sequence_number":1,"response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"))
	}))
	defer srv.Close()

	assistant := session.NewAssistantMessage("", packReasoningItems([]reasoningItem{{ID: "rs_bad", Blob: "opaque-blob"}}), []session.ToolCall{{
		ID: "call_1", Name: "Read", Args: json.RawMessage(`{"path":"README.md"}`), ItemID: "fc_keep",
	}})
	assistant.ReasoningItemID = "rs_bad"
	assistant.Text = "visible assistant text"
	assistant.ProviderPhase = "commentary"
	req := port.LLMRequest{Model: "gpt-5.6-terra", Messages: []session.Message{
		session.NewUserMessage("inspect"),
		assistant,
		{Role: session.RoleTool, ToolResult: func() *session.ToolResult {
			result := session.NewToolResult("call_1", "ok")
			return &result
		}()},
	}}
	p := New(WithAPIKey("test-key"), WithBaseURL(srv.URL+"/v1"), testAllowLoopbackHTTP())
	ctx := port.WithSessionID(context.Background(), "fallback-session")
	seq, err := p.Stream(ctx, req)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	var text string
	for chunk, streamErr := range seq {
		if streamErr != nil {
			t.Fatalf("recovery stream: %v", streamErr)
		}
		if chunk.Kind == port.ChunkText {
			text += chunk.Text
		}
	}
	if text != "recovered" {
		t.Fatalf("text = %q, want recovered", text)
	}
	if len(bodies) != 2 {
		t.Fatalf("request count = %d, want exactly 2", len(bodies))
	}
	for i, header := range headers {
		if header != "fallback-session" {
			t.Errorf("request %d X-Mecatl-Session-ID = %q, want fallback-session", i, header)
		}
	}

	var first, second struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(bodies[0], &first); err != nil {
		t.Fatalf("decode first request: %v", err)
	}
	if err := json.Unmarshal(bodies[1], &second); err != nil {
		t.Fatalf("decode fallback request: %v", err)
	}
	if got := countInputType(first.Input, "reasoning"); got != 1 {
		t.Fatalf("first reasoning items = %d, want 1", got)
	}
	if got := countInputType(second.Input, "reasoning"); got != 0 {
		t.Fatalf("fallback reasoning items = %d, want 0", got)
	}
	firstWithoutReasoning := make([]map[string]any, 0, len(first.Input)-1)
	for _, item := range first.Input {
		if item["type"] != "reasoning" {
			firstWithoutReasoning = append(firstWithoutReasoning, item)
		}
	}
	wantKept, _ := json.Marshal(firstWithoutReasoning)
	gotKept, _ := json.Marshal(second.Input)
	if !bytes.Equal(gotKept, wantKept) {
		t.Fatalf("fallback changed non-reasoning history:\n got: %s\nwant: %s", gotKept, wantKept)
	}
	var keptID string
	for _, item := range second.Input {
		if item["type"] == "function_call" {
			keptID, _ = item["id"].(string)
		}
	}
	if keptID != "fc_keep" {
		t.Fatalf("fallback function-call item id = %q, want fc_keep", keptID)
	}
	if req.Messages[1].Reasoning != packReasoningItems([]reasoningItem{{ID: "rs_bad", Blob: "opaque-blob"}}) || req.Messages[1].ReasoningItemID != "rs_bad" {
		t.Fatal("recovery mutated the caller's request")
	}
}

func TestStreamEncryptedReasoningRecoveryBoundary(t *testing.T) {
	invalidBody := `{"error":{"code":"invalid_encrypted_content","message":"Encrypted content could not be verified or decrypted"}}`
	tests := []struct {
		name      string
		reasoning string
		itemID    string
		body      string
	}{
		{name: "unrelated 400", reasoning: packReasoningItems([]reasoningItem{{ID: "rs_1", Blob: "blob"}}), body: `{"error":{"message":"unrelated bad parameter"}}`},
		{name: "bare historical ciphertext is unsupported", reasoning: "blob", itemID: "rs_legacy", body: invalidBody},
		{name: "partial current envelope is malformed", reasoning: `{"v":1,"items":[{"i":"rs_1","e":"blob"},{"i":"rs_2"}]}`, body: invalidBody},
		{name: "wrong version is unsupported", reasoning: `{"v":2,"items":[{"i":"rs_1","e":"blob"}]}`, body: invalidBody},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int
			var requestBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				requestBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			assistant := session.NewAssistantMessage("visible", tt.reasoning, nil)
			assistant.ReasoningItemID = tt.itemID
			req := port.LLMRequest{Model: "gpt-test", Messages: []session.Message{assistant}}
			err := collectStreamError(t, New(WithAPIKey("test-key"), WithBaseURL(srv.URL+"/v1"), testAllowLoopbackHTTP()), req)
			if err == nil {
				t.Fatal("stream error = nil, want rejected request")
			}
			if calls != 1 {
				t.Fatalf("request count = %d, want 1 (no hidden fallback)", calls)
			}
			if len(unpackReasoningItems(tt.reasoning)) == 0 {
				var wire struct {
					Input []map[string]any `json:"input"`
				}
				if err := json.Unmarshal(requestBody, &wire); err != nil {
					t.Fatalf("decode request: %v", err)
				}
				if got := countInputType(wire.Input, "reasoning"); got != 0 {
					t.Fatalf("unsupported/malformed reasoning serialized %d reasoning envelope(s), want 0", got)
				}
			}
		})
	}
}

func TestStreamDoesNotRepairPreChunkSSEError(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w,
			"event: error\n"+
				`data: {"type":"error","sequence_number":0,"code":"invalid_encrypted_content","message":"Encrypted content could not be verified or decrypted"}`+"\n\n")
	}))
	defer srv.Close()

	assistant := session.NewAssistantMessage("", packReasoningItems([]reasoningItem{{ID: "rs_1", Blob: "blob"}}), nil)
	assistant.ReasoningItemID = "rs_1"
	err := collectStreamError(t, New(WithAPIKey("test-key"), WithBaseURL(srv.URL+"/v1"), WithRequestOption(option.WithMaxRetries(0)), testAllowLoopbackHTTP()),
		port.LLMRequest{Model: "gpt-test", Messages: []session.Message{assistant}})
	if err == nil {
		t.Fatal("stream error = nil, want pre-chunk SSE rejection")
	}
	if calls != 1 {
		t.Fatalf("request count = %d, want 1 because HTTP 200 SSE errors do not unlock repair", calls)
	}
}

func TestStreamDoesNotRepairAfterNeutralChunk(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w,
			"event: response.reasoning_summary_text.delta\n"+
				`data: {"type":"response.reasoning_summary_text.delta","sequence_number":0,"delta":"thinking"}`+"\n\n"+
				"event: error\n"+
				`data: {"type":"error","sequence_number":1,"code":"invalid_encrypted_content","message":"Encrypted content could not be verified or decrypted"}`+"\n\n")
	}))
	defer srv.Close()

	assistant := session.NewAssistantMessage("", packReasoningItems([]reasoningItem{{ID: "rs_1", Blob: "blob"}}), nil)
	assistant.ReasoningItemID = "rs_1"
	err := collectStreamError(t, New(WithAPIKey("test-key"), WithBaseURL(srv.URL+"/v1"), WithRequestOption(option.WithMaxRetries(0)), testAllowLoopbackHTTP()),
		port.LLMRequest{Model: "gpt-test", Messages: []session.Message{assistant}})
	if err == nil {
		t.Fatal("stream error = nil, want invalid encrypted-content event")
	}
	if calls != 1 {
		t.Fatalf("request count = %d, want 1 after a neutral chunk committed the attempt", calls)
	}
}

func TestStreamFailedEncryptedReasoningFallbackIsNonRetryableAndCausal(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"invalid_encrypted_content","message":"Encrypted content could not be verified or decrypted"}}`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"server_error","message":"cleaned fallback unavailable"}}`)
	}))
	defer srv.Close()

	assistant := session.NewAssistantMessage("", packReasoningItems([]reasoningItem{{ID: "rs_1", Blob: "blob"}}), nil)
	assistant.ReasoningItemID = "rs_1"
	err := collectStreamError(t, New(WithAPIKey("test-key"), WithBaseURL(srv.URL+"/v1"), WithRequestOption(option.WithMaxRetries(0)), testAllowLoopbackHTTP()),
		port.LLMRequest{Model: "gpt-test", Messages: []session.Message{assistant}})
	if calls != 2 {
		t.Fatalf("request count = %d, want initial request plus exactly one cleaned fallback", calls)
	}
	var retryDecision interface{ Retryable() bool }
	if !errors.As(err, &retryDecision) || retryDecision.Retryable() {
		t.Fatalf("fallback error = %T %v, want explicit non-retryable marker", err, err)
	}
	var apiErr *oai.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("fallback error cause = %T %v, want unwrap-visible OpenAI 503", err, err)
	}
}

func collectStreamError(t *testing.T, p *Provider, req port.LLMRequest) error {
	t.Helper()
	seq, err := p.Stream(context.Background(), req)
	if err != nil {
		return err
	}
	var streamErr error
	for _, err := range seq {
		if err != nil {
			streamErr = err
		}
	}
	return streamErr
}

type testRoundTripFunc func(*http.Request) (*http.Response, error)

func (f testRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestHTTPClientIsFinalAfterGenericRequestOptions(t *testing.T) {
	var guardedCalls, bypassCalls int
	guarded := &http.Client{Transport: testRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		guardedCalls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(
				"event: response.completed\n" +
					`data: {"type":"response.completed","sequence_number":0,"response":{"status":"completed"}}` + "\n\n")),
			Request: req,
		}, nil
	})}
	bypass := &http.Client{Transport: testRoundTripFunc(func(*http.Request) (*http.Response, error) {
		bypassCalls++
		return nil, errors.New("guard bypassed")
	})}
	provider := New(
		WithAPIKey("test-key"),
		WithBaseURL("https://example.invalid/v1"),
		WithHTTPClient(guarded),
		WithRequestOption(option.WithHTTPClient(bypass)),
		WithMaxRetries(0),
	)
	if err := collectStreamError(t, provider, port.LLMRequest{Model: "gpt-test", Messages: []session.Message{session.NewUserMessage("hello")}}); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if guardedCalls != 1 || bypassCalls != 0 {
		t.Fatalf("guarded/bypass calls = %d/%d, want 1/0", guardedCalls, bypassCalls)
	}
}

func countInputType(items []map[string]any, kind string) int {
	var count int
	for _, item := range items {
		if item["type"] == kind {
			count++
		}
	}
	return count
}

func itoa(i int) string {
	return string(rune('0' + i%10)) // single-digit-ish; sequence_number value is not asserted
}

// TestResponseStreamErrorRetryDisposition exercises typed retry classification.
// Non-retryable 4xx (≠408/429) and context-overflow messages are permanent;
// transient codes (408, 429, 5xx) and unknown (0) are NOT permanent (fail-open).
func TestResponseStreamErrorRetryDisposition(t *testing.T) {
	tests := []struct {
		msg    string
		status int
		want   session.RetryDisposition
	}{
		// Non-retryable 4xx — permanent client-side rejections.
		{"response failed: invalid_request_error: bad request", 400, session.RetryDispositionPermanent},
		{"response failed: permission_error: forbidden", 403, session.RetryDispositionPermanent},
		{"response failed: not_found_error: not found", 404, session.RetryDispositionPermanent},
		// Retryable codes.
		{"response failed: rate_limit_exceeded: too many requests", 429, session.RetryDispositionRetryable},
		{"response failed: server_error: internal error", 503, session.RetryDispositionRetryable},
		{"response failed: gateway_timeout: upstream timeout", 504, session.RetryDispositionRetryable},
		// Status 0 is conservatively unknown.
		{"response failed: unknown code", 0, session.RetryDispositionUnknown},
		{"", 0, session.RetryDispositionUnknown},
		// Context overflow is permanent even with a transient-looking status.
		{"response failed: server_error: Your input exceeds the context window of this model.", 503, session.RetryDispositionPermanent},
		{"stream error: server_error: input exceeds the context length", 503, session.RetryDispositionPermanent},
		{"response failed: server_error: maximum context length exceeded", 503, session.RetryDispositionPermanent},
		{"response failed: server_error: prompt exceeds the token limit", 503, session.RetryDispositionPermanent},
		{"response failed: server_error: request exceeded the token limit for this model", 503, session.RetryDispositionPermanent},
	}
	for _, tt := range tests {
		e := &responseStreamError{msg: tt.msg, status: tt.status}
		if got := e.RetryDisposition(); got != tt.want {
			t.Errorf("RetryDisposition() = %v for msg=%q status=%d, want %v", got, tt.msg, tt.status, tt.want)
		}
	}
}

func TestResponseStreamErrorSafeCategory(t *testing.T) {
	e := &responseStreamError{msg: "response failed: rate_limit_exceeded: Too Many Requests", status: 429}
	if got := e.Error(); got != "provider request failed (429 Too Many Requests)" {
		t.Errorf("Error() = %q, want safe rate-limit category", got)
	}
}

// TestCurrentReasoningEnvelopeStampedExactly asserts that a current envelope
// produces a reasoning input item whose opaque id and encrypted content are
// forwarded verbatim. Message.ReasoningItemID is deliberately stale: replay must
// derive identity only from the current envelope.
func TestCurrentReasoningEnvelopeStampedExactly(t *testing.T) {
	m := session.NewAssistantMessage("", packReasoningItems([]reasoningItem{{ID: "rs_x", Blob: "REASONING_BLOB"}}), nil)
	m.ReasoningItemID = "rs_stale"
	req := port.LLMRequest{
		Model: "gpt-5.2",
		Messages: []session.Message{
			session.NewUserMessage("hi"),
			m,
		},
	}
	params, err := buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	raw, err := json.Marshal(params.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}
	var reasoning map[string]any
	for _, it := range items {
		if it["type"] == "reasoning" {
			reasoning = it
			break
		}
	}
	if reasoning == nil {
		t.Fatalf("no reasoning item in:\n%s", raw)
	}
	if got, ok := reasoning["id"].(string); !ok || got != "rs_x" {
		t.Errorf("reasoning item[id] = %v, want %q (current envelope id must be forwarded verbatim)\n%s", reasoning["id"], "rs_x", raw)
	}
	if got := reasoning["encrypted_content"]; got != "REASONING_BLOB" {
		t.Errorf("reasoning item[encrypted_content] = %v, want REASONING_BLOB", got)
	}
}

// TestBareHistoricalReasoningIsNotReplayed asserts the removed compatibility
// path cannot be revived by the vestigial Message.ReasoningItemID field. Bare
// ciphertext is unsupported and must never be reinterpreted as a current item.
func TestBareHistoricalReasoningIsNotReplayed(t *testing.T) {
	m := session.NewAssistantMessage("", "REASONING_BLOB", nil)
	m.ReasoningItemID = "rs_legacy"
	req := port.LLMRequest{
		Model: "gpt-5.2",
		Messages: []session.Message{
			session.NewUserMessage("hi"),
			m,
		},
	}
	params, err := buildParams(req)
	if err != nil {
		t.Fatalf("buildParams: %v", err)
	}
	raw, err := json.Marshal(params.Input.OfInputItemList)
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}
	for _, it := range items {
		if it["type"] == "reasoning" {
			t.Errorf("bare historical reasoning must be omitted, but found: %v\n%s", it, raw)
		}
	}
}

// TestTranslateProviderRouteEmitted pins the issue-#480 echo: a response.completed
// event whose raw JSON carries openrouter_metadata yields a ChunkProviderRoute
// (the selected downstream display label) BEFORE the usage/done chunks; a cache-hit
// completed event (metadata stripped) yields none.
func TestTranslateProviderRouteEmitted(t *testing.T) {
	sse := "event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","sequence_number":0,"delta":"hi"}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","sequence_number":1,"response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1},"openrouter_metadata":{"endpoints":{"available":[{"provider":"Google Vertex","selected":false},{"provider":"Anthropic","selected":true}]},"attempts":[{"provider":"Google Vertex"},{"provider":"Anthropic"}]}}}` + "\n\n"
	got, err := decodeSSE(strings.NewReader(sse))
	if err != nil {
		t.Fatalf("decodeSSE: %v", err)
	}
	want := []port.Chunk{
		{Kind: port.ChunkText, Text: "hi"},
		{Kind: port.ChunkProviderRoute, Text: "Anthropic"},
		{Kind: port.ChunkUsage, Usage: &session.Usage{InputTokens: 1, OutputTokens: 1}},
		{Kind: port.ChunkDone, Stop: session.StopEndTurn},
	}
	assertChunks(t, got, want)
}

// TestTranslateProviderRouteAbsentOnCacheHit pins the honest degradation: a
// response.completed with NO openrouter_metadata (a cache hit, or any
// non-openrouter response) emits no ChunkProviderRoute — never a fabricated value.
func TestTranslateProviderRouteAbsentOnCacheHit(t *testing.T) {
	sse := "event: response.completed\n" +
		`data: {"type":"response.completed","sequence_number":0,"response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	got, err := decodeSSE(strings.NewReader(sse))
	if err != nil {
		t.Fatalf("decodeSSE: %v", err)
	}
	for _, c := range got {
		if c.Kind == port.ChunkProviderRoute {
			t.Fatalf("cache-hit completed emitted ChunkProviderRoute %q, want none", c.Text)
		}
	}
}

// TestStreamStampsProviderBodyAndHeader is the STRICT wire-injection guard
// (issue #480): with WithOpenRouterProviderPreferences + WithOpenRouterMetadata armed, the
// outgoing request body carries the `provider` object (order + allow_fallbacks)
// and the X-OpenRouter-Metadata header; with neither (the openai-entry parity
// path) it carries NEITHER. This is the only thing standing between us and a
// silent SDK behaviour change on WithJSONSet — keep it strict.
func TestStreamStampsProviderBodyAndHeader(t *testing.T) {
	completed := "event: response.completed\n" +
		`data: {"type":"response.completed","sequence_number":0,"response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1},"openrouter_metadata":{"endpoints":{"available":[{"provider":"Anthropic","selected":true}]}}}}` + "\n\n"

	type captured struct {
		body        map[string]any
		metadataHdr string
	}
	serve := func(capd *captured) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			}
			capd.metadataHdr = r.Header.Get("X-OpenRouter-Metadata")
			if err := json.Unmarshal(raw, &capd.body); err != nil {
				t.Errorf("unmarshal request body: %v (body=%s)", err, raw)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(completed))
		}))
	}

	stream := func(t *testing.T, p *Provider) bool {
		t.Helper()
		seq, err := p.Stream(context.Background(), port.LLMRequest{
			Model:    "anthropic/claude-sonnet-4-6",
			Messages: []session.Message{session.NewUserMessage("hi")},
		})
		if err != nil {
			t.Fatalf("Stream outer error: %v", err)
		}
		var routed bool
		for chunk, err := range seq {
			if err != nil {
				t.Fatalf("stream error: %v", err)
			}
			if chunk.Kind == port.ChunkProviderRoute {
				routed = true
			}
		}
		return routed
	}

	t.Run("openrouter entry stamps provider object and header", func(t *testing.T) {
		var capd captured
		srv := serve(&capd)
		defer srv.Close()
		allow := false
		p := New(
			WithAPIKey("k"), WithBaseURL(srv.URL+"/v1"), testAllowLoopbackHTTP(),
			WithOpenRouterProviderPreferences(func(string) *OpenRouterProviderPreferences {
				return &OpenRouterProviderPreferences{Order: []string{"anthropic", "google-vertex"}, AllowFallbacks: &allow}
			}),
			WithOpenRouterMetadata(true),
		)
		if routed := stream(t, p); !routed {
			t.Error("openrouter entry did not emit provider route from armed metadata")
		}

		prov, ok := capd.body["provider"].(map[string]any)
		if !ok {
			t.Fatalf("request body missing provider object; body=%v", capd.body)
		}
		order, ok := prov["order"].([]any)
		if !ok || len(order) != 2 || order[0] != "anthropic" || order[1] != "google-vertex" {
			t.Errorf("provider.order = %v, want [anthropic google-vertex]", prov["order"])
		}
		if af, ok := prov["allow_fallbacks"].(bool); !ok || af != false {
			t.Errorf("provider.allow_fallbacks = %v, want false", prov["allow_fallbacks"])
		}
		if capd.metadataHdr != "enabled" {
			t.Errorf("X-OpenRouter-Metadata = %q, want enabled", capd.metadataHdr)
		}
	})

	t.Run("nil prefs resolver sends no provider key but header still armed", func(t *testing.T) {
		var capd captured
		srv := serve(&capd)
		defer srv.Close()
		p := New(
			WithAPIKey("k"), WithBaseURL(srv.URL+"/v1"), testAllowLoopbackHTTP(),
			WithOpenRouterProviderPreferences(func(string) *OpenRouterProviderPreferences { return nil }),
			WithOpenRouterMetadata(true),
		)
		if routed := stream(t, p); !routed {
			t.Error("metadata-enabled entry did not emit provider route")
		}
		if _, present := capd.body["provider"]; present {
			t.Errorf("nil prefs resolver stamped a provider key; body=%v", capd.body)
		}
		if capd.metadataHdr != "enabled" {
			t.Errorf("X-OpenRouter-Metadata = %q, want enabled (echo works with no order)", capd.metadataHdr)
		}
	})

	t.Run("openai parity: neither option sends neither key nor header", func(t *testing.T) {
		var capd captured
		srv := serve(&capd)
		defer srv.Close()
		p := New(WithAPIKey("k"), WithBaseURL(srv.URL+"/v1"), testAllowLoopbackHTTP())
		if routed := stream(t, p); routed {
			t.Error("default (openai) entry emitted provider route from unarmed metadata")
		}
		if _, present := capd.body["provider"]; present {
			t.Errorf("default (openai) entry stamped a provider key; body=%v", capd.body)
		}
		if capd.metadataHdr != "" {
			t.Errorf("default (openai) entry sent X-OpenRouter-Metadata=%q, want empty", capd.metadataHdr)
		}
	})
}

// TestStopDetailNamesCollapsedStatus pins that every terminal status mapStop
// collapses into StopError is named, refined by a known incomplete reason.
func TestStopDetailNamesCollapsedStatus(t *testing.T) {
	cases := []struct {
		status responses.ResponseStatus
		reason string
		want   string
	}{
		{responses.ResponseStatusIncomplete, "max_output_tokens", "incomplete:max_output_tokens"},
		{responses.ResponseStatusIncomplete, "content_filter", "incomplete:content_filter"},
		{responses.ResponseStatusIncomplete, "Something Unexpected", "incomplete"},
		{responses.ResponseStatusFailed, "", "failed"},
		{responses.ResponseStatusCompleted, "", ""},
		{responses.ResponseStatusCancelled, "", ""},
	}
	for _, tc := range cases {
		if got := stopDetail(tc.status, tc.reason); got != tc.want {
			t.Errorf("stopDetail(%q, %q) = %q, want %q", tc.status, tc.reason, got, tc.want)
		}
		if (mapStop(tc.status) == session.StopError) != (tc.want != "") {
			t.Errorf("status %q: mapStop=%q but stopDetail=%q; a StopError must carry a detail", tc.status, mapStop(tc.status), tc.want)
		}
	}
}

// TestDecodeCompletedIncompleteCarriesStopDetail drives a terminal response
// whose status is incomplete through the real decode path, so the done chunk
// must carry the refined detail, not only the stopDetail helper.
func TestDecodeCompletedIncompleteCarriesStopDetail(t *testing.T) {
	sse := "event: response.completed\n" +
		`data: {"type":"response.completed","sequence_number":1,"response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1,"input_tokens_details":{"cached_tokens":0},"output_tokens":1,"output_tokens_details":{"reasoning_tokens":1},"total_tokens":2}}}` + "\n\n"
	chunks, err := decodeSSE(strings.NewReader(sse))
	if err != nil {
		t.Fatalf("decodeSSE: %v", err)
	}
	done := chunks[len(chunks)-1]
	if done.Kind != port.ChunkDone || done.Stop != session.StopError || done.StopDetail != "incomplete:max_output_tokens" {
		t.Fatalf("done = %+v, want ChunkDone StopError incomplete:max_output_tokens", done)
	}
}
