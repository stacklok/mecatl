package ui

import (
	"errors"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/modeldisplay"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
	"github.com/stacklok/mecatl/cmd/mecatui/ui/internal/bounded"
)

type switchReceiptKind uint8

const (
	switchReceiptNone switchReceiptKind = iota
	switchReceiptModel
	switchReceiptReset
)

// pendingSwitchReceipt records the structured kind and suffix of an in-flight
// carryover or restart model switch so SessionReadyMsg can format the receipt
// with the server's resolved tuple without matching prose strings.
type pendingSwitchReceipt struct {
	kind   switchReceiptKind
	suffix string
}

func (m *Model) armModelSwitchReceipt(kind switchReceiptKind, suffix, fallbackNote string) {
	m.pendingModelSwitchNote = fallbackNote
	m.pendingModelSwitchReceipt = pendingSwitchReceipt{kind: kind, suffix: suffix}
}

func (m *Model) clearModelSwitchReceipt() {
	m.pendingModelSwitchNote = ""
	m.pendingModelSwitchReceipt = pendingSwitchReceipt{}
}

// models.go owns /models installation plus model-selection restart and persistence
// effects. The dynamic picker state and rendering live in models_surface.go; durable
// catalog state lives in models_catalog.go.

// openModels opens the dynamic picker, seeds its request ownership from the last
// root-synchronized catalog token, and starts a fresh listing request. The root
// token advances only when this surface closes, preserving root-owned startup and
// closed-picker result handling while the picker is open.
func (m Model) openModels() (tea.Model, tea.Cmd) {
	if m.phase != phaseIdle || m.deps.Models == nil {
		return m, nil
	}
	requestToken := m.modelCatalogRequestToken + 1
	m.gatewayNotice = ""
	m.prompt.Blur()
	ti := textinput.New()
	ti.Placeholder = "filter models…"
	ti.SetWidth(40)
	ti.Focus()
	surface := &modelsState{
		view:          modelsPanel,
		requestToken:  requestToken,
		catalog:       m.pickerModelCatalog(),
		desiredEffort: m.pickerInitialEffort(),
		loading:       true,
		filter:        ti,
		list:          new(bounded.List),
		deps:          (&m).surfaceDeps(),
	}
	m.syncModelsProvenance(surface)
	m.modal = surface
	return m, tea.Batch(client.ListModelsCmd(m.deps.Ctx, m.deps.Models, requestToken), textinput.Blink)
}

// formatLabelWithEffort appends a sanitized "(effort)" suffix when effort is
// non-empty, leaving label untouched otherwise.
func formatLabelWithEffort(label, effort string) string {
	if effort == "" {
		return label
	}
	return label + " (" + terminaltext.SanitizeSingleLine(effort) + ")"
}

// selectionFromModelChange projects a client.ModelChange onto the corresponding
// persisted client.ModelSelection. When ResetModel is true, ProviderID and
// ModelID are cleared regardless of what the caller populated.
func selectionFromModelChange(change client.ModelChange) client.ModelSelection {
	sel := client.ModelSelection{}
	if !change.ResetModel {
		sel.ProviderID = change.ProviderID
		sel.ModelID = change.ModelID
	}
	if change.ReasoningEffort != nil {
		sel.ReasoningEffort = *change.ReasoningEffort
	}
	return sel
}

func (m Model) isKnownAgentBound() bool {
	return m.sessionID != "" && m.agentBoundSessionID == m.sessionID
}

func (m Model) hasResolvedEffort() bool {
	return m.resolvedSessionModel.ReasoningEffort != "" || m.resolvedSessionModel.RequestedReasoningEffort != ""
}

// knownSessionOverrides returns the bound session's stored (provider, model,
// reasoning effort) overrides when they are known reliably: from the server's
// authoritative Override* fields under session_model_reset, or from this
// client's createModelSelection when this run created or switched the session
// without a subsequent catalog-reconcile or saved-only effort clear. Returns
// false for a session known to be agent-bound, where the server intentionally
// leaves Override* fields empty.
func (m Model) knownSessionOverrides() (client.ModelSelection, bool) {
	if m.isKnownAgentBound() {
		return client.ModelSelection{}, false
	}
	if overrides, ok := m.serverReportedOverrides(); ok {
		return overrides, true
	}
	if !m.sessionSelectionAdopted && !m.liveSessionKeepsClearedPick && !m.liveSessionKeepsClearedEffort && m.resolvedSessionModel.ProviderID != "" {
		return m.createModelSelection, true
	}
	return client.ModelSelection{}, false
}

// effectiveEffortMatches reports whether the bound session's resolved effort
// already reflects want ("" = inherit server/alias default, "auto" = provider
// default, or a concrete tier including a stepped-down RequestedReasoningEffort).
// Callers must pair this with a stored-override check so "" never matches an
// active override and stepped-down tiers never mask a different request.
func (m Model) effectiveEffortMatches(want string) bool {
	switch want {
	case "":
		return true
	case effortAuto:
		return m.resolvedSessionModel.ReasoningEffort == "" || m.resolvedSessionModel.ReasoningEffort == effortAuto
	default:
		return m.resolvedSessionModel.ReasoningEffort == want || m.resolvedSessionModel.RequestedReasoningEffort == want
	}
}

// exactResolvedEffortMatches reports whether the bound session's resolved
// effort strictly equals an explicit non-empty tier want without conflating a
// stepped-down effective tier with a different requested tier. Used on
// agent-bound refusal paths where server Override* fields are intentionally
// empty.
func (m Model) exactResolvedEffortMatches(want string) bool {
	if want == "" {
		return false
	}
	req := m.resolvedSessionModel.RequestedReasoningEffort
	eff := m.resolvedSessionModel.ReasoningEffort
	if want == effortAuto {
		return (req == "" || req == effortAuto) && (eff == "" || eff == effortAuto)
	}
	if req != "" {
		return req == want
	}
	return eff == want
}

