package ui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/modeldisplay"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
	"github.com/stacklok/mecatl/cmd/mecatui/theme"
	"github.com/stacklok/mecatl/cmd/mecatui/ui/internal/bounded"
)

// Schedule setup obtains the owner's grant for a schedule's unattended runs.
// The review shows the server's current version of the schedule and sends
// back the digest of exactly that version, so a schedule that changes between
// review and setup is refused and shown again rather than authorized blind.

type scheduleSetupPhase int

const (
	setupReviewing scheduleSetupPhase = iota
	setupPending
	setupRefreshing
	setupDone
)

// scheduleSetupView is the setup review of one schedule.
type scheduleSetupView struct {
	sched   client.Schedule // the version under review; its digest is sent
	back    scheduleView
	phase   scheduleSetupPhase
	reason  string // why the review opened, such as after create or edit
	notice  string // the schedule changed since the owner reviewed it
	refused string // the precondition refusal a re-read is checking
	err     string // the last attempt's failure
	result  client.ScheduleSetup
	renewal bool
	detail  bounded.Viewport
	rows    int
}

// scheduleSetupUnavailableText says why setup is not offered.
const scheduleSetupUnavailableText = "schedule setup is not available on this server: it needs the identity broker with schedule grants turned on"

// openSetup opens the setup review of row, or explains why it cannot.
func (s *scheduleState) openSetup(row client.Schedule, reason string) {
	if !s.deps.caps.ScheduleSetup {
		s.actionErr, s.notice = "", scheduleSetupUnavailableText
		return
	}
	if row.Setup == nil || row.Setup.Digest == "" {
		s.actionErr, s.notice = "", "cannot set up "+row.Spec.Name+": the server reported no setup status for it"
		return
	}
	back := s.view
	if back != scheduleInspect && back != scheduleDetails {
		back = schedulePanel
	}
	s.setup = scheduleSetupView{sched: row, back: back, reason: reason}
	s.actionErr, s.notice = "", ""
	s.view = scheduleSetup
}

func (s *scheduleState) setupKey(msg tea.KeyPressMsg) (tea.Cmd, bool, bool) {
	if move, nav := boundedNavigationMove(msg, s.deps.keys); nav {
		s.setup.detail.Move(move, s.setup.rows)
		return nil, true, false
	}
	switch {
	case key.Matches(msg, s.deps.keys.Close):
		s.view = s.setup.back
	case key.Matches(msg, s.deps.keys.Choose):
		switch s.setup.phase {
		case setupDone:
			s.view = s.setup.back
		case setupReviewing:
			return s.submitSetup(), true, false
		}
	}
	return nil, true, false
}

// submitSetup sets the reviewed version up; the client refreshes its access
// token first, since setup spends it.
func (s *scheduleState) submitSetup() tea.Cmd {
	if s.pendingAction != "" || s.compact {
		return nil
	}
	setup := s.setup.sched.Setup
	if setup == nil || setup.Digest == "" {
		s.setup.err = "cannot set up: the server reported no setup status for this schedule"
		return nil
	}
	name, digest := s.setup.sched.Spec.Name, setup.Digest
	cmd := s.mutate(client.SetUpScheduleCmd(s.deps.ctx, s.lister, name, digest), "setup", name)
	s.setup.phase, s.setup.err = setupPending, ""
	return cmd
}

