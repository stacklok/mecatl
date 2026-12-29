package session_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// Distinct payload sentinels: no record Summary may contain any of them.
const (
	sentUserText     = "SECRET_USER_TEXT_SENTINEL"
	sentModelText    = "SECRET_MODEL_TEXT_SENTINEL"
	sentReasoning    = "SECRET_REASONING_SENTINEL"
	sentRefusal      = "SECRET_REFUSAL_SENTINEL"
	sentRootInstr    = "SECRET_ROOT_INSTR_SENTINEL"
	sentUserInstr    = "SECRET_USER_INSTR_SENTINEL"
	sentEffective    = "SECRET_EFFECTIVE_TEXT_SENTINEL"
	sentToolArgs     = "SECRET_TOOL_ARGS_SENTINEL"
	sentCallArgs     = "SECRET_CALL_ARGS_SENTINEL"
	sentToolOutput   = "SECRET_TOOL_OUTPUT_SENTINEL"
	sentToolJSON     = "SECRET_TOOL_JSON_SENTINEL"
	sentToolResource = "SECRET_TOOL_RESOURCE_SENTINEL"
	sentToolDiag     = "SECRET_TOOL_DIAGNOSTIC_SENTINEL"
	sentMedia        = "SECRET_MEDIA_BYTES_SENTINEL"
	sentMediaURI     = "SECRET_MEDIA_URI_SENTINEL"
	sentOpaque       = "SECRET_OPAQUE_PRIVATE_SENTINEL"
	sentFailure      = "SECRET_FAILURE_EXPLANATION_SENTINEL"
	sentEvidence     = "SECRET_EVIDENCE_SENTINEL"
	sentEnding       = "SECRET_ENDING_EXPLANATION_SENTINEL"
	sentToolDesc     = "SECRET_TOOL_DESC_SENTINEL"
	sentToolSchema   = "SECRET_TOOL_SCHEMA_SENTINEL"
	sentRecipe       = "SECRET_RECIPE_SENTINEL"
	sentSource       = "SECRET_CONTENT_SOURCE_SENTINEL"
	sentSettings     = "SECRET_SETTINGS_SENTINEL"
)

var recordSentinels = []string{sentUserText, sentModelText, sentReasoning, sentRefusal, sentRootInstr, sentUserInstr,
	sentEffective, sentToolArgs, sentCallArgs, sentToolOutput, sentToolJSON, sentToolResource, sentToolDiag, sentMedia,
	sentMediaURI, sentOpaque, sentFailure, sentEvidence, sentEnding, sentToolDesc, sentToolSchema, sentRecipe, sentSource,
	sentSettings}

// assertSummarySafe fails when s leaks a sentinel or spans lines.
func assertSummarySafe(t testing.TB, s string, sentinels []string) {
	t.Helper()
	for _, sentinel := range sentinels {
		if strings.Contains(s, sentinel) {
			t.Errorf("summary leaks %s: %q", sentinel, s)
		}
	}
	if strings.ContainsAny(s, "\n\r\u2028\u2029") {
		t.Errorf("summary spans lines: %q", s)
	}
}

type summaryFixtureState struct {
	snapshot session.Snapshot
	loaded   session.Snapshot
}