// sessionMatchesModelSelection reports whether the bound session's stored
// overrides match want without contradicting this run's non-adopted client
// selection.
func (m Model) sessionMatchesModelSelection(want client.ModelSelection) bool {
	overrides, ok := m.knownSessionOverrides()
	if !ok || overrides != want {
		return false
	}
	if !m.sessionSelectionAdopted {
		return !m.liveSessionKeepsClearedPick && !m.liveSessionKeepsClearedEffort && m.createModelSelection == want
	}
	return true
}

func (m Model) alreadyOnModelNote(fallbackLabel string) string {
	if tuple := m.resolvedModelTuple(); tuple != "" {
		return "already on " + tuple
	}
	return "already on " + terminaltext.SanitizeSingleLine(fallbackLabel)
}

func (m Model) alreadyOnEffortNote(effort string) string {
	tuple := m.resolvedModelTuple()
	if tuple == "" {
		return "already on effort " + pickerEffortLabel(effort)
	}
	if effort == "" {
		return "already on default effort · " + tuple
	}
	return "already on " + tuple
}

func (m Model) alreadyOnServerDefaultNote(label string) string {
	if tuple := m.resolvedModelTuple(); tuple != "" {
		return "already on " + label + " · " + tuple
	}
	return "already on " + label
}

func (m Model) shortCircuitModelChange(change client.ModelChange, sel client.ModelSelection, displayLabel string) (tea.Model, tea.Cmd, bool) {
	if m.sessionID == "" || m.resolvedSessionModel.ProviderID != change.ProviderID || m.resolvedSessionModel.ModelID != change.ModelID {
		return m, nil, false
	}
	if m.isKnownAgentBound() {
		if change.ReasoningEffort != nil && !m.exactResolvedEffortMatches(*change.ReasoningEffort) {
			return m, nil, false
		}
		want := sel
		if change.ReasoningEffort == nil {
			want.ReasoningEffort = m.preservedEffortForModelSwitch(m.resolvedSessionModel, true)
		}
		(&m).setActiveModelSelection(want)
		m.sessionSelectionAdopted = false
		m.liveSessionKeepsClearedPick = false
		m.statusMsg = m.deps.Theme.Style("muted").Render(m.alreadyOnModelNote(displayLabel))
		m.refreshView()
		return m, m.saveSelectionCmd(want), true
	}
	overrides, ok := m.knownSessionOverrides()
	if !ok {
		return m, nil, false
	}
	want := sel
	if change.ReasoningEffort == nil {
		want.ReasoningEffort = overrides.ReasoningEffort
	}
	if change.ReasoningEffort != nil && !m.effectiveEffortMatches(*change.ReasoningEffort) {
		return m, nil, false
	}
	if !m.sessionMatchesModelSelection(want) {
		return m, nil, false
	}
	(&m).setActiveModelSelection(want)
	m.sessionSelectionAdopted = false
	m.liveSessionKeepsClearedPick = false
	m.statusMsg = m.deps.Theme.Style("muted").Render(m.alreadyOnModelNote(displayLabel))
	m.refreshView()
	return m, m.saveSelectionCmd(want), true
}

func (m Model) modelChangeCarryover(change client.ModelChange, label, displayLabel string, agentBound bool) (tea.Model, tea.Cmd, bool) {
	if agentBound && m.resolvedSessionModel.ProviderID == change.ProviderID && m.resolvedSessionModel.ModelID == change.ModelID &&
		(change.ReasoningEffort == nil || m.exactResolvedEffortMatches(*change.ReasoningEffort)) {
		want := selectionFromModelChange(change)
		if change.ReasoningEffort == nil {
			want.ReasoningEffort = m.preservedEffortForModelSwitch(m.resolvedSessionModel, true)
		}
		(&m).setActiveModelSelection(want)
		m.sessionSelectionAdopted = false
		m.liveSessionKeepsClearedPick = false
		focusCmd := m.prompt.Focus()
		m.statusMsg = m.deps.Theme.Style("muted").Render(m.alreadyOnModelNote(displayLabel))
		m.refreshView()
		return m, tea.Batch(focusCmd, m.saveSelectionCmd(want)), true
	}
	forkChange := change
	opts := carryoverOpts{agentBound: agentBound}
	note := modelSwitchNote(displayLabel)
	kind := switchReceiptModel
	if change.ReasoningEffort != nil && *change.ReasoningEffort == "" && !m.caps.SessionModelReset {
		// Older servers without session_model_reset treat empty ForkSession
		// effort as inherit. Keep the conversation, omit reset_reasoning_effort
		// on the wire, clear only the saved workspace override for new sessions,
		// and report honestly if an active effort override could not be cleared.
		forkChange.ReasoningEffort = nil
		opts.clearSavedEffort = true
		if m.pickerInitialEffort() != "" {
			note = modelSwitchNote(label) + " (saved effort cleared for new sessions; server kept active effort)"
			kind = switchReceiptNone
		} else {
			note = modelSwitchNote(label)
		}
	}
	(&m).armModelSwitchReceipt(kind, "", note)
	return m.restartOnModelWithCarryover(forkChange, opts)
}

