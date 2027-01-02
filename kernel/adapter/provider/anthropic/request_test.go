package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/stacklok/mecatl/kernel/adapter/history/mem"
	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/history"
	"github.com/stacklok/mecatl/kernel/modelexec"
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
	noMaxTokens      bool // keep MaxOutputTokens exactly as settings carries it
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
		model = "claude-sonnet-5"
	}
	settings := cfg.settings
	if settings.MaxOutputTokens == nil && !cfg.noMaxTokens {
		settings.MaxOutputTokens = new(int64(4096))
	}
	if err := b.ReplaceModelBinding(sid, session.ModelBinding{
		Route:     "test-route",
		APIFlavor: api,
		Model:     model,
		Settings:  settings,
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

// --- helpers ---

// noCache is the zero policy: no cache_control, no prefix-mismatch controls.
var noCache = wirePolicy{}

func text(s string) []session.ContentPart { return []session.ContentPart{{Text: new(s)}} }

func returnedText(status session.ToolReturnStatus, s string) session.ToolDisposition {
	return session.ToolDisposition{Returned: &session.ToolReturned{
		Status: status,
		Output: session.ToolOutput{
			Capture: session.ToolCaptureComplete,
			Parts:   []session.ToolOutputPart{{Content: &session.ContentPart{Text: new(s)}}},
		},
	}}
}

// toolCall is a captured call: a non-empty id rides the tool_use envelope as
// ingress stamps it; an empty id yields a call without Private (the shape of
// a call captured from another provider).
func toolCall(id, name, args string) session.ResponseItem {
	item := session.ResponseItem{Call: &session.RequestedCall{Name: name, Arguments: []byte(args)}}
	if id != "" {
		item.Private = toolUsePrivate(id)
	}
	return item
}

func toolUsePrivate(id string) *session.OpaqueProviderData {
	return &session.OpaqueProviderData{Adapter: Adapter, Kind: PrivateKindToolUse, Version: PrivateVersion, Data: []byte(id)}
}

func toolCallWith(adapter, kind string, version int64, data []byte) session.ResponseItem {
	return session.ResponseItem{
		Call:    &session.RequestedCall{Name: "n", Arguments: []byte(`{}`)},
		Private: &session.OpaqueProviderData{Adapter: adapter, Kind: kind, Version: version, Data: data},
	}
}

func output(s string) session.ResponseItem {
	return session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: text(s)}}
}

func reasoning(kind string, data []byte, parts ...session.ContentPart) session.ResponseItem {
	return session.ResponseItem{
		Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: parts},
		Private: &session.OpaqueProviderData{Adapter: Adapter, Kind: kind, Version: PrivateVersion, Data: data},
	}
}

func reasoningWith(adapter, kind string, version int64, data []byte) session.ResponseItem {
	return session.ResponseItem{
		Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: text("x")},
		Private: &session.OpaqueProviderData{Adapter: adapter, Kind: kind, Version: version, Data: data},
	}
}

func normalResponse(items ...session.ResponseItem) session.ModelResponse {
	return session.ModelResponse{Terminal: session.ResponseTerminalNormal, Items: items}
}

// replayed builds a request whose single prior response is items, with a
// not-invoked disposition for each call.
func replayed(t *testing.T, items ...session.ResponseItem) modelrequest.Request {
	t.Helper()
	var outcomes []session.ToolDisposition
	for _, it := range items {
		if it.Call != nil {
			outcomes = append(outcomes, session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedUnavailable}})
		}
	}
	return buildTestRequest(t, requestFixtureConfig{
		turns: []priorTurn{{response: normalResponse(items...), outcomes: outcomes}},
	})
}

func mustBuild(t *testing.T, req modelrequest.Request, policy wirePolicy) (builtRequest, map[string]any) {
	t.Helper()
	built, fail := buildParams(req, policy)
	if fail != nil {
		t.Fatalf("buildParams unexpected failure: %s", *fail.Explanation)
	}
	return built, toMap(t, built.params)
}

func toMap(t *testing.T, v any) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(mustJSON(t, v)), &m); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	return m
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return string(raw)
}

