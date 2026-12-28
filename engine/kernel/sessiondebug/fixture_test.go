package sessiondebug_test

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// Distinct payload sentinels planted in every payload field the renderer reads.
const (
	sentUserText   = "USER_TEXT_SENTINEL"
	sentModelText  = "MODEL_TEXT_SENTINEL"
	sentReasoning  = "REASONING_SENTINEL"
	sentRefusal    = "REFUSAL_SENTINEL"
	sentRootInstr  = "ROOT_INSTR_SENTINEL"
	sentUserInstr  = "USER_INSTR_SENTINEL"
	sentEffective  = "EFFECTIVE_TEXT_SENTINEL"
	sentToolArgs   = "TOOL_ARGS_SENTINEL"
	sentCallArgs   = "CALL_ARGS_SENTINEL"
	sentToolOutput = "TOOL_OUTPUT_SENTINEL"
	sentToolJSON   = "TOOL_JSON_SENTINEL"
	sentResource   = "TOOL_RESOURCE_SENTINEL"
	sentToolDiag   = "TOOL_DIAGNOSTIC_SENTINEL"
	sentMediaBytes = "MEDIA_BYTES_SENTINEL"
	sentFailure    = "FAILURE_EXPLANATION_SENTINEL"
	sentEnding     = "ENDING_EXPLANATION_SENTINEL"
	sentToolDesc   = "TOOL_DESC_SENTINEL"
	sentToolSchema = "TOOL_SCHEMA_SENTINEL"
	sentOpaque     = "OPAQUE_PRIVATE_SENTINEL"
	sentRecipe     = "RECIPE_SENTINEL"
)

// fixture is a session with one record of every kind, committed one batch at a
// time; heads[i] is the accepted head after batch i.
type fixture struct {
	snapshot session.Snapshot
	heads    []history.CommitRef
}

// newSession returns an empty session over in-memory history and its ID.
func newSession(t testing.TB) (*session.Session, sessionid.SessionID) {
	t.Helper()
	limits := codec.Limits{MaxBytes: 8 << 20, MaxStringBytes: 1 << 20, MaxByteStringBytes: 1 << 20,
		MaxArrayElements: 8192, MaxMapPairs: 32, MaxDepth: 32, MaxNodes: 1 << 20, MaxCollectionElements: 1 << 20}
	policy := session.Policy{CommitLimits: limits, PayloadLimits: limits, MaxRecordsPerCommit: 8192,
		SoftMaxRetainedRecords: 8192, MaxRetainedRecords: 8192, SoftMaxPayloadBytes: 32 << 20, MaxPayloadBytes: 32 << 20,
		SoftMaxDecodedWork: 1 << 38, MaxDecodedWork: 1 << 38}
	h, err := history.New(mem.NewUnfenced(), history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2})
	must(t, err)
	sid, err := sessionid.ParseSessionID("SES1111111111111111111111")
	must(t, err)
	s, err := session.New(h, sid, session.Config{Policy: policy, InstanceID: 1, Now: func() time.Time { return time.Unix(0, 0) }})
	must(t, err)
	return s, sid
}

