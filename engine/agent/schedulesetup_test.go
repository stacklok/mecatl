package agent_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// schedulesetup_test.go pins the schedule-setup ask: after the Schedule tool
// creates a schedule on a host that sets schedules up, the run asks the owner
// and waits; the tool reports the setup status it reads after the answer, never
// the verdict alone, and the model has no path to approve or set up.

// setupScheduleManager adds port.ScheduleSetupReader to the stub manager. The
// test plays the owner's client: setUp marks a schedule set up, as a
// successful SetUpSchedule would, before the test answers the ask.
type setupScheduleManager struct {
	*stubScheduleManager
	mu        sync.Mutex
	available bool
	state     map[string]string
	digest    map[string]string
	reads     int
}

func newSetupScheduleManager(available bool) *setupScheduleManager {
	return &setupScheduleManager{stubScheduleManager: newStubScheduleManager(), available: available, state: map[string]string{}, digest: map[string]string{}}
}

func (m *setupScheduleManager) ScheduleSetupStatus(ctx context.Context, name string) (port.ScheduleSetupStatus, bool, error) {
	if _, err := m.GetSchedule(ctx, name); err != nil {
		return port.ScheduleSetupStatus{}, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	if !m.available {
		return port.ScheduleSetupStatus{}, false, nil
	}
	state, digest := m.state[name], m.digest[name]
	if state == "" {
		state = "not_set_up"
	}
	if digest == "" {
		digest = "digest-1-" + name
	}
	return port.ScheduleSetupStatus{State: state, Digest: digest}, true, nil
}

// setUp records name as set up at digest, as the owner's client's setup would.
func (m *setupScheduleManager) setUp(name, digest string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state[name], m.digest[name] = port.ScheduleSetupSetUp, digest
}

// edit changes name's digest, as an edit of its run-defining fields would.
func (m *setupScheduleManager) edit(name, digest string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.digest[name] = digest
}

const setupCreateArgs = `{"verb":"create","name":"nightly","prompt":"summarize","cron":"0 9 * * *"}`

// setupEngine is an interactive engine whose model creates one schedule and
// then ends its turn.
func setupEngine(mgr port.ScheduleManager, interactive bool, wrap func(tool.Tool) tool.Tool) *agent.Engine {
	cat := tool.NewCatalog()
	base := agent.NewScheduleTool(mgr)
	if wrap != nil {
		base = wrap(base)
	}
	cat.MustRegister(base)
	return agent.NewEngine(agent.Deps{
		LLM: mockllm.New(
			mockllm.ToolCallTurn(toolCall("c1", agent.ScheduleToolName, setupCreateArgs)),
			mockllm.TextTurn("done"),
		),
		Catalog:     cat,
		Policy:      permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Interactive: interactive,
		Store:       memstore.New(),
	})
}

// setupRun drives one run, answering each schedule-setup ask with answer, and
// returns the asks seen, the approval events, and the Schedule result.
func setupRun(t *testing.T, eng *agent.Engine, presents bool, answer func(*agent.Run, session.PendingAsk)) (asks []session.PendingAsk, approvals []session.ApprovalPayload, result session.ToolResult) {
	t.Helper()
	sess := session.New("owner-session", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	run := eng.Run(context.Background(), sess, agent.MemEnv("/ws"), agent.RunRequest{Text: "schedule it", CanPresentAuthorization: presents})
	for ev := range run.Events() {
		switch {
		case ev.Type == session.EvPermissionAsk && ev.Ask != nil:
			asks = append(asks, *ev.Ask)
			if sess.State != session.StateAwaiting {
				t.Errorf("session state while asking = %s, want awaiting", sess.State)
			}
			answer(run, *ev.Ask)
		case ev.Type == session.EvApproval && ev.Approval != nil:
			approvals = append(approvals, *ev.Approval)
		case ev.Type == session.EvToolResult && ev.ToolResult != nil:
			result = *ev.ToolResult
		}
	}
	return asks, approvals, result
}

func TestScheduleSetupAsk_ApproveRoundTrip(t *testing.T) {
	t.Parallel()
	mgr := newSetupScheduleManager(true)
	asks, approvals, result := setupRun(t, setupEngine(mgr, true, nil), true, func(run *agent.Run, ask session.PendingAsk) {
		// The owner's client sets the schedule up with the digest the ask
		// names, then answers.
		mgr.setUp(ask.ScheduleSetup.Name, ask.ScheduleSetup.Digest)
		if got := run.ResolveOrdinaryAsk(ask.AskID, session.VerdictAllowOnce); got != agent.AskResolutionResolved {
			t.Errorf("ResolveOrdinaryAsk = %v, want resolved", got)
		}
	})
	if len(asks) != 1 {
		t.Fatalf("asks = %d, want 1", len(asks))
	}
	ask := asks[0]
	if ask.Origin != session.ApprovalOriginScheduleSetup || ask.Tool != agent.ScheduleToolName || ask.Call != "c1" || ask.Guardrail != nil {
		t.Fatalf("ask = %+v, want a schedule-setup ask on the Schedule call", ask)
	}
	if ask.ScheduleSetup == nil || ask.ScheduleSetup.Name != "nightly" || ask.ScheduleSetup.Digest != "digest-1-nightly" {
		t.Fatalf("ask scope = %+v, want the created schedule and its digest", ask.ScheduleSetup)
	}
	if !strings.Contains(ask.Reason, `"nightly"`) {
		t.Fatalf("ask reason = %q, want it to name the schedule", ask.Reason)
	}
	if len(approvals) != 1 || approvals[0].Origin != session.ApprovalOriginScheduleSetup || approvals[0].Verdict != session.VerdictString(session.VerdictAllowOnce) {
		t.Fatalf("approvals = %+v, want one allow_once schedule-setup approval", approvals)
	}
	if result.IsError || !strings.Contains(result.Content, `Schedule "nightly" created.`) || !strings.Contains(result.Content, "setup: set up; its owner approved it") {
		t.Fatalf("result = %+v, want created and set up", result)
	}
	if len(mgr.created) != 1 {
		t.Fatalf("created %d schedules, want 1", len(mgr.created))
	}
}

func TestScheduleSetupAsk_Decline(t *testing.T) {
	t.Parallel()
	mgr := newSetupScheduleManager(true)
	_, approvals, result := setupRun(t, setupEngine(mgr, true, nil), true, func(run *agent.Run, ask session.PendingAsk) {
		if err := run.Approve(ask.AskID, session.VerdictDeny); err != nil {
			t.Errorf("Approve: %v", err)
		}
	})
	if len(approvals) != 1 || approvals[0].Verdict != session.VerdictString(session.VerdictDeny) {
		t.Fatalf("approvals = %+v, want one deny", approvals)
	}
	// Declining leaves the schedule created and not set up: the result is not
	// an error, and it tells the model not to call the schedule ready.
	if result.IsError || !strings.Contains(result.Content, "setup: not set up; its owner declined") || !strings.Contains(result.Content, "Do not tell the user it is ready") {
		t.Fatalf("result = %+v, want created, declined, not ready", result)
	}
}

// TestScheduleSetupAsk_AnswerAloneSetsNothingUp pins that the verdict never
// stands in for setup: an approval from a client that did not set the
// schedule up (an older client, an automated resolver) reports it not set up.
func TestScheduleSetupAsk_AnswerAloneSetsNothingUp(t *testing.T) {
	t.Parallel()
	for _, verdict := range []session.ApprovalVerdict{session.VerdictAllowOnce, session.VerdictAllowAlways} {
		mgr := newSetupScheduleManager(true)
		_, _, result := setupRun(t, setupEngine(mgr, true, nil), true, func(run *agent.Run, ask session.PendingAsk) {
			if err := run.Approve(ask.AskID, verdict); err != nil {
				t.Errorf("Approve(%v): %v", verdict, err)
			}
		})
		if !strings.Contains(result.Content, "setup: not set up; its owner's approval did not complete its setup") {
			t.Fatalf("verdict %v result = %q, want not set up", verdict, result.Content)
		}
	}
}

// TestScheduleSetupAsk_ChangedWhilePending pins the fingerprint guard from the
// engine's side: the ask names the digest the schedule had when created, and a
// schedule edited while the ask is pending is not reported set up by the
// owner's approval of the earlier version.
func TestScheduleSetupAsk_ChangedWhilePending(t *testing.T) {
	t.Parallel()
	mgr := newSetupScheduleManager(true)
	asks, _, result := setupRun(t, setupEngine(mgr, true, nil), true, func(run *agent.Run, ask session.PendingAsk) {
		// The schedule is edited before the owner answers; the client's
		// setup with the ask's digest is refused, so nothing is set up.
		mgr.edit(ask.ScheduleSetup.Name, "digest-2-nightly")
		_ = run.Approve(ask.AskID, session.VerdictAllowOnce)
	})
	if len(asks) != 1 || asks[0].ScheduleSetup.Digest != "digest-1-nightly" {
		t.Fatalf("asks = %+v, want the created version's digest", asks)
	}
	if !strings.Contains(result.Content, "setup: not set up") {
		t.Fatalf("result = %q, want not set up", result.Content)
	}

	// Set up as it is now (the owner reviewed the edit in the schedule list):
	// the tool says it is set up, but as changed.
	mgr = newSetupScheduleManager(true)
	_, _, result = setupRun(t, setupEngine(mgr, true, nil), true, func(run *agent.Run, ask session.PendingAsk) {
		mgr.setUp(ask.ScheduleSetup.Name, "digest-2-nightly")
		_ = run.Approve(ask.AskID, session.VerdictAllowOnce)
	})
	if !strings.Contains(result.Content, "setup: set up, but the schedule changed after its owner was asked") {
		t.Fatalf("result = %q, want set up as changed", result.Content)
	}
}

// TestScheduleSetupAsk_NoClient pins that a run without an owner's client to
// ask never pauses: a run whose transport cannot present the ask reports the
// schedule not set up at once, whether or not the engine is interactive. A
// headless engine whose run can present the ask still asks: Interactive only
// routes child asks, and the main run's client is there.
func TestScheduleSetupAsk_NoClient(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		interactive, presents bool
		wantAsk               bool
	}{
		{name: "interactive engine, no presenting transport", interactive: true, presents: false},
		{name: "headless engine, no presenting transport", interactive: false, presents: false},
		{name: "headless engine, presenting transport", interactive: false, presents: true, wantAsk: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mgr := newSetupScheduleManager(true)
			asks, _, result := setupRun(t, setupEngine(mgr, tc.interactive, nil), tc.presents, func(run *agent.Run, ask session.PendingAsk) {
				if !tc.wantAsk {
					t.Error("asked with no client to ask")
				}
				if err := run.Approve(ask.AskID, session.VerdictDeny); err != nil {
					t.Errorf("Approve: %v", err)
				}
			})
			if !tc.wantAsk {
				if len(asks) != 0 {
					t.Fatalf("asks = %d, want 0", len(asks))
				}
				if result.IsError || !strings.Contains(result.Content, "setup: not set up; it awaits its owner's approval, and no client is here to ask") {
					t.Fatalf("result = %+v, want not set up, awaiting approval", result)
				}
				return
			}
			if len(asks) != 1 || asks[0].Origin != session.ApprovalOriginScheduleSetup {
				t.Fatalf("asks = %+v, want one schedule-setup ask", asks)
			}
			if result.IsError || !strings.Contains(result.Content, "setup: not set up; its owner declined") {
				t.Fatalf("result = %+v, want declined", result)
			}
		})
	}
}

