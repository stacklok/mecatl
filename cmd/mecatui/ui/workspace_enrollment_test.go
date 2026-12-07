package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/ui/internal/scrollback"
)

func TestWorkspaceEnrollmentIsNonBlocking(t *testing.T) {
	control := &workspaceEnrollmentControlFake{connect: client.WorkspaceEnrollment{
		ID: "bundle-1", Status: client.WorkspaceEnrollmentPending, RequiredServices: 2,
		PresentationURL: "https://provider-private.example/callback?token=token-canary",
	}}
	m := New(Deps{Ctx: context.Background(), WorkspaceEnrollment: control, OpenURL: func(context.Context, string) error { return nil }})
	m = applyAll(m, tea.WindowSizeMsg{Width: 100, Height: 30}, client.SessionReadyMsg{
		SessionID: "session-1", Capabilities: client.Capabilities{WorkspaceEnrollment: true},
	})

	if m.phase != phaseIdle || m.modal != nil || !m.prompt.Focused() {
		t.Fatalf("opening an enrollment session must remain promptable: phase=%v modal=%T focused=%t", m.phase, m.modal, m.prompt.Focused())
	}
	if !strings.Contains(m.workspaceEnrollmentNotice, "/mcp-refresh") {
		t.Fatalf("workspaceEnrollmentNotice = %q, want /mcp-refresh", m.workspaceEnrollmentNotice)
	}
	if got := stripANSIstr(m.idleFooterLeft()); !strings.Contains(got, "/mcp-refresh") {
		t.Fatalf("footer-left = %q, want enrollment notice", got)
	}

	mm, cmd := m.runToolsConnect()
	m = mm.(Model)
	if cmd == nil {
		t.Fatal("/tools-connect returned no command")
	}
	mm, presentationCmd := m.Update(cmd())
	m = mm.(Model)
	if presentationCmd == nil {
		t.Fatal("pending enrollment did not request browser presentation")
	}
	m = applyAll(m, presentationCmd())
	if control.connectCalls != 1 || m.enrollment.ID != "bundle-1" {
		t.Fatalf("connect calls/state = %d/%+v", control.connectCalls, m.enrollment)
	}
	if got := stripANSIstr(m.idleFooterLeft()); !strings.Contains(got, "notified when connected") {
		t.Fatalf("footer-left after a pending connect = %q, want automatic completion notice", got)
	}
	if got := stripANSIstr(m.idleFooterLeft()); strings.Contains(got, "https://") || strings.Contains(got, "token-canary") {
		t.Fatalf("footer rendered private presentation data: %s", got)
	}
	if got := fmt.Sprintf("%+v", m.enrollment); strings.Contains(got, "https://") || strings.Contains(got, "token-canary") {
		t.Fatalf("enrollment state retained private presentation data: %s", got)
	}
}

// TestWorkspaceEnrollmentUserCopy covers the concise user-facing states around
// /tools-connect so each remedy stays tied to its actual condition.
func TestWorkspaceEnrollmentUserCopy(t *testing.T) {
	if got := builtinCommands(client.Capabilities{WorkspaceEnrollment: true}, wiredCollaborators{Workspace: true}); !hasBuiltinDescription(got, "tools-connect", "deprecated alias for /mcp-refresh") {
		t.Fatalf("/tools-connect built-in = %#v, want deprecated broker alias", got)
	}

	for _, tc := range []struct {
		name, want string
		setup      func() Model
	}{
		{"unavailable", "cannot be connected on this server", func() Model { return New(Deps{Ctx: context.Background()}) }},
		{"no session", "no active session", func() Model {
			return New(Deps{Ctx: context.Background(), WorkspaceEnrollment: &workspaceEnrollmentControlFake{}})
		}},
		{"busy", "already connecting", func() Model {
			m := New(Deps{Ctx: context.Background(), WorkspaceEnrollment: &workspaceEnrollmentControlFake{}})
			m.sessionID = "session-1"
			m.phase = phaseIdle
			m.enrollment.busy = true
			return m
		}},
		{"non-idle", "before sending a prompt", func() Model {
			m := New(Deps{Ctx: context.Background(), WorkspaceEnrollment: &workspaceEnrollmentControlFake{}})
			m.sessionID = "session-1"
			m.phase = phaseRunning
			return m
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.setup()
			mm, cmd := m.runToolsConnect()
			m = mm.(Model)
			if cmd != nil || !strings.Contains(m.workspaceEnrollmentNotice, tc.want) {
				t.Fatalf("notice = %q, command=%v; want %q", m.workspaceEnrollmentNotice, cmd != nil, tc.want)
			}
		})
	}

	if terminal, _, got := terminalWorkspaceEnrollmentNotice(client.WorkspaceEnrollmentDenied); !terminal || !strings.Contains(got, "declined") || !strings.Contains(got, "/mcp-refresh") {
		t.Fatalf("denied notice = terminal:%t copy:%q", terminal, got)
	}
	if got := friendlyWorkspaceEnrollmentRejection(enginePendingRefusal); !strings.Contains(got, "enable protected tools") || !strings.Contains(got, "/mcp-refresh") {
		t.Fatalf("rejection = %q", got)
	}
	for _, phrase := range []string{"timed out", "uncertain", "/clear", "/mcp-refresh"} {
		if !strings.Contains(workspaceEnrollmentTimeoutNotice, phrase) {
			t.Fatalf("timeout notice missing %q: %q", phrase, workspaceEnrollmentTimeoutNotice)
		}
	}
}

func hasBuiltinDescription(builtins []builtin, name, want string) bool {
	for _, b := range builtins {
		if b.name == name {
			return strings.Contains(b.desc, want)
		}
	}
	return false
}

