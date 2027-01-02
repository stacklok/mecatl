package openai

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openai/openai-go/v4/shared"

	"github.com/stacklok/mecatl/kernel/adapter/history/mem"
	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/value"
)

// priorTurn is one committed model response, its tool dispositions (one per
// requested call, in call order), and optional follow-up user input.
type priorTurn struct {
	response session.ModelResponse
	outcomes []session.ToolDisposition
	followUp []session.ContentPart
}

type requestFixtureConfig struct {
	api              string
	model            string
	settings         session.ModelSettings
	rootInstructions []session.InstructionBlock
	userInstructions []session.InstructionBlock
	tools            []session.ToolDefinition
	userParts        []session.ContentPart
	turns            []priorTurn
}

func buildTestRequest(t *testing.T, cfg requestFixtureConfig) modelrequest.Request {
	t.Helper()
	ctx := context.Background()
	limits := codec.Limits{
		MaxBytes:              64 * 1024,
		MaxStringBytes:        8 * 1024,
		MaxByteStringBytes:    8 * 1024,
		MaxArrayElements:      64,
		MaxMapPairs:           64,
		MaxDepth:              12,
		MaxNodes:              4096,
		MaxCollectionElements: 1024,
	}
	policy := session.Policy{
		CommitLimits:           limits,
		PayloadLimits:          limits,
		MaxRecordsPerCommit:    32,
		SoftMaxRetainedRecords: 256,
		MaxRetainedRecords:     256,
		SoftMaxPayloadBytes:    256 * 1024,
		MaxPayloadBytes:        256 * 1024,
		SoftMaxDecodedWork:     1 << 24,
		MaxDecodedWork:         1 << 24,
	}
	h, err := history.New(mem.NewUnfenced(), history.Policy{
		CommitLimits:   limits,
		RetryWindow:    16,
		MaxPageBytes:   limits.MaxBytes,
		MaxPageCommits: 16,
	})
	if err != nil {
		t.Fatalf("history.New: %v", err)
	}
	sid, err := sessionid.ParseSessionID("SES1111111111111111111111")
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	s, err := session.New(h, sid, session.Config{Policy: policy, InstanceID: 1})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}

	b, err := s.BeginCommit()
	if err != nil {
		t.Fatalf("BeginCommit: %v", err)
	}
	defer b.Discard()
	if err := b.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	run, err := b.StartRun()
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	api := cfg.api
	if api == "" {
		api = APIFlavor
	}
	model := cfg.model
	if model == "" {
		model = "gpt-4.1-mini"
	}
	if err := b.ReplaceModelBinding(sid, session.ModelBinding{
		Route:     "test-route",
		APIFlavor: api,
		Model:     model,
		Settings:  cfg.settings,
	}); err != nil {
		t.Fatalf("ReplaceModelBinding: %v", err)
	}
	if len(cfg.rootInstructions) > 0 {
		if err := b.ReplaceRootInstructions(sid, session.RootInstructions{Blocks: cfg.rootInstructions}); err != nil {
			t.Fatalf("ReplaceRootInstructions: %v", err)
		}
	}
	if len(cfg.userInstructions) > 0 {
		if err := b.ReplaceUserInstructions(sid, session.UserInstructions{Blocks: cfg.userInstructions}); err != nil {
			t.Fatalf("ReplaceUserInstructions: %v", err)
		}
	}
	if len(cfg.tools) > 0 {
		if err := b.ReplaceToolCatalog(sid, session.ToolCatalog{Tools: cfg.tools}); err != nil {
			t.Fatalf("ReplaceToolCatalog: %v", err)
		}
	}
	userParts := cfg.userParts
	if len(userParts) == 0 {
		userParts = []session.ContentPart{{Text: new("hello")}}
	}
	uid, err := b.AddUserInput(run, session.UserInput{Parts: userParts})
	if err != nil {
		t.Fatalf("AddUserInput: %v", err)
	}
	if err := b.AddEffectiveInput(run, session.EffectiveInput{
		Inputs: []session.InputItem{{UserInputID: new(uid.RunRelative())}},
	}); err != nil {
		t.Fatalf("AddEffectiveInput: %v", err)
	}

	// Select every retained item's private envelope so it reaches the request.
	paramsV1 := modelrequestformat.ParametersV1{}
	for _, turn := range cfg.turns {
		for _, item := range turn.response.Items {
			if item.Private == nil {
				continue
			}
			sel := modelrequestformat.PrivateReplaySelector{
				SourceRoute:     "test-route",
				SourceAPIFlavor: api,
				SourceModel:     model,
				Adapter:         item.Private.Adapter,
				Kind:            item.Private.Kind,
				Version:         item.Private.Version,
			}
			if !slices.Contains(paramsV1.PrivateReplay, sel) {
				paramsV1.PrivateReplay = append(paramsV1.PrivateReplay, sel)
			}
		}
	}

	cur := b
	for i, turn := range cfg.turns {
		view, err := cur.View()
		if err != nil {
			t.Fatalf("turn %d View: %v", i, err)
		}
		built, err := modelrequest.Construct(view, paramsV1, limits)
		if err != nil {
			t.Fatalf("turn %d Construct: %v", i, err)
		}
		reqID, err := cur.AddModelRequest(run, view, session.ModelRequest{Recipe: built.Recipe()})
		if err != nil {
			t.Fatalf("turn %d AddModelRequest: %v", i, err)
		}
		if _, err := s.SubmitCommit(ctx, cur); err != nil {
			t.Fatalf("turn %d SubmitCommit request: %v", i, err)
		}

		bResp, err := s.BeginCommit()
		if err != nil {
			t.Fatalf("turn %d BeginCommit response: %v", i, err)
		}
		defer bResp.Discard()
		if err := bResp.AddModelResponse(reqID, turn.response); err != nil {
			t.Fatalf("turn %d AddModelResponse: %v", i, err)
		}
		if _, err := s.SubmitCommit(ctx, bResp); err != nil {
			t.Fatalf("turn %d SubmitCommit response: %v", i, err)
		}

		snap := s.Snapshot()
		accepted, ok := snap.RecordAt(snap.RecordCount() - 1).ModelResponse()
		if !ok {
			t.Fatalf("turn %d: last record is not ModelResponse", i)
		}

		bInv, err := s.BeginCommit()
		if err != nil {
			t.Fatalf("turn %d BeginCommit invocations: %v", i, err)
		}
		defer bInv.Discard()
		invoked := false
		for j, disp := range turn.outcomes {
			if disp.Returned != nil || disp.Indeterminate != nil {
				invoked = true
				callID := accepted.CallAt(j).ID()
				if err := bInv.AddToolInvocation(callID, session.ToolInvocation{Name: accepted.CallAt(j).Name()}); err != nil {
					t.Fatalf("turn %d AddToolInvocation(%d): %v", i, j, err)
				}
			}
		}
		if invoked {
			if _, err := s.SubmitCommit(ctx, bInv); err != nil {
				t.Fatalf("turn %d SubmitCommit invocations: %v", i, err)
			}
		} else {
			bInv.Discard() // an open batch blocks the next BeginCommit
		}

		next, err := s.BeginCommit()
		if err != nil {
			t.Fatalf("turn %d BeginCommit dispositions: %v", i, err)
		}
		defer next.Discard()
		for j, disp := range turn.outcomes {
			if err := next.AddToolDisposition(accepted.CallAt(j).ID(), disp); err != nil {
				t.Fatalf("turn %d AddToolDisposition(%d): %v", i, j, err)
			}
		}
		if len(turn.followUp) > 0 {
			if err := next.AddEffectiveInput(run, session.EffectiveInput{Inputs: []session.InputItem{{
				Inline: &session.AttributedInput{
					Actor:   "operator",
					Purpose: session.PromptContext,
					Parts:   turn.followUp,
					Source:  session.ContentSource{Description: "follow-up user input"},
				},
			}}}); err != nil {
				t.Fatalf("turn %d AddEffectiveInput follow-up: %v", i, err)
			}
		}
		cur = next
	}

	view, err := cur.View()
	if err != nil {
		t.Fatalf("final View: %v", err)
	}
	built, err := modelrequest.Construct(view, paramsV1, limits)
	if err != nil {
		t.Fatalf("final Construct: %v", err)
	}
	return built.Request()
}

