package anthropic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v4/option"

	openaiadapter "github.com/stacklok/mecatl/kernel/adapter/provider/openai"
	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/internal/runtimetest"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/modelresilience"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
	"github.com/stacklok/mecatl/kernel/value"
)

// --- shared helpers ---

// scriptedInvoker returns one canned Outcome per call while keeping the real
// adapter's ModelPolicy (promoted from the embedded *Invoker).
type scriptedInvoker struct {
	*Invoker
	out   modelexec.Outcome
	calls atomic.Int32
}

func (s *scriptedInvoker) Invoke(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
	s.calls.Add(1)
	return s.out, nil
}

// routingInvoker dispatches Invoke and ModelPolicy by APIFlavor across both
// provisional adapters, as a multi-provider host would.
type routingInvoker struct {
	anthropic *Invoker
	openai    *openaiadapter.Invoker
}

var _ modelexec.ModelPolicy = routingInvoker{}

func (r routingInvoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	switch req.APIFlavor() {
	case APIFlavor:
		return r.anthropic.Invoke(ctx, req, emit)
	case openaiadapter.APIFlavor:
		return r.openai.Invoke(ctx, req, emit)
	}
	return modelexec.Outcome{}, fmt.Errorf("routingInvoker: unknown API flavor %q", req.APIFlavor())
}

func (r routingInvoker) NormalizeBinding(b session.ModelBinding) (session.ModelBinding, error) {
	switch b.APIFlavor {
	case APIFlavor:
		return r.anthropic.NormalizeBinding(b)
	case openaiadapter.APIFlavor:
		return r.openai.NormalizeBinding(b)
	}
	return session.ModelBinding{}, fmt.Errorf("routingInvoker: unknown API flavor %q", b.APIFlavor)
}

func (r routingInvoker) ReplayParameters(target session.ModelBindingView, observed []modelrequestformat.PrivateReplaySelector) (modelrequestformat.ParametersV1, error) {
	switch target.APIFlavor() {
	case APIFlavor:
		return r.anthropic.ReplayParameters(target, observed)
	case openaiadapter.APIFlavor:
		return r.openai.ReplayParameters(target, observed)
	}
	return modelrequestformat.ParametersV1{}, fmt.Errorf("routingInvoker: unknown API flavor %q", target.APIFlavor())
}

// thinkingTextTurn is a finished turn carrying a signed thinking block, a
// redacted_thinking block, and visible text.
func thinkingTextTurn(id, text string) []string {
	return []string{
		msgStart(id, `{"input_tokens":10}`),
		blockStart(0, `{"type":"thinking","thinking":"","signature":""}`),
		blockDelta(0, `{"type":"thinking_delta","thinking":`+jsonString(thinkingText)+`}`),
		blockDelta(0, `{"type":"signature_delta","signature":"`+sigSummarized+`"}`),
		blockStop(0),
		blockStart(1, `{"type":"redacted_thinking","data":"`+redactedData+`"}`),
		blockStop(1),
		textBlock(2, text),
		endTurn(),
	}
}

// openaiTextTurn is a finished OpenAI Responses text turn.
func openaiTextTurn(id, text string) []string {
	return []string{
		`event: response.created` + "\n" + `data: {"type":"response.created","sequence_number":0,"response":{"id":"` + id + `","status":"in_progress"}}` + "\n\n",
		`event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","sequence_number":1,"output_index":0,"content_index":0,"delta":` + jsonString(text) + `}` + "\n\n",
		`event: response.completed` + "\n" + `data: {"type":"response.completed","sequence_number":2,"response":{"id":"` + id + `","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":` + jsonString(text) + `}]}],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}}` + "\n\n",
	}
}