// handleSetupResult settles a setup. A refusal because the schedule changed
// reads it again for review; any other failure leaves it to retry.
func (s *scheduleState) handleSetupResult(r scheduleResultMsg) (tea.Cmd, bool, bool) {
	result, ok := r.result.(client.ScheduleSetupMsg)
	if !ok || result.Name != r.name {
		return nil, true, false
	}
	s.pendingAction, s.pendingName = "", ""
	s.invalidateReads()
	// The review owns the result only while the owner is still looking at it;
	// otherwise the panel reports it.
	reviewing := s.setup.sched.Spec.Name == r.name && s.setup.phase == setupPending
	viewing := reviewing && s.view == scheduleSetup
	if reviewing && !viewing {
		s.setup.phase = setupReviewing
	}
	cmds := []tea.Cmd{s.listCmd()}
	if result.Err == nil {
		s.notice = scheduleSetupDoneText(r.name, result.Setup, result.Renewal)
		if reviewing {
			s.setup.phase, s.setup.result, s.setup.renewal = setupDone, result.Setup, result.Renewal
		}
	} else {
		var failure string
		reason := client.ServerErrorText(result.Err)
		switch client.ClassifyScheduleSetupError(result.Err) {
		case client.ScheduleSetupStale:
			if viewing {
				s.setup.refused = reason
				cmds = append(cmds, s.refreshSetupCmd())
				break
			}
			failure = "setup of " + r.name + " was refused (" + reason + "); press s to review the version the server holds"
		case client.ScheduleSetupUnavailable:
			failure = "schedule setup is not available on this server: " + reason
		default:
			failure = "setup failed: " + reason + " — the schedule exists; set it up again to retry"
		}
		if viewing && failure != "" {
			s.setup.phase, s.setup.err = setupReviewing, failure
		} else if failure != "" {
			s.actionErr = failure
		}
	}
	if s.view == scheduleInspect || s.view == scheduleDetails {
		cmds = append(cmds, s.inspectCmd())
	}
	return tea.Batch(cmds...), true, false
}

func (s *scheduleState) refreshSetupCmd() tea.Cmd {
	s.setupRequest++
	s.setup.phase = setupRefreshing
	name := s.setup.sched.Spec.Name
	return s.wrap(client.GetScheduleCmd(s.deps.ctx, s.lister, name), "setupRefresh", name, s.setupRequest)
}

// handleSetupRefresh shows the owner the version the server now holds.
func (s *scheduleState) handleSetupRefresh(r scheduleResultMsg) {
	if r.request != s.setupRequest || s.setup.phase != setupRefreshing || s.setup.sched.Spec.Name != r.name {
		return
	}
	result, ok := r.result.(client.ScheduleMsg)
	if !ok || result.Err == nil && result.Schedule.Spec.Name != r.name {
		return
	}
	s.setup.phase = setupReviewing
	refused := s.setup.refused
	s.setup.refused = ""
	if result.Err != nil {
		s.setup.err = "the server refused the setup (" + refused + ") and the schedule could not be read again: " + client.ServerErrorText(result.Err)
		return
	}
	reviewed := ""
	if s.setup.sched.Setup != nil {
		reviewed = s.setup.sched.Setup.Digest
	}
	s.setup.sched = result.Schedule
	s.setup.detail.Reset()
	setup := result.Schedule.Setup
	switch {
	case setup == nil || setup.Digest == "":
		s.setup.err = "the server no longer reports a setup status for this schedule"
	case setup.Digest == reviewed:
		// The same precondition reason covers refusals that are not about
		// content, such as a pending deletion; an unchanged digest means the
		// owner already reviewed this version, so say so rather than loop.
		s.setup.err = "the server refused the setup: " + refused + ". The schedule has not changed since you reviewed it."
	default:
		s.setup.notice = "The server refused the setup (" + refused + "). This is the version it holds now; review it before you set it up."
	}
}

func (s *scheduleState) renderSetup(width, height int) (string, []ClickableRegion) {
	th := s.deps.theme
	verb := "set up"
	if s.setup.sched.Setup != nil && s.setup.sched.Setup.IsSetUp() {
		verb = "renew"
	}
	title := skillsTextLines(th.Style("title"), verb+" schedule — "+terminaltext.SanitizeSingleLine(terminaltext.ExpandTabs(s.setup.sched.Spec.Name, terminaltext.DefaultTabWidth)), width)
	var status []string
	if s.setup.err != "" {
		status = append(status, skillsTextLines(th.Style("errorText"), terminaltext.Sanitize(s.setup.err), width)...)
	}
	switch s.setup.phase {
	case setupPending:
		status = append(status, skillsTextLines(th.Style("muted"), "setting up… (closing does not undo it)", width)...)
	case setupRefreshing:
		status = append(status, skillsTextLines(th.Style("muted"), "the server refused the setup; reading the schedule again…", width)...)
	}
	foot := skillsTextLines(th.Style("muted"), s.setupHints(verb), width)
	rows := height - len(title) - len(status) - len(foot) - 1
	if width < 16 || rows < 3 {
		return s.renderCompact(width)
	}
	lines := s.setupLines(width)
	s.setup.detail.SetGeometry(width, rows-1, 0, bounded.Clip)
	s.setup.rows = len(lines)
	view := s.setup.detail.View(lines)
	body := append([]string{}, title...)
	body = append(body, status...)
	body = append(body, ansi.Cut(fmt.Sprintf("↑ %d · ↓ %d more", view.Above, view.Below), 0, width))
	body = append(body, view.Rows...)
	for len(body) < height-len(foot) {
		body = append(body, "")
	}
	s.compact = false
	return strings.Join(append(body, foot...), "\n"), nil
}