func TestWorkspaceEnrollmentConnectedRechecksAndResubmitsOnce(t *testing.T) {
	control := &workspaceEnrollmentControlFake{connect: client.WorkspaceEnrollment{
		ID: "bundle-1", Status: client.WorkspaceEnrollmentPending, PresentationURL: "https://authorization.example/",
	}}
	m, send := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m.deps.WorkspaceEnrollment = control
	m.deps.OpenURL = func(context.Context, string) error { return nil }
	m.pendingInitialPrompt = "list my open pull requests"

	mm, cmd := m.runToolsConnect()
	m = mm.(Model)
	mm, presentationCmd := m.Update(cmd())
	m = mm.(Model)
	mm, _ = m.Update(presentationCmd())
	m = mm.(Model)
	control.connect = client.WorkspaceEnrollment{ID: "bundle-1", Status: client.WorkspaceEnrollmentConnected}

	mm, finalizeCmd := m.applyWorkspaceEnrollmentPollTick(workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen})
	m = mm.(Model)
	mm, finalizeCmd = m.Update(finalizeCmd())
	m = mm.(Model)
	if control.connectCalls != 2 || m.enrollment.ID != "" || m.workspaceEnrollmentNotice != "" {
		t.Fatalf("connected recheck did not finalize: calls=%d enrollment=%+v notice=%q", control.connectCalls, m.enrollment, m.workspaceEnrollmentNotice)
	}
	if m.pendingInitialPrompt != "" {
		t.Fatalf("pendingInitialPrompt not consumed: %q", m.pendingInitialPrompt)
	}
	runBatchLeaves(finalizeCmd)
	if got := promptTexts(send); len(got) != 1 || got[0] != "list my open pull requests" {
		t.Fatalf("resubmitted prompts = %v", got)
	}

	m.phase = phaseIdle
	mm, cmd = m.runToolsConnect()
	m = mm.(Model)
	m = applyAll(m, cmd())
	if got := promptTexts(send); len(got) != 1 {
		t.Fatalf("connected recheck resubmitted more than once: %v", got)
	}
}

// enginePendingRefusal is the engine's refusal of a prompt while the workspace
// enrollment is pending, as a run result carries it. internal/adapter/server's
// TestPromptWhileEnrollmentIsPendingIsRefusedWithTheTextTheTUIMatches pins the
// text against a real run.
const enginePendingRefusal = "agent: record user prompt: session: illegal transition: RecordUserPrompt while workspace enrollment is pending"

// submitWhilePending submits text in a session whose enrollment this client
// tracks as pending, and delivers the engine's refusal as the run result.
func submitWhilePending(t *testing.T, text string) (Model, *fakeSender) {
	t.Helper()
	m, send := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending}
	m = typeText(t, m, text)
	mm, _ := m.submitPrompt()
	m = mm.(Model)
	mm, _ = m.applyResult(client.ResultMsg{Stop: stopError, Error: enginePendingRefusal})
	return mm.(Model), send
}

func connectedEnrollment(m Model) (Model, tea.Cmd) {
	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: "check", sessionID: m.sessionID, targetEnrollmentID: "bundle-1",
		result: client.WorkspaceEnrollment{ID: "bundle-1", Status: client.WorkspaceEnrollmentConnected},
	})
	return mm.(Model), cmd
}

func TestPromptRefusedWhilePendingIsHeldAndSentOnConnect(t *testing.T) {
	m, send := submitWhilePending(t, "list PRs")
	if got := m.pendingInitialPrompt; got != "list PRs" || !m.promptHeldForEnrollment {
		t.Fatalf("held prompt = %q (held %t)", got, m.promptHeldForEnrollment)
	}
	if !strings.Contains(m.workspaceEnrollmentNotice, "waiting for workspace tools to connect") {
		t.Fatalf("notice = %q", m.workspaceEnrollmentNotice)
	}
	for _, block := range m.conv.testBlocks() {
		if got := testCardText(block); strings.Contains(got, "illegal transition") || strings.Contains(got, "list PRs") {
			t.Fatalf("transcript still shows the refused prompt or the raw engine error: %q", got)
		}
	}

	m, cmd := connectedEnrollment(m)
	runBatchLeaves(cmd)
	if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
		t.Fatalf("held prompt not consumed: %q", m.pendingInitialPrompt)
	}
	if got := promptTexts(send); len(got) != 1 || got[0] != "list PRs" {
		t.Fatalf("sent prompts = %v, want the held prompt once", got)
	}
}

func TestHeldPromptIsReleasedToTheDraftWhenTheEnrollmentIsCancelled(t *testing.T) {
	m, send := submitWhilePending(t, "list PRs")
	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: "cancel", sessionID: m.sessionID, targetEnrollmentID: "bundle-1",
		result: client.WorkspaceEnrollment{ID: "bundle-1", Status: client.WorkspaceEnrollmentCancelled},
	})
	m = mm.(Model)
	runBatchLeaves(cmd)
	if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
		t.Fatalf("cancel kept the held prompt: %q", m.pendingInitialPrompt)
	}
	if got := m.prompt.Value(); got != "list PRs" {
		t.Fatalf("draft = %q, want the released prompt", got)
	}
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("cancel sent the prompt: %v", got)
	}
}

func TestHeldPromptDoesNotOverwriteANewerDraft(t *testing.T) {
	m, send := submitWhilePending(t, "original")
	m.prompt.Rewrite("newer draft")
	m, cmd := connectedEnrollment(m)
	runBatchLeaves(cmd)
	if got := m.prompt.Value(); got != "newer draft" {
		t.Fatalf("draft = %q", got)
	}
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("a held prompt replaced the draft and was sent: %v", got)
	}
	blocks := m.conv.testBlocks()
	if got := testCardText(blocks[len(blocks)-1]); !strings.Contains(got, "prompt not sent") || !strings.Contains(got, "original") {
		t.Fatalf("error block = %q, want the held text reported", got)
	}
}

func TestPromptRefusedWithoutATrackedEnrollmentIsReportedNotHeld(t *testing.T) {
	m, _ := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m = typeText(t, m, "list PRs")
	mm, _ := m.submitPrompt()
	m = mm.(Model)
	mm, _ = m.applyResult(client.ResultMsg{Stop: stopError, Error: enginePendingRefusal})
	m = mm.(Model)
	if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
		t.Fatalf("held a prompt nothing would release: %q", m.pendingInitialPrompt)
	}
	if got := testCardText(m.conv.testBlocks()[len(m.conv.testBlocks())-1]); !strings.Contains(got, "/mcp-refresh") {
		t.Fatalf("error block = %q, want the /mcp-refresh hint", got)
	}
}