// newFixture accepts one record of every kind, with sentinel payloads, through
// the real aggregate and in-memory history.
func newFixture(t testing.TB) fixture {
	t.Helper()
	s, sid := newSession(t)

	var f fixture
	submit := func(build func(b *session.SessionCommit)) {
		t.Helper()
		b, err := s.BeginCommit()
		must(t, err)
		build(b)
		result, err := s.SubmitCommit(context.Background(), b)
		if err != nil || !result.Accepted {
			t.Fatalf("SubmitCommit = %+v, %v", result, err)
		}
		f.heads = append(f.heads, result.Head)
	}
	capture := func(b *session.SessionCommit) session.CommitView {
		v, err := b.View()
		must(t, err)
		return v
	}
	text := func(v string) []session.ContentPart {
		return []session.ContentPart{{Text: new(v)},
			{Media: &session.Media{Kind: session.MediaKindImage, Source: session.MediaSourceInline, MIMEType: "image/png", InlineData: []byte(sentMediaBytes)}},
			{Media: &session.Media{Kind: session.MediaKindDocument, Source: session.MediaSourceRemote, RemoteURI: "https://example.test/doc.pdf", Filename: "doc.pdf", Title: "A doc"}}}
	}
	source := session.ContentSource{Description: "workspace file", WorkspaceFile: &session.WorkspaceFileSource{Path: "a.txt"}}
	report := session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{
		{SelectedRoute: new("route"), SelectedModel: new("model"), Counters: session.UsageCounters{Input: new(int64(10)), Output: new(int64(5))}}}}
	scope := sid

	submit(func(b *session.SessionCommit) {
		must(t, b.Create())
		must(t, b.ReplaceRootInstructions(scope, session.RootInstructions{Blocks: []session.InstructionBlock{{Key: "root", Parts: text(sentRootInstr), Source: source}}}))
		must(t, b.ReplaceUserInstructions(scope, session.UserInstructions{Blocks: []session.InstructionBlock{{Key: "user", Parts: text(sentUserInstr), Source: source}}}))
		must(t, b.ReplaceToolCatalog(scope, session.ToolCatalog{Tools: []session.ToolDefinition{
			{Name: "read_file", Description: sentToolDesc, ArgumentSchema: []byte(`{"description":"` + sentToolSchema + `"}`)},
			{Name: "exec", Description: "multi\nline", ArgumentSchema: []byte("true")}}}))
		must(t, b.ReplaceModelBinding(scope, session.ModelBinding{Route: "route", APIFlavor: "responses", Model: "model"}))
	})
	var run session.RunID
	submit(func(b *session.SessionCommit) {
		var err error
		run, err = b.StartRun()
		must(t, err)
		_, err = b.AddUserInput(run, session.UserInput{Parts: text(sentUserText)})
		must(t, err)
		must(t, b.AddEffectiveInput(run, session.EffectiveInput{Inputs: []session.InputItem{{UserInputID: new(uint64(1))},
			{Inline: &session.AttributedInput{Parts: text(sentEffective), Actor: "harness", Purpose: session.PromptContext, Source: source}}}}))
	})
	recipe := session.ConstructionRecipe{Algorithm: "alg", Version: 1, Parameters: []byte(sentRecipe), Check: []byte(sentRecipe)}
	var first, second session.ModelRequestID
	submit(func(b *session.SessionCommit) {
		var err error
		first, err = b.AddModelRequest(run, capture(b), session.ModelRequest{Recipe: recipe})
		must(t, err)
	})
	submit(func(b *session.SessionCommit) {
		must(t, b.AddInvocationFailure(first, session.InvocationFailure{Class: session.InvocationFailureTransport, Explanation: new(sentFailure)}))
		_, err := b.AddUsage(nil, &first, session.UsagePurposeMain, report)
		must(t, err)
	})
	submit(func(b *session.SessionCommit) {
		var err error
		second, err = b.AddModelRequest(run, capture(b), session.ModelRequest{Recipe: recipe, RetryOf: new(first.RunRelative())})
		must(t, err)
	})
	submit(func(b *session.SessionCommit) {
		content := func(kind session.ResponseContentKind, v string) session.ResponseItem {
			return session.ResponseItem{Content: &session.ResponseContent{Kind: kind, Parts: []session.ContentPart{{Text: new(v)}}}}
		}
		// Opaque provider data is per item and attached to both branches.
		private := func() *session.OpaqueProviderData {
			return &session.OpaqueProviderData{Adapter: "adapter", Kind: "kind", Version: 1, Data: []byte(sentOpaque)}
		}
		reasoning := content(session.ResponseContentReasoning, sentReasoning)
		reasoning.Private = private()
		must(t, b.AddModelResponse(second, session.ModelResponse{Terminal: session.ResponseTerminalNormal, ProviderStopReason: new("stop"),
			Items: []session.ResponseItem{reasoning, content(session.ResponseContentOutput, sentModelText),
				content(session.ResponseContentRefusal, sentRefusal),
				{Call: &session.RequestedCall{ProviderCallID: "call-1", Name: "read_file", Arguments: []byte(`{"x":"` + sentCallArgs + `"}`)}, Private: private()},
				{Call: &session.RequestedCall{ProviderCallID: "call-2", Name: "exec", Arguments: []byte(`{}`)}},
				{Call: &session.RequestedCall{ProviderCallID: "call-3", Name: "skip", Arguments: []byte(`{}`)}}}}))
	})
	response, _ := s.Snapshot().RecordAt(s.Snapshot().RecordCount() - 1).ModelResponse()
	var calls []session.RequestedCallID
	for c := range response.Calls() {
		calls = append(calls, c.ID())
	}
	args := value.Map{"k": value.String(sentToolArgs)}
	submit(func(b *session.SessionCommit) {
		must(t, b.AddToolInvocation(calls[0], session.ToolInvocation{Name: "read_file", Arguments: args}))
	})
	submit(func(b *session.SessionCommit) {
		must(t, b.AddToolDisposition(calls[0], session.ToolDisposition{Diagnostic: new(sentToolDiag), Returned: &session.ToolReturned{Status: session.ToolReturnSuccess,
			Output: session.ToolOutput{Capture: session.ToolCaptureComplete, Parts: []session.ToolOutputPart{
				{Content: &session.ContentPart{Text: new(sentToolOutput)}},
				{Content: &session.ContentPart{Media: &session.Media{Kind: session.MediaKindImage, Source: session.MediaSourceInline, MIMEType: "image/png", InlineData: []byte(sentMediaBytes)}}},
				{JSON: new([]byte(`{"v":"` + sentToolJSON + `"}`))},
				{ResourceLink: &session.ToolResource{URI: "urn:link", Name: new(sentResource), MIMEType: new("text/plain")}},
				{Resource: &session.ToolEmbeddedResource{Resource: session.ToolResource{URI: "urn:text"}, Text: new(sentResource)}},
				{Resource: &session.ToolEmbeddedResource{Resource: session.ToolResource{URI: "urn:blob"}, Blob: new([]byte(sentResource))}},
			}}}}))
	})
	submit(func(b *session.SessionCommit) {
		must(t, b.AddToolInvocation(calls[1], session.ToolInvocation{Name: "exec", Arguments: args, Prerequisites: []uint64{1}}))
	})
	submit(func(b *session.SessionCommit) {
		must(t, b.AddToolDisposition(calls[1], session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedPolicyRejected}}))
		must(t, b.AddToolInvocation(calls[2], session.ToolInvocation{Name: "skip", Arguments: args}))
	})
	var usage session.UsageID
	submit(func(b *session.SessionCommit) {
		must(t, b.AddToolDisposition(calls[2], session.ToolDisposition{Indeterminate: &session.ToolIndeterminate{Reason: session.ToolIndeterminateTimeout,
			Output: session.ToolOutput{Capture: session.ToolCaptureTruncated, Parts: []session.ToolOutputPart{{Content: &session.ContentPart{Text: new("partial")}}}}}}))
		var err error
		usage, err = b.AddUsage(nil, &second, session.UsagePurposeMain, report)
		must(t, err)
	})
	submit(func(b *session.SessionCommit) {
		must(t, b.ReplaceUsage(usage, session.UsageReport{State: session.UsageReportWithdrawn}))
		must(t, b.AddRunEnded(run, session.RunEnded{Reason: session.RunEndedError, Explanation: new(sentEnding)}))
	})
	f.snapshot = s.Snapshot()
	return f
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