// toolCall is a captured call: a non-empty id rides the function_call envelope
// as ingress stamps it; an empty id yields a call without Private (the shape of
// a call captured from another provider).
func toolCall(id, name, args string) session.ResponseItem {
	item := session.ResponseItem{Call: &session.RequestedCall{Name: name, Arguments: []byte(args)}}
	if id != "" {
		item.Private = functionCallPrivate(id)
	}
	return item
}

func functionCallPrivate(id string) *session.OpaqueProviderData {
	return &session.OpaqueProviderData{Adapter: Adapter, Kind: PrivateKindFunctionCall, Version: PrivateVersion, Data: []byte(id)}
}

func toolCallWith(adapter, kind string, version int64, data []byte) session.ResponseItem {
	return session.ResponseItem{
		Call:    &session.RequestedCall{Name: "n", Arguments: []byte(`{}`)},
		Private: &session.OpaqueProviderData{Adapter: adapter, Kind: kind, Version: version, Data: data},
	}
}

func normalResponse(items ...session.ResponseItem) session.ModelResponse {
	return session.ModelResponse{Terminal: session.ResponseTerminalNormal, Items: items}
}

func outputItem(s string) session.ResponseItem {
	return session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: &s}}}}
}

func returnedOK(s string) session.ToolDisposition {
	return session.ToolDisposition{Returned: &session.ToolReturned{
		Status: session.ToolReturnSuccess,
		Output: session.ToolOutput{
			Capture: session.ToolCaptureComplete,
			Parts:   []session.ToolOutputPart{{Content: &session.ContentPart{Text: &s}}},
		},
	}}
}