// The poll's connected reply can land before the refused run's result.
func TestRefusalAfterTheEnrollmentConnectedSendsThePromptOnce(t *testing.T) {
	m, send := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending}
	m = typeText(t, m, "list PRs")
	mm, _ := m.submitPrompt()
	m = mm.(Model)
	m, cmd := connectedEnrollment(m)
	runBatchLeaves(cmd)
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("sent before the refusal: %v", got)
	}

	mm, cmd = m.applyResult(client.ResultMsg{Stop: stopError, Error: enginePendingRefusal})
	m = mm.(Model)
	runBatchLeaves(cmd)
	if got := promptTexts(send); len(got) != 1 || got[0] != "list PRs" {
		t.Fatalf("sent prompts = %v, want the prompt once", got)
	}
	if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
		t.Fatalf("a held prompt is left: %q", m.pendingInitialPrompt)
	}

	// A second refusal of the resent prompt is reported and the prompt kept in
	// the draft, not sent again.
	mm, cmd = m.applyResult(client.ResultMsg{Stop: stopError, Error: enginePendingRefusal})
	m = mm.(Model)
	runBatchLeaves(cmd)
	if got := promptTexts(send); len(got) != 1 {
		t.Fatalf("a second refusal sent again: %v", got)
	}
	if got := m.prompt.Value(); got != "list PRs" {
		t.Fatalf("draft = %q, want the prompt kept", got)
	}
}

func TestHeldPromptNoticeSurvivesTheNextPoll(t *testing.T) {
	m, _ := submitWhilePending(t, "list PRs")
	m.enrollment.presentationDelivered = true
	mm, _ := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: "check", sessionID: m.sessionID, targetEnrollmentID: "bundle-1",
		result: client.WorkspaceEnrollment{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending},
	})
	m = mm.(Model)
	if !strings.Contains(m.workspaceEnrollmentNotice, "waiting for workspace tools to connect") {
		t.Fatalf("notice = %q, want the held-prompt wording", m.workspaceEnrollmentNotice)
	}
}

// A refusal that cannot be held or resent never drops the prompt, even with a
// newer draft in the textarea.
func TestRefusedPromptIsReportedWhenANewerDraftExists(t *testing.T) {
	m, send := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m = typeText(t, m, "original prompt")
	mm, _ := m.submitPrompt()
	m = mm.(Model)
	m.prompt.Rewrite("newer draft")
	mm, cmd := m.applyResult(client.ResultMsg{Stop: stopError, Error: enginePendingRefusal})
	m = mm.(Model)
	runBatchLeaves(cmd)
	if got := m.prompt.Value(); got != "newer draft" {
		t.Fatalf("draft = %q", got)
	}
	found := false
	for _, block := range m.conv.testBlocks() {
		if strings.Contains(testCardText(block), "original prompt") {
			found = true
		}
	}
	if !found {
		t.Fatal("the refused prompt's text is nowhere in the transcript")
	}
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("sent: %v", got)
	}
}

// A /models fork switch rebinds through SessionReadyMsg without a reset: the
// prompt held for the old session's enrollment must not be sent to the new one.
func TestHeldPromptIsNotSentToASwitchedSession(t *testing.T) {
	m, send := submitWhilePending(t, "list PRs")
	mm, cmd := m.Update(client.SessionReadyMsg{SessionID: "sess-forked-0002", Capabilities: client.Capabilities{}})
	m = mm.(Model)
	runBatchLeaves(cmd)
	if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
		t.Fatalf("held prompt survived the switch: %q", m.pendingInitialPrompt)
	}
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("the old session's held prompt was sent to the successor: %v", got)
	}
	if got := m.prompt.Value(); got != "list PRs" {
		t.Fatalf("draft = %q, want the released prompt", got)
	}
}

func TestHeldPromptIsDroppedOnSessionReset(t *testing.T) {
	m, _ := submitWhilePending(t, "original")
	m = m.resetSession()
	if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
		t.Fatalf("reset kept the held prompt: %q", m.pendingInitialPrompt)
	}
}

func TestPromptTransportFailureRestoresDraftWithoutReplay(t *testing.T) {
	m, send := builtinDispatchModel(t, client.Capabilities{}, false)
	m = typeText(t, m, "review this change")
	mm, _ := m.submitPrompt()
	m = mm.(Model)

	mm, _ = m.Update(client.StreamErrMsg{Err: errors.New("connection lost")})
	m = mm.(Model)
	if got := m.prompt.Value(); got != "review this change" {
		t.Fatalf("restored draft = %q", got)
	}
	if m.promptRecovery != nil {
		t.Fatalf("ambiguous failure retained replay state: %#v", m.promptRecovery)
	}
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("ambiguous failure replayed prompt: %v", got)
	}
}

func TestWorkspaceEnrollmentRejectionRewriteAppliesToResultErrors(t *testing.T) {
	if got := friendlyWorkspaceEnrollmentRejection(enginePendingRefusal); !strings.Contains(got, "/mcp-refresh") {
		t.Fatalf("friendlyWorkspaceEnrollmentRejection = %q", got)
	}
	m, _ := newQueueModel(t)
	mm, _ := m.applyResult(client.ResultMsg{Stop: stopError, Error: enginePendingRefusal})
	m = mm.(Model)
	if got := testCardText(m.conv.testBlocks()[len(m.conv.testBlocks())-1]); !strings.Contains(got, "/mcp-refresh") {
		t.Fatalf("result error block = %q", got)
	}
}