func (s *scheduleState) setupHints(verb string) string {
	back := s.deps.marks.closeOnly + ": back"
	choose := s.chooseKey()
	switch s.setup.phase {
	case setupPending:
		return back + " (operation continues)"
	case setupDone:
		if choose != "" {
			return choose + "/" + back
		}
		return back
	case setupReviewing:
		hints := s.deps.marks.scroll + ": scroll  "
		if choose != "" {
			label := verb
			if s.setup.err != "" {
				label = "retry setup"
			}
			hints += choose + ": " + label + "  "
		}
		return hints + back
	}
	return back
}

// setupLines is the setup body wrapped to width: what the owner authorizes,
// then the schedule's prompt fenced below it.
func (s *scheduleState) setupLines(width int) []string {
	th := s.deps.theme
	lines := skillsTextLines(th.Style("text"), s.setupBody(), width)
	if s.setup.phase == setupDone {
		return lines
	}
	return append(lines, schedulePromptLines(th, s.setup.sched.Spec.Prompt, width)...)
}

// setupBody is what the owner authorizes, or, once set up, what they got.
// Every fact is one line of its own. The prompt is not part of it: it may be
// agent-written, so schedulePromptLines renders it after the facts, fenced.
func (s *scheduleState) setupBody() string {
	var b strings.Builder
	spec := s.setup.sched.Spec
	if s.setup.phase == setupDone {
		b.WriteString(terminaltext.Sanitize(scheduleSetupDoneText(spec.Name, s.setup.result, s.setup.renewal)) + "\n\n")
		b.WriteString(scheduleCeilingText(s.setup.result, s.deps.caps.ScheduleSetupCeiling) + "\n")
		b.WriteString(scheduleLeftOutText(s.setup.result.LeftOut) + "\n")
		return b.String()
	}
	if s.setup.reason != "" {
		b.WriteString(terminaltext.Sanitize(s.setup.reason) + "\n\n")
	}
	if s.setup.notice != "" {
		b.WriteString(terminaltext.Sanitize(s.setup.notice) + "\n\n")
	}
	b.WriteString(scheduleSetupAuthorizationText(s.setup.sched, s.deps.caps.ScheduleSetupCeiling))
	return b.String()
}

// scheduleSetupAuthorizationText is what setting sched up authorizes, and its
// current setup state. The /schedule setup review and the conversation's
// schedule-setup ask both show it. ceilingListed reports whether the server
// lists the setup ceiling's servers and tools.
func scheduleSetupAuthorizationText(sched client.Schedule, ceilingListed bool) string {
	var b strings.Builder
	spec := sched.Spec
	b.WriteString("Setting up lets this schedule's runs act for you at the MCP gateway while you are away, until the grant ends. You are authorizing:\n\n")
	trigger := triggerSummary(spec)
	if spec.Timezone != "" {
		trigger += " (" + spec.Timezone + ")"
	}
	b.WriteString("trigger: " + terminaltext.SanitizeSingleLine(trigger) + "\n")
	mode := spec.Mode
	if mode == "" {
		mode = "server default"
	}
	b.WriteString("permission mode: " + terminaltext.SanitizeSingleLine(mode) + "\n")
	b.WriteString("runs may change things: " + yesNo(spec.Mutating) + "\n")
	if spec.Selector.ProviderID != "" || spec.Selector.ModelID != "" {
		b.WriteString("model: " + modeldisplay.QualifiedID(spec.Selector.ProviderID, spec.Selector.ModelID) + "\n")
	}
	if spec.Profile != "" {
		b.WriteString("workspace access: " + scheduleWorkspaceAccessText(spec.Profile) + "\n")
	}
	for _, setting := range scheduleRunSettings(spec) {
		b.WriteString(setting + "\n")
	}
	if setup := sched.Setup; setup != nil {
		b.WriteString(scheduleCeilingText(*setup, ceilingListed) + "\nSetup checks them now and leaves out any you have not connected.\n")
		b.WriteString("\ncurrently: " + scheduleSetupStateText(*setup) + "\n")
	}
	return b.String()
}