func assertJSON(t *testing.T, got any, want string) {
	t.Helper()
	gb := mustJSON(t, got)
	var g, w any
	if err := json.Unmarshal([]byte(gb), &g); err != nil {
		t.Fatalf("Unmarshal got: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad want JSON: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("JSON mismatch\n got: %s\nwant: %s", gb, want)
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

func assertRejected(t *testing.T, req modelrequest.Request, policy wirePolicy, wantSubstr string) {
	t.Helper()
	_, fail := buildParams(req, policy)
	assertLocalFailure(t, fail)
	if fail != nil && wantSubstr != "" && !strings.Contains(*fail.Explanation, wantSubstr) {
		t.Errorf("Explanation = %q, want substring %q", *fail.Explanation, wantSubstr)
	}
}

func modelOptionsSettings(t *testing.T, o ModelOptions, effort *string, maxTokens *int64) session.ModelSettings {
	t.Helper()
	opts, err := o.Map()
	if err != nil {
		t.Fatalf("Map: %v", err)
	}
	return session.ModelSettings{ReasoningEffort: effort, MaxOutputTokens: maxTokens, Options: opts}
}

// sendWire posts built through a real SDK service against a loopback server
// and returns the received body and headers, exercising per-request options.
func sendWire(t *testing.T, built builtRequest, opts ...Option) (map[string]any, http.Header) {
	t.Helper()
	var (
		mu      sync.Mutex
		body    map[string]any
		headers http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		headers = r.Header.Clone()
		_ = json.Unmarshal(raw, &body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"m","stop_reason":"end_turn","usage":{}}`))
	}))
	defer srv.Close()
	all := append([]Option{WithBaseURL(srv.URL), WithAPIKey("sk-test-key"), WithHTTPClient(srv.Client())}, opts...)
	inv := mustNew(t, all...)
	if _, err := inv.service.New(context.Background(), built.params, built.opts...); err != nil {
		t.Fatalf("service.New: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return body, headers
}

// --- tests ---

func TestBuildParamsMinimal(t *testing.T) {
	built, body := mustBuild(t, buildTestRequest(t, requestFixtureConfig{model: "claude-opus-5"}), noCache)
	if len(built.opts) != 0 {
		t.Errorf("per-request opts = %d, want 0", len(built.opts))
	}
	assertJSON(t, body, `{
		"model": "claude-opus-5",
		"max_tokens": 4096,
		"messages": [{"role": "user", "content": [{"type": "text", "text": "hello"}]}]
	}`)
}

func TestBuildParamsRequestEnvelopeRejections(t *testing.T) {
	assertRejected(t, modelrequest.Request{}, noCache, "unset")
	assertRejected(t, buildTestRequest(t, requestFixtureConfig{api: "openai-responses"}), noCache, "flavor")
}

func TestBuildParamsMaxOutputTokensRequired(t *testing.T) {
	// The session binding rejects non-positive MaxOutputTokens, so only the
	// omitted case is reachable through a real Request; the <= 0 guard in
	// buildParams is defense in depth.
	req := buildTestRequest(t, requestFixtureConfig{noMaxTokens: true})
	assertRejected(t, req, noCache, "max output tokens")
	_, body := mustBuild(t, buildTestRequest(t, requestFixtureConfig{settings: session.ModelSettings{MaxOutputTokens: new(int64(77))}}), noCache)
	if body["max_tokens"] != float64(77) {
		t.Errorf("max_tokens = %v, want 77", body["max_tokens"])
	}
}

func TestBuildParamsReasoningEffort(t *testing.T) {
	_, body := mustBuild(t, buildTestRequest(t, requestFixtureConfig{}), noCache)
	if _, has := body["output_config"]; has {
		t.Errorf("output_config = %v, want omitted when effort unset", body["output_config"])
	}
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
		t.Run(effort, func(t *testing.T) {
			req := buildTestRequest(t, requestFixtureConfig{settings: session.ModelSettings{ReasoningEffort: new(effort)}})
			_, body := mustBuild(t, req, noCache)
			assertJSON(t, body["output_config"], `{"effort":"`+effort+`"}`)
		})
	}
	// The session binding already rejects an empty effort token.
	for _, effort := range []string{"none", "minimal", "auto"} {
		t.Run("reject_"+effort, func(t *testing.T) {
			req := buildTestRequest(t, requestFixtureConfig{settings: session.ModelSettings{ReasoningEffort: new(effort)}})
			assertRejected(t, req, noCache, "reasoning effort")
		})
	}
}

func TestBuildParamsThinking(t *testing.T) {
	cases := []struct {
		name string
		opts ModelOptions
		want string // JSON for body["thinking"]; empty means omitted
	}{
		{name: "omitted"},
		{name: "adaptive", opts: ModelOptions{ThinkingMode: ThinkingModeAdaptive}, want: `{"type":"adaptive"}`},
		{name: "adaptive_summarized", opts: ModelOptions{ThinkingMode: ThinkingModeAdaptive, ThinkingDisplay: ThinkingDisplaySummarized}, want: `{"type":"adaptive","display":"summarized"}`},
		{name: "adaptive_omitted", opts: ModelOptions{ThinkingMode: ThinkingModeAdaptive, ThinkingDisplay: ThinkingDisplayOmitted}, want: `{"type":"adaptive","display":"omitted"}`},
		{name: "enabled", opts: ModelOptions{ThinkingMode: ThinkingModeEnabled, ThinkingBudgetTokens: 2048}, want: `{"type":"enabled","budget_tokens":2048}`},
		{name: "enabled_display", opts: ModelOptions{ThinkingMode: ThinkingModeEnabled, ThinkingBudgetTokens: 1024, ThinkingDisplay: ThinkingDisplayOmitted}, want: `{"type":"enabled","budget_tokens":1024,"display":"omitted"}`},
		{name: "disabled", opts: ModelOptions{ThinkingMode: ThinkingModeDisabled}, want: `{"type":"disabled"}`},
		{name: "between_tools", opts: ModelOptions{ThinkingMode: ThinkingModeBetweenTools}, want: `{"type":"between_tools"}`},
		{name: "budget_just_below_max", opts: ModelOptions{ThinkingMode: ThinkingModeEnabled, ThinkingBudgetTokens: 4095}, want: `{"type":"enabled","budget_tokens":4095}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := buildTestRequest(t, requestFixtureConfig{settings: modelOptionsSettings(t, tc.opts, nil, new(int64(4096)))})
			_, body := mustBuild(t, req, noCache)
			if tc.want == "" {
				if _, has := body["thinking"]; has {
					t.Errorf("thinking = %v, want omitted", body["thinking"])
				}
				return
			}
			assertJSON(t, body["thinking"], tc.want)
		})
	}

	for name, max := range map[string]int64{"budget_equals_max": 2048, "budget_above_max": 2000} {
		t.Run(name, func(t *testing.T) {
			req := buildTestRequest(t, requestFixtureConfig{settings: modelOptionsSettings(t,
				ModelOptions{ThinkingMode: ThinkingModeEnabled, ThinkingBudgetTokens: 2048}, nil, new(max))})
			assertRejected(t, req, noCache, "thinking budget")
		})
	}

	t.Run("invalid_options", func(t *testing.T) {
		req := buildTestRequest(t, requestFixtureConfig{settings: session.ModelSettings{
			Options: value.Map{"thinking_mode": value.String("auto")},
		}})
		assertRejected(t, req, noCache, "model options")
	})
}

func TestBuildParamsPromptCaching(t *testing.T) {
	req := func(t *testing.T) modelrequest.Request {
		return buildTestRequest(t, requestFixtureConfig{
			rootInstructions: []session.InstructionBlock{{Key: "harness/core", Parts: text("root"), Source: session.ContentSource{Description: "root"}}},
			userInstructions: []session.InstructionBlock{{Key: "operator/p", Parts: text("persona"), Source: session.ContentSource{Description: "user"}}},
			tools: []session.ToolDefinition{
				{Name: "first", ArgumentSchema: []byte(`{}`)},
				{Name: "last", ArgumentSchema: []byte(`{}`)},
			},
		})
	}
	cc := func(ttl string) string {
		if ttl == "" {
			return `{"type":"ephemeral"}`
		}
		return `{"type":"ephemeral","ttl":"` + ttl + `"}`
	}
	for _, tc := range []struct{ name, ttl string }{{"1h", "1h"}, {"5m", "5m"}, {"default", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			_, body := mustBuild(t, req(t), wirePolicy{promptCacheEnabled: true, promptCacheTTL: PromptCacheTTL(tc.ttl)})
			assertJSON(t, body["cache_control"], cc(tc.ttl))
			assertJSON(t, body["system"], `[
				{"type":"text","text":"root"},
				{"type":"text","text":"persona","cache_control":`+cc(tc.ttl)+`}
			]`)
			tools := body["tools"].([]any)
			if _, has := tools[0].(map[string]any)["cache_control"]; has {
				t.Errorf("first tool has cache_control, want only the last")
			}
			assertJSON(t, tools[1].(map[string]any)["cache_control"], cc(tc.ttl))
		})
	}

	t.Run("without_caching_has_no_cache_control_anywhere", func(t *testing.T) {
		built, _ := mustBuild(t, req(t), wirePolicy{promptCacheEnabled: false, promptCacheTTL: PromptCacheTTL1h})
		if raw := mustJSON(t, built.params); strings.Contains(raw, "cache_control") {
			t.Errorf("body contains cache_control: %s", raw)
		}
	})
	t.Run("no_system_no_tools_still_top_level", func(t *testing.T) {
		_, body := mustBuild(t, buildTestRequest(t, requestFixtureConfig{}), wirePolicy{promptCacheEnabled: true, promptCacheTTL: PromptCacheTTL1h})
		assertJSON(t, body["cache_control"], cc("1h"))
		if _, has := body["system"]; has {
			t.Errorf("system = %v, want omitted", body["system"])
		}
	})
	t.Run("invalid_ttl_rejected_by_new", func(t *testing.T) {
		if _, err := New(WithPromptCaching(PromptCacheConfig{TTL: "10m"})); err == nil || !strings.Contains(err.Error(), "prompt cache TTL") {
			t.Errorf("New(invalid TTL) err = %v, want prompt cache TTL error", err)
		}
	})
	t.Run("invalid_ttl_ignored_when_disabled", func(t *testing.T) {
		if inv := mustNew(t, WithPromptCaching(PromptCacheConfig{TTL: "10m"}), WithoutPromptCaching()); inv.policy.promptCacheEnabled {
			t.Errorf("policy = %+v, want disabled", inv.policy)
		}
	})
	t.Run("new_defaults_to_1h", func(t *testing.T) {
		if got := mustNew(t).policy; !got.promptCacheEnabled || got.promptCacheTTL != PromptCacheTTL1h {
			t.Errorf("default policy = %+v, want enabled 1h", got)
		}
		if got := mustNew(t, WithoutPromptCaching()).policy; got.promptCacheEnabled {
			t.Errorf("WithoutPromptCaching policy = %+v, want disabled", got)
		}
		if got := mustNew(t, WithoutPromptCaching(), WithPromptCaching(PromptCacheConfig{TTL: PromptCacheTTL5m})).policy; !got.promptCacheEnabled || got.promptCacheTTL != PromptCacheTTL5m {
			t.Errorf("WithPromptCaching(5m) policy = %+v, want enabled 5m", got)
		}
	})
}

