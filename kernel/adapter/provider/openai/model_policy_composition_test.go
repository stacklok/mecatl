package openai

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go/v4/option"

	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/internal/runtimetest"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	"github.com/stacklok/mecatl/kernel/modelresilience"
	"github.com/stacklok/mecatl/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
	"github.com/stacklok/mecatl/kernel/value"
)

// --- shared helpers ---

// bareInvoker exposes only Invoke, hiding the adapter's ModelPolicy and Unwrap.
type bareInvoker struct{ modelexec.Invoker }

// scriptedInvoker returns a canned Outcome for its first call and delegates
// later calls to the real adapter, keeping the adapter's ModelPolicy (promoted
// from the embedded *Invoker).
type scriptedInvoker struct {
	*Invoker
	first modelexec.Outcome
	calls atomic.Int32
}

func (s *scriptedInvoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	if s.calls.Add(1) == 1 {
		return s.first, nil
	}
	return s.Invoker.Invoke(ctx, req, emit)
}

// policyEnv is one live resource group over a recording store.
type policyEnv struct {
	rec      *runtimetest.RecordingStore
	mgr      *resourcegroup.Manager
	gid      groupid.GroupID
	group    *resourcegroup.Group
	pol      runtimetest.Policies
	instance uint64
}

func newPolicyEnv(ctx context.Context, t *testing.T) *policyEnv {
	t.Helper()
	env := &policyEnv{rec: runtimetest.NewRecordingStore(nil), gid: groupid.NewGroupID(), pol: runtimetest.DefaultPolicies(), instance: 1}
	env.mgr = runtimetest.NewManager(t, env.rec, nil)
	group, err := env.mgr.Load(ctx, env.gid)
	if err != nil {
		t.Fatalf("mgr.Load: %v", err)
	}
	env.group = group
	return env
}

func (env *policyEnv) config(inv modelexec.Invoker, cfgOpts []func(*sessionruntime.Config)) sessionruntime.Config {
	cfg := sessionruntime.Config{
		Session: session.Config{Policy: env.pol.Session, InstanceID: env.instance},
		History: env.pol.History,
		Invoker: inv,
	}
	for _, o := range cfgOpts {
		o(&cfg)
	}
	return cfg
}

// newRuntime creates a Session in env with binding authored before any run.
func (env *policyEnv) newRuntime(ctx context.Context, t *testing.T, inv modelexec.Invoker, binding session.ModelBinding, cfgOpts ...func(*sessionruntime.Config)) (*sessionruntime.SessionRuntime, sessionid.SessionID) {
	t.Helper()
	rt, sid := runtimetest.CreateRuntime(t, ctx, env.group, env.config(inv, cfgOpts))
	setupSession(ctx, t, rt, binding, "", nil)
	return rt, sid
}

// reopen shuts env's Manager down and loads sid over the same store in a fresh
// one, as after a process restart.
func (env *policyEnv) reopen(ctx context.Context, t *testing.T, sid sessionid.SessionID, inv modelexec.Invoker) *sessionruntime.SessionRuntime {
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
	return runtimetest.LoadRuntime(t, ctx, group, sid, env.config(inv, nil))
}

func loopbackInvoker(t *testing.T, srv *httptest.Server) *Invoker {
	t.Helper()
	return mustNew(t,
		WithAPIKey("sk-test"),
		WithBaseURL(srv.URL+"/v1"),
		WithHTTPClient(srv.Client()),
		WithRequestOption(option.WithUnsafeAllowHTTP()),
	)
}

// textTurnFrames is a finished OpenAI Responses text turn.
func textTurnFrames(id, text string) []string {
	quoted := `"` + text + `"`
	return []string{
		"event: response.created\ndata: {\"type\":\"response.created\",\"sequence_number\":0,\"response\":{\"id\":\"" + id + "\",\"status\":\"in_progress\"}}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"output_index\":0,\"content_index\":0,\"delta\":" + quoted + "}\n\n",
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"" + id + "\",\"status\":\"completed\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":" + quoted + "}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":3,\"total_tokens\":8}}}\n\n",
	}
}

// textServer answers every request with a finished text turn, counting hits
// and keeping each raw request body.
func textServer(t *testing.T) (srv *httptest.Server, hits *atomic.Int32, bodies *[][]byte) {
	t.Helper()
	hits, bodies = new(atomic.Int32), new([][]byte)
	var mu sync.Mutex
	srv = newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		mu.Lock()
		*bodies = append(*bodies, buf.Bytes())
		mu.Unlock()
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		for _, f := range textTurnFrames("resp_ok", "ok") {
			_, _ = w.Write([]byte(f))
		}
	})
	return srv, hits, bodies
}