// schedulePromptGutter starts every row of a fenced prompt, wrapped rows
// included, and no row of the facts above it, so prompt text cannot pass for
// a fact even without color.
const schedulePromptGutter = "│ "

// schedulePromptLines fences a schedule's prompt, which may be agent-written:
// a label, then each row behind schedulePromptGutter in a muted style, with
// terminal controls removed and runs of blank lines collapsed to one so
// padding cannot push text out of view.
func schedulePromptLines(th theme.Theme, prompt string, width int) []string {
	out := []string{""}
	out = append(out, skillsTextLines(th.Style("muted"), schedulePromptLabel, width)...)
	inner := max(1, width-ansi.StringWidth(schedulePromptGutter))
	for _, line := range schedulePromptRows(prompt) {
		for _, row := range strings.Split(ansi.Hardwrap(line, inner, true), "\n") {
			out = append(out, th.Style("border").Render(schedulePromptGutter)+th.Style("muted").Render(row))
		}
	}
	return out
}

// schedulePromptLabel heads a fenced prompt.
const schedulePromptLabel = "prompt, as the author wrote it (each line marked │):"

// schedulePromptRows is a schedule's prompt as display rows, before wrapping:
// terminal controls removed, line separators split, tabs expanded, trailing
// spaces trimmed and runs of blank lines collapsed to one.
func schedulePromptRows(prompt string) []string {
	text := strings.NewReplacer("\u2028", "\n", "\u2029", "\n").Replace(terminaltext.Sanitize(prompt))
	text = terminaltext.ExpandTabs(text, terminaltext.DefaultTabWidth)
	var out []string
	blank := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, " ")
		if line == "" {
			if blank {
				continue
			}
			blank = true
		} else {
			blank = false
		}
		out = append(out, line)
	}
	return out
}