// chooseModelChange applies a combined (model, reasoning effort) ModelChange
// atomically in one RPC (SetModel in place, carryover ForkSession, or fresh
// CreateSession). It follows client.ModelChange's contract: ResetModel resets
// the session's model to the server default; empty ProviderID and ModelID with
// ResetModel false keeps the session's current model and applies only
// ReasoningEffort. change.ReasoningEffort is a tri-state: nil preserves the
// session's authoritative effort override, &"" clears the effort override back
// to server/alias default, and a non-empty pointer sets that concrete tier.
func (m Model) chooseModelChange(change client.ModelChange, label string) (tea.Model, tea.Cmd, bool) {
	if change.ResetModel {
		effort := ""
		if change.ReasoningEffort != nil {
			effort = *change.ReasoningEffort
		}
		return m.resetModelToDefault(effort)
	}
	if change.ProviderID == "" && change.ModelID == "" {
		if change.ReasoningEffort == nil {
			return m, nil, false
		}
		return m.switchEffort(m.effortSelection(*change.ReasoningEffort))
	}
	sel := selectionFromModelChange(change)
	if label == "" {
		label = modelSelLabel(sel)
	}
	displayLabel := label
	if change.ReasoningEffort != nil {
		displayLabel = formatLabelWithEffort(label, pickerEffortLabel(*change.ReasoningEffort))
	}
	if mm, cmd, ok := m.shortCircuitModelChange(change, sel, displayLabel); ok {
		return mm, cmd, true
	}
	carryover := func(m Model, agentBound bool) (tea.Model, tea.Cmd, bool) {
		return m.modelChangeCarryover(change, label, displayLabel, agentBound)
	}
	if m.sessionID != "" {
		if m.isKnownAgentBound() {
			return carryover(m, true)
		}
		if m.canSwitchInPlace(sel) {
			return m.switchInPlace(sel, change, displayLabel, "switching model…", modelSwitchedInPlaceNote(displayLabel), carryover)
		}
		return carryover(m, false)
	}
	(&m).armModelSwitchReceipt(switchReceiptModel, "", modelSwitchNote(displayLabel))
	if change.ReasoningEffort == nil && !m.sessionSelectionAdopted {
		sel.ReasoningEffort = m.createModelSelection.ReasoningEffort
	}
	return m.restartOnModel(sel)
}

// resetModelToDefault clears the session's explicit provider/model override and
// workspace selection back to the server default. When effort is empty (the
// default on the "Server default" row), it also clears any reasoning-effort
// override so both model and effort return cleanly to server/alias config; when
// effort is non-empty, it resets the model while applying that explicit effort.
// On a server with session_model_switch and session_model_reset it attempts
// SetModel in place and falls back to ForkWithCarryover when resetting crosses
// providers or hits an agent-bound session. Older servers without
// session_model_reset restart onto a fresh session with sel, unless this run's
// session already runs the server default model, in which case a matching effort
// only persists the cleared pick and a different effort uses switchEffort to
// keep the conversation.
func (m Model) resetModelToDefault(effort string) (tea.Model, tea.Cmd, bool) {
	sel := client.ModelSelection{ReasoningEffort: effort}
	label := formatLabelWithEffort(serverDefaultLabel, effort)
	change := client.ModelChange{ResetModel: true, ReasoningEffort: new(effort)}
	noteFor := func(suffix string) string {
		return "reset to " + label + " — " + suffix
	}
	if m.sessionID != "" {
		if !m.sessionSelectionAdopted &&
			m.sessionMatchesModelSelection(sel) && m.effectiveEffortMatches(effort) {
			(&m).setActiveModelSelection(sel)
			m.sessionSelectionAdopted = false
			m.liveSessionKeepsClearedPick = false
			m.pinWorkspaceToServerDefault()
			m.statusMsg = m.deps.Theme.Style("muted").Render(m.alreadyOnServerDefaultNote(label))
			m.refreshView()
			return m, m.saveSelectionCmd(sel), true
		}
		if m.caps.SessionModelSwitch && m.caps.SessionModelReset && m.deps.Session != nil {
			if m.isKnownAgentBound() {
				(&m).armModelSwitchReceipt(switchReceiptReset, "conversation kept", noteFor("conversation kept"))
				return m.restartOnModelWithCarryover(change, carryoverOpts{agentBound: true})
			}
			return m.switchInPlace(sel, change, label,
				"resetting to server default…", noteFor("same session"),
				func(m Model, agentBound bool) (tea.Model, tea.Cmd, bool) {
					(&m).armModelSwitchReceipt(switchReceiptReset, "conversation kept", noteFor("conversation kept"))
					return m.restartOnModelWithCarryover(change, carryoverOpts{agentBound: agentBound})
				})
		}
		if m.caps.SessionModelReset {
			(&m).armModelSwitchReceipt(switchReceiptReset, "conversation kept", noteFor("conversation kept"))
			return m.restartOnModelWithCarryover(change, carryoverOpts{agentBound: m.isKnownAgentBound()})
		}
		if !m.sessionSelectionAdopted && m.createModelSelection.ProviderID == "" && m.createModelSelection.ModelID == "" &&
			!m.liveSessionKeepsClearedPick {
			if !m.liveSessionKeepsClearedEffort && effort == m.createModelSelection.ReasoningEffort {
				// The session already runs the server default at the requested effort
				// (this run created it without a model pick, and no catalog reconcile
				// cleared a pick that the live session or its /clear successor still
				// runs): a restart would discard the conversation for nothing, so only
				// persist the cleared pick.
				(&m).setActiveModelSelection(sel)
				m.pinWorkspaceToServerDefault()
				m.statusMsg = m.deps.Theme.Style("success").Render(noteFor("already on server default"))
				m.refreshView()
				return m, m.saveSelectionCmd(sel), true
			}
			// Already on the server default model; only effort changes, so switchEffort
			// keeps the conversation instead of restarting.
			return m.switchEffort(sel)
		}
		(&m).armModelSwitchReceipt(switchReceiptReset, "new session", noteFor("new session"))
		return m.restartOnModel(sel)
	}
	(&m).armModelSwitchReceipt(switchReceiptReset, "new session", noteFor("new session"))
	return m.restartOnModel(sel)
}