// wireCallIDs returns the function_call and function_call_output call_ids of
// a built request, in input order.
func wireCallIDs(t *testing.T, req modelrequest.Request) (calls, outputs []string) {
	t.Helper()
	params, fail := buildParams(req)
	if fail != nil {
		t.Fatalf("buildParams unexpected failure: %+v", fail)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var body struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for _, it := range body.Input {
		id, _ := it["call_id"].(string)
		switch it["type"] {
		case "function_call":
			calls = append(calls, id)
		case "function_call_output":
			outputs = append(outputs, id)
		}
	}
	return calls, outputs
}

func TestBuildParamsValidFullRequest(t *testing.T) {
	req := buildTestRequest(t, requestFixtureConfig{
		model: "gpt-5.4-mini",
		settings: session.ModelSettings{
			MaxOutputTokens: new(int64(256)),
			ReasoningEffort: new("medium"),
		},
		rootInstructions: []session.InstructionBlock{
			{
				Key:    "harness/core",
				Parts:  []session.ContentPart{{Text: new("Root A ")}, {Text: new("Root B")}},
				Source: session.ContentSource{Description: "root"},
			},
		},
		userInstructions: []session.InstructionBlock{
			{
				Key:    "operator/persona",
				Parts:  []session.ContentPart{{Text: new("User guidance")}},
				Source: session.ContentSource{Description: "user"},
			},
		},
		tools: []session.ToolDefinition{
			{
				Name:           "lookup_codeword",
				Description:    "Look up a codeword by topic",
				ArgumentSchema: []byte(`{"type":"object","properties":{"topic":{"type":"string"}},"required":["topic"]}`),
			},
			{
				Name:           "ping",
				ArgumentSchema: []byte(`{}`),
			},
		},
		userParts: []session.ContentPart{{Text: new("first prompt")}},
		turns: []priorTurn{{
			response: normalResponse(
				session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new("checking now")}}}},
				toolCall("call_1", "lookup_codeword", `{ "topic" : "smoke" }`),
				session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentRefusal, Parts: []session.ContentPart{{Text: new("declined extra")}}}},
				toolCall("call_2", "ping", `{}`),
			),
			outcomes: []session.ToolDisposition{
				returnedOK("codeword:KRNL-1234"),
				{NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedPolicyRejected}},
			},
		}},
	})

	params, fail := buildParams(req)
	if fail != nil {
		t.Fatalf("buildParams unexpected failure: %+v", fail)
	}

	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("json.Marshal(params): %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	if body["model"] != "gpt-5.4-mini" {
		t.Errorf("model = %v, want gpt-5.4-mini", body["model"])
	}
	if body["store"] != false {
		t.Errorf("store = %v, want false", body["store"])
	}
	if body["instructions"] != "Root A Root B\n\nUser guidance" {
		t.Errorf("instructions = %q, want %q", body["instructions"], "Root A Root B\n\nUser guidance")
	}
	if body["max_output_tokens"] != float64(256) {
		t.Errorf("max_output_tokens = %v, want 256", body["max_output_tokens"])
	}
	reasoning, _ := body["reasoning"].(map[string]any)
	if reasoning["effort"] != "medium" {
		t.Errorf("reasoning.effort = %v, want medium", reasoning["effort"])
	}
	if _, hasInclude := body["include"]; hasInclude {
		t.Errorf("unexpected include field: %v", body["include"])
	}

	tools, _ := body["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("len(tools) = %d, want 2", len(tools))
	}
	tool0, _ := tools[0].(map[string]any)
	if tool0["type"] != "function" || tool0["name"] != "lookup_codeword" || tool0["description"] != "Look up a codeword by topic" {
		t.Errorf("tool[0] = %v", tool0)
	}
	if _, hasStrict := tool0["strict"]; hasStrict {
		t.Errorf("tool[0] unexpectedly sets strict: %v", tool0["strict"])
	}
	tool1, _ := tools[1].(map[string]any)
	if _, hasDesc := tool1["description"]; hasDesc {
		t.Errorf("tool[1] unexpectedly sets description: %v", tool1["description"])
	}

	input, _ := body["input"].([]any)
	// Expected order:
	// 0: user("first prompt")
	// 1: assistant("checking now")
	// 2: function_call(call_1, raw arguments preserved)
	// 3: assistant("declined extra")
	// 4: function_call(call_2)
	// 5: function_call_output(call_1, "codeword:KRNL-1234")
	// 6: function_call_output(call_2, "Tool execution was denied by policy")
	if len(input) != 7 {
		t.Fatalf("len(input) = %d, want 7; body=%s", len(input), string(raw))
	}
	item := func(idx int) map[string]any {
		m, _ := input[idx].(map[string]any)
		return m
	}
	if item(0)["role"] != "user" || item(0)["content"] != "first prompt" {
		t.Errorf("input[0] = %v", item(0))
	}
	if item(1)["role"] != "assistant" || item(1)["content"] != "checking now" {
		t.Errorf("input[1] = %v", item(1))
	}
	if item(2)["type"] != "function_call" || item(2)["call_id"] != "call_1" || item(2)["name"] != "lookup_codeword" || item(2)["arguments"] != `{ "topic" : "smoke" }` {
		t.Errorf("input[2] = %v", item(2))
	}
	if item(3)["role"] != "assistant" || item(3)["content"] != "declined extra" {
		t.Errorf("input[3] = %v", item(3))
	}
	if item(4)["type"] != "function_call" || item(4)["call_id"] != "call_2" || item(4)["name"] != "ping" {
		t.Errorf("input[4] = %v", item(4))
	}
	if item(5)["type"] != "function_call_output" || item(5)["call_id"] != "call_1" || item(5)["output"] != "codeword:KRNL-1234" {
		t.Errorf("input[5] = %v", item(5))
	}
	if item(6)["type"] != "function_call_output" || item(6)["call_id"] != "call_2" || item(6)["output"] != "Tool execution was denied by policy" {
		t.Errorf("input[6] = %v", item(6))
	}
}