// TestScheduleSetupAsk_CancelledWhilePending pins an ask nobody answers: the
// run's cancellation ends the wait and the schedule stays not set up.
func TestScheduleSetupAsk_CancelledWhilePending(t *testing.T) {
	t.Parallel()
	mgr := newSetupScheduleManager(true)
	eng := setupEngine(mgr, true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := session.New("owner-session", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{}, time.Unix(0, 0))
	run := eng.Run(ctx, sess, agent.MemEnv("/ws"), agent.RunRequest{Text: "schedule it", CanPresentAuthorization: true})
	asked := false
	var result *session.ToolResult
	for ev := range run.Events() {
		switch ev.Type {
		case session.EvPermissionAsk:
			asked = true
			cancel()
		case session.EvToolResult:
			result = ev.ToolResult
		}
	}
	if !asked {
		t.Fatal("no schedule-setup ask")
	}
	if result == nil || !strings.Contains(result.Content, "setup: not set up; the owner did not answer before the run stopped") {
		t.Fatalf("result = %+v, want not set up, unanswered", result)
	}
	if stop, _ := sess.StopReason(); stop != session.StopCancelled {
		t.Fatalf("stop = %q, want cancelled", stop)
	}
	if status, _, _ := mgr.ScheduleSetupStatus(context.Background(), "nightly"); status.State == port.ScheduleSetupSetUp {
		t.Fatal("an unanswered ask set the schedule up")
	}
}

// TestScheduleSetupAsk_SetupUnavailable pins the unchanged path: a host that
// cannot set schedules up never asks, and the result carries no setup line.
func TestScheduleSetupAsk_SetupUnavailable(t *testing.T) {
	t.Parallel()
	for _, mgr := range []port.ScheduleManager{newSetupScheduleManager(false), newStubScheduleManager()} {
		asks, _, result := setupRun(t, setupEngine(mgr, true, nil), true, func(*agent.Run, session.PendingAsk) {
			t.Error("asked where setup is unavailable")
		})
		if len(asks) != 0 || result.IsError || strings.Contains(result.Content, "setup:") {
			t.Fatalf("asks %d, result %+v: want no ask and no setup line", len(asks), result)
		}
	}
}

// TestScheduleSetupAsk_PlanModeWrapperAsksSerially pins that the plan-mode
// variant, which plan mode advertises as read-only, still dispatches serially
// so its create may pause the session, and asks like the base tool.
func TestScheduleSetupAsk_PlanModeWrapperAsksSerially(t *testing.T) {
	t.Parallel()
	mgr := newSetupScheduleManager(true)
	wrapped := agent.NewPlanAwareScheduleTool(agent.NewScheduleTool(mgr), mgr)
	if _, ok := wrapped.(tool.DispatchSerial); !ok {
		t.Fatal("the plan-mode Schedule tool is not DispatchSerial; its ask could surface from a parallel read batch")
	}
	wrap := func(base tool.Tool) tool.Tool { return agent.NewPlanAwareScheduleTool(base, mgr) }
	asks, _, result := setupRun(t, setupEngine(mgr, true, wrap), true, func(run *agent.Run, ask session.PendingAsk) {
		mgr.setUp(ask.ScheduleSetup.Name, ask.ScheduleSetup.Digest)
		_ = run.Approve(ask.AskID, session.VerdictAllowOnce)
	})
	if len(asks) != 1 || !strings.Contains(result.Content, "setup: set up") {
		t.Fatalf("asks %d, result %q: want one ask and set up", len(asks), result.Content)
	}
}

// TestScheduleSetupAsk_ModelCannotApprove pins that the model has no path to
// approve or set up a schedule: the Schedule tool has no such verb, its
// arguments cannot name a digest or an answer, and without the owner's answer
// the schedule is never set up. The ask itself resolves only through the
// run's client controls (Run.Approve / ResolveOrdinaryAsk), which no tool
// reaches.
func TestScheduleSetupAsk_ModelCannotApprove(t *testing.T) {
	t.Parallel()
	mgr := newSetupScheduleManager(true)
	st := agent.NewScheduleTool(mgr)
	for _, verb := range []string{"setup", "set_up", "approve", "renew"} {
		res, err := st.Execute(context.Background(), scheduleCall(t, `{"verb":"`+verb+`","name":"nightly"}`), agent.MemEnv("/ws"))
		if err != nil || !res.IsError || !strings.Contains(res.Content, "unknown verb") {
			t.Fatalf("verb %q = (%v, %+v), want an unknown-verb error", verb, err, res)
		}
	}
	if strings.Contains(string(st.Spec().Schema), "digest") || strings.Contains(string(st.Spec().Schema), "approve") {
		t.Fatal("the Schedule schema lets the model name a digest or an approval")
	}

	// A create whose arguments claim an approval is still only a create: with
	// no client to ask, nothing is set up.
	res, err := st.Execute(context.Background(), scheduleCall(t, `{"verb":"create","name":"self","prompt":"p","cron":"0 9 * * *","approved":true,"digest":"digest-1-self"}`), agent.MemEnv("/ws"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError && !strings.Contains(res.Content, "setup: not set up") {
		t.Fatalf("create claiming approval = %+v, want rejected or not set up", res)
	}
	if mgr.state["self"] == port.ScheduleSetupSetUp {
		t.Fatal("the model's arguments set a schedule up")
	}
}

// TestScheduleSetupAsk_ResumeAfterRestart pins an ask restored from a store:
// the schedule already exists, so the resumed call never creates it again, and
// its result is the setup status read now.
func TestScheduleSetupAsk_ResumeAfterRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		setUp   bool
		verdict session.ApprovalVerdict
		want    string
	}{
		{name: "approved and set up", setUp: true, verdict: session.VerdictAllowOnce, want: "setup: set up; its owner approved it"},
		{name: "declined", verdict: session.VerdictDeny, want: "setup: not set up; its owner declined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mgr := newSetupScheduleManager(true)
			if _, err := mgr.CreateSchedule(context.Background(), port.ScheduleSpec{Name: "nightly"}); err != nil {
				t.Fatal(err)
			}
			mgr.created = nil
			if tc.setUp {
				mgr.setUp("nightly", "digest-1-nightly")
			}
			call := toolCall("c1", agent.ScheduleToolName, setupCreateArgs)
			env := agent.MemEnv("/ws")
			sess := session.New("restored", session.ModeDefault, env.Ref(), session.Limits{MaxTurns: 3}, time.Now())
			if err := sess.BeginTurn(); err != nil {
				t.Fatal(err)
			}
			if err := sess.RecordAssistant(session.NewAssistantMessage("", "", []session.ToolCall{call})); err != nil {
				t.Fatal(err)
			}
			const askID = "restored:0:c1:r1"
			if err := sess.PauseForApproval(session.PendingAsk{
				AskID: askID, Tool: call.Name, Args: call.Args, Call: call.ID, Origin: session.ApprovalOriginScheduleSetup,
				ScheduleSetup: &session.ScheduleSetupPendingScope{Name: "nightly", Digest: "digest-1-nightly"},
			}); err != nil {
				t.Fatal(err)
			}
			cat := tool.NewCatalog()
			cat.MustRegister(agent.NewScheduleTool(mgr))
			eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("done")), Catalog: cat, Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Interactive: true})
			var result session.ToolResult
			for ev := range eng.ResumeApproval(context.Background(), sess, env, askID, tc.verdict).Events() {
				if ev.Type == session.EvToolResult && ev.ToolResult != nil {
					result = *ev.ToolResult
				}
			}
			if !strings.Contains(result.Content, tc.want) {
				t.Fatalf("result = %+v, want %q", result, tc.want)
			}
			if len(mgr.created) != 0 {
				t.Fatalf("resume created %d schedules, want none", len(mgr.created))
			}
		})
	}
}

