package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
)

// connectAction is the workspace-enrollment action used by /tools-connect.
const connectAction = "connect"

// checkAction is the background observation of a pending enrollment.
const checkAction = "check"

const workspaceEnrollmentPollInterval = 3 * time.Second

// workspaceEnrollmentTimeout bounds each cooperative unary enrollment action.
// It is a variable only so tests can exercise the fixed production duration.
var workspaceEnrollmentTimeout = 30 * time.Second

const workspaceEnrollmentTimeoutNotice = "connecting workspace tools timed out; the result may be uncertain — start a new session with /clear, which connects again automatically, or run /mcp-refresh"

// workspaceEnrollmentPollTickMsg is bound to the session and pending enrollment
// it observes, so stale timer deliveries cannot affect a replacement session.
type workspaceEnrollmentPollTickMsg struct {
	sessionID, enrollmentID string
	gen                     uint64
}

func workspaceEnrollmentPollTickCmd(sessionID, enrollmentID string, gen uint64) tea.Cmd {
	return tea.Tick(workspaceEnrollmentPollInterval, func(time.Time) tea.Msg {
		return workspaceEnrollmentPollTickMsg{sessionID: sessionID, enrollmentID: enrollmentID, gen: gen}
	})
}

func (m Model) applyWorkspaceEnrollmentPollTick(msg workspaceEnrollmentPollTickMsg) (tea.Model, tea.Cmd) {
	if !m.currentWorkspaceEnrollmentMessage(msg.sessionID, msg.enrollmentID, msg.gen) || !m.enrollment.presentationDelivered ||
		m.enrollment.Status != client.WorkspaceEnrollmentPending || m.enrollment.busy || m.deps.WorkspaceEnrollment == nil {
		return m, nil
	}
	m.enrollment.busy = true
	return m.startWorkspaceEnrollmentControl(checkAction)
}

// workspaceEnrollmentState is distinct from permission approval and per-tool MCP
// authorization. It retains only safe whole-bundle correlation and counts.
type workspaceEnrollmentState struct {
	ID                    string
	Status                client.WorkspaceEnrollmentStatus
	RequiredServices      uint32
	busy                  bool
	controlGen            uint64
	controlCancel         context.CancelFunc
	presentationCancel    context.CancelFunc
	presentationDelivered bool
	err                   string
	// auto marks an enrollment this TUI started on its own at session launch,
	// from the status read to the end of consent. Typed prompts wait while it
	// is set; an explicit /mcp-refresh clears it.
	auto bool
	// link is the connect link shown (not opened) when there is no display. It
	// is set only for that case and dies with the enrollment state.
	link string
	// unpresented marks a pending enrollment this TUI observes without having
	// shown its link (declined latch, or already opened earlier). An explicit
	// /mcp-refresh asks for the link again.
	unpresented bool
}

type workspaceEnrollmentMsg struct {
	result             client.WorkspaceEnrollment
	action             string
	sessionID          string
	targetEnrollmentID string
	gen                uint64
	err                error
}

type workspaceEnrollmentPresentationMsg struct {
	sessionID, enrollmentID string
	gen                     uint64
	err                     error
}

func workspaceEnrollmentPresentationCmd(ctx context.Context, openURL func(context.Context, string) error, sessionID, enrollmentID string, gen uint64, presentationURL string) tea.Cmd {
	return func() tea.Msg {
		if err := ctx.Err(); err != nil {
			return workspaceEnrollmentPresentationMsg{sessionID: sessionID, enrollmentID: enrollmentID, gen: gen, err: err}
		}
		if err := openURL(ctx, presentationURL); err != nil {
			return workspaceEnrollmentPresentationMsg{sessionID: sessionID, enrollmentID: enrollmentID, gen: gen, err: err}
		}
		return workspaceEnrollmentPresentationMsg{sessionID: sessionID, enrollmentID: enrollmentID, gen: gen}
	}
}

func (m Model) startWorkspaceEnrollmentPresentation(presentationURL string) (tea.Model, tea.Cmd) {
	if m.enrollment.presentationCancel != nil {
		m.enrollment.presentationCancel()
	}
	ctx, cancel := context.WithCancel(m.deps.Ctx)
	m.enrollment.presentationCancel = cancel
	return m, workspaceEnrollmentPresentationCmd(ctx, m.deps.OpenURL, m.sessionID, m.enrollment.ID, m.enrollment.controlGen, presentationURL)
}

