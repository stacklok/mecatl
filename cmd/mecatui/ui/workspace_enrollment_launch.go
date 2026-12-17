package ui

import (
	"context"
	"errors"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
)

// Enrollment at launch: every session bind that this TUI makes starts the
// workspace-services enrollment itself, so the first prompt can already use the
// gateway tools. The rules that keep it safe:
//
//   - every bind through applySessionReady is a new broker incarnation with no
//     completed enrollment (internal/adapter/server/placement_successor.go), so
//     connecting resets nothing, even when /effort or /models carried history
//     over. The one thing connect would destroy is a completed enrollment on a
//     session that has messages, so a resumed session is read first: completed
//     or not_required does nothing; pending connects only to observe; not_started,
//     unknown and unavailable connect on purpose (after a restart the tools are
//     really gone). When the status cannot be read, only a session this TUI just
//     created is connected, and any other gets the /mcp-refresh hint;
//   - a browser opens at most once per enrollment ID per TUI process;
//   - after the user cancels, declines or lets an enrollment expire, nothing
//     starts automatically until /mcp-refresh clears that latch;
//   - without a display no browser is launched: the link is shown in the footer
//     and copied only when the user presses the copy key.

// Connector inventory values the launch decision reads (harness.proto
// ListSessionMcpConnectorsResponse).
const (
	connectorAvailabilityAvailable = "available"
	connectorEnrollmentPending     = "pending"
	connectorEnrollmentCompleted   = "completed"
	connectorEnrollmentNotRequired = "not_required"
)

const (
	resumeEnrollmentHint        = "protected tools missing? run /mcp-refresh to connect workspace services"
	declinedEnrollmentHint      = "workspace tools are not connected — run /mcp-refresh to connect them"
	activeRunRefusalText        = "session has an active run"
	invalidEnrollmentLinkNotice = "workspace tool connection link was refused: "
)

// enrollmentLaunchState is the per-process memory of automatic enrollment. It
// is shared by every copy of the Model on purpose: it outlives each session.
type enrollmentLaunchState struct {
	opened   map[string]struct{} // enrollment IDs this TUI already presented
	declined bool                // the user cancelled, declined or let one expire
}

func (s *enrollmentLaunchState) wasOpened(id string) bool {
	if s == nil {
		return false
	}
	_, ok := s.opened[id]
	return ok
}

func (s *enrollmentLaunchState) markOpened(id string) {
	if s == nil || id == "" {
		return
	}
	if len(s.opened) >= 64 {
		s.opened = nil
	}
	if s.opened == nil {
		s.opened = map[string]struct{}{}
	}
	s.opened[id] = struct{}{}
}

func (s *enrollmentLaunchState) isDeclined() bool { return s != nil && s.declined }

func (s *enrollmentLaunchState) setDeclined(v bool) {
	if s != nil {
		s.declined = v
	}
}

// enrollmentLaunchStatusMsg carries the launch-time connector status read.
type enrollmentLaunchStatusMsg struct {
	sessionID string
	gen       uint64
	created   bool
	inventory client.MCPConnectorInventory
	err       error
}

// beginEnrollmentAtLaunch runs after every session bind. created is true when
// applySessionReady binds a session this TUI just made (launch, /clear,
// /effort, /models, a worktree switch), including one that carried history over:
// each is a new broker incarnation without a completed enrollment, so connect
// resets nothing. It is false for a resumed session, which is only connected
// when the server says it is not enrolled. It never blocks the model: the status read and the
// connect run as commands, and a -p seed prompt waits in pendingInitialPrompt
// until releaseLaunchPrompts or finalizeWorkspaceEnrollmentConnected sends it.
func (m Model) beginEnrollmentAtLaunch(created bool) (Model, tea.Cmd) {
	if !m.workspaceEnrollmentActive() {
		return m, nil
	}
	if m.enrollment.controlCancel != nil {
		m.enrollment.controlCancel()
	}
	if m.enrollment.presentationCancel != nil {
		m.enrollment.presentationCancel()
	}
	m.enrollment = workspaceEnrollmentState{controlGen: m.enrollment.controlGen}
	m.workspaceEnrollmentNotice = ""
	// A status read from an earlier bind (even of the same session) must not
	// act on this one. controlGen is kept in the reset above so a connect reply
	// from an earlier bind stays stale.
	m.launchGen++
	if m.deps.WorkspaceEnrollment == nil || m.sessionID == "" {
		m.workspaceEnrollmentNotice = resumeEnrollmentHint
		return m.releaseLaunchPrompts()
	}
	if m.caps.MCPConnectorStatus {
		if reader, ok := m.deps.MCP.(client.MCPConnectorReader); ok && reader != nil {
			m.enrollment.auto = true
			sessionID, ctx, gen := m.sessionID, m.deps.Ctx, m.launchGen
			return m, func() tea.Msg {
				readCtx, cancel := context.WithTimeout(ctx, workspaceEnrollmentTimeout)
				defer cancel()
				inventory, err := reader.ListMCPConnectors(readCtx, sessionID)
				return enrollmentLaunchStatusMsg{sessionID: sessionID, gen: gen, created: created, inventory: inventory, err: err}
			}
		}
	}
	return m.decideWithoutStatus(created)
}