// TestScheduleSetupAsk_ResumeMatchesTheAsksCall pins that a restored ask
// settles the call it was raised for when one assistant message holds two
// Schedule creates: weekly's result lands on weekly's call, never on
// nightly's, which shares the tool name.
func TestScheduleSetupAsk_ResumeMatchesTheAsksCall(t *testing.T) {
	t.Parallel()
	mgr := newSetupScheduleManager(true)
	for _, name := range []string{"nightly", "weekly"} {
		if _, err := mgr.CreateSchedule(context.Background(), port.ScheduleSpec{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	mgr.created = nil
	mgr.setUp("weekly", "digest-1-weekly")
	nightly := toolCall("c1", agent.ScheduleToolName, setupCreateArgs)
	weekly := toolCall("c2", agent.ScheduleToolName, `{"verb":"create","name":"weekly","prompt":"report","cron":"0 9 * * 1"}`)
	env := agent.MemEnv("/ws")
	sess := session.New("restored", session.ModeDefault, env.Ref(), session.Limits{MaxTurns: 3}, time.Now())
	if err := sess.BeginTurn(); err != nil {
		t.Fatal(err)
	}
	if err := sess.RecordAssistant(session.NewAssistantMessage("", "", []session.ToolCall{nightly, weekly})); err != nil {
		t.Fatal(err)
	}
	const askID = "restored:1:c2:r1"
	if err := sess.PauseForApproval(session.PendingAsk{
		AskID: askID, Tool: weekly.Name, Args: weekly.Args, Call: weekly.ID, Origin: session.ApprovalOriginScheduleSetup,
		ScheduleSetup: &session.ScheduleSetupPendingScope{Name: "weekly", Digest: "digest-1-weekly"},
	}); err != nil {
		t.Fatal(err)
	}
	cat := tool.NewCatalog()
	cat.MustRegister(agent.NewScheduleTool(mgr))
	eng := agent.NewEngine(agent.Deps{LLM: mockllm.New(mockllm.TextTurn("done")), Catalog: cat, Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil), Interactive: true})
	results := map[session.ToolCallID]session.ToolResult{}
	for ev := range eng.ResumeApproval(context.Background(), sess, env, askID, session.VerdictAllowOnce).Events() {
		if ev.Type == session.EvToolResult && ev.ToolResult != nil {
			results[ev.ToolResult.CallID] = *ev.ToolResult
		}
	}
	if got := results["c2"]; got.IsError || !strings.Contains(got.Content, `"weekly"`) || !strings.Contains(got.Content, "setup: set up; its owner approved it") {
		t.Fatalf("weekly's call = %+v, want its own set-up result", got)
	}
	if got := results["c1"]; strings.Contains(got.Content, "weekly") {
		t.Fatalf("nightly's call = %+v, carries weekly's result", got)
	}
	if len(mgr.created) != 0 {
		t.Fatalf("resume created %d schedules, want none", len(mgr.created))
	}
}

// TestScheduleSetupAsk_ScopeRequired pins that a restored schedule-setup ask
// without its schedule fails closed rather than resolving.
func TestScheduleSetupAsk_ScopeRequired(t *testing.T) {
	t.Parallel()
	ask := session.PendingAsk{AskID: "a", Origin: session.ApprovalOriginScheduleSetup}
	if err := agent.ValidateApprovalResolution(ask, agent.ApprovalResolution{AskID: "a", Verdict: session.VerdictAllowOnce}); err == nil {
		t.Fatal("a schedule-setup ask without its schedule validated")
	}
	ask.ScheduleSetup = &session.ScheduleSetupPendingScope{Name: "n", Digest: "d"}
	if err := agent.ValidateApprovalResolution(ask, agent.ApprovalResolution{AskID: "a", Verdict: session.VerdictAllowOnce}); err != nil {
		t.Fatalf("a complete schedule-setup ask did not validate: %v", err)
	}
	perm := session.PendingAsk{AskID: "a", Origin: session.ApprovalOriginPermission, ScheduleSetup: ask.ScheduleSetup}
	if err := agent.ValidateApprovalResolution(perm, agent.ApprovalResolution{AskID: "a", Verdict: session.VerdictAllowOnce}); err == nil {
		t.Fatal("a permission ask carrying a schedule validated")
	}
}