// tryRun starts and awaits a run, returning StartRun and Wait errors alike.
func tryRun(ctx context.Context, rt *sessionruntime.SessionRuntime, text string) (sessionruntime.RunResult, error) {
	run, err := rt.StartRun(sessionruntime.RunInput{
		UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new(text)}}},
		MaxTurns:  1,
	})
	if err != nil {
		return sessionruntime.RunResult{}, err
	}
	return run.Wait(ctx)
}

func mustCompleteRun(ctx context.Context, t *testing.T, rt *sessionruntime.SessionRuntime, text string) {
	t.Helper()
	if res, err := tryRun(ctx, rt, text); err != nil || res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run %q = %+v, %v; want completed", text, res, err)
	}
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
		return session.ModelBinding{Route: "route-bad", APIFlavor: APIFlavor, Model: "gpt-test", Settings: s}
	}
	return map[string]invalidBinding{
		"foreign_flavor": {session.ModelBinding{Route: "route-bad", APIFlavor: "anthropic-messages", Model: "claude"}, "API flavor mismatch"},
		"effort_bogus":   {bind(session.ModelSettings{ReasoningEffort: new("bogus")}), "unsupported reasoning effort"},
		"effort_auto":    {bind(session.ModelSettings{ReasoningEffort: new("auto")}), "unsupported reasoning effort"},
		"unknown_option": {bind(session.ModelSettings{Options: value.Map{"service_tier": value.String("flex")}}), "invalid model options"},
		"bad_summary":    {bind(session.ModelSettings{Options: value.Map{reasoningSummaryKey: value.String("verbose")}}), "invalid model options"},
		// NormalizeBinding surfaces session.ModelBinding.Validate's refusal, which
		// runs before the adapter's own checks. cold_loaded omits this case because
		// a Session never commits a non-positive MaxOutputTokens to load back.
		"zero_max": {bind(session.ModelSettings{MaxOutputTokens: new(int64(0))}), "maximum output tokens must be positive"},
	}
}

// assertAdapterRefusal fails t unless err is the adapter's own refusal
// carrying want, so a wrong-reason failure cannot pass.
func assertAdapterRefusal(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("accepted an invalid ModelBinding")
	}
	if msg := err.Error(); !strings.Contains(msg, "openai-responses") || !strings.Contains(msg, want) {
		t.Fatalf("error = %q, want the adapter's %q refusal", msg, want)
	}
}