func TestBuildParamsPrefixMismatch(t *testing.T) {
	adaptive := ModelOptions{ThinkingMode: ThinkingModeAdaptive}
	enabled := ModelOptions{ThinkingMode: ThinkingModeEnabled, ThinkingBudgetTokens: 1024}
	for _, behavior := range []ThinkingPrefixMismatchBehavior{ThinkingPrefixMismatchError, ThinkingPrefixMismatchDropBlock} {
		for name, o := range map[string]ModelOptions{"adaptive": adaptive, "enabled": enabled} {
			t.Run(string(behavior)+"_"+name, func(t *testing.T) {
				req := buildTestRequest(t, requestFixtureConfig{settings: modelOptionsSettings(t, o, nil, nil)})
				built, _ := mustBuild(t, req, wirePolicy{prefixMismatch: behavior})
				if len(built.opts) != 2 {
					t.Fatalf("per-request opts = %d, want 2", len(built.opts))
				}
				body, headers := sendWire(t, built)
				thinking := body["thinking"].(map[string]any)
				assertJSON(t, thinking["block_binding"], `{"prefix_mismatch_behavior":"`+string(behavior)+`"}`)
				if got := headers.Values("anthropic-beta"); !slices.Contains(got, "thinking-binding-controls-2026-08-01") {
					t.Errorf("anthropic-beta = %v, want thinking-binding-controls-2026-08-01", got)
				}
			})
		}
		for name, o := range map[string]ModelOptions{
			"omitted":       {},
			"disabled":      {ThinkingMode: ThinkingModeDisabled},
			"between_tools": {ThinkingMode: ThinkingModeBetweenTools},
		} {
			t.Run(string(behavior)+"_not_attached_"+name, func(t *testing.T) {
				req := buildTestRequest(t, requestFixtureConfig{settings: modelOptionsSettings(t, o, nil, nil)})
				built, _ := mustBuild(t, req, wirePolicy{prefixMismatch: behavior})
				if len(built.opts) != 0 {
					t.Errorf("per-request opts = %d, want 0", len(built.opts))
				}
			})
		}
	}

	t.Run("default_sends_nothing", func(t *testing.T) {
		req := buildTestRequest(t, requestFixtureConfig{settings: modelOptionsSettings(t, adaptive, nil, nil)})
		built, _ := mustBuild(t, req, wirePolicy{})
		if len(built.opts) != 0 {
			t.Errorf("per-request opts = %d, want 0", len(built.opts))
		}
		body, headers := sendWire(t, built)
		if _, has := body["thinking"].(map[string]any)["block_binding"]; has {
			t.Errorf("block_binding present by default")
		}
		if got := headers.Values("anthropic-beta"); len(got) != 0 {
			t.Errorf("anthropic-beta = %v, want none", got)
		}
	})
	t.Run("invalid_token_rejected_by_new", func(t *testing.T) {
		if _, err := New(WithThinkingPrefixMismatch("warn")); err == nil || !strings.Contains(err.Error(), "prefix mismatch") {
			t.Errorf("New(invalid prefixMismatch) err = %v, want prefix mismatch error", err)
		}
	})
	t.Run("option_sets_policy", func(t *testing.T) {
		if got := mustNew(t, WithThinkingPrefixMismatch(ThinkingPrefixMismatchDropBlock)).policy.prefixMismatch; got != ThinkingPrefixMismatchDropBlock {
			t.Errorf("prefixMismatch = %q", got)
		}
	})
}