func (m Model) applyWorkspaceEnrollmentPresentation(msg workspaceEnrollmentPresentationMsg) (tea.Model, tea.Cmd) {
	if !m.currentWorkspaceEnrollmentMessage(msg.sessionID, msg.enrollmentID, msg.gen) || m.enrollment.Status != client.WorkspaceEnrollmentPending {
		return m, nil
	}
	if m.enrollment.presentationCancel != nil {
		m.enrollment.presentationCancel()
		m.enrollment.presentationCancel = nil
	}
	if msg.err != nil {
		if !errors.Is(msg.err, context.Canceled) {
			m.enrollment.err = oneLine(terminaltext.Sanitize(msg.err.Error()))
			m.statusMsg = m.deps.Theme.Style("warning").Render("could not open browser: " + m.enrollment.err)
			if m.enrollment.auto {
				// Nothing will present this enrollment again on its own: stop
				// holding prompts; /mcp-refresh retries it.
				m.enrollment.auto = false
				m.workspaceEnrollmentNotice = "could not open the browser — run /mcp-refresh to try again"
				return m.releaseLaunchPrompts()
			}
		}
		return m, nil
	}
	m.enrollment.presentationDelivered = true
	m.enrollment.err = ""
	m.workspaceEnrollmentNotice = m.waitingForEnrollmentNotice()
	return m, workspaceEnrollmentPollTickCmd(msg.sessionID, msg.enrollmentID, msg.gen)
}

func workspaceEnrollmentCmd(ctx context.Context, control client.WorkspaceEnrollmentController, sessionID, enrollmentID, action string, gen uint64) tea.Cmd {
	return func() tea.Msg {
		var result client.WorkspaceEnrollment
		var err error
		switch action {
		case connectCommand, checkAction:
			result, err = control.ConnectWorkspaceServices(ctx, sessionID)
		case "retry":
			result, err = control.RetryWorkspaceEnrollment(ctx, sessionID, enrollmentID)
		case "cancel":
			result, err = control.CancelWorkspaceEnrollment(ctx, sessionID, enrollmentID)
		default:
			err = fmt.Errorf("unknown workspace enrollment action")
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			// A controller may finish concurrently with cancellation after the
			// server has committed. The client context remains authoritative: never
			// publish a result observed only after its operation boundary expired.
			result = client.WorkspaceEnrollment{}
			err = ctxErr
		}
		return workspaceEnrollmentMsg{result: result, action: action, sessionID: sessionID, targetEnrollmentID: enrollmentID, gen: gen, err: err}
	}
}

func (m Model) currentWorkspaceEnrollmentMessage(sessionID, enrollmentID string, gen uint64) bool {
	return sessionID == m.sessionID && enrollmentID != "" && enrollmentID == m.enrollment.ID && gen == m.enrollment.controlGen
}

func (m Model) startWorkspaceEnrollmentControl(action string) (tea.Model, tea.Cmd) {
	if m.enrollment.controlCancel != nil {
		m.enrollment.controlCancel()
	}
	if m.enrollment.presentationCancel != nil {
		m.enrollment.presentationCancel()
		m.enrollment.presentationCancel = nil
	}
	m.enrollment.controlGen++
	gen := m.enrollment.controlGen
	ctx, cancel := context.WithTimeout(m.deps.Ctx, workspaceEnrollmentTimeout)
	m.enrollment.controlCancel = cancel
	return m, workspaceEnrollmentCmd(ctx, m.deps.WorkspaceEnrollment, m.sessionID, m.enrollment.ID, action, gen)
}