// sequenceServer answers request i with turns[i] and any extra request with 500.
func sequenceServer(t *testing.T, turns ...[]string) (srvURL string, client *http.Client, wire *wireLog) {
	t.Helper()
	var n atomic.Int32
	wire = &wireLog{}
	srv := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		wire.record(r)
		i := int(n.Add(1)) - 1
		if i >= len(turns) {
			http.Error(w, "unexpected extra turn", http.StatusInternalServerError)
			return
		}
		writeSSE(w, turns[i]...)
	})
	return srv.URL, srv.Client(), wire
}

func anthropicInvoker(t *testing.T, srvURL string, client *http.Client) *Invoker {
	t.Helper()
	return mustNew(t, WithAPIKey(testAPIKey), WithBaseURL(srvURL), WithHTTPClient(client))
}

func openaiInvoker(t *testing.T, srvURL string, client *http.Client) *openaiadapter.Invoker {
	t.Helper()
	inv, err := openaiadapter.New(
		openaiadapter.WithAPIKey("sk-openai-test"),
		openaiadapter.WithBaseURL(srvURL+"/v1"),
		openaiadapter.WithHTTPClient(client),
		openaiadapter.WithRequestOption(option.WithUnsafeAllowHTTP()),
	)
	if err != nil {
		t.Fatalf("openai New: %v", err)
	}
	return inv
}

// tryRun starts and awaits a run, returning StartRun and Wait errors alike.
func tryRun(ctx context.Context, rt *sessionruntime.SessionRuntime, in sessionruntime.RunInput) (sessionruntime.RunResult, error) {
	run, err := rt.StartRun(in)
	if err != nil {
		return sessionruntime.RunResult{}, err
	}
	return run.Wait(ctx)
}

func mustCompleteRun(ctx context.Context, t *testing.T, rt *sessionruntime.SessionRuntime, text string) sessionruntime.RunResult {
	t.Helper()
	res, err := tryRun(ctx, rt, userRun(text, 1))
	if err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run %q = %+v, %v; want completed", text, res, err)
	}
	return res
}

// reopen shuts env's Manager down and loads sid over the same store in a fresh
// one, as after a process restart.
func (env *compositionEnv) reopen(ctx context.Context, t *testing.T, sid sessionid.SessionID, inv modelexec.Invoker, cfgOpts ...func(*sessionruntime.Config)) *sessionruntime.SessionRuntime {
	t.Helper()
	if err := env.mgr.Shutdown(ctx); err != nil {
		t.Fatalf("mgr.Shutdown: %v", err)
	}
	env.mgr = runtimetest.NewManager(t, env.rec, nil)
	t.Cleanup(func() { _ = env.mgr.Shutdown(context.Background()) })
	group, err := env.mgr.Load(ctx, env.gid)
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}
	env.group = group
	env.instance++
	cfg := sessionruntime.Config{
		Session: session.Config{Policy: env.pol.Session, InstanceID: env.instance},
		History: env.pol.History,
		Invoker: inv,
	}
	for _, o := range cfgOpts {
		o(&cfg)
	}
	return runtimetest.LoadRuntime(t, ctx, group, sid, cfg)
}

// assertColdReconstruct reopens sid with no adapter or policy and checks that
// each committed ModelRequest reconstructs to the live request's CID.
func assertColdReconstruct(ctx context.Context, t *testing.T, env *compositionEnv, sid sessionid.SessionID, ids []session.ModelRequestID, live []modelrequest.Request) {
	t.Helper()
	if len(ids) != len(live) || len(ids) == 0 {
		t.Fatalf("cold reconstruct: %d ids, %d live requests", len(ids), len(live))
	}
	cold := &runtimetest.FailInvoker{}
	rt := env.reopen(ctx, t, sid, cold)
	snap, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("cold Snapshot: %v", err)
	}
	for i, id := range ids {
		rebuilt, err := modelrequest.Reconstruct(snap, id, env.pol.Limits)
		if err != nil {
			t.Fatalf("cold Reconstruct(%d): %v", i, err)
		}
		if rebuilt.CID() != live[i].CID() {
			t.Errorf("cold request %d CID = %s, want %s", i, rebuilt.CID(), live[i].CID())
		}
	}
	if cold.Calls() != 0 {
		t.Errorf("cold invoker calls = %d, want 0", cold.Calls())
	}
}