func TestWorkspaceEnrollmentPollCompletesWithoutManualRecheck(t *testing.T) {
	control := &workspaceEnrollmentControlFake{connect: client.WorkspaceEnrollment{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending}}
	m := New(Deps{Ctx: context.Background(), WorkspaceEnrollment: control})
	m.sessionID = "session-1"
	m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending, presentationDelivered: true}

	mm, cmd := m.applyWorkspaceEnrollmentPollTick(workspaceEnrollmentPollTickMsg{sessionID: "session-1", enrollmentID: "bundle-1"})
	m = mm.(Model)
	if cmd == nil || !m.enrollment.busy {
		t.Fatal("pending enrollment poll did not start an observation")
	}
	if _, duplicate := m.applyWorkspaceEnrollmentPollTick(workspaceEnrollmentPollTickMsg{sessionID: "session-1", enrollmentID: "bundle-1"}); duplicate != nil {
		t.Fatal("duplicate enrollment poll overlapped the in-flight observation")
	}
	control.connect = client.WorkspaceEnrollment{ID: "bundle-1", Status: client.WorkspaceEnrollmentConnected}
	m = applyAll(m, cmd())
	if control.connectCalls != 1 || m.enrollment.ID != "" || m.statusMsg != "workspace tools connected" {
		t.Fatalf("automatic completion = calls %d, enrollment %+v, status %q", control.connectCalls, m.enrollment, m.statusMsg)
	}
}

func TestWorkspaceEnrollmentPollIgnoresStaleSessionOrEnrollment(t *testing.T) {
	control := &workspaceEnrollmentControlFake{}
	m := New(Deps{Ctx: context.Background(), WorkspaceEnrollment: control})
	m.sessionID = "session-current"
	m.enrollment = workspaceEnrollmentState{ID: "bundle-current", Status: client.WorkspaceEnrollmentPending, controlGen: 9}
	for _, tick := range []workspaceEnrollmentPollTickMsg{
		{sessionID: "session-old", enrollmentID: "bundle-current", gen: 9},
		{sessionID: "session-current", enrollmentID: "bundle-old", gen: 9},
		{sessionID: "session-current", enrollmentID: "bundle-current", gen: 8},
	} {
		if _, cmd := m.applyWorkspaceEnrollmentPollTick(tick); cmd != nil {
			t.Fatalf("stale tick %#v started a poll", tick)
		}
	}
	m.enrollment.Status = client.WorkspaceEnrollmentCancelled
	if _, cmd := m.applyWorkspaceEnrollmentPollTick(workspaceEnrollmentPollTickMsg{sessionID: "session-current", enrollmentID: "bundle-current", gen: 9}); cmd != nil {
		t.Fatal("cancelled enrollment continued polling")
	}
}

func TestWorkspaceEnrollmentStaleResultAndBrowserFailureAreCorrelated(t *testing.T) {
	m := New(Deps{Ctx: context.Background(), WorkspaceEnrollment: &workspaceEnrollmentControlFake{}})
	m.sessionID = "session-current"
	m.enrollment = workspaceEnrollmentState{ID: "bundle-current", Status: client.WorkspaceEnrollmentPending, controlGen: 4}
	m.statusMsg = "unchanged"

	for _, msg := range []workspaceEnrollmentMsg{
		{action: "check", sessionID: "session-old", targetEnrollmentID: "bundle-current", gen: 4, result: client.WorkspaceEnrollment{ID: "bundle-current", Status: client.WorkspaceEnrollmentConnected}},
		{action: "check", sessionID: "session-current", targetEnrollmentID: "bundle-old", gen: 4, result: client.WorkspaceEnrollment{ID: "bundle-old", Status: client.WorkspaceEnrollmentConnected}},
		{action: "check", sessionID: "session-current", targetEnrollmentID: "bundle-current", gen: 3, result: client.WorkspaceEnrollment{ID: "bundle-current", Status: client.WorkspaceEnrollmentConnected}},
		{action: "check", sessionID: "session-old", targetEnrollmentID: "bundle-current", gen: 4, result: client.WorkspaceEnrollment{ID: "bundle-other", Status: client.WorkspaceEnrollmentConnected}},
		{action: "check", sessionID: "session-current", targetEnrollmentID: "bundle-current", gen: 3, result: client.WorkspaceEnrollment{ID: "bundle-other", Status: client.WorkspaceEnrollmentConnected}},
	} {
		m = applyAll(m, msg)
	}
	if m.enrollment.ID != "bundle-current" || m.statusMsg != "unchanged" {
		t.Fatalf("stale result changed enrollment: %+v status=%q", m.enrollment, m.statusMsg)
	}

	m = applyAll(m, workspaceEnrollmentPresentationMsg{sessionID: "session-current", enrollmentID: "bundle-current", gen: 4, err: errors.New("browser failed\nsecret")})
	if !strings.Contains(m.statusMsg, "browser failed") || strings.Contains(m.statusMsg, "\n") {
		t.Fatalf("browser failure was not visible and sanitized: %q", m.statusMsg)
	}
}

func TestWorkspaceEnrollmentFailedDoesNotPollOrRetry(t *testing.T) {
	control := &workspaceEnrollmentControlFake{}
	m := New(Deps{Ctx: context.Background(), WorkspaceEnrollment: control})
	m.sessionID = "session-1"
	m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentFailed, controlGen: 3}

	if _, cmd := m.applyWorkspaceEnrollmentPollTick(workspaceEnrollmentPollTickMsg{sessionID: "session-1", enrollmentID: "bundle-1", gen: 3}); cmd != nil {
		t.Fatal("failed enrollment restarted background polling")
	}
	if control.connectCalls != 0 {
		t.Fatalf("failed enrollment rechecked %d times", control.connectCalls)
	}
	terminal, _, guidance := terminalWorkspaceEnrollmentNotice(client.WorkspaceEnrollmentFailed)
	if !terminal || !strings.Contains(guidance, "failed") || !strings.Contains(guidance, "/mcp-refresh") || strings.Contains(guidance, "bundle-1") {
		t.Fatalf("terminal conflict copy = terminal:%t %q; want safe retry guidance", terminal, guidance)
	}
}

