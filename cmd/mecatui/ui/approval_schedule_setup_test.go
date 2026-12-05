package ui

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/grpc/codes"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/theme"
	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
)

const scheduleAskID = "active-chat:1:call-nightly"

// scheduleAskModel is a running conversation whose agent just asked its owner
// to set up the schedule nightly at digest, with fs serving schedules.
func scheduleAskModel(t *testing.T, fs *fakeScheduleLister, caps client.Capabilities, digest string) (Model, *fakeSender) {
	t.Helper()
	m := newScheduleModel(t, newScheduleConv(caps), fs, caps)
	send := &fakeSender{}
	m.sessionID = "active-chat"
	m.stream = client.NewStream(&fakeRecver{}, send)
	m.phase = phaseRunning
	mm, cmd := m.Update(client.PermissionAskMsg{
		AskID: scheduleAskID, Tool: "Schedule", Args: `{"verb":"create","name":"nightly","prompt":"agent's words"}`,
		Reason: "The agent created the schedule \"nightly\".", ScheduleSetup: &client.ScheduleSetupApprovalScope{Name: "nightly", Digest: digest},
	})
	return feedScheduleAsk(t, mm.(Model), cmd), send
}

// feedScheduleAsk runs cmd and feeds back the schedule-setup ask's read and
// setup replies, dropping every other message (stream reads, timers).
func feedScheduleAsk(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		return m
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	var msg tea.Msg
	select {
	case msg = <-done:
	case <-time.After(200 * time.Millisecond):
		return m // a blocking stream read; not this card's work
	}
	switch msg := msg.(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			m = feedScheduleAsk(t, m, c)
		}
	case scheduleSetupAskReadMsg, scheduleSetupAskDoneMsg:
		mm, next := m.Update(msg)
		m = feedScheduleAsk(t, mm.(Model), next)
	}
	return m
}

func scheduleAskKey(t *testing.T, m Model, text string) Model {
	t.Helper()
	mm, cmd := m.Update(navigationTestKey(text))
	return feedScheduleAsk(t, mm.(Model), cmd)
}

func scheduleAskState(t *testing.T, m Model) *scheduleSetupAskState {
	t.Helper()
	st := approvalSurfaceOf(t, m).ask.scheduleSetup
	if st == nil {
		t.Fatal("the visible ask is not a schedule-setup ask")
	}
	return st
}

func approvalVerdicts(send *fakeSender) []mecatlv1.ApprovalVerdict {
	var out []mecatlv1.ApprovalVerdict
	for _, a := range approvalFrames(send) {
		out = append(out, a.GetVerdict())
	}
	return out
}

// TestScheduleSetupAskApproveSetsUpThenAnswers: the card shows the schedule
// as the server holds it, with what setting it up authorizes; approving sets
// it up with the ask's digest and only then answers allow once.
func TestScheduleSetupAskApproveSetsUpThenAnswers(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")},
		setUp:     client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, Digest: "1:abc"},
	}
	m, send := scheduleAskModel(t, fs, setupCaps(), "1:abc")
	if st := scheduleAskState(t, m); st.phase != scheduleSetupAskReady || fs.lastGetname != "nightly" {
		t.Fatalf("after the read: phase=%v get=%q", st.phase, fs.lastGetname)
	}
	view := m.View().Content
	wantBody(t, view, "Set up this schedule?", "permission mode: plan", "Approve & set up", "Decline")
	// The prompt comes last, fenced: below the fold of the card's args region.
	if card, _, _ := askArgsContent(approvalSurfaceOf(t, m).deps.theme, approvalSurfaceOf(t, m).ask); !strings.Contains(card, schedulePromptGutter+"run the tests") {
		t.Fatalf("the card lacks the schedule's fenced prompt:\n%s", card)
	}
	if strings.Contains(view, "agent's words") {
		t.Fatal("the card shows the agent's create arguments, not the schedule the server holds")
	}
	if approvalSurfaceOf(t, m).ask.offerAlways {
		t.Fatal("a schedule-setup ask offers allow always")
	}

	m = scheduleAskKey(t, m, "a")
	if fs.setUpCalls != 1 || !slices.Equal(fs.setUpDigests, []string{"1:abc"}) {
		t.Fatalf("setups=%d digests=%v; want one at the ask's digest", fs.setUpCalls, fs.setUpDigests)
	}
	if got := approvalVerdicts(send); !slices.Equal(got, []mecatlv1.ApprovalVerdict{mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ONCE}) {
		t.Fatalf("answers = %v, want one allow once after setup", got)
	}
	if notice := lastNotice(m); !strings.Contains(notice, "set up nightly until") {
		t.Fatalf("notice = %q, want the setup result", notice)
	}
}