// wantReplay asserts p selects exactly this adapter's envelopes of the given
// kinds produced under src, with OmitUnmatchedPrivate == omit.
func wantReplay(t *testing.T, label string, p modelrequestformat.ParametersV1, src session.ModelBinding, kinds []string, omit bool) {
	t.Helper()
	var want []modelrequestformat.PrivateReplaySelector
	for _, kind := range kinds {
		want = append(want, modelrequestformat.PrivateReplaySelector{
			SourceRoute: src.Route, SourceAPIFlavor: src.APIFlavor, SourceModel: src.Model,
			Adapter: Adapter, Kind: kind, Version: PrivateVersion,
		})
	}
	if !slices.Equal(p.PrivateReplay, want) || p.OmitUnmatchedPrivate != omit {
		t.Errorf("%s parameters = %+v, want replay %v omit=%t", label, p, kinds, omit)
	}
}

var allThinkingKinds = []string{PrivateKindThinking, PrivateKindRedactedThinking}

// --- Adapter-owned private replay ---

func TestCompositionAutoDiscoveredReplayThroughResilientWrapper(t *testing.T) {
	ctx := context.Background()
	url, client, wire := sequenceServer(t, append(turn1Head(), turn1Tail()...), finalTextTurn("msg_turn_2", "done", 20))
	env := newCompositionEnv(ctx, t)
	obs := runtimetest.NewObservingInvoker(anthropicInvoker(t, url, client))
	resilient, err := modelresilience.Wrap(obs, modelresilience.Config{
		Clock: runtimetest.WallClock{}, MaxAttempts: 2, RecoveryBudget: 30 * time.Second,
		BaseBackoff: 10 * time.Millisecond, MaxBackoff: time.Second, Rand: func() float64 { return 0 },
	})
	if err != nil {
		t.Fatalf("modelresilience.Wrap: %v", err)
	}
	binding := thinkingBinding(t, "loopback-anthropic", testModel)
	rt, sid := env.newRuntime(ctx, t, resilient, &codewordExecutor{nonce: "N"}, binding, lookupTools())

	res, err := tryRun(ctx, rt, userRun("Look up topic kernel-smoke.", 4))
	if err != nil || res.EndReason != session.RunEndedCompleted || res.Turns != 2 {
		t.Fatalf("run = %+v, %v; want completed in 2 turns", res, err)
	}

	bodies, raws, _ := wire.snapshot()
	if len(bodies) != 2 {
		t.Fatalf("wire requests = %d, want 2", len(bodies))
	}
	for _, opaque := range []string{sigSummarized, sigOmitted, redactedData} {
		if !bytes.Contains(raws[1], []byte(`"`+opaque+`"`)) {
			t.Errorf("turn 2 lacks replayed %q", opaque)
		}
	}
	params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt), env.pol.Limits)
	if len(params) != 2 {
		t.Fatalf("recorded recipes = %d, want 2", len(params))
	}
	wantReplay(t, "turn 1", params[0], binding, nil, false)
	// Turn 1's tool_use envelope (its wire ID) replays alongside the thinking
	// blocks.
	wantReplay(t, "turn 2", params[1], binding, append(slices.Clone(allThinkingKinds), PrivateKindToolUse), false)
	if !bytes.Contains(raws[1], []byte(`"id":"`+lookupCallID+`"`)) || !bytes.Contains(raws[1], []byte(`"tool_use_id":"`+lookupCallID+`"`)) {
		t.Errorf("turn 2 lacks replayed tool_use ID %q", lookupCallID)
	}

	assertColdReconstruct(ctx, t, env, sid, obs.RequestIDs(), obs.Requests())
}