// scheduleRunSettings are the run-defining settings the edit form does not
// author, one line each, so neither the setup review nor an edit hides what
// setup binds.
func scheduleRunSettings(spec client.ScheduleSpec) []string {
	var out []string
	if l := spec.Limits; l != (client.ScheduleLimits{}) {
		var caps []string
		if l.MaxTurns > 0 {
			caps = append(caps, fmt.Sprintf("%d model turns", l.MaxTurns))
		}
		if l.MaxToolCalls > 0 {
			caps = append(caps, fmt.Sprintf("%d tool calls", l.MaxToolCalls))
		}
		if l.MaxConsecutiveFailures > 0 {
			caps = append(caps, fmt.Sprintf("%d tool failures in a row", l.MaxConsecutiveFailures))
		}
		out = append(out, "limits per run: at most "+strings.Join(caps, ", "))
	}
	if spec.CarryContext {
		out = append(out, "carried context: each run sees the previous run's conversation, as untrusted context")
	}
	if spec.Parts > 0 {
		out = append(out, fmt.Sprintf("attachments: %d image or audio parts sent with the prompt", spec.Parts))
	}
	if spec.OneShotRetry && spec.Trigger.Cron == "" {
		retries := "the server's default number of"
		if spec.OneShotMaxRetries > 0 {
			retries = fmt.Sprint(spec.OneShotMaxRetries)
		}
		out = append(out, "retries: a failed one-shot run is retried up to "+retries+" times")
	}
	return out
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

// scheduleSetupDoneText reports a completed setup with its horizon.
func scheduleSetupDoneText(name string, setup client.ScheduleSetup, renewal bool) string {
	verb := "set up "
	if renewal {
		verb = "renewed "
	}
	return verb + name + " until " + formatScheduleTime(setup.Horizon) + " UTC"
}

// scheduleCeilingText is the most a schedule's runs may use: the servers and
// tools its definition allows where the server reports them (listed), and a
// description of them otherwise.
func scheduleCeilingText(setup client.ScheduleSetup, listed bool) string {
	if !listed {
		return "the most runs may use: the gateway servers this deployment's agent definition allows."
	}
	if len(setup.Ceiling) == 0 {
		return "the most runs may use: no gateway servers; the agent definition allows none."
	}
	var b strings.Builder
	b.WriteString("the most runs may use, as the agent definition allows:")
	for _, server := range setup.Ceiling {
		tools := "every tool"
		switch {
		case len(server.Tools) > 0:
			tools = "only " + strings.Join(server.Tools, ", ")
		case len(server.ExceptTools) > 0:
			tools = "every tool except " + strings.Join(server.ExceptTools, ", ")
		}
		b.WriteString("\n  " + server.Server + ": " + tools)
	}
	return terminaltext.Sanitize(b.String())
}

// scheduleLeftOutText names the gateway servers setup left out.
func scheduleLeftOutText(leftOut []string) string {
	if len(leftOut) == 0 {
		return "No gateway servers were left out."
	}
	return "Left out: " + terminaltext.Sanitize(strings.Join(leftOut, ", ")) + ". These listed no tools while you were present, usually because you have not connected your account with that provider. Connect it at the gateway, then renew to bring them in."
}

// scheduleSetupLabel is a short name for a setup state; a state this client
// does not recognise is shown as the server sent it.
func scheduleSetupLabel(state string) string {
	switch state {
	case client.ScheduleSetupNotSetUp:
		return "not set up"
	case client.ScheduleSetupChangedSinceSetup:
		return "changed since setup"
	case client.ScheduleSetupGrantLost:
		return "grant lost"
	case client.ScheduleSetupSetUp:
		return "set up"
	case client.ScheduleSetupExpired:
		return "expired"
	case client.ScheduleSetupRevoked:
		return client.ScheduleSetupRevoked
	case client.ScheduleSetupEnded:
		return "ended"
	default:
		return terminaltext.SanitizeSingleLine(state)
	}
}

// scheduleSetupStateText is a setup state with its remedy.
func scheduleSetupStateText(setup client.ScheduleSetup) string {
	switch setup.State {
	case client.ScheduleSetupSetUp:
		return "set up until " + formatScheduleTime(setup.Horizon) + " UTC"
	case client.ScheduleSetupNotSetUp:
		return "not set up; its runs cannot act for you until you set it up"
	case client.ScheduleSetupChangedSinceSetup:
		return "changed since setup in what its runs do; review it and set it up again"
	case client.ScheduleSetupGrantLost:
		return "grant lost: the identity broker no longer holds it, for example after a restart; set it up again"
	case client.ScheduleSetupExpired:
		return "expired at " + formatScheduleTime(setup.Horizon) + " UTC; set it up again"
	case client.ScheduleSetupRevoked:
		return "revoked; set it up again to restore it"
	case client.ScheduleSetupEnded:
		return "ended: the identity broker ended its grant because the schedule was deleted"
	default:
		return scheduleSetupLabel(setup.State) + ": not recognised, so treated as not set up; set it up"
	}
}

// scheduleSetupBadge is the list row's setup cell.
func scheduleSetupBadge(setup client.ScheduleSetup) string {
	if setup.IsSetUp() {
		return "set up until " + formatScheduleTime(setup.Horizon)
	}
	return "needs setup (" + scheduleSetupLabel(setup.State) + ")"
}

// scheduleSetupDetailText is the details view's setup section; empty where
// the server reports no setup status.
func scheduleSetupDetailText(sched client.Schedule, available, ceiling bool) string {
	setup := sched.Setup
	if setup == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nsetup\n" + scheduleSetupStateText(*setup) + "\n")
	if setup.IsSetUp() || setup.State == client.ScheduleSetupExpired {
		if ceiling {
			b.WriteString(scheduleCeilingText(*setup, true) + "\n")
		}
		b.WriteString(scheduleLeftOutText(setup.LeftOut) + "\n")
	}
	switch {
	case !available:
		b.WriteString(scheduleSetupUnavailableText + "\n")
	case setup.State == client.ScheduleSetupEnded:
	case setup.IsSetUp():
		b.WriteString("go back and press s to renew or x to revoke\n")
	case setup.HeldGrant():
		b.WriteString("go back and press s to set it up again or x to revoke\n")
	default:
		b.WriteString("go back and press s to set it up\n")
	}
	return b.String()
}