func TestBuildParamsReasoningEffortMapping(t *testing.T) {
	valid := []struct {
		token string
		want  shared.ReasoningEffort
	}{
		{"none", shared.ReasoningEffortNone},
		{"minimal", shared.ReasoningEffortMinimal},
		{"low", shared.ReasoningEffortLow},
		{"medium", shared.ReasoningEffortMedium},
		{"high", shared.ReasoningEffortHigh},
		{"xhigh", shared.ReasoningEffortXhigh},
		{"max", shared.ReasoningEffortMax},
	}
	for _, tc := range valid {
		t.Run("valid_"+tc.token, func(t *testing.T) {
			req := buildTestRequest(t, requestFixtureConfig{
				settings: session.ModelSettings{ReasoningEffort: new(tc.token)},
			})
			params, fail := buildParams(req)
			if fail != nil {
				t.Fatalf("unexpected failure: %+v", fail)
			}
			if params.Reasoning.Effort != tc.want {
				t.Errorf("Effort = %q, want %q", params.Reasoning.Effort, tc.want)
			}
		})
	}

	t.Run("omitted_nil", func(t *testing.T) {
		req := buildTestRequest(t, requestFixtureConfig{})
		params, fail := buildParams(req)
		if fail != nil {
			t.Fatalf("unexpected failure: %+v", fail)
		}
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if _, hasReasoning := body["reasoning"]; hasReasoning {
			t.Errorf("expected reasoning omitted when nil, got %v", body["reasoning"])
		}
		if _, hasMax := body["max_output_tokens"]; hasMax {
			t.Errorf("expected max_output_tokens omitted when nil, got %v", body["max_output_tokens"])
		}
		if _, hasInstr := body["instructions"]; hasInstr {
			t.Errorf("expected instructions omitted when empty, got %v", body["instructions"])
		}
	})

	for _, bad := range []string{"auto", "ultra", "HIGH"} {
		t.Run("reject_"+bad, func(t *testing.T) {
			req := buildTestRequest(t, requestFixtureConfig{
				settings: session.ModelSettings{ReasoningEffort: new(bad)},
			})
			_, fail := buildParams(req)
			assertLocalFailure(t, fail)
		})
	}
}

