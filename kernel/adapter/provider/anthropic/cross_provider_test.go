package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	openaiadapter "github.com/stacklok/mecatl/kernel/adapter/provider/openai"
	"github.com/stacklok/mecatl/kernel/internal/runtimetest"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
	"github.com/stacklok/mecatl/kernel/toolexec"
	"github.com/stacklok/mecatl/kernel/value"
)

// Cross-provider tool-call replay through both real adapters, real
// sessionruntime composition, and offline loopback SSE servers.

// objectArgs is a valid JSON object whose key order and number precision must
// survive replay on the other provider.
const objectArgs = `{"z":12345678901234567890,"a":1.000000000000000000001,"m":[true]}`

var anthropicToolIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func plainAnthropicBinding(route string) session.ModelBinding {
	return session.ModelBinding{Route: route, APIFlavor: APIFlavor, Model: testModel, Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}}
}

func openaiTestBinding(route string) session.ModelBinding {
	return session.ModelBinding{Route: route, APIFlavor: openaiadapter.APIFlavor, Model: "gpt-test", Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}}
}

// switchBindingPerTurn installs a PrepareTurn authoring bindings[k] before the
// k-th fresh turn (counted across runs); later turns keep the last binding.
func switchBindingPerTurn(bindings ...session.ModelBinding) func(*sessionruntime.Config) {
	var n atomic.Int32
	return func(c *sessionruntime.Config) {
		c.PrepareTurn = func(context.Context, sessionruntime.TurnPrepareInput) (func(*sessionruntime.Authoring) error, error) {
			i := int(n.Add(1)) - 1
			if i >= len(bindings) {
				return nil, nil
			}
			b := bindings[i]
			return func(a *sessionruntime.Authoring) error { return a.ReplaceModelBinding(b) }, nil
		}
	}
}

// echoExecutor invokes every call and returns "ok:<raw arguments>", so each
// replayed tool result is attributable to its call.
type echoExecutor struct{}

func (echoExecutor) Classify(toolexec.ClassifyInput) toolexec.Concurrency {
	return toolexec.ConcurrencyParallelRead
}

func (echoExecutor) Prepare(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	return toolexec.Preparation{Invocation: &session.ToolInvocation{
		Name:      in.Call.Name(),
		Arguments: value.Map{"raw": value.String(string(in.Call.Arguments().Copy()))},
	}}, nil
}

func (echoExecutor) Execute(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	encoded, err := in.Invocation.MutableClone().Arguments["raw"].MarshalJSON()
	if err != nil {
		return toolexec.Outcome{}, err
	}
	var raw string
	if err := json.Unmarshal(encoded, &raw); err != nil {
		return toolexec.Outcome{}, err
	}
	out := "ok:" + raw
	return toolexec.Outcome{Returned: &session.ToolReturned{
		Status: session.ToolReturnSuccess,
		Output: session.ToolOutput{
			Capture: session.ToolCaptureComplete,
			Parts:   []session.ToolOutputPart{{Content: &session.ContentPart{Text: &out}}},
		},
	}}, nil
}

// wireCall is one upstream call ID and its raw arguments.
type wireCall struct{ id, args string }

// anthropicCallTurn streams lead frames (blocks 0..leadBlocks-1), then one
// tool_use block per call, ending with stop_reason tool_use.
func anthropicCallTurn(msgID string, lead []string, leadBlocks int, calls ...wireCall) []string {
	frames := append([]string{msgStart(msgID, `{"input_tokens":10}`)}, lead...)
	for i, c := range calls {
		idx := leadBlocks + i
		frames = append(frames,
			blockStart(idx, `{"type":"tool_use","id":"`+c.id+`","name":"`+lookupToolName+`","input":{}}`),
			blockDelta(idx, `{"type":"input_json_delta","partial_json":`+jsonString(c.args)+`}`),
			blockStop(idx),
		)
	}
	return append(frames, msgDelta(`"tool_use"`, `{"output_tokens":7}`), msgStopFrame)
}

// thinkingLead is a signed thinking block, a redacted_thinking block, and text.
func thinkingLead(withRedacted bool) (frames []string, blocks int) {
	frames = []string{
		blockStart(0, `{"type":"thinking","thinking":"","signature":""}`),
		blockDelta(0, `{"type":"thinking_delta","thinking":`+jsonString(thinkingText)+`}`),
		blockDelta(0, `{"type":"signature_delta","signature":"`+sigSummarized+`"}`),
		blockStop(0),
	}
	if !withRedacted {
		return frames, 1
	}
	frames = append(frames,
		blockStart(1, `{"type":"redacted_thinking","data":"`+redactedData+`"}`),
		blockStop(1),
		textBlock(2, "Calling tools."),
	)
	return frames, 3
}