// summaryFixture accepts one record of every kind, each with sentinel text in
// every payload field, plus labels that need quoting or bounding.
func summaryFixture(t testing.TB) summaryFixtureState {
	t.Helper()
	h, s, p := newIteratorSession(t)
	scope := s.Snapshot().SessionID()
	text := func(v string) []session.ContentPart {
		return []session.ContentPart{{Text: new(v)},
			{Media: &session.Media{Kind: session.MediaKindImage, Source: session.MediaSourceInline, MIMEType: "image/png", InlineData: []byte(sentMedia)}},
			{Media: &session.Media{Kind: session.MediaKindDocument, Source: session.MediaSourceRemote, RemoteURI: "https://example.test/" + sentMediaURI, Title: sentMediaURI, Filename: sentMediaURI}}}
	}
	source := session.ContentSource{Description: sentSource, WorkspaceFile: &session.WorkspaceFileSource{Path: sentSource + ".txt"}}
	submit := func(f func(b *session.SessionCommit)) {
		t.Helper()
		b := beginBatch(t, s)
		f(b)
		submitBatch(t, s, b)
	}
	report := func(model string) session.UsageReport {
		return session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{
			{SelectedRoute: new("route"), SelectedModel: new(model), Counters: session.UsageCounters{Input: new(int64(10)), Output: new(int64(5)), CacheRead: new(int64(1)), CacheWrite: new(int64(0)), Reasoning: new(int64(2))}},
			{Counters: session.UsageCounters{Output: new(int64(0))}}}}
	}
	tools := []session.ToolDefinition{{Name: "read\nfile", Description: sentToolDesc, ArgumentSchema: []byte(`{"description":"` + sentToolSchema + `"}`)}}
	for i := range 9 {
		tools = append(tools, session.ToolDefinition{Name: "tool-" + string(rune('a'+i)), Description: sentToolDesc, ArgumentSchema: []byte("true")})
	}

	submit(func(b *session.SessionCommit) {
		mustBatch(t, b.Create())
		mustBatch(t, b.ReplaceRootInstructions(scope, session.RootInstructions{Blocks: []session.InstructionBlock{{Key: "root", Parts: text(sentRootInstr), Source: source}}}))
		mustBatch(t, b.ReplaceUserInstructions(scope, session.UserInstructions{Blocks: []session.InstructionBlock{{Key: "a", Parts: text(sentUserInstr), Source: source}, {Key: "b", Parts: text(sentUserInstr), Source: source}}}))
		mustBatch(t, b.ReplaceToolCatalog(scope, session.ToolCatalog{Tools: tools}))
		mustBatch(t, b.ReplaceModelBinding(scope, session.ModelBinding{Route: "route\nline", APIFlavor: "api", Model: strings.Repeat("m", 100),
			Settings: session.ModelSettings{ReasoningEffort: new(sentSettings), Options: value.Map{"k": value.String(sentSettings)}}}))
	})
	var run session.RunID
	submit(func(b *session.SessionCommit) {
		run = batchRun(t, b)
		_, err := b.AddUserInput(run, session.UserInput{Parts: text(sentUserText)})
		mustBatch(t, err)
		mustBatch(t, b.AddEffectiveInput(run, session.EffectiveInput{Inputs: []session.InputItem{{UserInputID: new(uint64(1))},
			{Inline: &session.AttributedInput{Parts: text(sentEffective), Actor: "harness", Purpose: session.PromptContext, Source: source}}}}))
	})
	recipe := session.ConstructionRecipe{Algorithm: "alg", Version: 1, Parameters: []byte(sentRecipe), Check: []byte(sentRecipe)}
	var first, second session.ModelRequestID
	submit(func(b *session.SessionCommit) {
		var err error
		first, err = b.AddModelRequest(run, captureCommit(t, b), session.ModelRequest{Recipe: recipe})
		mustBatch(t, err)
	})
	submit(func(b *session.SessionCommit) {
		mustBatch(t, b.AddInvocationFailure(first, session.InvocationFailure{Class: session.InvocationFailureTransport, Explanation: new(sentFailure),
			Evidence: &session.ObservedEvidence{Detail: new(sentEvidence), Correlation: new(sentEvidence)}}))
		_, err := b.AddUsage(nil, &first, session.UsagePurposeMain, report("first"))
		mustBatch(t, err)
	})
	submit(func(b *session.SessionCommit) {
		var err error
		second, err = b.AddModelRequest(run, captureCommit(t, b), session.ModelRequest{Recipe: recipe, RetryOf: new(first.RunRelative())})
		mustBatch(t, err)
	})
	var usage session.UsageID
	submit(func(b *session.SessionCommit) {
		content := func(kind session.ResponseContentKind, v string) session.ResponseItem {
			return session.ResponseItem{Content: &session.ResponseContent{Kind: kind, Parts: text(v)}}
		}
		withPrivate := func(item session.ResponseItem) session.ResponseItem {
			item.Private = &session.OpaqueProviderData{Adapter: "adapter", Kind: "kind", Version: 1, Data: []byte(sentOpaque)}
			return item
		}
		call := func(name string) session.ResponseItem {
			return session.ResponseItem{Call: &session.RequestedCall{ProviderCallID: "call-" + name, Name: name, Arguments: []byte(`{"x":"` + sentCallArgs + `"}`)}}
		}
		mustBatch(t, b.AddModelResponse(second, session.ModelResponse{Terminal: session.ResponseTerminalNormal, ProviderStopReason: new("stop\nreason"),
			Items: []session.ResponseItem{withPrivate(content(session.ResponseContentReasoning, sentReasoning)), content(session.ResponseContentOutput, sentModelText),
				withPrivate(content(session.ResponseContentRefusal, sentRefusal)), call("read\nfile"), call("write"), withPrivate(call("exec"))},
			Evidence: &session.ObservedEvidence{Detail: new(sentEvidence), Correlation: new(sentEvidence)}}))
		var err error
		usage, err = b.AddUsage(nil, &second, session.UsagePurposeMain, report("second"))
		mustBatch(t, err)
	})
	calls := func() []session.RequestedCallID {
		response, _ := s.Snapshot().RecordAt(s.Snapshot().RecordCount() - 2).ModelResponse()
		var ids []session.RequestedCallID
		for c := range response.Calls() {
			ids = append(ids, c.ID())
		}
		return ids
	}()
	args := value.Map{"k": value.String(sentToolArgs)}
	submit(func(b *session.SessionCommit) {
		mustBatch(t, b.AddToolInvocation(calls[0], session.ToolInvocation{Name: "read\nfile", Arguments: args}))
	})
	submit(func(b *session.SessionCommit) {
		mustBatch(t, b.AddToolDisposition(calls[0], session.ToolDisposition{Diagnostic: new(sentToolDiag), Returned: &session.ToolReturned{Status: session.ToolReturnSuccess,
			Output: session.ToolOutput{Capture: session.ToolCaptureComplete, Parts: []session.ToolOutputPart{
				{Content: &session.ContentPart{Text: new(sentToolOutput)}},
				{Content: &session.ContentPart{Media: &session.Media{Kind: session.MediaKindImage, Source: session.MediaSourceInline, MIMEType: "image/png", InlineData: []byte(sentMedia)}}},
				{JSON: new([]byte(`{"v":"` + sentToolJSON + `"}`))},
				{ResourceLink: &session.ToolResource{URI: "urn:" + sentToolResource, Name: new(sentToolResource), Title: new(sentToolResource), MIMEType: new(sentToolResource)}},
				{Resource: &session.ToolEmbeddedResource{Resource: session.ToolResource{URI: "urn:" + sentToolResource}, Text: new(sentToolResource)}},
				{Resource: &session.ToolEmbeddedResource{Resource: session.ToolResource{URI: "urn:" + sentToolResource}, Blob: new([]byte(sentToolResource))}},
			}}}}))
	})
	submit(func(b *session.SessionCommit) {
		mustBatch(t, b.AddToolInvocation(calls[1], session.ToolInvocation{Name: "write", Arguments: args, Prerequisites: []uint64{1}}))
	})
	submit(func(b *session.SessionCommit) {
		mustBatch(t, b.AddToolDisposition(calls[1], session.ToolDisposition{Diagnostic: new(sentToolDiag), NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedPolicyRejected}}))
		mustBatch(t, b.AddToolInvocation(calls[2], session.ToolInvocation{Name: "exec", Arguments: args}))
	})
	submit(func(b *session.SessionCommit) {
		mustBatch(t, b.AddToolDisposition(calls[2], session.ToolDisposition{Indeterminate: &session.ToolIndeterminate{Reason: session.ToolIndeterminateTimeout,
			Output: session.ToolOutput{Capture: session.ToolCaptureTruncated, Parts: []session.ToolOutputPart{{Content: &session.ContentPart{Text: new(sentToolOutput)}}}}}}))
	})
	submit(func(b *session.SessionCommit) {
		mustBatch(t, b.ReplaceUsage(usage, session.UsageReport{State: session.UsageReportWithdrawn}))
		mustBatch(t, b.AddRunEnded(run, session.RunEnded{Reason: session.RunEndedError, Explanation: new(sentEnding)}))
	})
	var run2 session.RunID
	var pending session.ModelRequestID
	submit(func(b *session.SessionCommit) {
		run2 = batchRun(t, b)
		_, err := b.AddUserInput(run2, session.UserInput{Parts: text(sentUserText)})
		mustBatch(t, err)
		pending, err = b.AddModelRequest(run2, captureCommit(t, b), session.ModelRequest{Recipe: recipe})
		mustBatch(t, err)
	})
	submit(func(b *session.SessionCommit) {
		mustBatch(t, b.AddRunEnded(run2, session.RunEnded{Reason: session.RunEndedCaptureFailed, BulkToolCloseout: true, Explanation: new(sentEnding),
			Capture: &session.CaptureFailureEvidence{RequestID: pending.RunRelative(), Evidence: &session.ObservedEvidence{Detail: new(sentEvidence)}}}))
	})
	loaded, err := session.Load(context.Background(), h, scope, testConfigFor(p))
	mustBatch(t, err)
	return summaryFixtureState{snapshot: s.Snapshot(), loaded: loaded.Snapshot()}
}