// decideWithoutStatus is the launch decision when the connector status cannot
// be read. Only a session bound through applySessionReady (created) is
// connected, even if it carried history: it is a new incarnation with nothing
// to reset. A resumed one is left alone because connect could reset a completed
// enrollment.
func (m Model) decideWithoutStatus(created bool) (Model, tea.Cmd) {
	if created {
		return m.startLaunchConnect(false)
	}
	m.enrollment = workspaceEnrollmentState{controlGen: m.enrollment.controlGen}
	m.workspaceEnrollmentNotice = resumeEnrollmentHint
	return m.releaseLaunchPrompts()
}

// applyEnrollmentLaunchStatus reduces the launch-time status read.
func (m Model) applyEnrollmentLaunchStatus(msg enrollmentLaunchStatusMsg) (Model, tea.Cmd) {
	if msg.sessionID != m.sessionID || msg.gen != m.launchGen || !m.enrollment.auto || m.enrollment.busy || m.enrollment.ID != "" {
		return m, nil
	}
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			m.enrollment = workspaceEnrollmentState{controlGen: m.enrollment.controlGen}
			return m, nil
		}
		return m.decideWithoutStatus(msg.created)
	}
	inventory := msg.inventory
	if inventory.Availability == connectorAvailabilityAvailable {
		switch inventory.EnrollmentState {
		case connectorEnrollmentCompleted, connectorEnrollmentNotRequired:
			// Nothing to do. Never connect here: on a session with messages it
			// would reset the completed enrollment and begin another. A prompt
			// that waited for the read is sent, as after a connect.
			m.enrollment = workspaceEnrollmentState{controlGen: m.enrollment.controlGen}
			m.workspaceEnrollmentNotice = ""
			mm, cmd := m.sendWaitingPrompt(nil)
			return mm.(Model), cmd
		case connectorEnrollmentPending:
			// Connect only observes a pending enrollment; the declined latch
			// does not apply because nothing new starts.
			return m.startLaunchConnect(true)
		}
	}
	// not_started, unknown, or unavailable (for example after a restart). Known
	// race: if another client completes the enrollment between the read and this
	// connect, connect resets it. Accepted; a full fix needs a server change.
	return m.startLaunchConnect(false)
}

// startLaunchConnect starts an automatic connect. The declined latch blocks it
// unless observing is true (a pending enrollment already exists).
func (m Model) startLaunchConnect(observing bool) (Model, tea.Cmd) {
	if !observing && m.launch.isDeclined() {
		m.enrollment = workspaceEnrollmentState{controlGen: m.enrollment.controlGen}
		m.workspaceEnrollmentNotice = declinedEnrollmentHint
		return m.releaseLaunchPrompts()
	}
	m.enrollment = workspaceEnrollmentState{auto: true, busy: true, controlGen: m.enrollment.controlGen}
	m.workspaceEnrollmentNotice = "connecting workspace tools…"
	mm, cmd := m.startWorkspaceEnrollmentControl(connectAction)
	return mm.(Model), cmd
}

// abandonLaunchEnrollment ends an automatic enrollment that will not proceed:
// the notice says how to continue and held prompts are released.
func (m Model) abandonLaunchEnrollment(notice string) (Model, tea.Cmd) {
	m.enrollment = workspaceEnrollmentState{controlGen: m.enrollment.controlGen}
	m.workspaceEnrollmentNotice = notice
	return m.releaseLaunchPrompts()
}