func TestBuildParamsOptions(t *testing.T) {
	reasoningBody := func(t *testing.T, settings session.ModelSettings) (map[string]any, bool) {
		t.Helper()
		params, fail := buildParams(buildTestRequest(t, requestFixtureConfig{settings: settings}))
		if fail != nil {
			t.Fatalf("unexpected failure: %+v", fail)
		}
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		r, ok := body["reasoning"].(map[string]any)
		return r, ok
	}
	withOptions := func(t *testing.T, o ModelOptions, effort *string) session.ModelSettings {
		t.Helper()
		opts, err := o.Map()
		if err != nil {
			t.Fatalf("Map: %v", err)
		}
		return session.ModelSettings{ReasoningEffort: effort, Options: opts}
	}

	for _, summary := range []ReasoningSummary{ReasoningSummaryAuto, ReasoningSummaryConcise, ReasoningSummaryDetailed} {
		t.Run("summary_"+string(summary), func(t *testing.T) {
			r, ok := reasoningBody(t, withOptions(t, ModelOptions{ReasoningSummary: summary}, nil))
			if !ok || r["summary"] != string(summary) {
				t.Errorf("reasoning = %v, want summary %s", r, summary)
			}
			if _, has := r["effort"]; has {
				t.Errorf("reasoning.effort = %v, want omitted", r["effort"])
			}
		})
	}
	t.Run("summary_with_effort", func(t *testing.T) {
		r, _ := reasoningBody(t, withOptions(t, ModelOptions{ReasoningSummary: ReasoningSummaryDetailed}, new("high")))
		if r["summary"] != "detailed" || r["effort"] != "high" {
			t.Errorf("reasoning = %v, want summary detailed and effort high", r)
		}
	})
	t.Run("zero_options_omit_reasoning", func(t *testing.T) {
		for _, s := range []session.ModelSettings{
			withOptions(t, ModelOptions{}, nil),
			{Options: value.Map{}},
			{Options: value.Map{reasoningSummaryKey: value.String("")}},
		} {
			if r, ok := reasoningBody(t, s); ok {
				t.Errorf("reasoning = %v, want omitted", r)
			}
		}
	})

	rejects := map[string]value.Map{
		"unknown_key":       {"service_tier": value.String("flex")},
		"unknown_with_good": {reasoningSummaryKey: value.String("auto"), "Reasoning_Summary": value.String("auto")},
		"int":               {reasoningSummaryKey: value.Int64(1)},
		"bool":              {reasoningSummaryKey: value.Bool(true)},
		"null":              {reasoningSummaryKey: value.Null()},
		"map":               {reasoningSummaryKey: value.Object(value.Map{"mode": value.String("auto")})},
		"array":             {reasoningSummaryKey: value.Array([]value.Value{value.String("auto")})},
		"unsupported":       {reasoningSummaryKey: value.String("verbose")},
		"wrong_case":        {reasoningSummaryKey: value.String("AUTO")},
	}
	for name, opts := range rejects {
		t.Run("reject_"+name, func(t *testing.T) {
			req := buildTestRequest(t, requestFixtureConfig{settings: session.ModelSettings{Options: opts}})
			_, fail := buildParams(req)
			assertLocalFailure(t, fail)
			if !strings.Contains(*fail.Explanation, "model options") {
				t.Errorf("Explanation = %q, want model options rejection", *fail.Explanation)
			}
		})
	}
}