// runToolsConnect drives bundled workspace-services enrollment on demand. A
// pending bundle is rechecked (or retried after a failed response) rather than
// starting a second bundle.
func (m Model) runToolsConnect() (tea.Model, tea.Cmd) {
	if m.deps.WorkspaceEnrollment == nil {
		m.workspaceEnrollmentNotice = "workspace tools cannot be connected on this server"
		return m, nil
	}
	if m.sessionID == "" {
		m.workspaceEnrollmentNotice = "cannot connect workspace tools: no active session"
		return m, nil
	}
	if m.phase != phaseIdle {
		m.workspaceEnrollmentNotice = "connect workspace tools before sending a prompt or after the current response finishes"
		return m, nil
	}
	if m.enrollment.busy {
		m.workspaceEnrollmentNotice = "workspace tools are already connecting"
		return m, nil
	}
	// An explicit request always works: it clears the declined latch and is no
	// longer an automatic enrollment (it opens its link even if one was opened).
	m.launch.setDeclined(false)
	m.enrollment.auto = false
	action := connectAction
	switch {
	case m.enrollment.ID != "" && m.enrollment.unpresented:
		// This TUI observed the pending enrollment without showing its link. Ask
		// the server to present it again with connect (a pending gateway
		// enrollment answers with its link and nothing is cancelled), rather than
		// retry, which would cancel a usable enrollment first.
		m.enrollment = workspaceEnrollmentState{controlGen: m.enrollment.controlGen}
	case m.enrollment.ID != "" && m.enrollment.err != "":
		action = "retry"
	case m.enrollment.ID != "":
		action = checkAction
	}
	m.enrollment.busy = true
	m.enrollment.err = ""
	// workspaceEnrollmentNotice, not statusMsg: idleFooterLeft gives the notice
	// priority over statusMsg (issue: a /tools-connect outcome written to
	// statusMsg renders invisibly whenever the ambient "not connected" notice
	// is also set — which it always is, right up until this call clears it).
	m.workspaceEnrollmentNotice = "connecting workspace tools…"
	return m.startWorkspaceEnrollmentControl(action)
}

// runToolsCancel cancels the caller-owned pending bundle.
func (m Model) runToolsCancel() (tea.Model, tea.Cmd) {
	if m.deps.WorkspaceEnrollment == nil || m.enrollment.ID == "" {
		m.workspaceEnrollmentNotice = "there is no workspace tool connection to cancel"
		return m, nil
	}
	if m.enrollment.busy {
		m.workspaceEnrollmentNotice = "workspace tools are already connecting"
		return m, nil
	}
	m.enrollment.busy = true
	m.enrollment.err = ""
	// workspaceEnrollmentNotice, not statusMsg — see runToolsConnect.
	m.workspaceEnrollmentNotice = "cancelling workspace tool connection…"
	return m.startWorkspaceEnrollmentControl("cancel")
}