// isActiveRunRefusal matches the server's refusal of a connect while the session
// has a run (internal/adapter/server pins the text against a real run).
func isActiveRunRefusal(raw string) bool {
	return strings.Contains(raw, activeRunRefusalText)
}

// releaseLaunchPrompts releases everything waiting on the enrollment when it
// leaves no pending enrollment: a typed prompt goes back to the draft, and a -p
// seed prompt is sent without the gateway tools, so -p never hangs.
func (m Model) releaseLaunchPrompts() (Model, tea.Cmd) {
	m.releaseHeldEnrollmentPrompt()
	if m.seedMustWait() {
		return m, nil
	}
	if p := strings.TrimSpace(m.pendingInitialPrompt); p != "" && m.deps.DebugTarget == "" {
		m.pendingInitialPrompt = ""
		mm, cmd := m.submitKeepingDraft(p)
		return mm.(Model), cmd
	}
	if mm, cmd, ok := m.startInitialPrompt(); ok {
		return mm.(Model), cmd
	}
	return m, nil
}

// seedMustWait reports whether a -p seed has to stay in pendingInitialPrompt: a
// session switch (/clear, /models, /effort, a worktree switch) is in flight, so
// the seed belongs to the successor. Queueing it now would lose it when the
// switch resets the queue, and sending it would go to the outgoing session. The
// successor's launch sends it; releaseSeedAfterFailedSwitch does if the switch
// fails.
func (m Model) seedMustWait() bool {
	return strings.TrimSpace(m.pendingInitialPrompt) != "" && !m.promptHeldForEnrollment && m.phase == phaseConnecting
}

// releaseSeedAfterFailedSwitch is called where a failed switch returns the
// phase to idle on the source session: a seed kept for the successor is sent to
// the source, unless its enrollment is still running (that ends with a release).
func (m Model) releaseSeedAfterFailedSwitch(cmd tea.Cmd) (Model, tea.Cmd) {
	if strings.TrimSpace(m.pendingInitialPrompt) == "" || m.promptHeldForEnrollment || m.enrollment.auto {
		return m, cmd
	}
	mm, relCmd := m.releaseLaunchPrompts()
	return mm, tea.Batch(cmd, relCmd)
}

// holdsTypedPrompt reports whether a typed prompt must wait for an enrollment
// this TUI started automatically (its status read, connect, or consent).
func (m Model) holdsTypedPrompt() bool { return m.enrollment.auto }

// holdTypedPrompt moves the typed text prompt into the held-prompt slot, which
// is sent when the enrollment connects and returned to the draft otherwise. It
// reports whether the prompt was taken. A prompt with attachments is left to the
// server's own refusal.
func (m *Model) holdTypedPrompt() bool {
	text := strings.TrimSpace(m.prompt.Value())
	if text == "" || len(m.stagedMedia) > 0 || len(m.stagedPastes) > 0 || len(m.pendingPromptMedia.Parts) > 0 {
		return false
	}
	if strings.TrimSpace(m.pendingInitialPrompt) != "" {
		// The notice, not statusMsg: the footer shows the notice first.
		m.workspaceEnrollmentNotice = "workspace tools are still connecting — wait a moment before sending another prompt"
		return true
	}
	m.pendingInitialPrompt = text
	m.promptHeldForEnrollment = true
	m.prompt.Reset()
	m.workspaceEnrollmentNotice = m.waitingForEnrollmentNotice()
	return true
}

// linkUnavailable ends the wait for a pending enrollment whose sign-in link this
// TUI can no longer get. Prompts are released, nothing polls, and the err it
// sets makes the next /mcp-refresh retry, which cancels the enrollment and
// begins a new one with a fresh link.
func (m Model) linkUnavailable() (tea.Model, tea.Cmd) {
	notice := "the sign-in link for this pending connection isn't available here — run /mcp-refresh to start a new one"
	m.enrollment.auto = false
	m.enrollment.unpresented = false
	m.enrollment.presentationDelivered = false
	m.enrollment.err = notice
	m.workspaceEnrollmentNotice = notice
	return m.releaseLaunchPrompts()
}

// observeWorkspaceEnrollment polls a pending enrollment without opening a
// browser for it.
func (m Model) observeWorkspaceEnrollment() (tea.Model, tea.Cmd) {
	m.enrollment.presentationDelivered = true
	m.workspaceEnrollmentNotice = m.waitingForEnrollmentNotice()
	return m, workspaceEnrollmentPollTickCmd(m.sessionID, m.enrollment.ID, m.enrollment.controlGen)
}