func TestBaseURLValidation(t *testing.T) {
	for _, ok := range []string{
		"https://api.anthropic.com",
		"https://openrouter.ai/api",
		"http://localhost:8080",
		"http://LOCALHOST:8080",
		"http://127.0.0.1:1234",
		"http://[::1]:8080",
	} {
		t.Run("accept_"+ok, func(t *testing.T) {
			mustNew(t, WithBaseURL(ok))
		})
	}
	for _, bad := range []string{
		"http://api.anthropic.com",
		"http://10.0.0.1:8080",
		"http://localhost.evil.com",
		"http://127.0.0.1.nip.io",
		"http://0.0.0.0",
		"ftp://api.anthropic.com",
		"api.anthropic.com",
		"https://",
		"https://user:pass@api.anthropic.com",
		"https://user@api.anthropic.com",
		"https://api.anthropic.com?a=1",
		"https://api.anthropic.com?",
		"https://api.anthropic.com#x",
		"://bad",
	} {
		t.Run("reject_"+bad, func(t *testing.T) {
			inv, err := New(WithBaseURL(bad), WithAPIKey("sk-secret"))
			if err == nil || inv != nil {
				t.Fatalf("New(%q) = (%v, %v), want (nil, error)", bad, inv, err)
			}
			if strings.Contains(err.Error(), "pass") || strings.Contains(err.Error(), "sk-secret") || strings.Contains(err.Error(), "user") {
				t.Errorf("error leaks input: %q", err.Error())
			}
		})
	}
	t.Run("empty_defaults", func(t *testing.T) {
		mustNew(t, WithBaseURL(""))
	})
}

func TestInvokeFailsClosedBeforeNetwork(t *testing.T) {
	req := buildTestRequest(t, requestFixtureConfig{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := mustNew(t).Invoke(ctx, req, nil); err == nil {
		t.Error("Invoke(canceled ctx) err = nil, want ctx.Err()")
	}
	out, err := mustNew(t).Invoke(context.Background(), modelrequest.Request{}, nil)
	if err != nil {
		t.Fatalf("Invoke err = %v", err)
	}
	assertLocalFailure(t, out.Failure)
	wantMeta := modelexec.FailureMetadata{RetryDisposition: modelexec.RetryDispositionPermanent}
	if out.FailureMetadata == nil || *out.FailureMetadata != wantMeta {
		t.Errorf("FailureMetadata = %+v, want %+v", out.FailureMetadata, wantMeta)
	}
}

func TestNewTransportIsolation(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "env-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "env-token")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Env: leaked")
	built, _ := mustBuild(t, buildTestRequest(t, requestFixtureConfig{}), noCache)
	_, headers := sendWire(t, built,
		// Caller extras run before the enforced options and must not displace them.
		WithRequestOption(option.WithBaseURL("http://127.0.0.1:1"), option.WithHeader("X-Api-Key", "caller-key"), option.WithMaxRetries(5)),
	)
	if got := headers.Get("X-Api-Key"); got != "sk-test-key" {
		t.Errorf("X-Api-Key = %q, want explicit key", got)
	}
	for _, h := range []string{"Authorization", "X-Env"} {
		if got := headers.Get(h); got != "" {
			t.Errorf("%s = %q, want absent", h, got)
		}
	}
	if got := headers.Get("anthropic-version"); got != "2023-06-01" {
		t.Errorf("anthropic-version = %q, want 2023-06-01", got)
	}
}

func TestBuildParamsSystemBlocks(t *testing.T) {
	req := buildTestRequest(t, requestFixtureConfig{
		rootInstructions: []session.InstructionBlock{
			{Key: "harness/a", Parts: []session.ContentPart{{Text: new("Root A ")}, {Text: new("Root B")}}, Source: session.ContentSource{Description: "root"}},
			{Key: "harness/b", Parts: text("Root C"), Source: session.ContentSource{Description: "root"}},
		},
		userInstructions: []session.InstructionBlock{
			{Key: "operator/p", Parts: text("Persona"), Source: session.ContentSource{Description: "user"}},
		},
	})
	_, body := mustBuild(t, req, noCache)
	assertJSON(t, body["system"], `[
		{"type":"text","text":"Root A Root B"},
		{"type":"text","text":"Root C"},
		{"type":"text","text":"Persona"}
	]`)
}

var inlineImage = session.ContentPart{Media: &session.Media{
	Kind:       session.MediaKindImage,
	Source:     session.MediaSourceInline,
	MIMEType:   "image/png",
	InlineData: []byte{0x89, 0x50, 0x4e, 0x47},
}}

func TestBuildParamsMediaFailsClosed(t *testing.T) {
	cases := map[string]func(t *testing.T) modelrequest.Request{
		"root_instructions": func(t *testing.T) modelrequest.Request {
			return buildTestRequest(t, requestFixtureConfig{rootInstructions: []session.InstructionBlock{{Key: "harness/img", Parts: []session.ContentPart{inlineImage}, Source: session.ContentSource{Description: "img"}}}})
		},
		"user_instructions": func(t *testing.T) modelrequest.Request {
			return buildTestRequest(t, requestFixtureConfig{userInstructions: []session.InstructionBlock{{Key: "operator/img", Parts: []session.ContentPart{inlineImage}, Source: session.ContentSource{Description: "img"}}}})
		},
		"user_message": func(t *testing.T) modelrequest.Request {
			return buildTestRequest(t, requestFixtureConfig{userParts: []session.ContentPart{{Text: new("look")}, inlineImage}})
		},
		"assistant_output": func(t *testing.T) modelrequest.Request {
			return replayed(t, session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{inlineImage}}})
		},
		"assistant_refusal": func(t *testing.T) modelrequest.Request {
			return replayed(t, session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentRefusal, Parts: []session.ContentPart{inlineImage}}})
		},
		"tool_result": func(t *testing.T) modelrequest.Request {
			return buildTestRequest(t, requestFixtureConfig{turns: []priorTurn{{
				response: normalResponse(toolCall("toolu_1", "shot", `{}`)),
				outcomes: []session.ToolDisposition{{Returned: &session.ToolReturned{
					Status: session.ToolReturnSuccess,
					Output: session.ToolOutput{Capture: session.ToolCaptureComplete, Parts: []session.ToolOutputPart{{Content: &inlineImage}}},
				}}},
			}}})
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			assertRejected(t, mk(t), noCache, "media")
		})
	}
}