func TestWorkspaceEnrollmentAuthority_Scenario3_TerminalConflictUX(t *testing.T) {
	collision := status.Error(codes.FailedPrecondition, `workspace tool "mcp__prior__tool" conflicts with an existing registration; correct the broker configuration and retry`)
	control := &workspaceEnrollmentControlFake{connectErr: collision}
	m, send := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m.deps.WorkspaceEnrollment = control
	m.pendingInitialPrompt = "list my open pull requests"

	mm, connect := m.runToolsConnect()
	m = mm.(Model)
	if connect == nil {
		t.Fatal("/tools-connect returned no command")
	}
	m = applyAll(m, connect())
	if m.enrollment.Status != client.WorkspaceEnrollmentFailed || !strings.Contains(m.statusMsg, "failed") || !strings.Contains(m.statusMsg, "/mcp-refresh") {
		t.Fatalf("collision did not show terminal failure and retry: enrollment=%+v status=%q", m.enrollment, m.statusMsg)
	}
	if m.pendingInitialPrompt != "list my open pull requests" || len(promptTexts(send)) != 0 {
		t.Fatalf("terminal collision sent retained prompt: pending=%q sent=%v", m.pendingInitialPrompt, promptTexts(send))
	}
	control.connect = client.WorkspaceEnrollment{ID: "bundle-retry", Status: client.WorkspaceEnrollmentConnected}
	control.connectErr = nil
	mm, retry := m.runToolsConnect()
	m = mm.(Model)
	if retry == nil {
		t.Fatal("terminal collision did not offer explicit /tools-connect retry")
	}
	connectedMsg := retry()
	mm, connectedCmd := m.Update(connectedMsg)
	m = mm.(Model)
	if connectedCmd == nil {
		t.Fatal("successful retry did not produce connected state updates")
	}
	outer, ok := connectedCmd().(tea.BatchMsg)
	if !ok || len(outer) < 2 {
		t.Fatalf("connected retry command = %#v, want enrollment and prompt batches", outer)
	}
	firstBatchLeaf(t, outer[1])
	if m.cancelRun != nil {
		m.cancelRun()
	}
	if m.enrollment.Status != client.WorkspaceEnrollmentConnected || m.pendingInitialPrompt != "" {
		t.Fatalf("successful retry did not finalize enrollment and consume the retained prompt: enrollment=%+v pending=%q", m.enrollment, m.pendingInitialPrompt)
	}
	prompts := promptTexts(send)
	if len(prompts) != 1 || prompts[0] != "list my open pull requests" {
		t.Fatalf("successful retry sent prompts %q, want the retained prompt exactly once", prompts)
	}
	if control.connectCalls != 2 {
		t.Fatalf("connect calls = %d, want initial attempt and explicit retry", control.connectCalls)
	}
}

func TestWorkspaceEnrollmentAuthority_EmptyKeyConflictUsesSafeRetryUX(t *testing.T) {
	collision := status.Error(codes.FailedPrecondition, "workspace enrollment registration collision; correct the broker configuration and retry")
	control := &workspaceEnrollmentControlFake{connectErr: collision}
	m, _ := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m.deps.WorkspaceEnrollment = control

	mm, connect := m.runToolsConnect()
	m = mm.(Model)
	if connect == nil {
		t.Fatal("/tools-connect returned no command")
	}
	m = applyAll(m, connect())

	if m.enrollment.Status != client.WorkspaceEnrollmentFailed {
		t.Fatalf("empty-key collision enrollment = %+v, want failed", m.enrollment)
	}
	if !strings.Contains(m.statusMsg, "failed") || !strings.Contains(m.statusMsg, "/mcp-refresh") {
		t.Fatalf("empty-key collision did not show safe retry guidance: %q", m.statusMsg)
	}
	if strings.Contains(m.statusMsg, "registration collision") {
		t.Fatalf("empty-key collision leaked raw RPC detail: %q", m.statusMsg)
	}
}

// TestWorkspaceEnrollmentExpiredResetsInsteadOfPollingForever pins the bug
// found while implementing I-7's server-side fix: Expired had no branch at
// all in applyWorkspaceEnrollment, so it fell through to the
// presentationDelivered case and polled an already-dead transaction forever.
func TestWorkspaceEnrollmentExpiredResetsInsteadOfPollingForever(t *testing.T) {
	m, _ := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending, controlGen: 4, presentationDelivered: true}

	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: "check", sessionID: m.sessionID, targetEnrollmentID: "bundle-1", gen: 4,
		result: client.WorkspaceEnrollment{ID: "bundle-1", Status: client.WorkspaceEnrollmentExpired},
	})
	m = mm.(Model)
	if cmd != nil {
		t.Fatal("expired enrollment kept polling instead of resetting")
	}
	if m.enrollment.ID != "" {
		t.Fatalf("expired enrollment retained stale ID: %+v", m.enrollment)
	}
	if !strings.Contains(m.statusMsg, "expired") {
		t.Fatalf("statusMsg = %q, want an expiry notice", m.statusMsg)
	}
}

func TestWorkspaceEnrollmentDeniedResetsAndAllowsFreshConnect(t *testing.T) {
	m, _ := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending, controlGen: 4, presentationDelivered: true}

	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: "check", sessionID: m.sessionID, targetEnrollmentID: "bundle-1", gen: 4,
		result: client.WorkspaceEnrollment{ID: "bundle-1", Status: client.WorkspaceEnrollmentDenied},
	})
	m = mm.(Model)
	if cmd != nil {
		t.Fatal("denied enrollment kept polling instead of resetting")
	}
	if m.enrollment.ID != "" {
		t.Fatalf("denied enrollment retained stale ID: %+v", m.enrollment)
	}
	if !strings.Contains(m.statusMsg, "declined") {
		t.Fatalf("statusMsg = %q, want a declined notice", m.statusMsg)
	}

	// A fresh /tools-connect after a denial must start a brand-new enrollment
	// (connectAction), never "check"/"retry" against the now-cleared ID.
	control := &workspaceEnrollmentControlFake{connect: client.WorkspaceEnrollment{ID: "bundle-2", Status: client.WorkspaceEnrollmentPending}}
	m.deps.WorkspaceEnrollment = control
	mm, connectCmd := m.runToolsConnect()
	m = mm.(Model)
	if connectCmd == nil {
		t.Fatal("runToolsConnect returned no command")
	}
	m = applyAll(m, connectCmd())
	if control.connectCalls != 1 {
		t.Fatalf("connect calls = %d, want 1 (a fresh connectAction)", control.connectCalls)
	}
}