func TestCompositionSameAdapterSwitchOmitsIncompatiblePrivate(t *testing.T) {
	const route, model = "route-a", "claude-model-a"
	for _, tc := range []struct {
		name   string
		next   session.ModelBinding
		replay bool
	}{
		{name: "same_target", next: thinkingBinding(t, route, model), replay: true},
		{name: "model_switch", next: thinkingBinding(t, route, "claude-model-b")},
		{name: "route_switch", next: thinkingBinding(t, "route-b", model)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			url, client, wire := sequenceServer(t, thinkingTextTurn("msg_1", "first answer"), finalTextTurn("msg_2", "second answer", 30))
			env := newCompositionEnv(ctx, t)
			obs := runtimetest.NewObservingInvoker(anthropicInvoker(t, url, client))
			first := thinkingBinding(t, route, model)
			rt, sid := env.newRuntime(ctx, t, obs, nil, first, nil)

			mustCompleteRun(ctx, t, rt, "one")
			if _, err := rt.Commit(ctx, func(a *sessionruntime.Authoring) error { return a.ReplaceModelBinding(tc.next) }); err != nil {
				t.Fatalf("switch Commit: %v", err)
			}
			mustCompleteRun(ctx, t, rt, "two")

			_, raws, _ := wire.snapshot()
			if len(raws) != 2 {
				t.Fatalf("wire requests = %d, want 2", len(raws))
			}
			for _, opaque := range []string{sigSummarized, redactedData} {
				if got := bytes.Contains(raws[1], []byte(`"`+opaque+`"`)); got != tc.replay {
					t.Errorf("turn 2 carries %q = %t, want %t", opaque, got, tc.replay)
				}
			}
			if !bytes.Contains(raws[1], []byte("first answer")) {
				t.Error("turn 2 lost the visible assistant text")
			}
			params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt), env.pol.Limits)
			if len(params) != 2 {
				t.Fatalf("recorded recipes = %d, want 2", len(params))
			}
			if tc.replay {
				wantReplay(t, "turn 2", params[1], first, allThinkingKinds, false)
			} else {
				wantReplay(t, "turn 2", params[1], first, nil, true)
			}
			assertColdReconstruct(ctx, t, env, sid, obs.RequestIDs(), obs.Requests())
		})
	}
}

func TestCompositionUnsupportedSameAdapterEnvelopeFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    string
		version int64
	}{
		{name: "unknown_kind", kind: "future_kind", version: PrivateVersion},
		{name: "unsupported_version", kind: PrivateKindThinking, version: PrivateVersion + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := newCompositionEnv(ctx, t)
			inv := &scriptedInvoker{Invoker: mustNew(t), out: modelexec.Outcome{
				Response: &session.ModelResponse{
					Terminal: session.ResponseTerminalNormal,
					Items:    []session.ResponseItem{reasoningWith(Adapter, tc.kind, tc.version, []byte("opaque")), output("done")},
				},
			}}
			rt, _ := env.newRuntime(ctx, t, inv, nil, thinkingBinding(t, "route-a", testModel), nil)
			mustCompleteRun(ctx, t, rt, "one")

			before := env.rec.AttemptCount()
			res, err := tryRun(ctx, rt, userRun("two", 1))
			if err == nil || res.Stage != sessionruntime.RunStageRequestCommit {
				t.Fatalf("second run = %+v, %v; want RequestCommit-stage error", res, err)
			}
			// The adapter's policy refused, not the generic fail-closed default
			// for a missing policy.
			if msg := err.Error(); !strings.Contains(msg, "anthropic-messages private replay envelope") || !strings.Contains(msg, "is unsupported") || errors.Is(err, modelrequest.ErrIncompatiblePrivateReplay) {
				t.Fatalf("second run error = %q, want the adapter's unsupported-envelope refusal", msg)
			}
			requests, failures := runtimetest.RequestAndFailureCounts(runtimetest.MustSnapshot(t, rt))
			if requests != 1 || failures != 0 || inv.calls.Load() != 1 || env.rec.AttemptCount() != before {
				t.Errorf("requests=%d failures=%d invokes=%d appends=%d; want 1/0/1/0", requests, failures, inv.calls.Load(), env.rec.AttemptCount()-before)
			}
		})
	}
}