func TestBuildParamsTools(t *testing.T) {
	req := buildTestRequest(t, requestFixtureConfig{
		tools: []session.ToolDefinition{
			{
				Name:        "lookup",
				Description: "Look up a codeword",
				ArgumentSchema: []byte(`{
					"type":"object",
					"properties":{"topic":{"type":"string"},"ref":{"$ref":"#/$defs/r"}},
					"required":["topic"],
					"additionalProperties":false,
					"$defs":{"r":{"type":"integer"}}
				}`),
			},
			{Name: "ping", ArgumentSchema: []byte(`{}`)},
			{Name: "noType", ArgumentSchema: []byte(`{"properties":{"a":{"type":"string"}}}`)},
		},
	})
	built, body := mustBuild(t, req, noCache)
	assertJSON(t, body["tools"], `[
		{"name":"lookup","description":"Look up a codeword","input_schema":{
			"type":"object",
			"properties":{"topic":{"type":"string"},"ref":{"$ref":"#/$defs/r"}},
			"required":["topic"],
			"additionalProperties":false,
			"$defs":{"r":{"type":"integer"}}
		}},
		{"name":"ping","input_schema":{"type":"object","properties":{}}},
		{"name":"noType","input_schema":{"type":"object","properties":{"a":{"type":"string"}}}}
	]`)
	if raw := mustJSON(t, built.params.Tools[0]); strings.Count(raw, `"type":"object"`) != 1 {
		t.Errorf("tool marshals duplicate or missing type:object: %s", raw)
	}

	for name, schema := range map[string]string{
		"type_array":      `{"type":"array"}`,
		"type_string":     `{"type":"string"}`,
		"type_number":     `{"type":123}`,
		"type_null":       `{"type":null}`,
		"required_string": `{"required":"a"}`,
		"required_mixed":  `{"required":["a",1]}`,
		"boolean_true":    `true`,
		"boolean_false":   `false`,
		"null":            `null`,
		"array":           `[]`,
		"string":          `"x"`,
	} {
		t.Run("reject_"+name, func(t *testing.T) {
			req := buildTestRequest(t, requestFixtureConfig{tools: []session.ToolDefinition{{Name: "t", ArgumentSchema: []byte(schema)}}})
			assertRejected(t, req, noCache, "schema")
		})
	}
}

func TestToolInputSchemaRejectsMalformed(t *testing.T) {
	// The kernel validates ArgumentSchema as JSON, so malformed bytes are only
	// reachable by calling the translator directly.
	for _, raw := range []string{``, `{`, `{"a":1} trailing`, `{"a":1}{"b":2}`} {
		if _, ok := toolInputSchema([]byte(raw)); ok {
			t.Errorf("toolInputSchema(%q) ok, want rejection", raw)
		}
	}
}

func TestBuildParamsCoalescesToolResultsAndUserText(t *testing.T) {
	req := buildTestRequest(t, requestFixtureConfig{
		userParts: text("question"),
		turns: []priorTurn{{
			response: normalResponse(
				output("checking"),
				toolCall("toolu_1", "a", `{"x":1}`),
				toolCall("toolu_2", "b", `{}`),
				toolCall("toolu_3", "c", `{}`),
				toolCall("toolu_4", "d", `{}`),
			),
			outcomes: []session.ToolDisposition{
				returnedText(session.ToolReturnSuccess, "ok-1"),
				returnedText(session.ToolReturnError, "boom"),
				{NotInvoked: &session.ToolNotInvoked{Reason: session.ToolNotInvokedUnavailable}},
				{Indeterminate: &session.ToolIndeterminate{
					Reason: session.ToolIndeterminateTimeout,
					Output: session.ToolOutput{Capture: session.ToolCaptureTruncated, Parts: []session.ToolOutputPart{{Content: &session.ContentPart{Text: new("partial")}}}},
				}},
			},
			followUp: text("and also this"),
		}},
	})
	_, body := mustBuild(t, req, noCache)
	msgs := body["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3 (user, assistant, user): %s", len(msgs), mustJSON(t, msgs))
	}
	assertJSON(t, msgs[0], `{"role":"user","content":[{"type":"text","text":"question"}]}`)
	assertJSON(t, msgs[1], `{"role":"assistant","content":[
		{"type":"text","text":"checking"},
		{"type":"tool_use","id":"toolu_1","name":"a","input":{"x":1}},
		{"type":"tool_use","id":"toolu_2","name":"b","input":{}},
		{"type":"tool_use","id":"toolu_3","name":"c","input":{}},
		{"type":"tool_use","id":"toolu_4","name":"d","input":{}}
	]}`)

	last := msgs[2].(map[string]any)
	if last["role"] != "user" {
		t.Fatalf("last role = %v, want user", last["role"])
	}
	content := last["content"].([]any)
	if len(content) < 5 {
		t.Fatalf("user content = %d blocks, want >=5: %s", len(content), mustJSON(t, content))
	}
	for i, c := range content {
		ty := c.(map[string]any)["type"]
		if want := map[bool]string{true: "tool_result", false: "text"}[i < 4]; ty != want {
			t.Errorf("block[%d].type = %v, want %s (tool_result blocks first)", i, ty, want)
		}
	}
	wantErr := []bool{false, true, false, false}
	for i, c := range content[:4] {
		blk := c.(map[string]any)
		if want := "toolu_" + string(rune('1'+i)); blk["tool_use_id"] != want {
			t.Errorf("tool_result[%d].tool_use_id = %v, want %s", i, blk["tool_use_id"], want)
		}
		isErr, present := blk["is_error"].(bool)
		if present != wantErr[i] || isErr != wantErr[i] {
			t.Errorf("tool_result[%d].is_error = %v (present=%v), want %v", i, blk["is_error"], present, wantErr[i])
		}
		if len(blk["content"].([]any)) == 0 {
			t.Errorf("tool_result[%d] has no content", i)
		}
	}
	if !strings.Contains(mustJSON(t, content[4:]), "and also this") {
		t.Errorf("follow-up text missing from trailing blocks: %s", mustJSON(t, content[4:]))
	}
}