// presentWorkspaceEnrollment decides what to do with the link of a pending
// enrollment returned by a connect or retry: open it, show it, or only observe.
func (m Model) presentWorkspaceEnrollment(action, rawURL string) (tea.Model, tea.Cmd) {
	automatic := m.enrollment.auto && action == connectAction
	if rawURL == "" {
		pending := m.enrollment.Status == client.WorkspaceEnrollmentPending && action != checkAction
		if pending && !m.launch.wasOpened(m.enrollment.ID) && (automatic || m.deps.OpenURL != nil) {
			// A pending enrollment this TUI never presented, answered without a
			// link: the older OAuth path presents its address only from begin.
			return m.linkUnavailable()
		}
		if automatic || (pending && m.deps.OpenURL != nil) {
			return m.observeWorkspaceEnrollment()
		}
		if m.deps.OpenURL == nil {
			m.enrollment.err = "browser opening is unavailable"
			m.workspaceEnrollmentNotice = m.enrollment.err
		}
		return m, nil
	}
	if action == checkAction {
		return m, nil
	}
	if err := client.ValidateBrowserURL(rawURL); err != nil {
		m.enrollment.err = invalidEnrollmentLinkNotice + oneLine(terminaltext.Sanitize(err.Error()))
		m.workspaceEnrollmentNotice = m.enrollment.err
		m.enrollment.auto = false
		mm, cmd := m.releaseLaunchPrompts()
		return mm, cmd
	}
	if automatic && m.launch.isDeclined() {
		// The user turned a connection down: observe this one, never open it.
		// Nothing the user can finish is waiting, so prompts are released.
		m.enrollment.auto = false
		m.enrollment.unpresented = true
		mm, cmd := m.observeWorkspaceEnrollment()
		om := mm.(Model)
		om.workspaceEnrollmentNotice = "workspace tools are connecting but the link was not opened — run /mcp-refresh to open it"
		om, relCmd := om.releaseLaunchPrompts()
		return om, tea.Batch(cmd, relCmd)
	}
	if m.deps.NoBrowserDisplay {
		// No browser is launched here, so showing the link again is safe even
		// when this enrollment was presented before (a rebind lost the footer).
		m.launch.markOpened(m.enrollment.ID)
		return m.showEnrollmentLink(rawURL)
	}
	if automatic && m.launch.wasOpened(m.enrollment.ID) {
		// A browser already opened for this enrollment; never open a second one.
		// /mcp-refresh asks the server for the link again.
		m.enrollment.auto = false
		m.enrollment.unpresented = true
		mm, cmd := m.observeWorkspaceEnrollment()
		om := mm.(Model)
		om.workspaceEnrollmentNotice = "workspace tools are connecting; the sign-in page was opened earlier — run /mcp-refresh to open it again"
		om, relCmd := om.releaseLaunchPrompts()
		return om, tea.Batch(cmd, relCmd)
	}
	m.launch.markOpened(m.enrollment.ID)
	if m.deps.OpenURL == nil {
		m.enrollment.err = "browser opening is unavailable"
		m.workspaceEnrollmentNotice = m.enrollment.err
		return m, nil
	}
	return m.startWorkspaceEnrollmentPresentation(rawURL)
}

// showEnrollmentLink is the no-display path. The link is kept only in the
// enrollment state, shown in the footer notice, never written to the
// conversation or the clipboard on its own; the copy key copies it. The state is
// dropped with the enrollment.
func (m Model) showEnrollmentLink(link string) (tea.Model, tea.Cmd) {
	m.enrollment.link = link
	m.enrollment.presentationDelivered = true
	m.workspaceEnrollmentNotice = m.waitingForEnrollmentNotice()
	return m, workspaceEnrollmentPollTickCmd(m.sessionID, m.enrollment.ID, m.enrollment.controlGen)
}

// copyEnrollmentLink is the copy action for the link shown without a display.
func (m Model) copyEnrollmentLink() (Model, tea.Cmd) {
	mm, cmd := m.copyPayload(m.enrollment.link)
	if cmd != nil {
		// The notice outranks statusMsg in the footer, so confirm there.
		mm.workspaceEnrollmentNotice = "link copied — " + mm.waitingForEnrollmentNotice()
	}
	return mm, cmd
}