// openaiCallTurn is a completed OpenAI Responses turn with one function_call
// output item per call.
func openaiCallTurn(t *testing.T, respID string, calls ...wireCall) []string {
	t.Helper()
	output := make([]map[string]any, 0, len(calls))
	for i, c := range calls {
		output = append(output, map[string]any{
			"id": fmt.Sprintf("fc_%d", i), "type": "function_call", "status": "completed",
			"call_id": c.id, "name": lookupToolName, "arguments": c.args,
		})
	}
	completed, err := json.Marshal(map[string]any{
		"type": "response.completed", "sequence_number": 1,
		"response": map[string]any{
			"id": respID, "status": "completed", "output": output,
			"usage": map[string]any{"input_tokens": 5, "output_tokens": 3, "total_tokens": 8},
		},
	})
	if err != nil {
		t.Fatalf("marshal response.completed: %v", err)
	}
	return []string{
		`event: response.created` + "\n" + `data: {"type":"response.created","sequence_number":0,"response":{"id":"` + respID + `","status":"in_progress"}}` + "\n\n",
		"event: response.completed\ndata: " + string(completed) + "\n\n",
	}
}

// anthropicTranscript decodes an Anthropic Messages wire body into its raw
// messages and a flat, role-prefixed shape of every content block.
func anthropicTranscript(t *testing.T, raw []byte) (messages []json.RawMessage, shape []string) {
	t.Helper()
	var body struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode Anthropic body: %v; raw=%s", err, raw)
	}
	for _, m := range body.Messages {
		var msg struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				ID        string          `json:"id"`
				Input     json.RawMessage `json:"input"`
				ToolUseID string          `json:"tool_use_id"`
				Signature string          `json:"signature"`
				Data      string          `json:"data"`
				Content   []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"content"`
		}
		if err := json.Unmarshal(m, &msg); err != nil {
			t.Fatalf("decode Anthropic message: %v; raw=%s", err, m)
		}
		for _, b := range msg.Content {
			var s string
			switch b.Type {
			case "text":
				s = "text:" + b.Text
			case "thinking":
				s = "thinking:" + b.Signature
			case "redacted_thinking":
				s = "redacted:" + b.Data
			case "tool_use":
				s = "tool_use:" + b.ID + ":" + string(b.Input)
				if !anthropicToolIDPattern.MatchString(b.ID) {
					t.Errorf("tool_use id %q does not match %s", b.ID, anthropicToolIDPattern)
				}
			case "tool_result":
				var text strings.Builder
				for _, c := range b.Content {
					text.WriteString(c.Text)
				}
				s = "tool_result:" + b.ToolUseID + ":" + text.String()
				if !anthropicToolIDPattern.MatchString(b.ToolUseID) {
					t.Errorf("tool_result tool_use_id %q does not match %s", b.ToolUseID, anthropicToolIDPattern)
				}
			default:
				s = b.Type
			}
			shape = append(shape, msg.Role+"|"+s)
		}
	}
	return body.Messages, shape
}

// openaiShape decodes an OpenAI Responses wire body's input into one string
// per item.
func openaiShape(t *testing.T, raw []byte) []string {
	t.Helper()
	var body struct {
		Input []struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			CallID    string          `json:"call_id"`
			Arguments string          `json:"arguments"`
			Output    string          `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode OpenAI body: %v; raw=%s", err, raw)
	}
	var shape []string
	for _, it := range body.Input {
		switch {
		case it.Type == "function_call":
			shape = append(shape, "function_call:"+it.CallID+":"+it.Arguments)
		case it.Type == "function_call_output":
			shape = append(shape, "function_call_output:"+it.CallID+":"+it.Output)
		case it.Role != "":
			var text string
			if err := json.Unmarshal(it.Content, &text); err != nil {
				t.Fatalf("OpenAI %s message content is not a string: %s", it.Role, it.Content)
			}
			shape = append(shape, it.Role+":"+text)
		default:
			shape = append(shape, it.Type)
		}
	}
	return shape
}

func wantShape(t *testing.T, label string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s wire shape:\n got  %q\n want %q", label, got, want)
	}
}