// applyWorkspaceEnrollment reduces the direct RPC response from /tools-connect
// or /tools-cancel. Pending enrollments are observed periodically; failures remain
// explicit /tools-connect retries.
//
//nolint:gocyclo // status/action dispatch over the enrollment projection states; inherent.
func (m Model) applyWorkspaceEnrollment(msg workspaceEnrollmentMsg) (tea.Model, tea.Cmd) {
	current := msg.sessionID == m.sessionID && msg.gen == m.enrollment.controlGen
	if msg.action == connectAction {
		current = current && m.enrollment.ID == ""
	} else {
		current = current && msg.targetEnrollmentID != "" && msg.targetEnrollmentID == m.enrollment.ID
	}
	if !current {
		return m, nil
	}
	// A reply naming another enrollment than the one asked about is the server
	// answering with a replacement it began, for example after a restart.
	replacement := msg.err == nil && msg.action != connectAction && msg.result.ID != msg.targetEnrollmentID
	if replacement && (msg.action == "cancel" || msg.result.ID == "") {
		// Nothing is adopted, but the reply is current, so the control is done.
		m.enrollment.busy = false
		if m.enrollment.controlCancel != nil {
			m.enrollment.controlCancel()
			m.enrollment.controlCancel = nil
		}
		return m, nil
	}
	m.enrollment.busy = false
	if m.enrollment.controlCancel != nil {
		m.enrollment.controlCancel()
		m.enrollment.controlCancel = nil
	}
	if msg.err != nil {
		switch {
		case errors.Is(msg.err, context.DeadlineExceeded):
			// The unary RPC may have committed before its response was lost. Keep
			// the opaque correlation, but stop this same-session control loop: an
			// automatic retry could duplicate an overloaded connect operation.
			m.enrollment.presentationDelivered = false
			m.enrollment.link = ""
			m.enrollment.err = workspaceEnrollmentTimeoutNotice
			m.workspaceEnrollmentNotice = workspaceEnrollmentTimeoutNotice
			m.enrollment.auto = false
			return m.releaseLaunchPrompts()
		case errors.Is(msg.err, context.Canceled):
			// Parent/session replacement cancellation is expected teardown, not a
			// deadline outcome. Leave it silent and prevent a queued poll re-arm.
			m.enrollment.presentationDelivered = false
			return m, nil
		case isWorkspaceEnrollmentCollision(msg.err.Error()):
			_, notice, statusMsg := terminalWorkspaceEnrollmentNotice(client.WorkspaceEnrollmentFailed)
			m.enrollment = workspaceEnrollmentState{Status: client.WorkspaceEnrollmentFailed, controlGen: m.enrollment.controlGen}
			m.workspaceEnrollmentNotice = notice
			m.statusMsg = statusMsg
			return m.releaseLaunchPrompts()
		default:
			raw := msg.err.Error()
			if m.enrollment.auto && msg.action == connectAction && isActiveRunRefusal(raw) {
				// The session has a run (possibly started by another client): do
				// not wait for it. The hint says how to connect later.
				return m.abandonLaunchEnrollment(resumeEnrollmentHint)
			}
			m.enrollment.err = oneLine(terminaltext.Sanitize(raw))
			m.workspaceEnrollmentNotice = m.enrollment.err
			if msg.action == checkAction && m.enrollment.Status == client.WorkspaceEnrollmentPending && m.enrollment.presentationDelivered {
				return m, workspaceEnrollmentPollTickCmd(m.sessionID, m.enrollment.ID, m.enrollment.controlGen)
			}
			// A failed automatic connect, including "nothing to enroll", is
			// shown once; waiting prompts and a -p seed are released.
			m.enrollment.auto = false
			return m.releaseLaunchPrompts()
		}
	}
	if replacement && msg.action == checkAction && msg.result.Status == client.WorkspaceEnrollmentPending {
		return m.holdReplacementEnrollment(msg.result)
	}
	// Presentation data is ephemeral: it is opened, or (no display) kept only in
	// enrollment.link for the footer and the copy key; it is never logged.
	presentationURL := msg.result.PresentationURL
	if msg.result.ID != m.enrollment.ID {
		// Consent given for the previous enrollment does not cover this one.
		m.enrollment.presentationDelivered = false
	}
	m.enrollment.ID = msg.result.ID
	m.enrollment.Status = msg.result.Status
	m.enrollment.RequiredServices = msg.result.RequiredServices
	m.enrollment.err = ""
	if msg.result.Status == client.WorkspaceEnrollmentConnected {
		return m.finalizeWorkspaceEnrollmentConnected()
	}
	if terminal, notice, statusMsg := terminalWorkspaceEnrollmentNotice(msg.result.Status); terminal {
		// Clear the transaction, retaining only its terminal status and generation.
		// A new /tools-connect starts fresh; old replies remain stale.
		if m.enrollment.presentationCancel != nil {
			m.enrollment.presentationCancel()
		}
		m.enrollment = workspaceEnrollmentState{Status: msg.result.Status, controlGen: m.enrollment.controlGen}
		m.workspaceEnrollmentNotice = notice
		m.statusMsg = statusMsg
		switch msg.result.Status {
		case client.WorkspaceEnrollmentCancelled, client.WorkspaceEnrollmentDenied, client.WorkspaceEnrollmentExpired:
			// The user turned the connection down (or let it lapse): no later
			// session binds start it again until /mcp-refresh.
			m.launch.setDeclined(true)
		}
		return m.releaseLaunchPrompts()
	}
	if m.enrollment.presentationDelivered {
		m.workspaceEnrollmentNotice = m.waitingForEnrollmentNotice()
		return m, workspaceEnrollmentPollTickCmd(m.sessionID, m.enrollment.ID, m.enrollment.controlGen)
	}
	// A connect or retry reply may carry a link; a background check never opens
	// one. The link is validated, then opened or (without a display) shown. Only
	// the no-display path keeps it, in enrollment.link, until the enrollment ends.
	return m.presentWorkspaceEnrollment(msg.action, presentationURL)
}