func TestWorkspaceEnrollmentPresentationGatesAndSurvivesTransientObservationError(t *testing.T) {
	control := &workspaceEnrollmentControlFake{}
	m := New(Deps{Ctx: t.Context(), WorkspaceEnrollment: control})
	m.sessionID = "session-1"
	m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending, controlGen: 4}
	if _, cmd := m.applyWorkspaceEnrollmentPollTick(workspaceEnrollmentPollTickMsg{sessionID: "session-1", enrollmentID: "bundle-1", gen: 4}); cmd != nil {
		t.Fatal("poll began before browser presentation")
	}

	m.enrollment.presentationDelivered = true
	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{action: "check", sessionID: "session-1", targetEnrollmentID: "bundle-1", gen: 4, err: errors.New("temporary outage\nsecret")})
	m = mm.(Model)
	if cmd == nil || !strings.Contains(m.workspaceEnrollmentNotice, "temporary outage") || strings.Contains(m.workspaceEnrollmentNotice, "\n") {
		t.Fatalf("transient observation did not retain sanitized error and re-arm: notice=%q cmd=%v", m.workspaceEnrollmentNotice, cmd != nil)
	}
}

func TestWorkspaceEnrollmentQueuedPresentationIsCancelledBeforeOpen(t *testing.T) {
	for _, supersede := range []bool{false, true} {
		t.Run(fmt.Sprintf("supersede=%t", supersede), func(t *testing.T) {
			opened := 0
			m := New(Deps{Ctx: t.Context(), OpenURL: func(context.Context, string) error { opened++; return nil }})
			m.sessionID = "session-1"
			m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending, controlGen: 4}
			mm, presentationCmd := m.startWorkspaceEnrollmentPresentation("https://private.example/token")
			m = mm.(Model)
			if supersede {
				mm, _ = m.startWorkspaceEnrollmentControl("check")
				m = mm.(Model)
			} else {
				m = m.resetSessionDerived()
			}
			_ = presentationCmd()
			if opened != 0 {
				t.Fatalf("stale presentation opened browser %d times", opened)
			}
		})
	}
}

type workspaceEnrollmentControlFake struct {
	connect      client.WorkspaceEnrollment
	connectErr   error
	connectCalls int
	cancelCalls  int

	retry      client.WorkspaceEnrollment
	retryErr   error
	retryCalls int
	retriedID  string
}

func (f *workspaceEnrollmentControlFake) ConnectWorkspaceServices(context.Context, string) (client.WorkspaceEnrollment, error) {
	f.connectCalls++
	return f.connect, f.connectErr
}

func (f *workspaceEnrollmentControlFake) RetryWorkspaceEnrollment(_ context.Context, _ string, id string) (client.WorkspaceEnrollment, error) {
	f.retryCalls++
	f.retriedID = id
	return f.retry, f.retryErr
}

func (f *workspaceEnrollmentControlFake) CancelWorkspaceEnrollment(_ context.Context, _ string, id string) (client.WorkspaceEnrollment, error) {
	f.cancelCalls++
	return client.WorkspaceEnrollment{ID: id, Status: client.WorkspaceEnrollmentCancelled}, nil
}

// replacementModel is a session whose enrollment B was being polled when the
// server restarted and began a replacement. It holds a refused prompt.
func replacementModel(t *testing.T, control *workspaceEnrollmentControlFake, opened *[]string) Model {
	t.Helper()
	m, _ := submitWhilePending(t, "list PRs")
	m.deps.WorkspaceEnrollment = control
	m.deps.OpenURL = func(_ context.Context, u string) error { *opened = append(*opened, u); return nil }
	m.enrollment.presentationDelivered = true
	m.enrollment.busy = true
	return m
}

func checkReply(m Model, result client.WorkspaceEnrollment) (Model, tea.Cmd) {
	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: "check", sessionID: m.sessionID, targetEnrollmentID: "bundle-1", gen: m.enrollment.controlGen, result: result,
	})
	return mm.(Model), cmd
}

func TestReplacementPendingEnrollmentOnPollAsksTheUserAndKeepsThePrompt(t *testing.T) {
	var opened []string
	m := replacementModel(t, &workspaceEnrollmentControlFake{}, &opened)
	m, cmd := checkReply(m, client.WorkspaceEnrollment{ID: "bundle-2", Status: client.WorkspaceEnrollmentPending, PresentationURL: "https://consent.example/b"})
	if cmd != nil {
		t.Fatal("a replacement enrollment scheduled work (poll or browser)")
	}
	if m.enrollment.ID != "bundle-2" || m.enrollment.Status != client.WorkspaceEnrollmentPending || m.enrollment.busy || m.enrollment.presentationDelivered {
		t.Fatalf("enrollment = %+v", m.enrollment)
	}
	for _, got := range []string{m.workspaceEnrollmentNotice, m.enrollment.err} {
		if !strings.Contains(got, "restarted") || !strings.Contains(got, "/mcp-refresh") || !strings.Contains(got, "your prompt is kept") {
			t.Fatalf("notice = %q", got)
		}
	}
	if len(opened) != 0 {
		t.Fatalf("a background poll opened the browser: %v", opened)
	}
	if m.pendingInitialPrompt != "list PRs" || !m.promptHeldForEnrollment {
		t.Fatalf("held prompt = %q (held %t)", m.pendingInitialPrompt, m.promptHeldForEnrollment)
	}
}