// keepAdoptedModelAcrossSelectionClear records, before an effort-only switch
// drops sessionSelectionAdopted, that a resumed session may run a model that
// createModelSelection does not name (an effort-only pick leaves the model
// empty), so a zero createModelSelection afterwards still does not mean the
// session runs the server default.
func (m *Model) keepAdoptedModelAcrossSelectionClear() {
	if m.sessionSelectionAdopted && !m.caps.SessionModelReset {
		m.liveSessionKeepsClearedPick = true
	}
}

// setActiveModelSelection updates the three lockstep client selection fields
// (picker active marker, next-session create selector, and this-session pick).
func (m *Model) setActiveModelSelection(sel client.ModelSelection) {
	m.modelCatalog.active = sel
	m.createModelSelection = sel
	m.pickedThisSession = sel
}

// preservedEffortForModelSwitch returns the explicit effort override to keep
// in client state and models.yaml after an ordinary /models pick (whose
// ReasoningEffort was empty) succeeds.
//
//   - On an agent-bound fallback (agentBound == true), the server intentionally
//     leaves Override* fields empty because the agent definition owns the
//     session's model and effort. Keep the client's own explicit
//     createModelSelection.ReasoningEffort when !m.sessionSelectionAdopted so a
//     workspace override is not wiped while an agent-definition effort never
//     leaks into models.yaml.
//   - Under session_model_reset on an ordinary session, resolved.OverrideReasoningEffort
//     is authoritative (distinguishing explicit overrides, including "auto",
//     from inherited plan-slot, alias, or CLI effort "").
//   - On older servers without session_model_reset, prefer
//     resolved.RequestedReasoningEffort, falling back to local
//     createModelSelection.ReasoningEffort ("auto", or any explicit local tier
//     when the older server does not echo effort fields) when
//     !m.sessionSelectionAdopted.
func (m Model) preservedEffortForModelSwitch(resolved client.ResolvedModel, agentBound bool) string {
	if agentBound {
		if !m.sessionSelectionAdopted {
			return m.createModelSelection.ReasoningEffort
		}
		return ""
	}
	if m.caps.SessionModelReset {
		return resolved.OverrideReasoningEffort
	}
	if resolved.RequestedReasoningEffort != "" {
		return resolved.RequestedReasoningEffort
	}
	if !m.sessionSelectionAdopted && (m.createModelSelection.ReasoningEffort == effortAuto || resolved.ReasoningEffort == "") {
		return m.createModelSelection.ReasoningEffort
	}
	return ""
}

// canSwitchInPlace reports whether sel can change the bound session's model or
// effort with SetModel instead of a new session: the server advertises the
// feature, and sel stays on the session's own provider. A session whose provider
// is not yet known keeps the fork, which resolves it server-side, and so does a
// provider change, which would strip the provider state from the history.
func (m Model) canSwitchInPlace(sel client.ModelSelection) bool {
	if !m.caps.SessionModelSwitch || m.sessionID == "" || m.deps.Session == nil {
		return false
	}
	current := m.resolvedSessionModel.ProviderID
	return current != "" && (sel.ProviderID == current || sel.ProviderID == "" && sel.ModelID == "")
}

// modelSwitchedInPlaceNote is the receipt for a switch that kept the session.
func modelSwitchedInPlaceNote(label string) string {
	return "switched to " + terminaltext.SanitizeSingleLine(label) + " — same session"
}

// resolvedInPlaceSwitchNote formats the post-RPC status receipt for an in-place
// SetModel switch using the server's resolved provider/model (effort) tuple
// when advertised, falling back to msg.note on older servers.
func (m Model) resolvedInPlaceSwitchNote(msg modelSetReadyMsg) string {
	tuple := m.resolvedModelTuple()
	if tuple == "" {
		return msg.note
	}
	switch {
	case msg.resetModel:
		return "reset to server default · " + tuple + " — same session"
	case msg.sel.ProviderID == "" && msg.sel.ModelID == "":
		if msg.sel.ReasoningEffort == "" {
			return "effort reset to default · " + tuple
		}
		return "effort set to " + tuple
	default:
		return modelSwitchedInPlaceNote(tuple)
	}
}

// resolvedSwitchNote formats a carryover/restart switch receipt using the
// server's resolved provider/model (effort) tuple once SessionReadyMsg arrives,
// preserving verbatim caveat notices (switchReceiptNone) and falling back to
// fallback when no resolved model is echoed.
func (m Model) resolvedSwitchNote(receipt pendingSwitchReceipt, fallback string) string {
	tuple := m.resolvedModelTuple()
	if tuple == "" {
		return fallback
	}
	switch receipt.kind {
	case switchReceiptModel:
		return modelSwitchNote(tuple)
	case switchReceiptReset:
		if receipt.suffix != "" {
			return "reset to server default · " + tuple + " — " + receipt.suffix
		}
		return "reset to server default · " + tuple
	default:
		return fallback
	}
}

// modelSetReadyMsg reports a SetModel that the server applied. The session id,
// transcript, usage and live feed are untouched, so only the model-derived
// state is refreshed from the returned snapshot.
type modelSetReadyMsg struct {
	token          uint64
	sessionID      string
	sel            client.ModelSelection
	explicitEffort bool
	resetModel     bool
	note           string
	snapshot       client.SessionSnapshot
}

// modelSetFailedMsg reports a SetModel the server refused. The session was not
// changed, so the model state stays exactly as it was.
type modelSetFailedMsg struct {
	token     uint64
	sessionID string
	what      string
	err       error
	// fallback is the fork path the same pick took before SetModel. The server
	// refuses an agent-bound session or a cross-provider model reset, which the
	// client cannot always tell apart up front, so those refusals run it instead
	// of showing an error. agentBound reports whether the refusal was specifically
	// an agent-bound session (where the server leaves Override* fields empty).
	fallback func(Model, bool) (tea.Model, tea.Cmd, bool)
}

