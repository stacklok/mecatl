package ui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
)

// A schedule-setup ask is the Schedule tool asking the owner, in the
// conversation, to set up a schedule the agent just created. The card shows
// the schedule as the server holds it, with what setting it up authorizes (the
// /schedule setup review's text). Approving sets the schedule up with the
// owner's own token, sending the digest the agent's ask named, and only then
// answers the ask; declining answers the ask and leaves the schedule not set
// up. The answer never sets anything up by itself: the server's tool reads the
// schedule again after it.

type scheduleSetupAskPhase uint8

const (
	// scheduleSetupAskLoading: the schedule is being read.
	scheduleSetupAskLoading scheduleSetupAskPhase = iota
	// scheduleSetupAskReady: the schedule read matches the ask; approve sets
	// it up.
	scheduleSetupAskReady
	// scheduleSetupAskSettingUp: setup is in flight.
	scheduleSetupAskSettingUp
	// scheduleSetupAskSetUp: setup succeeded and the answer is being sent;
	// approving again only resends the answer.
	scheduleSetupAskSetUp
	// scheduleSetupAskBlocked: the owner cannot approve here; only decline.
	scheduleSetupAskBlocked
)

// scheduleSetupAskState is a schedule-setup ask's review state. It is shared by
// pointer between the ask's copies (queue, resolved intent), so a refused
// answer restores the ask with its setup outcome intact.
type scheduleSetupAskState struct {
	name, digest string
	phase        scheduleSetupAskPhase
	sched        client.Schedule
	read         bool   // sched holds a read of the schedule
	listed       bool   // the server lists sched's setup ceiling
	err          string // the last failure, or why approval is blocked
	request      uint64 // the in-flight read or setup this state awaits
	requests     uint64 // numbers this state's reads and setups
	setup        client.ScheduleSetup
	version      uint64 // bumped on every change, for view caches
}

func (st *scheduleSetupAskState) changed() { st.version++ }

// begin numbers a new read or setup and awaits it. The numbers belong to the
// state, not the surface, so a reopened surface never reuses one an old reply
// still carries.
func (st *scheduleSetupAskState) begin() uint64 {
	st.requests++
	st.request = st.requests
	return st.request
}

// scheduleSetupAskReadMsg is the read of a schedule-setup ask's schedule. It
// carries the ask's state, so it settles that ask wherever the ask is: the
// visible card, the queue, or a refused answer restored later.
type scheduleSetupAskReadMsg struct {
	st      *scheduleSetupAskState
	request uint64
	result  client.ScheduleMsg
}

// scheduleSetupAskDoneMsg is the outcome of setting a schedule-setup ask's
// schedule up. Like a read, it settles its own ask's state.
type scheduleSetupAskDoneMsg struct {
	st      *scheduleSetupAskState
	request uint64
	result  client.ScheduleSetupMsg
}

// newScheduleSetupAskState is the state of a new schedule-setup ask.
func newScheduleSetupAskState(ask client.ScheduleSetupApprovalScope) *scheduleSetupAskState {
	return &scheduleSetupAskState{name: ask.Name, digest: ask.Digest}
}

// scheduleSetupReadCmd reads the visible ask's schedule when it is a
// schedule-setup ask that has not been read. Model calls it whenever an ask
// becomes the visible head: opened, promoted from the queue, or restored after
// a refused answer. A read or setup already in flight is left to finish: its
// reply settles the ask wherever it is when the reply arrives.
func (s *approvalSurface) scheduleSetupReadCmd() tea.Cmd {
	st := s.ask.scheduleSetup
	if st == nil || st.phase != scheduleSetupAskLoading || st.request != 0 {
		return nil
	}
	if s.schedules == nil || !s.deps.caps.ScheduleSetup {
		st.phase = scheduleSetupAskBlocked
		st.err = "This client cannot set schedules up on this server. Decline, then set it up later from /schedule."
		st.changed()
		return nil
	}
	st.listed = s.deps.caps.ScheduleSetupCeiling
	request, ctx, lister, name := st.begin(), s.deps.ctx, s.schedules, st.name
	return func() tea.Msg {
		msg, _ := client.GetScheduleCmd(ctx, lister, name)().(client.ScheduleMsg)
		return scheduleSetupAskReadMsg{st: st, request: request, result: msg}
	}
}

// settleRead settles the read the state awaits. The owner may approve only the
// version the agent's ask named.
func (st *scheduleSetupAskState) settleRead(msg scheduleSetupAskReadMsg) {
	if st.request != msg.request || st.phase != scheduleSetupAskLoading {
		return
	}
	st.request = 0
	defer st.changed()
	if msg.result.Err != nil {
		st.phase = scheduleSetupAskBlocked
		st.err = "The schedule could not be read (" + client.ServerErrorText(msg.result.Err) + "). Decline, then set it up later from /schedule."
		return
	}
	st.sched, st.read = msg.result.Schedule, true
	switch setup := st.sched.Setup; {
	case setup == nil || setup.Digest == "":
		st.phase = scheduleSetupAskBlocked
		st.err = "The server reports no setup status for this schedule. Decline, then check it in /schedule."
	case setup.Digest != st.digest:
		st.phase = scheduleSetupAskBlocked
		st.err = "The schedule changed after the agent asked, so this is not the version it created. Decline, then review it and set it up from /schedule."
	case setup.IsSetUp():
		// Already set up at this version, for example from this card before a
		// reconnect: approving only answers, without spending another token.
		st.phase, st.setup = scheduleSetupAskSetUp, *setup
	default:
		st.phase = scheduleSetupAskReady
	}
}