// assertOnlyPrivateFrom fails t if any envelope in req's conversation was
// stamped by an adapter other than adapter.
func assertOnlyPrivateFrom(t *testing.T, label string, req modelrequest.Request, adapter string) {
	t.Helper()
	conv := req.Conversation()
	for i := range conv.Len() {
		a, ok := conv.At(i).Assistant()
		if !ok {
			continue
		}
		items := a.Items()
		for j := range items.Len() {
			if p, ok := items.At(j).Private(); ok && p.Adapter() != adapter {
				t.Errorf("%s conversation[%d] item %d carries %s/%s envelope, want only %s", label, i, j, p.Adapter(), p.Kind(), adapter)
			}
		}
	}
}

// wantSelectors asserts p's recipe exactly.
func wantSelectors(t *testing.T, label string, p modelrequestformat.ParametersV1, omit bool, want ...modelrequestformat.PrivateReplaySelector) {
	t.Helper()
	if !slices.Equal(p.PrivateReplay, want) || p.OmitUnmatchedPrivate != omit {
		t.Errorf("%s parameters = %+v, want replay %+v omit=%t", label, p, want, omit)
	}
}

func selector(src session.ModelBinding, adapter, kind string, version int64) modelrequestformat.PrivateReplaySelector {
	return modelrequestformat.PrivateReplaySelector{
		SourceRoute: src.Route, SourceAPIFlavor: src.APIFlavor, SourceModel: src.Model,
		Adapter: adapter, Kind: kind, Version: version,
	}
}

func rawWrapped(args string) string {
	raw, _ := json.Marshal(map[string]string{"_raw": args})
	return string(raw)
}

func TestCrossProviderOpenAIToAnthropicMidRun(t *testing.T) {
	ctx := context.Background()
	oaiBinding := openaiTestBinding("route-openai")
	anthBinding := plainAnthropicBinding("route-anthropic")
	oaiCalls := []wireCall{
		{"call_oai_obj", objectArgs},
		{"call_oai_arr", `[1,2]`},
		{"call_oai_str", `"hi"`},
		{"call_oai_bad", `{truncated`},
	}
	anthCall := wireCall{"toolu_anth_2", `{"topic":"two"}`}
	oURL, oClient, oWire := sequenceServer(t, openaiCallTurn(t, "resp_1", oaiCalls...))
	aURL, aClient, aWire := sequenceServer(t,
		anthropicCallTurn("msg_2", nil, 0, anthCall),
		finalTextTurn("msg_3", "done", 50),
	)
	env := newCompositionEnv(ctx, t)
	obs := runtimetest.NewObservingInvoker(routingInvoker{
		anthropic: anthropicInvoker(t, aURL, aClient),
		openai:    openaiInvoker(t, oURL, oClient),
	})
	rt, sid := env.newRuntime(ctx, t, obs, echoExecutor{}, oaiBinding, lookupTools(), switchBindingPerTurn(oaiBinding, anthBinding))

	res, err := tryRun(ctx, rt, userRun("go", 3))
	if err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 3 || res.ToolCalls != 5 {
		t.Fatalf("run = %+v, %v; want completed in 3 turns with 5 tool calls", res, err)
	}
	if _, oRaws, _ := oWire.snapshot(); len(oRaws) != 1 {
		t.Fatalf("OpenAI wire requests = %d, want 1", len(oRaws))
	}
	_, aRaws, _ := aWire.snapshot()
	if len(aRaws) != 2 {
		t.Fatalf("Anthropic wire requests = %d, want 2", len(aRaws))
	}
	reqs := obs.Requests()
	for i := 1; i < len(reqs); i++ {
		assertOnlyPrivateFrom(t, fmt.Sprintf("anthropic request %d", i), reqs[i], Adapter)
	}
	for i, raw := range aRaws {
		if strings.Contains(string(raw), "call_oai_") {
			t.Errorf("Anthropic request %d leaked an OpenAI call_id", i)
		}
	}

	// Turn 1's OpenAI calls sit at conversation index 1: synthesized IDs, the
	// object argument byte-exact, and non-object arguments wrapped as _raw.
	turn1 := []string{
		"user|text:go",
		"assistant|tool_use:toolu_mctl_1_0:" + objectArgs,
		"assistant|tool_use:toolu_mctl_1_1:" + rawWrapped(`[1,2]`),
		"assistant|tool_use:toolu_mctl_1_2:" + rawWrapped(`"hi"`),
		"assistant|tool_use:toolu_mctl_1_3:" + rawWrapped(`{truncated`),
		"user|tool_result:toolu_mctl_1_0:ok:" + objectArgs,
		"user|tool_result:toolu_mctl_1_1:ok:[1,2]",
		"user|tool_result:toolu_mctl_1_2:ok:\"hi\"",
		"user|tool_result:toolu_mctl_1_3:ok:{truncated",
	}
	msgs2, shape2 := anthropicTranscript(t, aRaws[0])
	wantShape(t, "anthropic turn 2", shape2, turn1)

	// Turn 3 reuses the same synthesized IDs and replays Anthropic's own wire ID.
	msgs3, shape3 := anthropicTranscript(t, aRaws[1])
	wantShape(t, "anthropic turn 3", shape3, append(slices.Clone(turn1),
		"assistant|tool_use:toolu_anth_2:"+anthCall.args,
		"user|tool_result:toolu_anth_2:ok:"+anthCall.args,
	))
	if len(msgs3) < len(msgs2) {
		t.Fatalf("turn 3 messages = %d, want at least %d", len(msgs3), len(msgs2))
	}
	for i := range msgs2 {
		if string(msgs3[i]) != string(msgs2[i]) {
			t.Errorf("turn 3 message %d is not byte-stable across turns:\n turn 2 %s\n turn 3 %s", i, msgs2[i], msgs3[i])
		}
	}

	params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt), env.pol.Limits)
	if len(params) != 3 {
		t.Fatalf("recorded recipes = %d, want 3", len(params))
	}
	wantSelectors(t, "openai turn 1", params[0], false)
	wantSelectors(t, "anthropic turn 2", params[1], true)
	wantSelectors(t, "anthropic turn 3", params[2], true, selector(anthBinding, Adapter, PrivateKindToolUse, PrivateVersion))

	assertColdReconstruct(ctx, t, env, sid, obs.RequestIDs(), obs.Requests())
}