func TestBuildParamsLocalRejections(t *testing.T) {
	inlineImage := session.ContentPart{
		Media: &session.Media{
			Kind:       session.MediaKindImage,
			Source:     session.MediaSourceInline,
			MIMEType:   "image/png",
			InlineData: []byte{0x89, 0x50, 0x4e, 0x47},
		},
	}

	private := &session.OpaqueProviderData{Adapter: Adapter, Kind: "item", Version: 1, Data: []byte("opaque")}
	replayed := func(item session.ResponseItem, outcomes ...session.ToolDisposition) func(t *testing.T) modelrequest.Request {
		return func(t *testing.T) modelrequest.Request {
			return buildTestRequest(t, requestFixtureConfig{
				turns: []priorTurn{{response: normalResponse(item), outcomes: outcomes}},
			})
		}
	}
	text := []session.ContentPart{{Text: new("x")}}
	notInvoked := session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedUnavailable}}

	cases := []struct {
		name        string
		req         func(t *testing.T) modelrequest.Request
		explanation string // required Explanation substring; empty means any
	}{
		{
			name:        "private_on_assistant_output",
			req:         replayed(session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: text}, Private: private}),
			explanation: "private replay",
		},
		{
			name:        "private_on_assistant_refusal",
			req:         replayed(session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentRefusal, Parts: text}, Private: private}),
			explanation: "private replay",
		},
		{
			name: "private_on_assistant_call",
			req: replayed(
				session.ResponseItem{Call: &session.RequestedCall{Name: "tool", Arguments: []byte(`{}`)}, Private: private},
				session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedUnavailable}},
			),
			explanation: "private data",
		},
		{
			// modelrequest projects reasoning only with matched Private.
			name:        "assistant_reasoning_item",
			req:         replayed(session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: text}, Private: private}),
			explanation: "reasoning replay",
		},
		{
			name:        "zero_request",
			req:         func(*testing.T) modelrequest.Request { return modelrequest.Request{} },
			explanation: "unset",
		},
		{
			name: "api_mismatch",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{api: "anthropic-messages"})
			},
		},
		{
			name: "media_in_root_instructions",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					rootInstructions: []session.InstructionBlock{{
						Key:    "harness/img",
						Parts:  []session.ContentPart{inlineImage},
						Source: session.ContentSource{Description: "img"},
					}},
				})
			},
		},
		{
			name: "media_in_user_instructions",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					userInstructions: []session.InstructionBlock{{
						Key:    "operator/img",
						Parts:  []session.ContentPart{inlineImage},
						Source: session.ContentSource{Description: "img"},
					}},
				})
			},
		},
		{
			name: "media_in_user_message",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					userParts: []session.ContentPart{{Text: new("look")}, inlineImage},
				})
			},
		},
		{
			name: "media_in_assistant_output",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					turns: []priorTurn{{response: normalResponse(session.ResponseItem{
						Content: &session.ResponseContent{
							Kind:  session.ResponseContentOutput,
							Parts: []session.ContentPart{inlineImage},
						},
					})}},
				})
			},
		},
		{
			name: "media_in_assistant_refusal",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					turns: []priorTurn{{response: session.ModelResponse{
						Terminal: session.ResponseTerminalRefusal,
						Items: []session.ResponseItem{{
							Content: &session.ResponseContent{
								Kind:  session.ResponseContentRefusal,
								Parts: []session.ContentPart{inlineImage},
							},
						}},
					}}},
				})
			},
		},
		{
			name: "media_in_tool_result",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					turns: []priorTurn{{
						response: normalResponse(toolCall("call_img", "screenshot", `{}`)),
						outcomes: []session.ToolDisposition{{
							Returned: &session.ToolReturned{
								Status: session.ToolReturnSuccess,
								Output: session.ToolOutput{
									Capture: session.ToolCaptureComplete,
									Parts:   []session.ToolOutputPart{{Content: &inlineImage}},
								},
							},
						}},
					}},
				})
			},
		},
		{
			name: "tool_schema_boolean_true",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					tools: []session.ToolDefinition{{Name: "t", ArgumentSchema: []byte("true")}},
				})
			},
		},
		{
			name: "tool_schema_boolean_false",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					tools: []session.ToolDefinition{{Name: "t", ArgumentSchema: []byte("false")}},
				})
			},
		},
		{
			name: "tool_schema_null",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					tools: []session.ToolDefinition{{Name: "t", ArgumentSchema: []byte("null")}},
				})
			},
		},
		{
			name: "tool_schema_array",
			req: func(t *testing.T) modelrequest.Request {
				return buildTestRequest(t, requestFixtureConfig{
					tools: []session.ToolDefinition{{Name: "t", ArgumentSchema: []byte("[]")}},
				})
			},
		},
		{
			name:        "private_on_call_foreign_adapter",
			req:         replayed(toolCallWith("anthropic-messages", PrivateKindFunctionCall, PrivateVersion, []byte("call_1")), notInvoked),
			explanation: "private data",
		},
		{
			name:        "private_on_call_wrong_kind",
			req:         replayed(toolCallWith(Adapter, "tool_use", PrivateVersion, []byte("call_1")), notInvoked),
			explanation: "private data",
		},
		{
			name:        "private_on_call_wrong_version",
			req:         replayed(toolCallWith(Adapter, PrivateKindFunctionCall, PrivateVersion+1, []byte("call_1")), notInvoked),
			explanation: "private data",
		},
		{
			name:        "call_id_empty",
			req:         replayed(toolCallWith(Adapter, PrivateKindFunctionCall, PrivateVersion, nil), notInvoked),
			explanation: "invalid",
		},
		{
			name:        "call_id_invalid_utf8",
			req:         replayed(toolCallWith(Adapter, PrivateKindFunctionCall, PrivateVersion, []byte{0xff, 0xfe}), notInvoked),
			explanation: "invalid",
		},
		{
			name:        "function_call_private_on_output",
			req:         replayed(session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: text}, Private: functionCallPrivate("call_1")}),
			explanation: "private replay",
		},
		{
			name:        "function_call_private_on_refusal",
			req:         replayed(session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentRefusal, Parts: text}, Private: functionCallPrivate("call_1")}),
			explanation: "private replay",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req(t)
			_, fail := buildParams(req)
			assertLocalFailure(t, fail)
			if tc.explanation != "" && !strings.Contains(*fail.Explanation, tc.explanation) {
				t.Errorf("Explanation = %q, want substring %q", *fail.Explanation, tc.explanation)
			}
		})
	}
}