// switchInPlace asks the server to change the bound session's model and/or
// effort in place. Unlike the fork handoffs it closes nothing and rebinds
// nothing, so the session id, the transcript, the counters and the live feed all
// stay. Input is held (phaseConnecting) until the answer, and the local
// selection and persisted pick change only once the server has applied it.
func (m Model) switchInPlace(sel client.ModelSelection, change client.ModelChange, what, status, note string, fallback func(Model, bool) (tea.Model, tea.Cmd, bool)) (tea.Model, tea.Cmd, bool) {
	m.modelSwitchRequestToken++
	token := m.modelSwitchRequestToken
	m.phase = phaseConnecting
	m.statusMsg = status
	m.refreshView()
	deps, id := m.deps, m.sessionID
	cmd := func() tea.Msg {
		snapshot, err := deps.Session.SetModel(deps.Ctx, id, change)
		if err != nil {
			return modelSetFailedMsg{token: token, sessionID: id, what: what, err: err, fallback: fallback}
		}
		return modelSetReadyMsg{
			token: token, sessionID: id, sel: sel,
			explicitEffort: change.ReasoningEffort != nil, resetModel: change.ResetModel,
			note: note, snapshot: snapshot,
		}
	}
	return m, tea.Batch(cmd, m.sp.Tick), true
}

// modelSwitchNote is the transient status note armed at chooseModel time and surfaced
// on the SessionReadyMsg rebind. The picker owns the single cache warning; this
// receipt only confirms that the server-authoritative conversation was adopted.
func modelSwitchNote(label string) string {
	return "switched to " + terminaltext.SanitizeSingleLine(label) + " — conversation kept"
}

// restartOnModel performs the restart-now handoff: it persists the pick
// per-workspace, records it as the explicit this-session pick (provenance), tears
// down ALL per-session client state bound to the OLD session, resets the
// conversation transcript, drives the phase back to phaseConnecting, and fires the
// restartOnModelCmd (CloseSession(old) → CreateSession(new, selector)). The new
// header/caps/resolvedSessionModel all arrive on the resulting SessionReadyMsg, so the UI
// rebinds entirely from the NEW session. See restartOnModelCmd for the teardown
// rationale (esp. the stream-subscription invalidation).
func (m Model) restartOnModel(sel client.ModelSelection) (tea.Model, tea.Cmd, bool) {
	// Cancel any in-flight run FIRST: endRun bumps streamGen (invalidating the old
	// reader) and tears down the stream/cancelRun, so no goroutine stays subscribed to
	// the soon-to-be-closed session. Pass "" so endRun sets no stop-status (we set the
	// "switching model" status below). Safe even when idle (endRun is a no-op then).
	m = m.endRun("")

	oldID := m.sessionID
	(&m).setActiveModelSelection(sel)
	m.sessionSelectionAdopted = false
	m.liveSessionKeepsClearedPick = false
	m.liveSessionKeepsClearedEffort = false
	if sel.ProviderID == "" && sel.ModelID == "" {
		m.pinWorkspaceToServerDefault()
	}
	// Suppress the first-run welcome splash for the rest of the run (resetSession
	// empties the conversation; without this the restart's empty-idle frame re-fires
	// the first-run splash on every model switch).
	m.restartedThisRun = true

	// Reset the conversation/transcript + all stream-accumulated session state via the
	// single resetSession seam (changed-files, usage, context size, queue, selection…).
	m = m.resetSession()

	// Rebind the rest of the per-session client state to "no session yet": the new
	// values arrive on the NEW session's SessionReadyMsg.
	m = m.bindSessionID("")
	m.resolvedSessionModel = client.ResolvedModel{}
	m.caps = client.Capabilities{}
	m.restartFailed = false // a fresh attempt; clear any prior failure flag
	m.phase = phaseConnecting
	m.statusMsg = "switching model — reconnecting…"

	m.refreshView()
	// m.sp.Tick re-arms the spinner for the transition into phaseConnecting (the
	// phase-gated spinner.TickMsg handler dropped the chain in the prior phase).
	return m, tea.Batch(m.restartOnModelCmd(oldID, sel), m.saveSelectionCmd(sel), m.sp.Tick), true
}

// restartOnModelCmd closes the OLD session (best-effort) then creates a NEW session
// carrying the picked selector, off the update goroutine. On SUCCESS it returns the
// same SessionReadyMsg the connect path uses, so the reducer rebinds the session id,
// caps, and resolvedSessionModel uniformly (no second code path). On FAILURE it returns a
// DISTINCT restartFailedMsg (NOT client.ConnectErrMsg): a ConnectErrMsg would drive
// the TERMINAL fatal screen, which is right for "never connected" but WRONG here — we
// just destroyed a working session at the user's request, so a transient blip (server
// hiccup, revoked key, rate limit) must stay RECOVERABLE. restartFailedMsg's reducer
// keeps the app usable (idle, retryable). A CloseSession failure is swallowed —
// orphaning a server-side session is preferable to blocking the re-create.
func (m Model) restartOnModelCmd(oldID string, sel client.ModelSelection) tea.Cmd {
	deps := m.deps
	return func() tea.Msg {
		if oldID != "" {
			_ = deps.Session.CloseSession(deps.Ctx, oldID)
		}
		id, caps, resolved, err := deps.Session.CreateSession(deps.Ctx, sel, m.desiredMode())
		if err != nil {
			return restartFailedMsg{err: err, model: modelSelLabel(sel)}
		}
		return client.SessionReadyMsg{SessionID: id, Capabilities: caps, ResolvedModel: resolved, Mode: createdSessionMode(deps, id, m.desiredMode())}
	}
}

// carryoverOpts carries client-only commit context for a carryover fork that is
// not part of the wire client.ModelChange itself.
type carryoverOpts struct {
	// clearSavedEffort clears only the client's saved/active effort override
	// without asking an older server without session_model_reset to clear
	// effort on ForkSession.
	clearSavedEffort bool
	// agentBound marks a fallback from an agent-bound SetModel refusal, where
	// the server intentionally leaves ResolvedModel.Override* fields empty.
	agentBound bool
}