func TestCompositionCrossProviderSwitchOmitsPrivate(t *testing.T) {
	anthropicBinding := thinkingBinding(t, "route-anthropic", testModel)
	openaiBinding := session.ModelBinding{
		Route: "route-openai", APIFlavor: openaiadapter.APIFlavor, Model: "gpt-test",
		Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))},
	}
	assertNoAnthropicBytes := func(t *testing.T, raw []byte) {
		t.Helper()
		for _, leak := range []string{sigSummarized, sigOmitted, redactedData, thinkingText, "redacted_thinking", "signature"} {
			if bytes.Contains(raw, []byte(leak)) {
				t.Errorf("OpenAI request leaked Anthropic private data %q", leak)
			}
		}
	}

	for _, via := range []string{"commit", "prepare_turn"} {
		t.Run("cold_reopen_in_openai_runtime_via_"+via, func(t *testing.T) {
			ctx := context.Background()
			aURL, aClient, _ := sequenceServer(t, thinkingTextTurn("msg_1", "Hello from Claude."))
			oURL, oClient, oWire := sequenceServer(t, openaiTextTurn("resp_1", "Hello from GPT."))
			env := newCompositionEnv(ctx, t)
			obsA := runtimetest.NewObservingInvoker(anthropicInvoker(t, aURL, aClient))
			rt, sid := env.newRuntime(ctx, t, obsA, nil, anthropicBinding, nil)
			mustCompleteRun(ctx, t, rt, "one")

			obsO := runtimetest.NewObservingInvoker(openaiInvoker(t, oURL, oClient))
			var next atomic.Pointer[session.ModelBinding]
			var cfgOpts []func(*sessionruntime.Config)
			if via == "prepare_turn" {
				next.Store(&openaiBinding)
				cfgOpts = append(cfgOpts, runtimetest.SwitchBindingOnTurn1(&next))
			}
			rt2 := env.reopen(ctx, t, sid, obsO, cfgOpts...)
			if via == "commit" {
				if _, err := rt2.Commit(ctx, func(a *sessionruntime.Authoring) error { return a.ReplaceModelBinding(openaiBinding) }); err != nil {
					t.Fatalf("switch Commit: %v", err)
				}
			}
			mustCompleteRun(ctx, t, rt2, "two")

			_, raws, _ := oWire.snapshot()
			if len(raws) != 1 {
				t.Fatalf("OpenAI wire requests = %d, want 1", len(raws))
			}
			assertNoAnthropicBytes(t, raws[0])
			if !bytes.Contains(raws[0], []byte("Hello from Claude.")) {
				t.Error("OpenAI request lost the visible assistant text")
			}
			params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt2), env.pol.Limits)
			if len(params) != 2 {
				t.Fatalf("recorded recipes = %d, want 2", len(params))
			}
			wantReplay(t, "openai turn", params[1], anthropicBinding, nil, true)

			ids := append(obsA.RequestIDs(), obsO.RequestIDs()...)
			live := append(obsA.Requests(), obsO.Requests()...)
			assertColdReconstruct(ctx, t, env, sid, ids, live)
		})
	}

	t.Run("routing_invoker_switches_during_prepare_turn", func(t *testing.T) {
		ctx := context.Background()
		aURL, aClient, aWire := sequenceServer(t, thinkingTextTurn("msg_1", "Hello from Claude."), finalTextTurn("msg_3", "Claude again.", 40))
		oURL, oClient, oWire := sequenceServer(t, openaiTextTurn("resp_1", "Hello from GPT."))
		env := newCompositionEnv(ctx, t)
		obs := runtimetest.NewObservingInvoker(routingInvoker{
			anthropic: anthropicInvoker(t, aURL, aClient),
			openai:    openaiInvoker(t, oURL, oClient),
		})
		var next atomic.Pointer[session.ModelBinding]
		rt, sid := env.newRuntime(ctx, t, obs, nil, anthropicBinding, nil, runtimetest.SwitchBindingOnTurn1(&next))

		mustCompleteRun(ctx, t, rt, "one")
		next.Store(&openaiBinding)
		mustCompleteRun(ctx, t, rt, "two")
		next.Store(&anthropicBinding)
		mustCompleteRun(ctx, t, rt, "three")

		_, oRaws, _ := oWire.snapshot()
		if len(oRaws) != 1 {
			t.Fatalf("OpenAI wire requests = %d, want 1", len(oRaws))
		}
		assertNoAnthropicBytes(t, oRaws[0])
		_, aRaws, _ := aWire.snapshot()
		if len(aRaws) != 2 {
			t.Fatalf("Anthropic wire requests = %d, want 2", len(aRaws))
		}
		for _, opaque := range []string{sigSummarized, redactedData} {
			if !bytes.Contains(aRaws[1], []byte(`"`+opaque+`"`)) {
				t.Errorf("switch back to Anthropic lost replayed %q", opaque)
			}
		}
		params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt), env.pol.Limits)
		if len(params) != 3 {
			t.Fatalf("recorded recipes = %d, want 3", len(params))
		}
		wantReplay(t, "anthropic turn 1", params[0], anthropicBinding, nil, false)
		wantReplay(t, "openai turn", params[1], anthropicBinding, nil, true)
		wantReplay(t, "anthropic return", params[2], anthropicBinding, allThinkingKinds, false)
		assertColdReconstruct(ctx, t, env, sid, obs.RequestIDs(), obs.Requests())
	})
}