// holdReplacementEnrollment records a pending enrollment the server began in
// place of the one being polled. A background poll must not open a browser, so
// it only tells the user; the err it sets makes the next /mcp-refresh retry,
// which opens the consent page for a fresh enrollment. After a manual
// /mcp-refresh a held prompt stays held; an automatic enrollment releases its
// prompts, since nothing will connect it by itself.
func (m Model) holdReplacementEnrollment(result client.WorkspaceEnrollment) (Model, tea.Cmd) {
	m.enrollment.ID = result.ID
	m.enrollment.Status = result.Status
	m.enrollment.RequiredServices = result.RequiredServices
	m.enrollment.presentationDelivered = false
	m.enrollment.unpresented = false
	m.enrollment.link = ""
	notice := "workspace connection restarted — run /mcp-refresh to continue"
	auto := m.enrollment.auto
	if m.promptHeldForEnrollment && !auto {
		notice += " (your prompt is kept)"
	}
	m.enrollment.err = notice
	m.workspaceEnrollmentNotice = notice
	if auto {
		// Nothing will poll or present the replacement on its own: stop holding
		// prompts. /mcp-refresh continues.
		m.enrollment.auto = false
		return m.releaseLaunchPrompts()
	}
	return m, nil
}

// terminalWorkspaceEnrollmentNotice reports whether status is a terminal,
// non-connected outcome and — if so — the ambient notice and status-line copy
// to show for it. Every terminal status gets its own accurate wording rather
// than lumping them under one generic message, so a user who explicitly
// cancelled sees different copy than one whose GitHub consent was denied or
// whose enrollment simply timed out.
//
//nolint:unparam // notice is always "" today (statusMsg carries every current terminal message); kept as a symmetric slot for a future terminal status that needs both.
func terminalWorkspaceEnrollmentNotice(status client.WorkspaceEnrollmentStatus) (terminal bool, notice, statusMsg string) {
	switch status {
	case client.WorkspaceEnrollmentCancelled:
		return true, "", "workspace tool connection cancelled — run /mcp-refresh to connect later"
	case client.WorkspaceEnrollmentDenied:
		return true, "", "workspace tool connection was declined — run /mcp-refresh to try again"
	case client.WorkspaceEnrollmentExpired:
		return true, "", "workspace tool connection expired — run /mcp-refresh to try again"
	case client.WorkspaceEnrollmentFailed:
		return true, "", "workspace tool connection failed — run /mcp-refresh to retry"
	default:
		return false, "", ""
	}
}

// holdPromptForEnrollment takes back the prompt the server refused because
// the workspace enrollment is still pending: its transcript block is removed
// and its text goes into the held-prompt slot a -p prompt waits in, to be sent
// when the enrollment connects. It reports whether the prompt is held. A
// prompt is held only while this client tracks a pending enrollment, which
// will release it, and only for an unmodified text prompt of this session with
// the slot free; otherwise the caller reports the refusal as an error.
func (m *Model) holdPromptForEnrollment(r *promptRecovery) bool {
	if r == nil || r.sessionID != m.sessionID || r.streamGen != m.streamGen ||
		m.enrollment.Status != client.WorkspaceEnrollmentPending || strings.TrimSpace(m.pendingInitialPrompt) != "" {
		return false
	}
	m.conv.scrollback.Messages().RemoveUser(r.blockID)
	m.pendingInitialPrompt = r.text
	m.promptHeldForEnrollment = true
	// The notice, not statusMsg: the run's end overwrites statusMsg.
	m.workspaceEnrollmentNotice = m.waitingForEnrollmentNotice()
	return true
}

// handleEnrollmentRefusal handles a run result that is the engine's refusal of
// a prompt while the enrollment is pending: the prompt is held, or taken back
// (resendAfterResult, the draft). It reports whether the prompt is held. Any
// other result clears the resent mark, so a later refusal is a new one.
func (m *Model) handleEnrollmentRefusal(msg client.ResultMsg, recovery *promptRecovery) bool {
	refused := msg.Stop == stopError && isWorkspaceEnrollmentRejection(msg.Error)
	resent := m.resentRefusedPrompt
	if !refused {
		m.resentRefusedPrompt = false
		return false
	}
	if m.holdPromptForEnrollment(recovery) {
		return true
	}
	m.resendAfterResult = m.takeBackRefusedPrompt(recovery, resent)
	return false
}