func TestBuildParamsCoalescesConsecutiveAssistantTurns(t *testing.T) {
	req := buildTestRequest(t, requestFixtureConfig{turns: []priorTurn{
		{response: normalResponse(output("first"))},
		{response: normalResponse(output("second"), toolCall("toolu_1", "a", `{}`)), outcomes: []session.ToolDisposition{
			returnedText(session.ToolReturnSuccess, "r"),
		}},
	}})
	_, body := mustBuild(t, req, noCache)
	msgs := body["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3: %s", len(msgs), mustJSON(t, msgs))
	}
	assertJSON(t, msgs[1], `{"role":"assistant","content":[
		{"type":"text","text":"first"},
		{"type":"text","text":"second"},
		{"type":"tool_use","id":"toolu_1","name":"a","input":{}}
	]}`)
	if msgs[2].(map[string]any)["role"] != "user" {
		t.Errorf("last role = %v, want user", msgs[2].(map[string]any)["role"])
	}
}

func TestBuildParamsAssistantContent(t *testing.T) {
	t.Run("refusal_and_output_become_text", func(t *testing.T) {
		req := replayed(t,
			output("hello"),
			session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentRefusal, Parts: text("no")}},
		)
		_, body := mustBuild(t, req, noCache)
		assertJSON(t, body["messages"].([]any)[1], `{"role":"assistant","content":[{"type":"text","text":"hello"},{"type":"text","text":"no"}]}`)
	})
	t.Run("empty_arguments_become_object", func(t *testing.T) {
		_, body := mustBuild(t, replayed(t, toolCall("toolu_1", "a", ``)), noCache)
		assertJSON(t, body["messages"].([]any)[1], `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"a","input":{}}]}`)
	})
	t.Run("arguments_preserve_large_integers", func(t *testing.T) {
		built, _ := mustBuild(t, replayed(t, toolCall("toolu_1", "a", `{ "n" : 9007199254740993 }`)), noCache)
		if raw := mustJSON(t, built.params); !strings.Contains(raw, `"input":{"n":9007199254740993}`) {
			t.Errorf("arguments not preserved: %s", raw)
		}
	})
	t.Run("empty_output_is_dropped_by_kernel", func(t *testing.T) {
		// modelrequest omits assistant items with no content, so no empty
		// assistant message (which Anthropic would 400) can reach the wire.
		_, body := mustBuild(t, replayed(t, output("")), noCache)
		if n := len(body["messages"].([]any)); n != 1 {
			t.Errorf("messages = %d, want 1 (user only)", n)
		}
	})
}

func TestBuildParamsAssistantRejections(t *testing.T) {
	foreign := &session.OpaqueProviderData{Adapter: "openai-responses", Kind: "item", Version: 1, Data: []byte("opaque")}
	ours := &session.OpaqueProviderData{Adapter: Adapter, Kind: PrivateKindThinking, Version: PrivateVersion, Data: []byte("sig")}
	cases := []struct {
		name string
		item session.ResponseItem
		want string
	}{
		{"private_on_output", session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: text("x")}, Private: ours}, "private"},
		{"private_on_refusal", session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentRefusal, Parts: text("x")}, Private: ours}, "private"},
		{"private_on_call_thinking_kind", toolCallWith(Adapter, PrivateKindThinking, PrivateVersion, []byte("toolu_1")), "private data"},
		{"private_on_call_foreign_adapter", toolCallWith("openai-responses", PrivateKindToolUse, PrivateVersion, []byte("toolu_1")), "private data"},
		{"private_on_call_wrong_version", toolCallWith(Adapter, PrivateKindToolUse, PrivateVersion+1, []byte("toolu_1")), "private data"},
		{"private_on_call_unknown_kind", toolCallWith(Adapter, "other", PrivateVersion, []byte("toolu_1")), "private data"},
		{"call_id_empty", toolCallWith(Adapter, PrivateKindToolUse, PrivateVersion, nil), "invalid"},
		{"call_id_invalid_utf8", toolCallWith(Adapter, PrivateKindToolUse, PrivateVersion, []byte{0xff, 0xfe}), "invalid"},
		{"call_id_bad_charset", toolCallWith(Adapter, PrivateKindToolUse, PrivateVersion, []byte("toolu 1")), "invalid"},
		{"call_id_non_ascii", toolCallWith(Adapter, PrivateKindToolUse, PrivateVersion, []byte("toolu_é")), "invalid"},
		{"call_id_too_long", toolCallWith(Adapter, PrivateKindToolUse, PrivateVersion, []byte(strings.Repeat("a", 65))), "invalid"},
		{"tool_use_private_on_output", session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: text("x")}, Private: toolUsePrivate("toolu_1")}, "private"},
		{"tool_use_private_on_reasoning", session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: text("x")}, Private: toolUsePrivate("toolu_1")}, "private data"},
		{"reasoning_foreign_adapter", session.ResponseItem{Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: text("x")}, Private: foreign}, "private data"},
		{"reasoning_wrong_adapter", reasoningWith("other", PrivateKindThinking, PrivateVersion, []byte("sig")), "private data"},
		{"reasoning_wrong_version", reasoningWith(Adapter, PrivateKindThinking, 2, []byte("sig")), "private data"},
		{"reasoning_unknown_kind", reasoningWith(Adapter, "other", PrivateVersion, []byte("sig")), "private data"},
		{"thinking_empty_signature", reasoning(PrivateKindThinking, nil, text("x")...), "invalid"},
		{"thinking_invalid_utf8_signature", reasoning(PrivateKindThinking, []byte{0xff, 0xfe}, text("x")...), "invalid"},
		{"redacted_empty_data", reasoning(PrivateKindRedactedThinking, nil), "invalid"},
		{"redacted_invalid_utf8", reasoning(PrivateKindRedactedThinking, []byte{0xc3, 0x28}), "invalid"},
		{"redacted_with_parts", reasoning(PrivateKindRedactedThinking, []byte("data"), text("x")...), "content"},
		{"thinking_media_part", reasoning(PrivateKindThinking, []byte("sig"), inlineImage), "media"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertRejected(t, replayed(t, tc.item), noCache, tc.want)
		})
	}
}