func TestBuildParamsReplayCallIDs(t *testing.T) {
	cases := []struct {
		name  string
		turns []priorTurn
		want  []string // function_call ids == function_call_output ids, in order
	}{
		{
			name: "wire_ids_replay_exactly_across_turns",
			turns: []priorTurn{
				{response: normalResponse(toolCall("call_A", "a", `{}`), toolCall("call_B", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1"), returnedOK("2")}},
				{response: normalResponse(toolCall("call_C", "c", `{}`)), outcomes: []session.ToolDisposition{returnedOK("3")}},
			},
			want: []string{"call_A", "call_B", "call_C"},
		},
		{
			// Conversation: user0, assistant1, result2, result3.
			name: "missing_private_synthesizes_from_logical_index",
			turns: []priorTurn{
				{response: normalResponse(toolCall("", "a", `{}`), toolCall("", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1"), returnedOK("2")}},
			},
			want: []string{"call_mctl_1_0", "call_mctl_1_1"},
		},
		{
			// Conversation: user0, assistant1 (text), assistant2 (call), result3.
			name: "synthesized_index_is_logical_conversation_index",
			turns: []priorTurn{
				{response: normalResponse(outputItem("first"))},
				{response: normalResponse(toolCall("", "a", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1")}},
			},
			want: []string{"call_mctl_2_0"},
		},
		{
			name: "mixed_wire_and_synthesized_in_one_turn",
			turns: []priorTurn{
				{response: normalResponse(toolCall("", "a", `{}`), toolCall("call_wire", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1"), returnedOK("2")}},
			},
			want: []string{"call_mctl_1_0", "call_wire"},
		},
		{
			// Conversation: user0, assistant1 (wire ID == the ID turn two would
			// synthesize), result2, assistant3 (no Private).
			name: "synthesized_collision_gets_suffix",
			turns: []priorTurn{
				{response: normalResponse(toolCall("call_mctl_3_0", "a", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1")}},
				{response: normalResponse(toolCall("", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("2")}},
			},
			want: []string{"call_mctl_3_0", "call_mctl_3_0_1"},
		},
		{
			// A reused wire ID would be a duplicate call_id, so the later call is synthesized.
			name: "cross_turn_wire_reuse_falls_back_to_synthesis",
			turns: []priorTurn{
				{response: normalResponse(toolCall("call_same", "a", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1")}},
				{response: normalResponse(toolCall("call_same", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("2")}},
			},
			want: []string{"call_same", "call_mctl_3_0"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, outputs := wireCallIDs(t, buildTestRequest(t, requestFixtureConfig{turns: tc.turns}))
			if !slices.Equal(calls, tc.want) || !slices.Equal(outputs, tc.want) {
				t.Errorf("function_call ids = %v, function_call_output ids = %v; want both %v", calls, outputs, tc.want)
			}
		})
	}
}

func TestBuildParamsDuplicateWireIDInOneTurnFails(t *testing.T) {
	req := buildTestRequest(t, requestFixtureConfig{turns: []priorTurn{{
		response: normalResponse(toolCall("call_1", "a", `{}`), toolCall("call_1", "b", `{}`)),
		outcomes: []session.ToolDisposition{returnedOK("1"), returnedOK("2")},
	}}})
	_, fail := buildParams(req)
	assertLocalFailure(t, fail)
	if !strings.Contains(*fail.Explanation, "call ID") {
		t.Errorf("Explanation = %q, want call ID rejection", *fail.Explanation)
	}
}

func TestRenderToolOutputEmptyFailsClosed(t *testing.T) {
	got, fail := renderToolOutput(modelrequest.ContentPartList{})
	assertLocalFailure(t, fail)
	if got != "" {
		t.Errorf("renderToolOutput(empty) = %q, want no invented text", got)
	}
}

func assertLocalFailure(t *testing.T, fail *session.InvocationFailure) {
	t.Helper()
	if fail == nil {
		t.Fatal("expected InvocationFailureLocal, got nil")
	}
	if fail.Class != session.InvocationFailureLocal {
		t.Errorf("Class = %q, want %q", fail.Class, session.InvocationFailureLocal)
	}
	if fail.RunID != 0 || fail.RequestID != 0 {
		t.Errorf("RunID/RequestID = %d/%d, want 0/0", fail.RunID, fail.RequestID)
	}
	if fail.Explanation == nil || *fail.Explanation == "" {
		t.Errorf("expected non-empty Explanation, got %v", fail.Explanation)
	}
}

func TestNormalizeModelBinding(t *testing.T) {
	binding := func(settings session.ModelSettings) session.ModelBinding {
		return session.ModelBinding{Route: "r", APIFlavor: APIFlavor, Model: "gpt-test", Settings: settings}
	}

	t.Run("canonicalizes_blank_options_without_mutating_input", func(t *testing.T) {
		in := binding(session.ModelSettings{
			ReasoningEffort: new("high"),
			MaxOutputTokens: new(int64(256)),
			Options:         value.Map{reasoningSummaryKey: value.String("")},
		})
		before := in.Clone()
		out, err := NormalizeModelBinding(in)
		if err != nil {
			t.Fatalf("NormalizeModelBinding: %v", err)
		}
		if !reflect.DeepEqual(in, before) {
			t.Fatalf("input mutated: %+v, want %+v", in, before)
		}
		if out.Settings.Options != nil {
			t.Errorf("Options = %v, want nil", out.Settings.Options)
		}
		out.Settings.Options, in.Settings.Options = nil, nil
		if !reflect.DeepEqual(out, in) {
			t.Errorf("out = %+v, want %+v apart from Options", out, in)
		}
		if out.Settings.MaxOutputTokens == in.Settings.MaxOutputTokens || out.Settings.ReasoningEffort == in.Settings.ReasoningEffort {
			t.Error("out shares Settings pointers with input")
		}
	})

	t.Run("idempotent_and_detached", func(t *testing.T) {
		in := binding(session.ModelSettings{
			ReasoningEffort: new("high"),
			MaxOutputTokens: new(int64(256)),
			Options:         value.Map{reasoningSummaryKey: value.String("auto")},
		})
		before := in.Clone()
		once, err := NormalizeModelBinding(in)
		if err != nil {
			t.Fatalf("first: %v", err)
		}
		twice, err := NormalizeModelBinding(once)
		if err != nil || !reflect.DeepEqual(once, twice) || !reflect.DeepEqual(once, before) {
			t.Fatalf("second = %+v, %v; want %+v", twice, err, once)
		}
		// Mutate every shared-by-reference field of the first result: an
		// implementation returning an uncloned binding would alias in and twice.
		once.Settings.Options[reasoningSummaryKey] = value.String("detailed")
		*once.Settings.MaxOutputTokens = 1
		*once.Settings.ReasoningEffort = "low"
		if !reflect.DeepEqual(in, before) {
			t.Errorf("mutating the result changed the input: %+v, want %+v", in, before)
		}
		if !reflect.DeepEqual(twice, before) {
			t.Errorf("mutating the result changed a sibling result: %+v, want %+v", twice, before)
		}
	})

	t.Run("never_injects_controls", func(t *testing.T) {
		out, err := NormalizeModelBinding(binding(session.ModelSettings{}))
		if err != nil || !reflect.DeepEqual(out, binding(session.ModelSettings{})) {
			t.Fatalf("out = %+v, %v; want the empty settings unchanged", out.Settings, err)
		}
	})

	const secret = "SECRET-effort-token"
	rejected := map[string]session.ModelBinding{
		"foreign_flavor":   {Route: "r", APIFlavor: "anthropic-messages", Model: "m"},
		"empty_model":      {Route: "r", APIFlavor: APIFlavor},
		"zero_binding":     {},
		"non_positive_max": binding(session.ModelSettings{MaxOutputTokens: new(int64(0))}),
		"effort_unknown":   binding(session.ModelSettings{ReasoningEffort: new(secret)}),
		"effort_auto":      binding(session.ModelSettings{ReasoningEffort: new("auto")}),
		"unknown_option":   binding(session.ModelSettings{Options: value.Map{"service_tier": value.String("flex")}}),
		"bad_summary":      binding(session.ModelSettings{Options: value.Map{reasoningSummaryKey: value.String("verbose")}}),
		"summary_type":     binding(session.ModelSettings{Options: value.Map{reasoningSummaryKey: value.Int64(1)}}),
	}
	for name, in := range rejected {
		t.Run("rejects_"+name, func(t *testing.T) {
			out, err := NormalizeModelBinding(in)
			if err == nil || !reflect.DeepEqual(out, session.ModelBinding{}) {
				t.Fatalf("NormalizeModelBinding = %+v, %v; want zero, error", out, err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error %q echoes a binding value", err)
			}
		})
	}
}

// TestNormalizeModelBindingMatchesBuildParams pins the shared validation: a
// binding is accepted before commit exactly when Invoke would accept it, with
// the same explanation.
func TestNormalizeModelBindingMatchesBuildParams(t *testing.T) {
	cases := map[string]requestFixtureConfig{
		"valid":           {settings: session.ModelSettings{ReasoningEffort: new("high"), MaxOutputTokens: new(int64(64))}},
		"valid_summary":   {settings: session.ModelSettings{Options: value.Map{reasoningSummaryKey: value.String("concise")}}},
		"blank_summary":   {settings: session.ModelSettings{Options: value.Map{reasoningSummaryKey: value.String("")}}},
		"foreign_flavor":  {api: "anthropic-messages"},
		"effort_unknown":  {settings: session.ModelSettings{ReasoningEffort: new("bogus")}},
		"unknown_option":  {settings: session.ModelSettings{Options: value.Map{"bogus": value.Int64(1)}}},
		"unsupported_opt": {settings: session.ModelSettings{Options: value.Map{reasoningSummaryKey: value.String("verbose")}}},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			req := buildTestRequest(t, cfg)
			_, fail := buildParams(req)
			_, err := NormalizeModelBinding(session.ModelBinding{
				Route: "test-route", APIFlavor: req.APIFlavor(), Model: req.Model(), Settings: req.Settings().MutableClone(),
			})
			switch {
			case fail == nil && err != nil:
				t.Fatalf("Normalize rejected what Invoke accepts: %v", err)
			case fail != nil && err == nil:
				t.Fatalf("Normalize accepted what Invoke rejects: %s", *fail.Explanation)
			case fail != nil && *fail.Explanation != err.Error():
				t.Errorf("Normalize error = %q, Invoke explanation = %q", err, *fail.Explanation)
			}
		})
	}
}