func TestCrossProviderAnthropicToOpenAIColdReopen(t *testing.T) {
	ctx := context.Background()
	anthBinding := thinkingBinding(t, "route-anthropic", testModel)
	oaiBinding := openaiTestBinding("route-openai")
	calls := []wireCall{{"toolu_a1", `{"topic":"one"}`}, {"toolu_a2", `{"topic":"two"}`}}
	lead, leadBlocks := thinkingLead(true)
	aURL, aClient, _ := sequenceServer(t,
		anthropicCallTurn("msg_1", lead, leadBlocks, calls...),
		finalTextTurn("msg_2", "Claude done.", 60),
	)
	oURL, oClient, oWire := sequenceServer(t, openaiTextTurn("resp_3", "GPT done."))
	env := newCompositionEnv(ctx, t)
	obsA := runtimetest.NewObservingInvoker(anthropicInvoker(t, aURL, aClient))
	rt, sid := env.newRuntime(ctx, t, obsA, echoExecutor{}, anthBinding, lookupTools())
	if res, err := tryRun(ctx, rt, userRun("go", 2)); err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 2 {
		t.Fatalf("anthropic run = %+v, %v; want completed in 2 turns", res, err)
	}

	obsO := runtimetest.NewObservingInvoker(openaiInvoker(t, oURL, oClient))
	rt2 := env.reopen(ctx, t, sid, obsO)
	if _, err := rt2.Commit(ctx, func(a *sessionruntime.Authoring) error { return a.ReplaceModelBinding(oaiBinding) }); err != nil {
		t.Fatalf("switch Commit: %v", err)
	}
	mustCompleteRun(ctx, t, rt2, "next")

	_, oRaws, _ := oWire.snapshot()
	if len(oRaws) != 1 {
		t.Fatalf("OpenAI wire requests = %d, want 1", len(oRaws))
	}
	for _, leak := range []string{sigSummarized, redactedData, thinkingText, "toolu_", "reasoning", "signature"} {
		if strings.Contains(string(oRaws[0]), leak) {
			t.Errorf("OpenAI request leaked Anthropic private data %q", leak)
		}
	}
	wantShape(t, "openai turn", openaiShape(t, oRaws[0]), []string{
		"user:go",
		"assistant:Calling tools.",
		"function_call:call_mctl_1_0:" + calls[0].args,
		"function_call:call_mctl_1_1:" + calls[1].args,
		"function_call_output:call_mctl_1_0:ok:" + calls[0].args,
		"function_call_output:call_mctl_1_1:ok:" + calls[1].args,
		"assistant:Claude done.",
		"user:next",
	})
	assertOnlyPrivateFrom(t, "openai request", obsO.Requests()[0], openaiadapter.Adapter)

	params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt2), env.pol.Limits)
	if len(params) != 3 {
		t.Fatalf("recorded recipes = %d, want 3", len(params))
	}
	wantSelectors(t, "anthropic turn 1", params[0], false)
	wantSelectors(t, "anthropic turn 2", params[1], false,
		selector(anthBinding, Adapter, PrivateKindThinking, PrivateVersion),
		selector(anthBinding, Adapter, PrivateKindRedactedThinking, PrivateVersion),
		selector(anthBinding, Adapter, PrivateKindToolUse, PrivateVersion),
	)
	wantSelectors(t, "openai turn", params[2], true)

	ids := append(obsA.RequestIDs(), obsO.RequestIDs()...)
	live := append(obsA.Requests(), obsO.Requests()...)
	assertColdReconstruct(ctx, t, env, sid, ids, live)
}