// --- Pre-commit binding validation ---

// invalidBinding is a binding the adapter must refuse, with the static
// adapter explanation its error must carry.
type invalidBinding struct {
	binding session.ModelBinding
	wantErr string
}

func invalidBindings() map[string]invalidBinding {
	bind := func(s session.ModelSettings) session.ModelBinding {
		return session.ModelBinding{Route: "route-bad", APIFlavor: APIFlavor, Model: testModel, Settings: s}
	}
	enabled := value.Map{"thinking_mode": value.String("enabled"), "thinking_budget_tokens": value.Int64(2048)}
	return map[string]invalidBinding{
		"foreign_flavor":     {session.ModelBinding{Route: "route-bad", APIFlavor: openaiadapter.APIFlavor, Model: "gpt-test", Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}}, "API flavor mismatch"},
		"missing_max_tokens": {bind(session.ModelSettings{}), "max output tokens must be set and positive"},
		"budget_equals_max":  {bind(session.ModelSettings{MaxOutputTokens: new(int64(2048)), Options: enabled}), "thinking budget must be less than max output tokens"},
		"effort_none":        {bind(session.ModelSettings{MaxOutputTokens: new(int64(256)), ReasoningEffort: new("none")}), "unsupported reasoning effort"},
		"effort_minimal":     {bind(session.ModelSettings{MaxOutputTokens: new(int64(256)), ReasoningEffort: new("minimal")}), "unsupported reasoning effort"},
		"unknown_option":     {bind(session.ModelSettings{MaxOutputTokens: new(int64(256)), Options: value.Map{"bogus": value.Bool(true)}}), "invalid model options"},
	}
}

// assertAdapterRefusal fails t unless err is the adapter's own refusal
// carrying want, so a wrong-reason failure cannot pass.
func assertAdapterRefusal(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("accepted an invalid ModelBinding")
	}
	if msg := err.Error(); !strings.Contains(msg, "anthropic-messages") || !strings.Contains(msg, want) {
		t.Fatalf("error = %q, want the adapter's %q refusal", msg, want)
	}
}