// restartOnModelWithCarryover creates a target session from the server-owned source
// transcript, then adopts the target's authoritative transcript before it rebinds
// the UI. Like switchInPlace, local selection state, adoption flags, and workspace
// persistence stay untouched until modelSwitchReadyMsg commits the target, so a
// failed fork leaves the still-live source session intact and models.yaml is
// written at most once per switch.
func (m Model) restartOnModelWithCarryover(change client.ModelChange, opts carryoverOpts) (tea.Model, tea.Cmd, bool) {
	m = m.endRun("")

	oldID := m.sessionID
	m.restartedThisRun = true
	m.restartFailed = false
	m.modelSwitchRequestToken++
	m.disarmLiveFeed()
	m.phase = phaseConnecting
	m.statusMsg = "switching model — adopting server transcript…"
	if change.ResetModel {
		m.statusMsg = "resetting to server default — adopting server transcript…"
	}
	m.refreshView()
	return m, tea.Batch(m.carryoverCmdWithOpts(oldID, change, m.modelSwitchRequestToken, opts), m.sp.Tick), true
}

// modelSwitchReadyMsg reports a carryover fork whose target transcript is
// complete and correlated. Selection state and workspace persistence commit on
// this message (matching modelSetReadyMsg) so failed forks leave source state
// intact and models.yaml is written once.
type modelSwitchReadyMsg struct {
	token      uint64
	sourceID   string
	change     client.ModelChange
	opts       carryoverOpts
	ready      client.SessionReadyMsg
	transcript client.SessionTranscript
}

type modelSwitchFailedMsg struct {
	token    uint64
	sourceID string
	model    string
	err      error
}

type effortHandoffReadyMsg struct {
	token    uint64
	sourceID string
	targetID string
	snapshot client.SessionSnapshot
}

type effortHandoffFailedMsg struct {
	token    uint64
	sourceID string
	targetID string
	sel      client.ModelSelection
	err      error
}

// carryoverCmd forks sourceSessionID with explicit model overrides and loads the
// authoritative target transcript.
func (m Model) carryoverCmd(oldID string, sel client.ModelSelection, token uint64) tea.Cmd {
	change := client.ModelChange{ProviderID: sel.ProviderID, ModelID: sel.ModelID}
	if sel.ReasoningEffort != "" {
		change.ReasoningEffort = new(sel.ReasoningEffort)
	}
	return m.carryoverCmdWithOpts(oldID, change, token, carryoverOpts{})
}

// carryoverCmdWithOpts forks sourceSessionID with change and validates the
// target's authoritative transcript.
func (m Model) carryoverCmdWithOpts(oldID string, change client.ModelChange, token uint64, opts carryoverOpts) tea.Cmd {
	deps := m.deps
	mode := m.desiredMode()
	errLabel := modelSelLabel(selectionFromModelChange(change))
	return func() tea.Msg {
		id, caps, resolved, err := deps.Session.ForkWithCarryover(deps.Ctx, oldID, change)
		if err != nil {
			return modelSwitchFailedMsg{token: token, sourceID: oldID, model: errLabel, err: err}
		}
		if deps.Transcript == nil {
			_ = deps.Session.CloseSession(deps.Ctx, id)
			return modelSwitchFailedMsg{token: token, sourceID: oldID, model: errLabel, err: errors.New("authoritative target transcript is unavailable")}
		}
		transcript, err := deps.Transcript.GetSessionTranscript(deps.Ctx, id)
		if err != nil || !transcript.Complete || transcript.SessionID != id {
			if err == nil {
				if !transcript.Complete {
					err = errIncompleteTranscript
				} else {
					err = errors.New("authoritative transcript target does not match created session")
				}
			}
			_ = deps.Session.CloseSession(deps.Ctx, id)
			return modelSwitchFailedMsg{token: token, sourceID: oldID, model: errLabel, err: err}
		}
		return modelSwitchReadyMsg{
			token: token, sourceID: oldID, change: change, opts: opts,
			ready:      client.SessionReadyMsg{SessionID: id, Capabilities: caps, ResolvedModel: resolved, Mode: mode},
			transcript: transcript,
		}
	}
}

// canShortCircuitEffort reports whether picking sel's effort would change
// nothing the bound session or workspace selection does not already hold. Only
// an adopted session can hide an agent-bound session behind empty Override*
// fields, so the resolved-effort guard for an inherited "" applies there alone.
func (m Model) canShortCircuitEffort(sel client.ModelSelection) bool {
	if m.sessionID == "" || (m.sessionSelectionAdopted && sel.ReasoningEffort == "" && m.hasResolvedEffort()) || !m.effectiveEffortMatches(sel.ReasoningEffort) {
		return false
	}
	overrides, ok := m.knownSessionOverrides()
	if !ok || overrides.ReasoningEffort != sel.ReasoningEffort {
		return false
	}
	if !m.sessionSelectionAdopted {
		return !m.liveSessionKeepsClearedPick && !m.liveSessionKeepsClearedEffort && m.createModelSelection.ReasoningEffort == sel.ReasoningEffort
	}
	// On an adopted session with empty overrides, we cannot tell an ordinary
	// server-default session from an agent-bound session without probing.
	return sel.ReasoningEffort != "" || overrides.ProviderID != "" || overrides.ModelID != ""
}