func TestCrossProviderRoundTripAnthropicOpenAIAnthropic(t *testing.T) {
	ctx := context.Background()
	anthBinding := thinkingBinding(t, "route-r1", "claude-model-m1")
	oaiBinding := openaiTestBinding("route-r2")
	orig := wireCall{"toolu_orig_1", `{"topic":"one"}`}
	oaiCall := wireCall{"call_oai_2", `{"topic":"two"}`}
	lead, leadBlocks := thinkingLead(false)
	aURL, aClient, aWire := sequenceServer(t,
		anthropicCallTurn("msg_1", lead, leadBlocks, orig),
		finalTextTurn("msg_3", "done", 70),
	)
	oURL, oClient, oWire := sequenceServer(t, openaiCallTurn(t, "resp_2", oaiCall))
	env := newCompositionEnv(ctx, t)
	obs := runtimetest.NewObservingInvoker(routingInvoker{
		anthropic: anthropicInvoker(t, aURL, aClient),
		openai:    openaiInvoker(t, oURL, oClient),
	})
	rt, sid := env.newRuntime(ctx, t, obs, echoExecutor{}, anthBinding, lookupTools(), switchBindingPerTurn(anthBinding, oaiBinding, anthBinding))

	if res, err := tryRun(ctx, rt, userRun("go", 3)); err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 3 {
		t.Fatalf("run = %+v, %v; want completed in 3 turns", res, err)
	}

	_, oRaws, _ := oWire.snapshot()
	if len(oRaws) != 1 {
		t.Fatalf("OpenAI wire requests = %d, want 1", len(oRaws))
	}
	for _, leak := range []string{sigSummarized, thinkingText, orig.id, "reasoning"} {
		if strings.Contains(string(oRaws[0]), leak) {
			t.Errorf("OpenAI request leaked Anthropic private data %q", leak)
		}
	}
	wantShape(t, "openai turn 2", openaiShape(t, oRaws[0]), []string{
		"user:go",
		"function_call:call_mctl_1_0:" + orig.args,
		"function_call_output:call_mctl_1_0:ok:" + orig.args,
	})

	_, aRaws, _ := aWire.snapshot()
	if len(aRaws) != 2 {
		t.Fatalf("Anthropic wire requests = %d, want 2", len(aRaws))
	}
	if strings.Contains(string(aRaws[1]), oaiCall.id) {
		t.Errorf("Anthropic turn 3 leaked OpenAI call_id %q", oaiCall.id)
	}
	// Turn 1's signature and wire ID replay byte-exact; the OpenAI call at
	// conversation index 3 gets a synthesized Anthropic ID.
	_, shape3 := anthropicTranscript(t, aRaws[1])
	wantShape(t, "anthropic turn 3", shape3, []string{
		"user|text:go",
		"assistant|thinking:" + sigSummarized,
		"assistant|tool_use:" + orig.id + ":" + orig.args,
		"user|tool_result:" + orig.id + ":ok:" + orig.args,
		"assistant|tool_use:toolu_mctl_3_0:" + oaiCall.args,
		"user|tool_result:toolu_mctl_3_0:ok:" + oaiCall.args,
	})
	reqs := obs.Requests()
	assertOnlyPrivateFrom(t, "openai request", reqs[1], openaiadapter.Adapter)
	assertOnlyPrivateFrom(t, "anthropic return request", reqs[2], Adapter)

	params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt), env.pol.Limits)
	if len(params) != 3 {
		t.Fatalf("recorded recipes = %d, want 3", len(params))
	}
	wantSelectors(t, "anthropic turn 1", params[0], false)
	wantSelectors(t, "openai turn 2", params[1], true)
	wantSelectors(t, "anthropic turn 3", params[2], true,
		selector(anthBinding, Adapter, PrivateKindThinking, PrivateVersion),
		selector(anthBinding, Adapter, PrivateKindToolUse, PrivateVersion),
	)

	assertColdReconstruct(ctx, t, env, sid, obs.RequestIDs(), obs.Requests())
}