func TestRecordViewSummaryZero(t *testing.T) {
	if got, want := (session.RecordView{}).Summary(), "record(unset)"; got != want {
		t.Fatalf("zero summary = %q; want %q", got, want)
	}
}

func TestRecordViewSummaryAllKinds(t *testing.T) {
	fixture := summaryFixture(t)
	sid := fixture.snapshot.SessionID().String()
	run1, run2 := sid+":run:1", sid+":run:2"
	req := func(run, n string) string { return run + ":req:" + n }
	want := []string{
		"created session=" + sid,
		"root-instructions session=" + sid + " blocks=1",
		"user-instructions session=" + sid + " blocks=2",
		"tool-catalog session=" + sid + ` tools=10 names=["read\nfile" "tool-a" "tool-b" "tool-c" "tool-d" "tool-e" "tool-f" "tool-g" +2]`,
		"model-binding session=" + sid + ` route="route\nline" api-flavor="api" model="` + strings.Repeat("m", 64) + `"...`,
		"run-started id=" + run1,
		"user-input id=" + run1 + ":input:1 parts=3",
		"effective-input run=" + run1 + " inputs=2",
		"model-request id=" + req(run1, "1"),
		"invocation-failure request=" + req(run1, "1") + " class=transport",
		"usage id=" + sid + `:usage:1 purpose="main" request=` + req(run1, "1") + ` state=active [route="route" model="first" in=10 out=5 cache-read=1 reasoning=2] [out=0]`,
		"model-request id=" + req(run1, "2") + " retry-of=" + req(run1, "1"),
		"model-response request=" + req(run1, "2") + ` terminal=normal stop-reason="stop\nreason" parts=9 calls=3 tools=["read\nfile" "write" "exec"]`,
		"usage id=" + sid + `:usage:2 purpose="main" request=` + req(run1, "2") + ` state=active [route="route" model="second" in=10 out=5 cache-read=1 reasoning=2] [out=0]`,
		"tool-invocation call=" + req(run1, "2") + `:call:1 name="read\nfile"`,
		"tool-disposition call=" + req(run1, "2") + ":call:1 outcome=returned status=success capture=complete parts=6",
		"tool-invocation call=" + req(run1, "2") + `:call:2 name="write" prerequisites=1`,
		"tool-disposition call=" + req(run1, "2") + ":call:2 outcome=not-invoked reason=policy-rejected",
		"tool-invocation call=" + req(run1, "2") + `:call:3 name="exec"`,
		"tool-disposition call=" + req(run1, "2") + ":call:3 outcome=indeterminate reason=timeout capture=truncated parts=1",
		"usage id=" + sid + ":usage:2 state=withdrawn buckets=0",
		"run-ended run=" + run1 + " reason=error",
		"run-started id=" + run2,
		"user-input id=" + run2 + ":input:1 parts=3",
		"model-request id=" + req(run2, "1"),
		"run-ended run=" + run2 + " reason=capture-failed bulk-tool-closeout=true capture-request=" + req(run2, "1"),
	}
	kinds := map[string]bool{}
	for name, snap := range map[string]session.Snapshot{"submitted": fixture.snapshot, "loaded": fixture.loaded} {
		t.Run(name, func(t *testing.T) {
			if snap.RecordCount() != len(want) {
				t.Fatalf("fixture has %d records; want %d", snap.RecordCount(), len(want))
			}
			for i := range snap.RecordCount() {
				record := snap.RecordAt(i)
				kinds[record.Kind()] = true
				got := record.Summary()
				assertSummarySafe(t, got, recordSentinels)
				if got != want[i] {
					t.Errorf("record %d (%s) summary = %q; want %q", i, record.Kind(), got, want[i])
				}
			}
		})
	}
	if len(kinds) != 15 {
		t.Fatalf("fixture covered %d record kinds; want 15: %v", len(kinds), kinds)
	}
}

func TestModelResponseSummaryOmitsAbsentStopReasonAndTools(t *testing.T) {
	_, s, _ := newIteratorSession(t)
	b := beginBatch(t, s)
	mustBatch(t, b.Create())
	run := batchRun(t, b)
	mustBatch(t, b.ReplaceModelBinding(run.SessionID(), session.ModelBinding{Route: "r", APIFlavor: "a", Model: "m"}))
	submitBatch(t, s, b)
	request := addInteractionRequest(t, s, run, nil, nil)
	b = beginBatch(t, s)
	mustBatch(t, b.AddModelResponse(request, session.ModelResponse{Terminal: session.ResponseTerminalNormal}))
	submitBatch(t, s, b)
	snap := s.Snapshot()
	got := snap.RecordAt(snap.RecordCount() - 1).Summary()
	want := "model-response request=" + request.String() + " terminal=normal items=0"
	if got != want {
		t.Fatalf("Summary = %q; want %q", got, want)
	}
	if strings.Contains(got, "stop-reason=") || strings.Contains(got, "tools=") {
		t.Fatalf("summary has absent fields: %q", got)
	}
}