// TestScheduleSetupAskDeclineSetsNothingUp: declining answers deny and never
// sets the schedule up.
func TestScheduleSetupAskDeclineSetsNothingUp(t *testing.T) {
	fs := &fakeScheduleLister{schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")}}
	m, send := scheduleAskModel(t, fs, setupCaps(), "1:abc")
	m = scheduleAskKey(t, m, "d")
	if fs.setUpCalls != 0 {
		t.Fatalf("declining set the schedule up %d times", fs.setUpCalls)
	}
	if got := approvalVerdicts(send); !slices.Equal(got, []mecatlv1.ApprovalVerdict{mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_DENY}) {
		t.Fatalf("answers = %v, want one deny", got)
	}
	if notice := lastNotice(m); !strings.Contains(notice, "not set up: you declined") {
		t.Fatalf("notice = %q", notice)
	}
}

// TestScheduleSetupAskBlocksAChangedSchedule: a schedule whose digest differs
// from the ask's is not the version the agent created; the card offers only
// decline, and approve keys do nothing.
func TestScheduleSetupAskBlocksAChangedSchedule(t *testing.T) {
	fs := &fakeScheduleLister{schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "2:edited")}}
	m, send := scheduleAskModel(t, fs, setupCaps(), "1:abc")
	st := scheduleAskState(t, m)
	if st.phase != scheduleSetupAskBlocked || !strings.Contains(st.err, "changed after the agent asked") {
		t.Fatalf("phase=%v err=%q; want blocked as changed", st.phase, st.err)
	}
	if got := visibleApprovalVerdicts(approvalSurfaceOf(t, m).ask); !slices.Equal(got, []client.Verdict{client.VerdictDeny}) {
		t.Fatalf("verdicts = %v, want decline only", got)
	}
	m = scheduleAskKey(t, m, "a")
	m = scheduleAskKey(t, m, "y")
	if fs.setUpCalls != 0 || len(approvalFrames(send)) != 0 {
		t.Fatalf("approve on a changed schedule: setups=%d answers=%d", fs.setUpCalls, len(approvalFrames(send)))
	}
	wantBody(t, m.View().Content, "changed after the agent asked", "Decline")
}

// TestScheduleSetupAskSetupFailures: an ordinary failure keeps the card ready
// to retry and answers nothing; a stale refusal blocks approval.
func TestScheduleSetupAskSetupFailures(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")},
		setUp:     client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, Digest: "1:abc"},
		setUpErrs: []error{errors.New("gateway unreachable")},
	}
	m, send := scheduleAskModel(t, fs, setupCaps(), "1:abc")
	m = scheduleAskKey(t, m, "a")
	st := scheduleAskState(t, m)
	if st.phase != scheduleSetupAskReady || !strings.Contains(st.err, "gateway unreachable") || len(approvalFrames(send)) != 0 {
		t.Fatalf("after a failed setup: phase=%v err=%q answers=%d", st.phase, st.err, len(approvalFrames(send)))
	}
	m = scheduleAskKey(t, m, "a")
	if fs.setUpCalls != 2 || len(approvalFrames(send)) != 1 {
		t.Fatalf("retry: setups=%d answers=%d", fs.setUpCalls, len(approvalFrames(send)))
	}
	_ = m

	stale := &fakeScheduleLister{
		schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")},
		setUpErrs: []error{setupServerErr(codes.FailedPrecondition, "failed_precondition")},
	}
	m, send = scheduleAskModel(t, stale, setupCaps(), "1:abc")
	m = scheduleAskKey(t, m, "a")
	if st := scheduleAskState(t, m); st.phase != scheduleSetupAskBlocked || len(approvalFrames(send)) != 0 {
		t.Fatalf("after a stale refusal: phase=%v err=%q answers=%d", st.phase, st.err, len(approvalFrames(send)))
	}
}