func TestBuildParamsPrivateReplayWire(t *testing.T) {
	req := buildTestRequest(t, requestFixtureConfig{turns: []priorTurn{{
		response: normalResponse(
			reasoning(PrivateKindThinking, []byte("sig-A"), session.ContentPart{Text: new("think ")}, session.ContentPart{Text: new("hard")}),
			reasoning(PrivateKindThinking, []byte("sig-omitted")),
			reasoning(PrivateKindThinking, []byte("sig-empty-text"), text("")...),
			reasoning(PrivateKindRedactedThinking, []byte("opaque-redacted-é")),
			output("answer"),
			toolCall("toolu_1", "a", `{"k":"v"}`),
		),
		outcomes: []session.ToolDisposition{returnedText(session.ToolReturnSuccess, "result")},
	}}})
	_, body := mustBuild(t, req, noCache)
	assertJSON(t, body["messages"].([]any)[1], `{"role":"assistant","content":[
		{"type":"thinking","thinking":"think hard","signature":"sig-A"},
		{"type":"thinking","thinking":"","signature":"sig-omitted"},
		{"type":"thinking","thinking":"","signature":"sig-empty-text"},
		{"type":"redacted_thinking","data":"opaque-redacted-é"},
		{"type":"text","text":"answer"},
		{"type":"tool_use","id":"toolu_1","name":"a","input":{"k":"v"}}
	]}`)
}

// callIDs returns the tool_use ids of assistant wire messages and the
// tool_use_id of every tool_result, each in wire order.
func callIDs(t *testing.T, body map[string]any) (uses, results []string) {
	t.Helper()
	for _, m := range body["messages"].([]any) {
		for _, c := range m.(map[string]any)["content"].([]any) {
			blk := c.(map[string]any)
			switch blk["type"] {
			case "tool_use":
				uses = append(uses, blk["id"].(string))
			case "tool_result":
				results = append(results, blk["tool_use_id"].(string))
			}
		}
	}
	return uses, results
}

func returnedOK(s string) session.ToolDisposition { return returnedText(session.ToolReturnSuccess, s) }