// approveScheduleSetup sets the visible ask's schedule up, or, once it is set
// up, answers the ask.
func (s *approvalSurface) approveScheduleSetup() (tea.Cmd, surfaceIntent) {
	st := s.ask.scheduleSetup
	switch st.phase {
	case scheduleSetupAskSetUp:
		return nil, s.resolveAsk(client.VerdictAllowOnce)
	case scheduleSetupAskReady:
	default:
		return nil, nil
	}
	st.phase, st.err = scheduleSetupAskSettingUp, ""
	st.changed()
	request, ctx, lister, name, digest := st.begin(), s.deps.ctx, s.schedules, st.name, st.digest
	return func() tea.Msg {
		msg, _ := client.SetUpScheduleCmd(ctx, lister, name, digest)().(client.ScheduleSetupMsg)
		return scheduleSetupAskDoneMsg{st: st, request: request, result: msg}
	}, nil
}

// settleSetup settles the setup the state awaits and reports whether it set
// the schedule up. A failure stays on the card so the owner can retry or
// decline.
func (st *scheduleSetupAskState) settleSetup(msg scheduleSetupAskDoneMsg) (setUp bool) {
	if st.request != msg.request || st.phase != scheduleSetupAskSettingUp {
		return false
	}
	st.request = 0
	defer st.changed()
	if msg.result.Err == nil {
		st.phase, st.setup = scheduleSetupAskSetUp, msg.result.Setup
		return true
	}
	reason := client.ServerErrorText(msg.result.Err)
	switch client.ClassifyScheduleSetupError(msg.result.Err) {
	case client.ScheduleSetupStale:
		st.phase = scheduleSetupAskBlocked
		st.err = "The server refused the setup (" + reason + "): the schedule changed after the agent asked. Decline, then review it and set it up from /schedule."
	case client.ScheduleSetupUnavailable:
		st.phase = scheduleSetupAskBlocked
		st.err = "Schedule setup is not available on this server (" + reason + "). Decline."
	default:
		st.phase = scheduleSetupAskReady
		st.err = "Setup failed (" + reason + "). Approve to retry, or decline."
	}
	return false
}

// handleScheduleSetupAskDone settles a setup. If it set the visible ask's
// schedule up, it answers that ask; an ask that is not visible keeps its
// outcome, and approving it once it is shown again only sends the answer.
func (s *approvalSurface) handleScheduleSetupAskDone(msg scheduleSetupAskDoneMsg) surfaceIntent {
	if msg.st.settleSetup(msg) && s.ask.scheduleSetup == msg.st {
		return s.resolveAsk(client.VerdictAllowOnce)
	}
	return nil
}

// scheduleSetupAskText is the card's content: the setup status, then what
// setting the schedule up authorizes.
func scheduleSetupAskText(st *scheduleSetupAskState) string {
	var b strings.Builder
	b.WriteString("schedule: " + terminaltext.SanitizeSingleLine(st.name) + "\n")
	switch st.phase {
	case scheduleSetupAskLoading:
		b.WriteString("reading the schedule…\n")
	case scheduleSetupAskSettingUp:
		b.WriteString("setting up… (it continues if you close the card)\n")
	case scheduleSetupAskSetUp:
		b.WriteString(terminaltext.Sanitize(scheduleSetupDoneText(st.name, st.setup, false)) + "; approve sends your answer\n")
	}
	if st.err != "" {
		b.WriteString(terminaltext.Sanitize(st.err) + "\n")
	}
	if st.read {
		b.WriteString("\n" + scheduleSetupAuthorizationText(st.sched, st.listed))
		// The agent wrote the prompt: it comes last, every row behind the
		// fence, which wrapAskArgsContinuations keeps on wrapped rows too.
		b.WriteString("\n" + schedulePromptLabel + "\n")
		for _, row := range schedulePromptRows(st.sched.Spec.Prompt) {
			b.WriteString(schedulePromptGutter + row + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// scheduleSetupAskNotice is the transcript notice for an answered
// schedule-setup ask.
func scheduleSetupAskNotice(st *scheduleSetupAskState) string {
	name := terminaltext.SanitizeSingleLine(st.name)
	if st.phase == scheduleSetupAskSetUp {
		// Setup succeeded, so the schedule is set up whatever the answer. Its
		// runs act only on the servers setup brought in.
		notice := scheduleSetupDoneText(st.name, st.setup, false)
		if len(st.setup.LeftOut) > 0 {
			notice += ". " + scheduleLeftOutText(st.setup.LeftOut)
		}
		return terminaltext.SanitizeSingleLine(notice)
	}
	return fmt.Sprintf("schedule %s not set up: you declined; set it up later from /schedule", name)
}