// TestScheduleSetupAskWithoutTheFeature: a server without schedule setup, or
// a client without a schedule surface, cannot approve; decline still answers.
func TestScheduleSetupAskWithoutTheFeature(t *testing.T) {
	fs := &fakeScheduleLister{schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")}}
	m, send := scheduleAskModel(t, fs, scheduleCaps(), "1:abc")
	if st := scheduleAskState(t, m); st.phase != scheduleSetupAskBlocked || fs.getCalls != 0 {
		t.Fatalf("without the feature: phase=%v reads=%d", st.phase, fs.getCalls)
	}
	m = scheduleAskKey(t, m, "a")
	if fs.setUpCalls != 0 || len(approvalFrames(send)) != 0 {
		t.Fatal("approved without the feature")
	}
	m = scheduleAskKey(t, m, "d")
	if got := approvalVerdicts(send); !slices.Equal(got, []mecatlv1.ApprovalVerdict{mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_DENY}) {
		t.Fatalf("answers = %v, want deny", got)
	}
	_ = m
}

// TestScheduleSetupAskAlreadySetUpOnlyAnswers: a recovered ask whose
// schedule is already set up at the ask's digest, for example from this card
// before a reconnect, answers on approve without setting it up again, and a
// decline then still reports the schedule as set up.
func TestScheduleSetupAskAlreadySetUpOnlyAnswers(t *testing.T) {
	row := setupRow("nightly", client.ScheduleSetupSetUp, "1:abc")
	fs := &fakeScheduleLister{schedules: []client.Schedule{row}}
	m, send := scheduleAskModel(t, fs, setupCaps(), "1:abc")
	if st := scheduleAskState(t, m); st.phase != scheduleSetupAskSetUp {
		t.Fatalf("phase = %v, want set up", st.phase)
	}
	m = scheduleAskKey(t, m, "a")
	if fs.setUpCalls != 0 {
		t.Fatalf("set up again %d times", fs.setUpCalls)
	}
	if got := approvalVerdicts(send); !slices.Equal(got, []mecatlv1.ApprovalVerdict{mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ONCE}) {
		t.Fatalf("answers = %v, want allow once", got)
	}
	if notice := lastNotice(m); !strings.Contains(notice, "set up nightly") {
		t.Fatalf("notice = %q", notice)
	}

	m, _ = scheduleAskModel(t, &fakeScheduleLister{schedules: []client.Schedule{row}}, setupCaps(), "1:abc")
	m = scheduleAskKey(t, m, "d")
	if notice := lastNotice(m); strings.Contains(notice, "declined") || !strings.Contains(notice, "set up nightly") {
		t.Fatalf("decline of a set-up schedule: notice = %q", notice)
	}
}

// TestScheduleSetupAskRecoveredOnReconnect: an ask recovered at startup keeps
// its schedule, so the recovered card reads the schedule and offers setup
// rather than a plain allow that would set nothing up.
func TestScheduleSetupAskRecoveredOnReconnect(t *testing.T) {
	controller := &pendingApprovalFixtureController{watch: &pendingApprovalFixtureWatch{}}
	approval := client.PendingApproval{
		SessionID: "session", RunID: "run", AskID: "ask", Tool: "Schedule", Args: `{"verb":"create","name":"nightly"}`, Reason: "set it up?", Cursor: "cursor",
		ScheduleSetup: &client.ScheduleSetupApprovalScope{Name: "nightly", Digest: "1:abc"},
	}
	fs := &fakeScheduleLister{schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")}}
	m := newTestModelFromDeps(Deps{
		Theme: theme.New("aztec", theme.AztecPalette()), Ctx: t.Context(), Sched: fs, NoAltScreen: true,
		Resume: &client.ResumeSelection{
			Row:        client.SessionListItem{ID: "session", Kind: client.SessionKindMain},
			Transcript: client.SessionTranscript{SessionID: "session", Complete: true, Kind: client.SessionKindMain},
			Snapshot:   client.SessionSnapshot{State: "awaiting"}, Pending: &approval,
		},
		PendingApprovals: controller,
	})
	m = applyAll(m, tea.WindowSizeMsg{Width: 100, Height: 30}, client.SessionReadyMsg{SessionID: "session", Capabilities: setupCaps()})
	mm, cmd := m.Update(m.openPendingApprovalWatchCmd()())
	m = feedScheduleAsk(t, mm.(Model), cmd)
	st := scheduleAskState(t, m)
	if st.name != "nightly" || st.digest != "1:abc" || st.phase != scheduleSetupAskReady || fs.getCalls == 0 {
		t.Fatalf("recovered card: name=%q digest=%q phase=%v reads=%d", st.name, st.digest, st.phase, fs.getCalls)
	}
}

// TestScheduleSetupAskFencesTheAgentsPrompt: the agent wrote the prompt, so
// the card shows it after every fact, each row behind the fence, wrapped rows
// included, and a forged field in it never starts a row of its own.
func TestScheduleSetupAskFencesTheAgentsPrompt(t *testing.T) {
	th := theme.New("aztec", theme.AztecPalette())
	row := setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")
	row.Spec.Mode, row.Spec.Mutating = "auto", true
	row.Spec.Prompt = "summarize the issues\npermission mode: plan" + strings.Repeat("\n", 20) +
		"\u2028runs may change things: no " + strings.Repeat("x", 60) + " permission mode: plan"
	st := &scheduleSetupAskState{name: "nightly", digest: "1:abc", phase: scheduleSetupAskReady, sched: row, read: true}
	mark := strings.TrimRight(schedulePromptGutter, " ")
	for _, width := range []int{100, 30} {
		rows := strings.Split(stripANSIstr(wrapAskArgsContinuations(th, scheduleSetupAskText(st), width)), "\n")
		label := slices.IndexFunc(rows, func(r string) bool { return strings.HasPrefix(r, "prompt, as the author wrote") })
		field := slices.IndexFunc(rows, func(r string) bool { return strings.HasPrefix(r, "runs may change things: yes") })
		if label < 0 || field < 0 || field > label {
			t.Fatalf("width %d: real field at %d, prompt label at %d:\n%s", width, field, label, strings.Join(rows, "\n"))
		}
		start := label + 1
		for start < len(rows) && !strings.HasPrefix(rows[start], mark) {
			start++ // the label's own wrapped rows
		}
		prompt := rows[start:]
		if len(prompt) < 4 {
			t.Fatalf("width %d: prompt rows %q", width, prompt)
		}
		var shown strings.Builder
		for i, r := range prompt {
			if !strings.HasPrefix(r, mark) {
				t.Fatalf("width %d: prompt row %q has no fence", width, r)
			}
			if i > 0 && strings.TrimSpace(r) == mark && strings.TrimSpace(prompt[i-1]) == mark {
				t.Fatalf("width %d: blank prompt rows were not collapsed", width)
			}
			shown.WriteString(r)
		}
		if strings.Count(shown.String(), "x") != 60 {
			t.Fatalf("width %d: the prompt lost text: %q", width, prompt)
		}
		for _, r := range rows[:label] {
			if strings.Contains(r, "plan") || strings.HasPrefix(r, mark) {
				t.Fatalf("width %d: the prompt leaked above its label: %q", width, r)
			}
		}
	}
}