func TestCompositionAuthoringRejectsInvalidBinding(t *testing.T) {
	good := session.ModelBinding{Route: "route-good", APIFlavor: APIFlavor, Model: testModel, Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}}
	assertUnchanged := func(t *testing.T, rt *sessionruntime.SessionRuntime) {
		t.Helper()
		snap := runtimetest.MustSnapshot(t, rt)
		mb, ok := snap.ModelBinding()
		if maxTokens, _ := mb.Settings().MaxOutputTokens(); !ok || mb.Route() != good.Route || mb.APIFlavor() != good.APIFlavor || mb.Model() != good.Model || maxTokens != *good.Settings.MaxOutputTokens {
			t.Errorf("committed ModelBinding = %+v, want the original", mb.MutableClone())
		}
		if requests, failures := runtimetest.RequestAndFailureCounts(snap); requests != 0 || failures != 0 {
			t.Errorf("requests=%d failures=%d, want none", requests, failures)
		}
	}

	for name, tc := range invalidBindings() {
		bad := tc.binding
		t.Run("commit/"+name, func(t *testing.T) {
			ctx := context.Background()
			var hits atomic.Int32
			srv := newTestServer(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
			env := newCompositionEnv(ctx, t)
			rt, _ := env.newRuntime(ctx, t, anthropicInvoker(t, srv.URL, srv.Client()), nil, good, nil)

			before := env.rec.AttemptCount()
			_, err := rt.Commit(ctx, func(a *sessionruntime.Authoring) error { return a.ReplaceModelBinding(bad) })
			assertAdapterRefusal(t, err, tc.wantErr)
			if env.rec.AttemptCount() != before || hits.Load() != 0 {
				t.Errorf("appends=%d hits=%d after a refused binding, want 0/0", env.rec.AttemptCount()-before, hits.Load())
			}
			assertUnchanged(t, rt)
		})

		t.Run("prepare_turn/"+name, func(t *testing.T) {
			ctx := context.Background()
			var hits atomic.Int32
			srv := newTestServer(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
			env := newCompositionEnv(ctx, t)
			var next atomic.Pointer[session.ModelBinding]
			next.Store(&bad)
			rt, _ := env.newRuntime(ctx, t, anthropicInvoker(t, srv.URL, srv.Client()), nil, good, nil, runtimetest.SwitchBindingOnTurn1(&next))

			before := env.rec.AttemptCount()
			res, err := tryRun(ctx, rt, userRun("hi", 1))
			assertAdapterRefusal(t, err, tc.wantErr)
			if res.Stage != sessionruntime.RunStageRequestCommit {
				t.Fatalf("run = %+v, %v; want RequestCommit-stage error", res, err)
			}
			if env.rec.AttemptCount() != before || hits.Load() != 0 {
				t.Errorf("appends=%d hits=%d after a refused binding, want 0/0", env.rec.AttemptCount()-before, hits.Load())
			}
			assertUnchanged(t, rt)
		})
	}

	// A binding committed before the adapter's policy existed fails in request
	// construction, before any ModelRequest or InvocationFailureLocal.
	for name, tc := range invalidBindings() {
		bad := tc.binding
		t.Run("cold_loaded/"+name, func(t *testing.T) {
			ctx := context.Background()
			var hits atomic.Int32
			srv := newTestServer(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
			env := newCompositionEnv(ctx, t)
			unchecked := bareInvoker{anthropicInvoker(t, srv.URL, srv.Client())}
			_, sid := env.newRuntime(ctx, t, unchecked, nil, bad, nil)

			rt := env.reopen(ctx, t, sid, anthropicInvoker(t, srv.URL, srv.Client()))
			before := env.rec.AttemptCount()
			res, err := tryRun(ctx, rt, userRun("hi", 1))
			assertAdapterRefusal(t, err, tc.wantErr)
			if res.Stage != sessionruntime.RunStageRequestCommit {
				t.Fatalf("run = %+v, %v; want RequestCommit-stage error", res, err)
			}
			requests, failures := runtimetest.RequestAndFailureCounts(runtimetest.MustSnapshot(t, rt))
			if requests != 0 || failures != 0 || hits.Load() != 0 || env.rec.AttemptCount() != before {
				t.Errorf("requests=%d failures=%d hits=%d appends=%d; want all 0", requests, failures, hits.Load(), env.rec.AttemptCount()-before)
			}
		})
	}
}

// --- Model options canonicalization ---

func TestCompositionBlankOptionsCommitCanonicalBytes(t *testing.T) {
	blank := value.Map{
		"thinking_mode":          value.String(""),
		"thinking_budget_tokens": value.Int64(0),
		"thinking_display":       value.String(""),
	}
	settings := func(opts value.Map) session.ModelSettings {
		return session.ModelSettings{ReasoningEffort: new("high"), MaxOutputTokens: new(int64(512)), Options: opts}
	}
	encodeBinding := func(t *testing.T, env *compositionEnv, rt *sessionruntime.SessionRuntime) []byte {
		t.Helper()
		mb, ok := runtimetest.MustSnapshot(t, rt).ModelBinding()
		if !ok || mb.Settings().Options().Len() != 0 {
			t.Fatalf("ModelBinding ok=%t options=%d, want present with no options", ok, mb.Settings().Options().Len())
		}
		raw, err := codec.Encode(mb.MutableClone(), env.pol.Limits)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		return raw
	}

	ctx := context.Background()
	srvURL, client, _ := sequenceServer(t, finalTextTurn("msg_1", "ok", 5))
	envNil, envBlank := newCompositionEnv(ctx, t), newCompositionEnv(ctx, t)
	bindingWith := func(opts value.Map) session.ModelBinding {
		return session.ModelBinding{Route: "route-canon", APIFlavor: APIFlavor, Model: testModel, Settings: settings(opts)}
	}

	rtNil, _ := envNil.newRuntime(ctx, t, anthropicInvoker(t, srvURL, client), nil, bindingWith(nil), nil)
	in := bindingWith(blank)
	rtBlank, _ := envBlank.newRuntime(ctx, t, anthropicInvoker(t, srvURL, client), nil, in, nil)
	if !in.Settings.Options.Equal(blank) || len(in.Settings.Options) != 3 {
		t.Fatal("authoring mutated the caller's Options map")
	}
	if !bytes.Equal(encodeBinding(t, envNil, rtNil), encodeBinding(t, envBlank, rtBlank)) {
		t.Error("blank options and nil options committed different canonical ModelBinding bytes")
	}
	for _, key := range []string{"thinking_mode", "thinking_budget_tokens", "thinking_display"} {
		if envBlank.rec.ContainsCommitted(key) {
			t.Errorf("committed bytes retain blank option key %q", key)
		}
	}

	t.Run("prepare_turn", func(t *testing.T) {
		env := newCompositionEnv(ctx, t)
		var next atomic.Pointer[session.ModelBinding]
		blankBinding := bindingWith(blank)
		next.Store(&blankBinding)
		rt, _ := env.newRuntime(ctx, t, anthropicInvoker(t, srvURL, client), nil, bindingWith(nil), nil, runtimetest.SwitchBindingOnTurn1(&next))
		mustCompleteRun(ctx, t, rt, "hi")
		if !bytes.Equal(encodeBinding(t, env, rt), encodeBinding(t, envNil, rtNil)) {
			t.Error("PrepareTurn-authored blank options committed different canonical bytes")
		}
		if env.rec.ContainsCommitted("thinking_") {
			t.Error("committed bytes retain a blank option key")
		}
	})
}