func TestRefreshAfterAReplacementEnrollmentRetriesAndOpensTheNewConsent(t *testing.T) {
	control := &workspaceEnrollmentControlFake{retry: client.WorkspaceEnrollment{
		ID: "bundle-3", Status: client.WorkspaceEnrollmentPending, PresentationURL: "https://consent.example/c",
	}}
	var opened []string
	m := replacementModel(t, control, &opened)
	m, _ = checkReply(m, client.WorkspaceEnrollment{ID: "bundle-2", Status: client.WorkspaceEnrollmentPending})

	mm, cmd := m.runToolsConnect()
	m = mm.(Model)
	if cmd == nil {
		t.Fatal("/mcp-refresh returned no command")
	}
	reply := cmd()
	if control.retryCalls != 1 || control.retriedID != "bundle-2" || control.connectCalls != 0 {
		t.Fatalf("retry/connect calls = %d/%d, retried %q; want one retry of bundle-2", control.retryCalls, control.connectCalls, control.retriedID)
	}
	mm, presentation := m.Update(reply)
	m = mm.(Model)
	if m.enrollment.ID != "bundle-3" || m.enrollment.busy || presentation == nil {
		t.Fatalf("retry reply was not adopted: %+v cmd=%v", m.enrollment, presentation != nil)
	}
	mm, tick := m.Update(presentation())
	m = mm.(Model)
	if len(opened) != 1 || opened[0] != "https://consent.example/c" {
		t.Fatalf("opened = %v, want the new consent page once", opened)
	}
	if !m.enrollment.presentationDelivered || tick == nil {
		t.Fatalf("no poll armed after opening: %+v", m.enrollment)
	}
	if got, ok := tick().(workspaceEnrollmentPollTickMsg); !ok || got.enrollmentID != "bundle-3" {
		t.Fatalf("poll tick = %+v, want one tied to bundle-3", got)
	}
	if m.pendingInitialPrompt != "list PRs" {
		t.Fatalf("held prompt lost: %q", m.pendingInitialPrompt)
	}
}

func TestReplacementConnectedEnrollmentOnPollSendsTheHeldPromptOnce(t *testing.T) {
	m, send := submitWhilePending(t, "list PRs")
	m.enrollment.busy = true
	m, cmd := checkReply(m, client.WorkspaceEnrollment{ID: "bundle-2", Status: client.WorkspaceEnrollmentConnected})
	runBatchLeaves(cmd)
	if m.enrollment.busy || m.enrollment.Status != client.WorkspaceEnrollmentConnected || m.pendingInitialPrompt != "" {
		t.Fatalf("not finalized: %+v pending=%q", m.enrollment, m.pendingInitialPrompt)
	}
	if got := promptTexts(send); len(got) != 1 || got[0] != "list PRs" {
		t.Fatalf("sent prompts = %v, want the held prompt once", got)
	}
}

func TestReplacementTerminalEnrollmentOnPollReleasesTheHeldPrompt(t *testing.T) {
	m, send := submitWhilePending(t, "list PRs")
	m.enrollment.busy = true
	m, cmd := checkReply(m, client.WorkspaceEnrollment{ID: "bundle-2", Status: client.WorkspaceEnrollmentDenied})
	runBatchLeaves(cmd)
	if m.enrollment.busy || m.promptHeldForEnrollment || m.pendingInitialPrompt != "" {
		t.Fatalf("held prompt not released: %+v", m.enrollment)
	}
	if got := m.prompt.Value(); got != "list PRs" {
		t.Fatalf("draft = %q, want the released prompt", got)
	}
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("sent: %v", got)
	}
}

func TestCancelReplyNamingAnotherEnrollmentClearsBusyAndAdoptsNothing(t *testing.T) {
	m, _ := submitWhilePending(t, "list PRs")
	m.enrollment.busy = true
	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: "cancel", sessionID: m.sessionID, targetEnrollmentID: "bundle-1", gen: m.enrollment.controlGen,
		result: client.WorkspaceEnrollment{ID: "bundle-2", Status: client.WorkspaceEnrollmentCancelled},
	})
	m = mm.(Model)
	if cmd != nil || m.enrollment.busy {
		t.Fatalf("busy = %t, cmd = %v", m.enrollment.busy, cmd != nil)
	}
	if m.enrollment.ID != "bundle-1" || m.enrollment.Status != client.WorkspaceEnrollmentPending || !m.promptHeldForEnrollment {
		t.Fatalf("a stale cancel reply changed state: %+v held=%t", m.enrollment, m.promptHeldForEnrollment)
	}
}

func TestRetryReplyWithANewIDIsAdoptedAndOpensTheBrowser(t *testing.T) {
	m := New(Deps{Ctx: context.Background(), WorkspaceEnrollment: &workspaceEnrollmentControlFake{}, OpenURL: func(context.Context, string) error { return nil }})
	m.sessionID = "session-1"
	m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending, controlGen: 2, busy: true, err: "boom", presentationDelivered: true}
	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: "retry", sessionID: "session-1", targetEnrollmentID: "bundle-1", gen: 2,
		result: client.WorkspaceEnrollment{ID: "bundle-2", Status: client.WorkspaceEnrollmentPending, PresentationURL: "https://consent.example/"},
	})
	m = mm.(Model)
	if m.enrollment.ID != "bundle-2" || m.enrollment.busy || m.enrollment.presentationDelivered || cmd == nil {
		t.Fatalf("retry reply not adopted for presentation: %+v cmd=%v", m.enrollment, cmd != nil)
	}
}

// A held prompt must not start a second run over one the user started since.
func TestHeldPromptIsNotSentWhileANewerRunIsActive(t *testing.T) {
	m, send := submitWhilePending(t, "prompt A")
	m = typeText(t, m, "prompt B")
	mm, cmd := m.submitPrompt()
	m = mm.(Model)
	_ = cmd
	if m.phase != phaseRunning {
		t.Fatalf("phase = %v, want B running", m.phase)
	}
	stream, recovery := m.stream, m.promptRecovery
	if stream == nil || recovery == nil {
		t.Fatalf("B's run state missing: stream=%v recovery=%v", stream, recovery)
	}

	m, cmd = connectedEnrollment(m)
	runBatchLeaves(cmd)
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("a second run was opened: %v", got)
	}
	if m.stream != stream || m.promptRecovery != recovery || m.phase != phaseRunning {
		t.Fatal("B's run state was overwritten")
	}
	if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
		t.Fatalf("held state not cleared: %q", m.pendingInitialPrompt)
	}
	if got := m.prompt.Value(); got != "prompt A" {
		t.Fatalf("draft = %q, want the returned prompt A", got)
	}
}