// switchEffort performs the /effort fork-resume handoff: like
// restartOnModel it persists the pick, records provenance, ends any in-flight run,
// and drives phaseConnecting — but it deliberately does NOT resetSession(): the
// server forks the session's conversation onto the peer session, so the transcript
// SURVIVES. The forked session's usage/contextTokens are zero (a fresh aggregate),
// so the footer self-corrects from the new session's SessionReadyMsg + the next
// turn-end ResultMsg/footer-heal refetch — clearing them here would be a needless
// flicker on state that re-derives anyway. The fork carries provider/model (only
// the effort delta rides the call), so capabilities are unchanged across the fork;
// m.caps is left in place and the new session's SessionReadyMsg re-binds it.
func (m Model) switchEffort(sel client.ModelSelection) (tea.Model, tea.Cmd, bool) {
	if m.isKnownAgentBound() {
		if m.exactResolvedEffortMatches(sel.ReasoningEffort) {
			return m.finishNoOpEffort(sel)
		}
		return m.forkOrClearEffort(sel)
	}
	if m.canShortCircuitEffort(sel) {
		return m.finishNoOpEffort(sel)
	}
	if m.canSwitchInPlace(sel) {
		// Only the effort changes, and the session's own model stays untouched.
		effort := sel.ReasoningEffort
		note := "effort set to " + pickerEffortLabel(effort)
		if effort == "" {
			note = "effort reset to default (server/alias)"
		}
		return m.switchInPlace(sel, client.ModelChange{ReasoningEffort: &effort}, "effort "+pickerEffortLabel(effort),
			"switching effort…", note, func(m Model, agentBound bool) (tea.Model, tea.Cmd, bool) {
				if agentBound && m.exactResolvedEffortMatches(sel.ReasoningEffort) {
					return m.finishNoOpEffort(sel)
				}
				// The in-place switch was refused (for example an agent-bound
				// session). Take the route a not-in-place pick takes, so a server
				// that cannot clear effort on a fork is not asked to.
				return m.forkOrClearEffort(sel)
			})
	}
	return m.forkOrClearEffort(sel)
}

func (m Model) finishNoOpEffort(sel client.ModelSelection) (tea.Model, tea.Cmd, bool) {
	focusCmd := m.prompt.Focus()
	(&m).setActiveModelSelection(sel)
	if sel.ProviderID == "" && sel.ModelID == "" {
		m.keepAdoptedModelAcrossSelectionClear()
	} else {
		m.liveSessionKeepsClearedPick = false
	}
	m.sessionSelectionAdopted = false
	if sel.IsZero() {
		m.pinWorkspaceToServerDefault()
	}
	m.statusMsg = m.deps.Theme.Style("muted").Render(m.alreadyOnEffortNote(sel.ReasoningEffort))
	m.refreshView()
	return m, tea.Batch(focusCmd, m.saveSelectionCmd(sel)), true
}

// forkOrClearEffort forks the conversation at sel's effort. A clear against a
// server without session_model_reset only clears the saved override instead.
func (m Model) forkOrClearEffort(sel client.ModelSelection) (tea.Model, tea.Cmd, bool) {
	if sel.ReasoningEffort == "" && !m.caps.SessionModelReset {
		// An older server without session_model_switch or session_model_reset
		// treats an empty ForkSession reasoning_effort as inherit rather than
		// clear, so clear the persisted override honestly without lying about
		// the active session.
		m.modelCatalog.active = sel
		m.createModelSelection = sel
		m.keepAdoptedModelAcrossSelectionClear()
		m.liveSessionKeepsClearedEffort = true
		m.sessionSelectionAdopted = false
		if sel.IsZero() {
			m.pickedThisSession = client.ModelSelection{}
			m.pinWorkspaceToServerDefault()
		}
		m.statusMsg = m.deps.Theme.Style("warning").Render(
			"saved effort override cleared for new sessions (server cannot clear effort on an active session)")
		focusCmd := m.prompt.Focus()
		m.refreshView()
		return m, tea.Batch(focusCmd, m.saveSelectionCmd(sel)), true
	}
	return m.forkOnEffort(sel)
}

// forkOnEffort is the fork-resume half of switchEffort, used when the server cannot
// change the effort in place.
func (m Model) forkOnEffort(sel client.ModelSelection) (tea.Model, tea.Cmd, bool) {
	// Cancel any in-flight run FIRST (same endRun rationale as restartOnModel: bump
	// streamGen + tear down the stream so nothing stays subscribed to the
	// soon-to-be-closed source session). Safe when idle (endRun is a no-op then).
	m = m.endRun("")

	oldID := m.sessionID
	(&m).setActiveModelSelection(sel)
	m.keepAdoptedModelAcrossSelectionClear()
	m.sessionSelectionAdopted = false
	if sel.IsZero() {
		m.pinWorkspaceToServerDefault()
	}
	// Suppress the first-run welcome splash for the rest of the run — the fork keeps
	// the transcript, but a fork at turn 0 (empty conversation) would otherwise
	// re-fire the splash on the switch's empty-idle frame (same rationale as
	// restartOnModel).
	m.restartedThisRun = true

	// NO resetSession() — the deliberate divergence from restartOnModel: the fork
	// carries the conversation, so m.conv (and the renderer's per-block caches, keyed
	// on the conversation index) stays intact. Usage/contextTokens/queue/asks stay
	// too: the forked session self-heals them (its usage is zero; the next ResultMsg
	// + footer heal re-derive the meter), and a queued/ask state belongs to the
	// user's uninterrupted flow, not to the old session id.

	// Keep the source binding and projection while the successor is hydrated. Only
	// its live feed is disarmed; phaseConnecting blocks input until adoption.
	m.disarmLiveFeed()
	m.modelSwitchRequestToken++
	token := m.modelSwitchRequestToken
	m.phase = phaseConnecting
	m.statusMsg = "switching effort — forking conversation…"

	m.refreshView()
	// m.sp.Tick re-arms the spinner for the transition into phaseConnecting (the
	// phase-gated spinner.TickMsg handler dropped the chain in the prior phase).
	return m, tea.Batch(m.switchEffortCmd(oldID, sel, token), m.saveSelectionCmd(sel), m.sp.Tick), true
}

