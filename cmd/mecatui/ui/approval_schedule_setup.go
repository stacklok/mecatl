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

// scheduleSetupAskReadMsg is the read of a schedule-setup ask's schedule.
type scheduleSetupAskReadMsg struct {
	askID   string
	request uint64
	result  client.ScheduleMsg
}

// scheduleSetupAskDoneMsg is the outcome of setting a schedule-setup ask's
// schedule up.
type scheduleSetupAskDoneMsg struct {
	askID   string
	request uint64
	result  client.ScheduleSetupMsg
}

// newScheduleSetupAskState is the state of a new schedule-setup ask.
func newScheduleSetupAskState(ask client.ScheduleSetupApprovalScope) *scheduleSetupAskState {
	return &scheduleSetupAskState{name: ask.Name, digest: ask.Digest}
}

// scheduleSetupReadCmd reads the visible ask's schedule when it is a
// schedule-setup ask that has not been read, or whose read or setup reply may
// have been lost. Model calls it whenever an ask becomes the visible head:
// opened, promoted from the queue, or restored after a refused answer.
//
// Replies are taken only for the visible ask, so one that arrived while
// another ask was visible, or while the surface was closed, was dropped. The
// ask then reads its schedule again: a setup that went through reads as set up
// at the ask's digest, where approving only sends the answer.
func (s *approvalSurface) scheduleSetupReadCmd() tea.Cmd {
	st := s.ask.scheduleSetup
	if st == nil {
		return nil
	}
	if st.request != 0 && (st.phase == scheduleSetupAskLoading || st.phase == scheduleSetupAskSettingUp) {
		st.phase, st.request, st.err = scheduleSetupAskLoading, 0, ""
		st.changed()
	}
	if st.phase != scheduleSetupAskLoading || st.request != 0 {
		return nil
	}
	if s.schedules == nil || !s.deps.caps.ScheduleSetup {
		st.phase = scheduleSetupAskBlocked
		st.err = "This client cannot set schedules up on this server. Decline, then set it up later from /schedule."
		st.changed()
		return nil
	}
	st.listed = s.deps.caps.ScheduleSetupCeiling
	askID, request, ctx, lister, name := s.ask.AskID, st.begin(), s.deps.ctx, s.schedules, st.name
	return func() tea.Msg {
		msg, _ := client.GetScheduleCmd(ctx, lister, name)().(client.ScheduleMsg)
		return scheduleSetupAskReadMsg{askID: askID, request: request, result: msg}
	}
}

// handleScheduleSetupAskRead settles the read of the visible ask's schedule.
// The owner may approve only the version the agent's ask named.
func (s *approvalSurface) handleScheduleSetupAskRead(msg scheduleSetupAskReadMsg) {
	st := s.ask.scheduleSetup
	if st == nil || s.ask.AskID != msg.askID || st.request != msg.request || st.phase != scheduleSetupAskLoading {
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
	askID, request, ctx, lister, name, digest := s.ask.AskID, st.begin(), s.deps.ctx, s.schedules, st.name, st.digest
	return func() tea.Msg {
		msg, _ := client.SetUpScheduleCmd(ctx, lister, name, digest)().(client.ScheduleSetupMsg)
		return scheduleSetupAskDoneMsg{askID: askID, request: request, result: msg}
	}, nil
}

// handleScheduleSetupAskDone settles a setup. Success answers the ask; a
// failure stays on the card so the owner can retry or decline.
func (s *approvalSurface) handleScheduleSetupAskDone(msg scheduleSetupAskDoneMsg) surfaceIntent {
	st := s.ask.scheduleSetup
	if st == nil || s.ask.AskID != msg.askID || st.request != msg.request || st.phase != scheduleSetupAskSettingUp {
		return nil
	}
	st.request = 0
	defer st.changed()
	if msg.result.Err == nil {
		st.phase, st.setup = scheduleSetupAskSetUp, msg.result.Setup
		return s.resolveAsk(client.VerdictAllowOnce)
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
		// Setup succeeded, so the schedule is set up whatever the answer.
		return terminaltext.SanitizeSingleLine(scheduleSetupDoneText(st.name, st.setup, false))
	}
	return fmt.Sprintf("schedule %s not set up: you declined; set it up later from /schedule", name)
}