func TestHeldPromptIsReportedWhenANewerRunAndADraftExist(t *testing.T) {
	m, _ := submitWhilePending(t, "prompt A")
	m = typeText(t, m, "prompt B")
	mm, _ := m.submitPrompt()
	m = mm.(Model)
	m.prompt.Rewrite("typing C")
	m, _ = connectedEnrollment(m)
	if got := m.prompt.Value(); got != "typing C" {
		t.Fatalf("draft = %q", got)
	}
	blocks := m.conv.testBlocks()
	if got := testCardText(blocks[len(blocks)-1]); !strings.Contains(got, "session is busy") || !strings.Contains(got, "prompt A") {
		t.Fatalf("error block = %q", got)
	}
}

// A refusal that arrives after /clear began must not resend into the session
// being cleared.
func TestRefusalDuringClearDoesNotResend(t *testing.T) {
	m, send := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
	m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending}
	m = typeText(t, m, "list PRs")
	mm, _ := m.submitPrompt()
	m = mm.(Model)
	m, cmd := connectedEnrollment(m)
	runBatchLeaves(cmd)
	m.clearPending = &clearHandoff{sourceID: m.sessionID, sourcePhase: m.phase}

	mm, cmd = m.applyResult(client.ResultMsg{Stop: stopError, Error: enginePendingRefusal})
	m = mm.(Model)
	runBatchLeaves(cmd)
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("resent into the session being cleared: %v", got)
	}
	if got := m.prompt.Value(); got != "list PRs" {
		t.Fatalf("draft = %q, want the prompt returned", got)
	}
	if m.resendAfterResult != "" {
		t.Fatalf("resendAfterResult = %q", m.resendAfterResult)
	}
}

func countUserBlocks(m Model, text string) int {
	n := 0
	for _, block := range m.conv.testBlocks() {
		if _, ok := block.Payload.(scrollback.UserCardSnapshot); ok && strings.Contains(testCardText(block), text) {
			n++
		}
	}
	return n
}

// The engine emits SessionInit before it refuses the prompt, which clears the
// admission; the refused prompt's block must still go.
func TestRefusedPromptBlockIsRemovedAfterSessionInit(t *testing.T) {
	refuse := func(m Model) Model {
		mm, _ := m.Update(client.SessionInitMsg{Seq: 1})
		mm, _ = mm.(Model).applyResult(client.ResultMsg{Stop: stopError, Error: enginePendingRefusal})
		return mm.(Model)
	}
	t.Run("held", func(t *testing.T) {
		m, send := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
		m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending}
		m = typeText(t, m, "list PRs")
		mm, _ := m.submitPrompt()
		m = refuse(mm.(Model))
		if !m.promptHeldForEnrollment || countUserBlocks(m, "list PRs") != 0 {
			t.Fatalf("held=%t, user blocks=%d", m.promptHeldForEnrollment, countUserBlocks(m, "list PRs"))
		}
		m, cmd := connectedEnrollment(m)
		runBatchLeaves(cmd)
		if got := promptTexts(send); len(got) != 1 || countUserBlocks(m, "list PRs") != 1 {
			t.Fatalf("sent=%v, user blocks=%d, want one each", got, countUserBlocks(m, "list PRs"))
		}
	})
	t.Run("take back and resend", func(t *testing.T) {
		m, send := builtinDispatchModel(t, client.Capabilities{WorkspaceEnrollment: true}, false)
		m.enrollment = workspaceEnrollmentState{ID: "bundle-1", Status: client.WorkspaceEnrollmentPending}
		m = typeText(t, m, "list PRs")
		mm, _ := m.submitPrompt()
		m, cmd := connectedEnrollment(mm.(Model))
		runBatchLeaves(cmd)
		mm, _ = m.Update(client.SessionInitMsg{Seq: 1})
		mm, cmd = mm.(Model).applyResult(client.ResultMsg{Stop: stopError, Error: enginePendingRefusal})
		m = mm.(Model)
		runBatchLeaves(cmd)
		if got := promptTexts(send); len(got) != 1 || countUserBlocks(m, "list PRs") != 1 {
			t.Fatalf("sent=%v, user blocks=%d, want one each", got, countUserBlocks(m, "list PRs"))
		}
	})
}

func TestHeldPromptIsReleasedNotSentOnStartupResume(t *testing.T) {
	m, send := submitWhilePending(t, "list PRs")
	mm, cmd := m.finishStartupResume()
	m = mm.(Model)
	runBatchLeaves(cmd)
	if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
		t.Fatalf("held prompt survived the resume: %q", m.pendingInitialPrompt)
	}
	if got := promptTexts(send); len(got) != 0 {
		t.Fatalf("held prompt sent on resume: %v", got)
	}
	if got := m.prompt.Value(); got != "list PRs" {
		t.Fatalf("draft = %q, want the released prompt", got)
	}
}

// /clear keeps the old session's ID until its successor is ready, so a poll can
// still deliver Connected for it; the held prompt must not be sent there.
func TestHeldPromptIsNotSentWhileTheSessionIsBeingCleared(t *testing.T) {
	for _, withDraft := range []bool{false, true} {
		t.Run(fmt.Sprintf("draft=%t", withDraft), func(t *testing.T) {
			m, send := submitWhilePending(t, "list PRs")
			m.phase = phaseConnecting
			m.clearPending = &clearHandoff{sourceID: m.sessionID, sourcePhase: phaseIdle}
			if withDraft {
				m.prompt.Rewrite("typing")
			}

			m, cmd := connectedEnrollment(m)
			runBatchLeaves(cmd)
			if got := promptTexts(send); len(got) != 0 {
				t.Fatalf("sent into the session being cleared: %v", got)
			}
			if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
				t.Fatalf("held state not cleared: %q", m.pendingInitialPrompt)
			}
			if !withDraft {
				if got := m.prompt.Value(); got != "list PRs" {
					t.Fatalf("draft = %q, want the returned prompt", got)
				}
				return
			}
			blocks := m.conv.testBlocks()
			if got := testCardText(blocks[len(blocks)-1]); !strings.Contains(got, "list PRs") {
				t.Fatalf("error block = %q, want the held text", got)
			}
		})
	}
}