// takeBackRefusedPrompt handles the enrollment refusal of a prompt that is not
// held: the enrollment is no longer pending here (a poll's connected reply
// landed first) or nothing tracks it. The prompt's transcript block is removed.
// When the enrollment is connected, and this prompt was not already sent again,
// its text is returned to be sent once; otherwise it goes back to the draft
// when the draft is empty, so the prompt is never lost.
func (m *Model) takeBackRefusedPrompt(r *promptRecovery, alreadyResent bool) string {
	if r == nil || r.sessionID != m.sessionID || r.streamGen != m.streamGen {
		return ""
	}
	m.conv.scrollback.Messages().RemoveUser(r.blockID)
	if m.enrollment.Status == client.WorkspaceEnrollmentConnected && !alreadyResent {
		return r.text
	}
	if strings.TrimSpace(m.prompt.Value()) == "" {
		m.prompt.Rewrite(r.text)
	} else {
		// A draft typed since is the newer composition; the prompt is reported,
		// never dropped.
		m.conv.addError("prompt not sent, workspace tools are not connected: " + oneLine(terminaltext.Sanitize(r.text)))
	}
	return ""
}

// waitingForEnrollmentNotice is the ambient notice while a pending enrollment
// is observed; a held prompt keeps its own wording.
func (m Model) waitingForEnrollmentNotice() string {
	notice := "waiting for browser consent — you'll be notified when connected"
	if m.promptHeldForEnrollment {
		notice = heldPromptNotice
	}
	if m.enrollment.link != "" {
		notice += " — no browser here: open " + oneLine(terminaltext.Sanitize(m.enrollment.link)) +
			" (" + m.keys.CopySelection.Help().Key + " copies it)"
	}
	return notice
}

const heldPromptNotice = "waiting for workspace tools to connect — your prompt will be sent when they are"

// releaseHeldEnrollmentPrompt returns a prompt held for the enrollment to the
// draft when the enrollment ends without connecting, so cancelling it never
// sends the prompt and never loses it. A draft typed since is kept; the held
// text is then reported, not dropped silently.
func (m *Model) releaseHeldEnrollmentPrompt() {
	if !m.promptHeldForEnrollment {
		return
	}
	held := m.pendingInitialPrompt
	m.pendingInitialPrompt, m.promptHeldForEnrollment = "", false
	if strings.TrimSpace(m.prompt.Value()) == "" {
		m.prompt.Rewrite(held)
		return
	}
	m.conv.addError("prompt not sent, workspace tools did not connect: " + oneLine(terminaltext.Sanitize(held)))
}

// finalizeWorkspaceEnrollmentConnected is the shared completion path. It sends
// the held prompt, if any, so it is sent exactly once.
func (m Model) finalizeWorkspaceEnrollmentConnected() (tea.Model, tea.Cmd) {
	if m.enrollment.controlCancel != nil {
		m.enrollment.controlCancel()
	}
	if m.enrollment.presentationCancel != nil {
		m.enrollment.presentationCancel()
	}
	m.enrollment = workspaceEnrollmentState{Status: client.WorkspaceEnrollmentConnected, controlGen: m.enrollment.controlGen}
	m.workspaceEnrollmentNotice = ""
	focusCmd := m.prompt.Focus()
	m.statusMsg = "workspace tools connected"
	return m.sendWaitingPrompt(tea.Batch(focusCmd, (&m).armLiveFeed()))
}