func TestBuildParamsCallIDReplay(t *testing.T) {
	cases := []struct {
		name  string
		turns []priorTurn
		want  []string // tool_use ids == tool_result ids, in order
	}{
		{
			name: "wire_ids_replay_exactly_across_turns",
			turns: []priorTurn{
				{response: normalResponse(toolCall("toolu_01A", "a", `{}`), toolCall("toolu_01B", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1"), returnedOK("2")}},
				{response: normalResponse(toolCall("toolu_01C", "c", `{}`)), outcomes: []session.ToolDisposition{returnedOK("3")}},
			},
			want: []string{"toolu_01A", "toolu_01B", "toolu_01C"},
		},
		{
			// Conversation: user0, assistant1, result2, result3.
			name: "missing_private_synthesizes_from_logical_index",
			turns: []priorTurn{
				{response: normalResponse(toolCall("", "a", `{}`), toolCall("", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1"), returnedOK("2")}},
			},
			want: []string{"toolu_mctl_1_0", "toolu_mctl_1_1"},
		},
		{
			// Conversation: user0, assistant1 (text), assistant2 (call), result3.
			// The wire merges assistant1+2 into message 1, so the index in the ID
			// must be the logical 2.
			name: "synthesized_index_ignores_wire_merge",
			turns: []priorTurn{
				{response: normalResponse(output("first"))},
				{response: normalResponse(toolCall("", "a", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1")}},
			},
			want: []string{"toolu_mctl_2_0"},
		},
		{
			name: "mixed_wire_and_synthesized_in_one_turn",
			turns: []priorTurn{
				{response: normalResponse(toolCall("", "a", `{}`), toolCall("toolu_wire", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1"), returnedOK("2")}},
			},
			want: []string{"toolu_mctl_1_0", "toolu_wire"},
		},
		{
			// Conversation: user0, assistant1 (wire ID == the ID turn two would
			// synthesize), result2, assistant3 (no Private).
			name: "synthesized_collision_gets_suffix",
			turns: []priorTurn{
				{response: normalResponse(toolCall("toolu_mctl_3_0", "a", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1")}},
				{response: normalResponse(toolCall("", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("2")}},
			},
			want: []string{"toolu_mctl_3_0", "toolu_mctl_3_0_1"},
		},
		{
			// Conversation: user0, assistant1, result2, assistant3. The reused wire
			// ID would be a duplicate tool_use.id, so the later call is synthesized.
			name: "cross_turn_wire_reuse_falls_back_to_synthesis",
			turns: []priorTurn{
				{response: normalResponse(toolCall("toolu_same", "a", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1")}},
				{response: normalResponse(toolCall("toolu_same", "b", `{}`)), outcomes: []session.ToolDisposition{returnedOK("2")}},
			},
			want: []string{"toolu_same", "toolu_mctl_3_0"},
		},
		{
			name: "boundary_length_wire_id_is_kept",
			turns: []priorTurn{
				{response: normalResponse(toolCall(strings.Repeat("a", 64), "a", `{}`)), outcomes: []session.ToolDisposition{returnedOK("1")}},
			},
			want: []string{strings.Repeat("a", 64)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, body := mustBuild(t, buildTestRequest(t, requestFixtureConfig{turns: tc.turns}), noCache)
			uses, results := callIDs(t, body)
			if !slices.Equal(uses, tc.want) || !slices.Equal(results, tc.want) {
				t.Errorf("tool_use ids = %v, tool_result ids = %v; want both %v", uses, results, tc.want)
			}
		})
	}
}

func TestBuildParamsDuplicateWireIDInOneTurnFails(t *testing.T) {
	req := replayed(t, toolCall("toolu_1", "a", `{}`), toolCall("toolu_1", "b", `{}`))
	assertRejected(t, req, noCache, "call ID")
}

func TestBuildParamsToolUseArguments(t *testing.T) {
	cases := []struct {
		name, args, wantInput string
	}{
		{"empty", ``, `{}`},
		{"object", `{"a":1}`, `{"a":1}`},
		{"array", `[1,2]`, `{"_raw":"[1,2]"}`},
		{"string", `"hi"`, `{"_raw":"\"hi\""}`},
		{"null", `null`, `{"_raw":"null"}`},
		{"number", `1`, `{"_raw":"1"}`},
		{"truncated", `{truncated`, `{"_raw":"{truncated"}`},
		{"trailing", `{} x`, `{"_raw":"{} x"}`},
		{"whitespace", ` `, `{"_raw":" "}`},
		{"invalid_utf8_plain", "ab\xffcd", "{\"_raw\":\"ab\ufffdcd\"}"},
		{"invalid_utf8_inside_object", "{\"a\":\"\xff\"}", "{\"_raw\":\"{\\\"a\\\":\\\"\ufffd\\\"}\"}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, body := mustBuild(t, replayed(t, toolCall("toolu_1", "a", tc.args)), noCache)
			assertJSON(t, body["messages"].([]any)[1], `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"a","input":`+tc.wantInput+`}]}`)
		})
	}
	t.Run("object_preserves_key_order_and_precision", func(t *testing.T) {
		built, _ := mustBuild(t, replayed(t, toolCall("toolu_1", "a", `{ "z" : 1, "a" : 9007199254740993, "m" : 1.0e2 }`)), noCache)
		if raw := mustJSON(t, built.params); !strings.Contains(raw, `"input":{"z":1,"a":9007199254740993,"m":1.0e2}`) {
			t.Errorf("arguments not preserved: %s", raw)
		}
	})
	t.Run("wrapping_is_deterministic", func(t *testing.T) {
		a, _ := mustBuild(t, replayed(t, toolCall("toolu_1", "a", `[1, 2]`)), noCache)
		b, _ := mustBuild(t, replayed(t, toolCall("toolu_1", "a", `[1, 2]`)), noCache)
		if mustJSON(t, a.params) != mustJSON(t, b.params) {
			t.Error("wrapped arguments differ between identical builds")
		}
	})
}

func TestNormalizeModelBinding(t *testing.T) {
	binding := func(settings session.ModelSettings) session.ModelBinding {
		return session.ModelBinding{Route: "r", APIFlavor: APIFlavor, Model: "claude-sonnet-5", Settings: settings}
	}
	enabled := func(budget int64) value.Map {
		return value.Map{"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Int64(budget)}
	}

	t.Run("canonicalizes_zero_options_without_mutating_input", func(t *testing.T) {
		in := binding(session.ModelSettings{
			ReasoningEffort: new("high"),
			MaxOutputTokens: new(int64(2048)),
			Options: value.Map{
				"thinking_mode":          value.String(""),
				"thinking_budget_tokens": value.Int64(0),
				"thinking_display":       value.String(""),
			},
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
			MaxOutputTokens: new(int64(4096)),
			Options:         enabled(1024),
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
		once.Settings.Options["thinking_budget_tokens"] = value.Int64(1)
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
		out, err := NormalizeModelBinding(binding(session.ModelSettings{MaxOutputTokens: new(int64(256))}))
		if err != nil || out.Settings.ReasoningEffort != nil || out.Settings.Options != nil {
			t.Fatalf("out = %+v, %v; want only the explicit MaxOutputTokens", out.Settings, err)
		}
	})

	secret := "SECRET-effort-token"
	rejected := map[string]session.ModelBinding{
		"foreign_flavor":       {Route: "r", APIFlavor: "openai-responses", Model: "m", Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}},
		"empty_model":          {Route: "r", APIFlavor: APIFlavor, Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}},
		"zero_binding":         {},
		"missing_max_tokens":   binding(session.ModelSettings{}),
		"non_positive_max":     binding(session.ModelSettings{MaxOutputTokens: new(int64(0))}),
		"effort_none":          binding(session.ModelSettings{MaxOutputTokens: new(int64(256)), ReasoningEffort: new("none")}),
		"effort_minimal":       binding(session.ModelSettings{MaxOutputTokens: new(int64(256)), ReasoningEffort: new("minimal")}),
		"effort_unknown":       binding(session.ModelSettings{MaxOutputTokens: new(int64(256)), ReasoningEffort: new(secret)}),
		"unknown_option_key":   binding(session.ModelSettings{MaxOutputTokens: new(int64(256)), Options: value.Map{"bogus": value.Bool(true)}}),
		"budget_equals_max":    binding(session.ModelSettings{MaxOutputTokens: new(int64(2048)), Options: enabled(2048)}),
		"budget_exceeds_max":   binding(session.ModelSettings{MaxOutputTokens: new(int64(2048)), Options: enabled(4096)}),
		"budget_without_mode":  binding(session.ModelSettings{MaxOutputTokens: new(int64(4096)), Options: value.Map{"thinking_budget_tokens": value.Int64(2048)}}),
		"display_without_mode": binding(session.ModelSettings{MaxOutputTokens: new(int64(4096)), Options: value.Map{"thinking_display": value.String("omitted")}}),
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
	enabled := func(budget int64) value.Map {
		return value.Map{"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Int64(budget)}
	}
	cases := map[string]requestFixtureConfig{
		"valid":              {settings: session.ModelSettings{ReasoningEffort: new("high")}},
		"valid_thinking":     {settings: session.ModelSettings{MaxOutputTokens: new(int64(4096)), Options: enabled(2048)}},
		"foreign_flavor":     {api: "openai-responses"},
		"missing_max_tokens": {noMaxTokens: true},
		"effort_none":        {settings: session.ModelSettings{ReasoningEffort: new("none")}},
		"unknown_option":     {settings: session.ModelSettings{Options: value.Map{"bogus": value.Int64(1)}}},
		"budget_equals_max":  {settings: session.ModelSettings{MaxOutputTokens: new(int64(2048)), Options: enabled(2048)}},
		"budget_below_min":   {settings: session.ModelSettings{MaxOutputTokens: new(int64(4096)), Options: enabled(512)}},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			req := buildTestRequest(t, cfg)
			_, fail := buildParams(req, noCache)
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