func TestCompositionAuthoringRejectsInvalidBinding(t *testing.T) {
	good := session.ModelBinding{Route: "route-good", APIFlavor: APIFlavor, Model: "gpt-test", Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}}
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
			srv, hits, _ := textServer(t)
			env := newPolicyEnv(ctx, t)
			rt, _ := env.newRuntime(ctx, t, loopbackInvoker(t, srv), good)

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
			srv, hits, _ := textServer(t)
			env := newPolicyEnv(ctx, t)
			var next atomic.Pointer[session.ModelBinding]
			next.Store(&bad)
			rt, _ := env.newRuntime(ctx, t, loopbackInvoker(t, srv), good, runtimetest.SwitchBindingOnTurn1(&next))

			before := env.rec.AttemptCount()
			res, err := tryRun(ctx, rt, "hi")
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
		if name == "zero_max" {
			continue // the Session itself never commits a non-positive MaxOutputTokens
		}
		bad := tc.binding
		t.Run("cold_loaded/"+name, func(t *testing.T) {
			ctx := context.Background()
			srv, hits, _ := textServer(t)
			env := newPolicyEnv(ctx, t)
			_, sid := env.newRuntime(ctx, t, bareInvoker{loopbackInvoker(t, srv)}, bad)

			rt := env.reopen(ctx, t, sid, loopbackInvoker(t, srv))
			before := env.rec.AttemptCount()
			res, err := tryRun(ctx, rt, "hi")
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
	blank := value.Map{reasoningSummaryKey: value.String("")}
	bindingWith := func(opts value.Map) session.ModelBinding {
		return session.ModelBinding{Route: "route-canon", APIFlavor: APIFlavor, Model: "gpt-test", Settings: session.ModelSettings{
			ReasoningEffort: new("high"), MaxOutputTokens: new(int64(512)), Options: opts,
		}}
	}
	encodeBinding := func(t *testing.T, env *policyEnv, rt *sessionruntime.SessionRuntime) []byte {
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
	srv, _, _ := textServer(t)
	envNil, envBlank := newPolicyEnv(ctx, t), newPolicyEnv(ctx, t)
	rtNil, _ := envNil.newRuntime(ctx, t, loopbackInvoker(t, srv), bindingWith(nil))
	in := bindingWith(blank)
	rtBlank, _ := envBlank.newRuntime(ctx, t, loopbackInvoker(t, srv), in)
	if len(in.Settings.Options) != 1 || !in.Settings.Options.Equal(blank) {
		t.Fatal("authoring mutated the caller's Options map")
	}
	if !bytes.Equal(encodeBinding(t, envNil, rtNil), encodeBinding(t, envBlank, rtBlank)) {
		t.Error("blank options and nil options committed different canonical ModelBinding bytes")
	}
	if envBlank.rec.ContainsCommitted(reasoningSummaryKey) {
		t.Errorf("committed bytes retain blank option key %q", reasoningSummaryKey)
	}

	t.Run("prepare_turn", func(t *testing.T) {
		env := newPolicyEnv(ctx, t)
		var next atomic.Pointer[session.ModelBinding]
		blankBinding := bindingWith(blank)
		next.Store(&blankBinding)
		rt, _ := env.newRuntime(ctx, t, loopbackInvoker(t, srv), bindingWith(nil), runtimetest.SwitchBindingOnTurn1(&next))
		mustCompleteRun(ctx, t, rt, "hi")
		if !bytes.Equal(encodeBinding(t, env, rt), encodeBinding(t, envNil, rtNil)) {
			t.Error("PrepareTurn-authored blank options committed different canonical bytes")
		}
		if env.rec.ContainsCommitted(reasoningSummaryKey) {
			t.Error("committed bytes retain a blank option key")
		}
	})
}

// --- Adapter-owned private replay ---

func TestCompositionForeignPrivateEnvelopesOmitted(t *testing.T) {
	const opaque = "anthropic-opaque-signature-7731"
	ctx := context.Background()
	srv, hits, bodies := textServer(t)
	env := newPolicyEnv(ctx, t)
	// The first turn replays a history produced by another provider, wrapped in
	// the resilience decorator: the runtime discovers the policy through Unwrap.
	scripted := &scriptedInvoker{Invoker: loopbackInvoker(t, srv), first: modelexec.Outcome{Response: &session.ModelResponse{
		Terminal: session.ResponseTerminalNormal,
		Items: []session.ResponseItem{
			{
				Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: []session.ContentPart{{Text: new("thinking")}}},
				Private: &session.OpaqueProviderData{Adapter: "anthropic-messages", Kind: "thinking", Version: 1, Data: []byte(opaque)},
			},
			{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new("earlier answer")}}}},
		},
	}}}
	resilient, err := modelresilience.Wrap(scripted, modelresilience.Config{
		Clock: runtimetest.WallClock{}, MaxAttempts: 2, RecoveryBudget: 30 * time.Second,
		BaseBackoff: 10 * time.Millisecond, MaxBackoff: time.Second, Rand: func() float64 { return 0 },
	})
	if err != nil {
		t.Fatalf("modelresilience.Wrap: %v", err)
	}
	binding := session.ModelBinding{Route: "route-openai", APIFlavor: APIFlavor, Model: "gpt-test", Settings: session.ModelSettings{MaxOutputTokens: new(int64(256))}}
	rt, sid := env.newRuntime(ctx, t, resilient, binding)

	mustCompleteRun(ctx, t, rt, "one")
	mustCompleteRun(ctx, t, rt, "two")

	if hits.Load() != 1 || len(*bodies) != 1 {
		t.Fatalf("OpenAI wire requests = %d, want 1 (the second turn)", hits.Load())
	}
	if bytes.Contains((*bodies)[0], []byte(opaque)) || !bytes.Contains((*bodies)[0], []byte("earlier answer")) {
		t.Errorf("OpenAI request = %s; want the visible text without the foreign envelope", (*bodies)[0])
	}
	params := runtimetest.RecipeParameters(t, runtimetest.MustSnapshot(t, rt), env.pol.Limits)
	if len(params) != 2 || params[0].OmitUnmatchedPrivate || len(params[0].PrivateReplay) != 0 ||
		!params[1].OmitUnmatchedPrivate || len(params[1].PrivateReplay) != 0 {
		t.Fatalf("recorded parameters = %+v, want [zero, omit-unmatched]", params)
	}

	// Cold reconstruction needs neither adapter nor policy.
	cold := &runtimetest.FailInvoker{}
	coldRT := env.reopen(ctx, t, sid, cold)
	snap := runtimetest.MustSnapshot(t, coldRT)
	for i := range snap.RecordCount() {
		mr, ok := snap.RecordAt(i).ModelRequest()
		if !ok {
			continue
		}
		if _, err := modelrequest.Reconstruct(snap, mr.ID(), env.pol.Limits); err != nil {
			t.Errorf("cold Reconstruct(record %d): %v", i, err)
		}
	}
	if cold.Calls() != 0 {
		t.Errorf("cold invoker calls = %d, want 0", cold.Calls())
	}
}