// sendWaitingPrompt sends the prompt that waited for the enrollment (a -p seed
// or a held typed prompt), once, and returns cmd batched with the send.
func (m Model) sendWaitingPrompt(cmd tea.Cmd) (tea.Model, tea.Cmd) {
	if p := strings.TrimSpace(m.pendingInitialPrompt); p != "" {
		held := m.promptHeldForEnrollment
		if !held && m.phase == phaseConnecting {
			// A -p seed must not go to the session being replaced. It stays for
			// the successor's launch, which sends it.
			return m, cmd
		}
		m.pendingInitialPrompt, m.promptHeldForEnrollment = "", false
		if held && (m.phase != phaseIdle || m.clearPending != nil) {
			// The user sent a newer prompt while this one waited, or is
			// clearing the session. Sending now would open a second stream over
			// the live run, or into a session about to be replaced.
			m.returnHeldPrompt(p, "prompt not sent, the session is busy: ")
			return m, cmd
		}
		if held && strings.TrimSpace(m.prompt.Value()) != "" {
			// A draft typed while waiting is the user's newer composition.
			m.conv.addError("prompt not sent, you started another draft: " + oneLine(terminaltext.Sanitize(p)))
			return m, cmd
		}
		mm, submitCmd := m.submitKeepingDraft(p)
		return mm, tea.Batch(cmd, submitCmd)
	}
	return m, cmd
}

// submitKeepingDraft submits text as a prompt without losing a draft the user
// typed meanwhile: the draft is put back after the submit. In any phase but idle
// (a run streaming, awaiting approval or MCP sign-in, a replay) the text joins
// the follow-up queue instead (sent when the run ends), so a second run is never
// opened over it. A session switch (phaseConnecting) never gets here: the seed
// waits in pendingInitialPrompt (seedMustWait).
func (m Model) submitKeepingDraft(text string) (tea.Model, tea.Cmd) {
	submit := func(m Model) (tea.Model, tea.Cmd) {
		m.prompt.Rewrite(text)
		if m.phase != phaseIdle {
			return m.queuePrompt(text)
		}
		return m.submitPrompt()
	}
	draft, pastes, media, pending := m.prompt.Value(), m.stagedPastes, m.stagedMedia, m.pendingPromptMedia
	if strings.TrimSpace(draft) == "" && len(pastes) == 0 && len(media) == 0 && len(pending.Parts) == 0 {
		return submit(m)
	}
	// Set the draft and its attachments aside: the submit would attach them to
	// the seed and clear their placeholders.
	m.stagedPastes, m.stagedMedia, m.pendingPromptMedia = nil, nil, client.MediaResult{}
	mm, cmd := submit(m)
	nm := mm.(Model)
	if nm.prompt.Value() != "" {
		// The submit returned early and left the seed in the input; report it
		// rather than lose it under the restored draft.
		nm.conv.addError("prompt not sent: " + oneLine(terminaltext.Sanitize(text)))
	}
	nm.prompt.Rewrite(draft)
	nm.stagedPastes, nm.stagedMedia, nm.pendingPromptMedia = pastes, media, pending
	return nm, cmd
}

// returnHeldPrompt puts text back in an empty draft, or reports it with the
// given prefix when a newer draft exists, so it is never lost.
func (m *Model) returnHeldPrompt(text, reportPrefix string) {
	if strings.TrimSpace(m.prompt.Value()) == "" {
		m.prompt.Rewrite(text)
		return
	}
	m.conv.addError(reportPrefix + oneLine(terminaltext.Sanitize(text)))
}

// friendlyWorkspaceEnrollmentRejection replaces the one pre-prompt server gate
// rejection with the built-in command that resolves it.
func friendlyWorkspaceEnrollmentRejection(raw string) string {
	if isWorkspaceEnrollmentRejection(raw) {
		return "workspace tools aren't connected — run /mcp-refresh before sending a prompt to enable protected tools"
	}
	return raw
}

func isWorkspaceEnrollmentCollision(raw string) bool {
	return (strings.Contains(raw, "workspace tool ") &&
		strings.Contains(raw, "conflicts with an existing registration") ||
		strings.Contains(raw, "workspace enrollment registration collision")) &&
		strings.Contains(raw, "correct the broker configuration and retry")
}

// workspaceEnrollmentPendingMarker is the text of the engine's refusal of a
// prompt while the session's workspace enrollment is pending. The ui package
// cannot import the engine; a server test pins this text against a real run.
const workspaceEnrollmentPendingMarker = "while workspace enrollment is pending"

func isWorkspaceEnrollmentRejection(raw string) bool {
	return strings.Contains(raw, workspaceEnrollmentPendingMarker)
}