func TestCrossTurnReusedWireCallIDSynthesizesDistinctID(t *testing.T) {
	first, second := `{"topic":"one"}`, `{"topic":"two"}`

	t.Run("anthropic", func(t *testing.T) {
		ctx := context.Background()
		binding := plainAnthropicBinding("route-anthropic")
		url, client, wire := sequenceServer(t,
			anthropicCallTurn("msg_1", nil, 0, wireCall{"toolu_reused", first}),
			anthropicCallTurn("msg_2", nil, 0, wireCall{"toolu_reused", second}),
			finalTextTurn("msg_3", "done", 30),
		)
		env := newCompositionEnv(ctx, t)
		obs := runtimetest.NewObservingInvoker(anthropicInvoker(t, url, client))
		rt, sid := env.newRuntime(ctx, t, obs, echoExecutor{}, binding, lookupTools())
		if res, err := tryRun(ctx, rt, userRun("go", 3)); err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 3 {
			t.Fatalf("run = %+v, %v; want completed in 3 turns", res, err)
		}

		_, raws, _ := wire.snapshot()
		if len(raws) != 3 {
			t.Fatalf("wire requests = %d, want 3", len(raws))
		}
		_, shape := anthropicTranscript(t, raws[2])
		wantShape(t, "turn 3", shape, []string{
			"user|text:go",
			"assistant|tool_use:toolu_reused:" + first,
			"user|tool_result:toolu_reused:ok:" + first,
			"assistant|tool_use:toolu_mctl_3_0:" + second,
			"user|tool_result:toolu_mctl_3_0:ok:" + second,
		})

		params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt), env.pol.Limits)
		if len(params) != 3 {
			t.Fatalf("recorded recipes = %d, want 3", len(params))
		}
		toolUse := selector(binding, Adapter, PrivateKindToolUse, PrivateVersion)
		wantSelectors(t, "turn 2", params[1], false, toolUse)
		wantSelectors(t, "turn 3", params[2], false, toolUse)
		assertColdReconstruct(ctx, t, env, sid, obs.RequestIDs(), obs.Requests())
	})

	t.Run("openai", func(t *testing.T) {
		ctx := context.Background()
		binding := openaiTestBinding("route-openai")
		url, client, wire := sequenceServer(t,
			openaiCallTurn(t, "resp_1", wireCall{"call_reused", first}),
			openaiCallTurn(t, "resp_2", wireCall{"call_reused", second}),
			openaiTextTurn("resp_3", "done"),
		)
		env := newCompositionEnv(ctx, t)
		obs := runtimetest.NewObservingInvoker(openaiInvoker(t, url, client))
		rt, sid := env.newRuntime(ctx, t, obs, echoExecutor{}, binding, lookupTools())
		if res, err := tryRun(ctx, rt, userRun("go", 3)); err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 3 {
			t.Fatalf("run = %+v, %v; want completed in 3 turns", res, err)
		}

		_, raws, _ := wire.snapshot()
		if len(raws) != 3 {
			t.Fatalf("wire requests = %d, want 3", len(raws))
		}
		wantShape(t, "turn 3", openaiShape(t, raws[2]), []string{
			"user:go",
			"function_call:call_reused:" + first,
			"function_call_output:call_reused:ok:" + first,
			"function_call:call_mctl_3_0:" + second,
			"function_call_output:call_mctl_3_0:ok:" + second,
		})

		params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt), env.pol.Limits)
		if len(params) != 3 {
			t.Fatalf("recorded recipes = %d, want 3", len(params))
		}
		call := selector(binding, openaiadapter.Adapter, openaiadapter.PrivateKindFunctionCall, openaiadapter.PrivateVersion)
		wantSelectors(t, "turn 2", params[1], false, call)
		wantSelectors(t, "turn 3", params[2], false, call)
		assertColdReconstruct(ctx, t, env, sid, obs.RequestIDs(), obs.Requests())
	})
}