// switchEffortCmd forks the OLD session at the new effort off the update goroutine.
// On SUCCESS it closes the source session (best-effort, swallowed — orphaning is
// preferable to blocking the handoff) and refetches the fork's resolved model via
// GetSession (the fork RPC carries no capabilities/resolved-model echo), returning
// the SAME SessionReadyMsg the connect path uses so the reducer rebinds session id,
// caps, and resolvedSessionModel uniformly. The resolved-model refetch is what drives the
// /effort cursor ● and the header effort suffix (the fork's effort echo).
// Capabilities come from the GetSession snapshot (snap.Capabilities), the
// same authoritative source as the footer-heal RefetchSessionCmd path.
// On FAILURE it returns an effortHandoffFailedMsg and the source session is
// deliberately NOT closed — the old session is still the user's live one, so a
// failed fork leaves it untouched and the reducer restores its live feed.
func (m Model) switchEffortCmd(oldID string, sel client.ModelSelection, token uint64) tea.Cmd {
	deps := m.deps
	mode := m.desiredMode()
	return func() tea.Msg {
		var (
			targetID string
			err      error
		)
		if sel.ReasoningEffort == "" {
			targetID, err = deps.Session.ForkSessionResetEffort(deps.Ctx, oldID)
		} else {
			targetID, err = deps.Session.ForkSession(deps.Ctx, oldID, sel.ReasoningEffort)
		}
		if err != nil {
			return effortHandoffFailedMsg{token: token, sourceID: oldID, sel: sel, err: err}
		}
		snap, err := deps.Session.GetSession(deps.Ctx, targetID)
		if err != nil {
			_ = deps.Session.CloseSession(deps.Ctx, targetID)
			return effortHandoffFailedMsg{token: token, sourceID: oldID, targetID: targetID, sel: sel, err: err}
		}
		if snap.Mode == "" {
			snap.Mode = mode
		}
		return effortHandoffReadyMsg{token: token, sourceID: oldID, targetID: targetID, snapshot: snap}
	}
}

// restartFailedMsg reports that a /models or /worktrees restart-now re-create
// FAILED. Distinct from client.ConnectErrMsg (which is terminal): its reducer
// leaves the app RECOVERABLE — idle with no session, a loud error status naming
// the failed model, and enter-to-retry armed.
// model is the human label for the status; err is the create error.
type restartFailedMsg struct {
	err   error
	model string
}

// modelSelLabel is the human label for a selection used in error and fallback
// statuses — provider/model when both are known, falling back to whichever half
// is present.
func modelSelLabel(sel client.ModelSelection) string {
	return modeldisplay.QualifiedID(sel.ProviderID, sel.ModelID)
}

// saveSelectionCmd persists the selection via the injected SelectionStore off the
// update goroutine. A nil store (persistence disabled) or a write failure is
// fail-soft: the in-memory active selection still holds for this run, and the
// failure surfaces as a muted notice — never a crash, never an aborted pick. The
// result arrives as a selectionSavedMsg.
func (m Model) saveSelectionCmd(sel client.ModelSelection) tea.Cmd {
	store := m.deps.SelectionStore
	ws := m.deps.Workspace
	return func() tea.Msg {
		if store == nil {
			return selectionSavedMsg{}
		}
		return selectionSavedMsg{err: store.Save(ws, sel)}
	}
}

// selectionSavedMsg is the result of a SelectionStore.Save (nil err on success).
type selectionSavedMsg struct{ err error }

// switchLineageSavedMsg is the fail-soft result of a SwitchLineageStore.Record call.
type switchLineageSavedMsg struct{ err error }

func cloneValidSuperseded(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for src, dst := range in {
		if src == "" || dst == "" || src == dst {
			continue
		}
		out[src] = dst
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// recordSwitchPredecessor records that a fork-based model or effort switch
// replaced sourceID with targetID, updating in-memory state immediately and
// persisting asynchronously via SwitchLineageStore when wired.
func (m *Model) recordSwitchPredecessor(sourceID, targetID string) tea.Cmd {
	if sourceID == "" || targetID == "" || sourceID == targetID {
		return nil
	}
	if m.supersededSessions == nil {
		m.supersededSessions = make(map[string]string)
	}
	m.supersededSessions[sourceID] = targetID
	store := m.deps.SwitchLineageStore
	if store == nil {
		return nil
	}
	return func() tea.Msg {
		return switchLineageSavedMsg{err: store.Record(sourceID, targetID)}
	}
}

// setGlobalDefault sets or clears the client global default: a non-zero sel
// marks the ★ row and persists it; a zero sel clears the global default so new
// workspaces use the server default. It does NOT change the active selection
// (the ● marker) or the live/next session — the global default only steers
// NEW/unseen workspaces.
func (m Model) setGlobalDefault(sel client.ModelSelection, label string) (tea.Model, tea.Cmd) {
	m.modelCatalog.globalDefault = sel
	m.deps.GlobalDefault = sel
	if sel.IsZero() {
		m.statusMsg = m.deps.Theme.Style("success").Render(
			"global default cleared (new workspaces use server default)")
	} else {
		m.statusMsg = m.deps.Theme.Style("success").Render(
			"global default set: " + terminaltext.Sanitize(label) + " (used by new workspaces)")
	}
	return m, m.saveGlobalDefaultCmd(sel)
}

// saveGlobalDefaultCmd persists the global default via the injected SelectionStore
// off the update goroutine. Fail-soft like saveSelectionCmd: a nil store or a write
// failure surfaces as a muted notice (selectionSavedMsg), never a crash.
func (m Model) saveGlobalDefaultCmd(sel client.ModelSelection) tea.Cmd {
	store := m.deps.SelectionStore
	return func() tea.Msg {
		if store == nil {
			return selectionSavedMsg{}
		}
		return selectionSavedMsg{err: store.SaveGlobalDefault(sel)}
	}
}
