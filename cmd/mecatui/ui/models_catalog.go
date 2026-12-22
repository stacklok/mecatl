// Package ui models_catalog.go owns the durable root-owned model catalog and
// selection reconciliation state, which survives /models picker instances.
package ui

import (
	"strconv"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/modeldisplay"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
)

// modelCatalog is Model-owned model discovery state. It survives picker close and
// supplies selection reconciliation, header provenance, and idle gateway status.
type modelCatalog struct {
	models                      []client.ModelInfo
	statuses                    []client.ProviderStatus
	configProvenanceProviderIDs map[string]bool
	active                      client.ModelSelection
	globalDefault               client.ModelSelection
	// workspaceDefault / workspaceDefaultSet mirror the per-workspace entry of the
	// state file: seeded from Deps at launch, then kept current by
	// pinWorkspaceToServerDefault so the provenance line follows a reset.
	workspaceDefault    client.ModelSelection
	workspaceDefaultSet bool
	// persistedWorkspace / persistedWorkspaceSet track the last confirmed
	// per-workspace entry stored in models.yaml (seeded from Deps at launch and
	// updated only when a workspace SelectionStore.Save succeeds). Unlike
	// createModelSelection, it never reflects global-default inheritance or an
	// unconfirmed/failed write.
	persistedWorkspace    client.ModelSelection
	persistedWorkspaceSet bool
}

// pinWorkspaceToServerDefault records that this workspace now explicitly follows
// the server default. SelectionStore.Save stores that as an explicit empty
// workspace entry whether or not a global default exists, so a later global
// default never silently takes over this workspace.
func (m *Model) pinWorkspaceToServerDefault() {
	m.modelCatalog.workspaceDefault = client.ModelSelection{}
	m.modelCatalog.workspaceDefaultSet = true
}

// serverReportedOverrides reports the live session's authoritative stored
// overrides when the server advertises session_model_reset and has reported a
// resolved model. Clients prefer this over local flags so plan/CLI effort and
// resumed sessions never drift from server state.
func (m Model) serverReportedOverrides() (client.ModelSelection, bool) {
	if !m.caps.SessionModelReset || m.resolvedSessionModel.ProviderID == "" {
		return client.ModelSelection{}, false
	}
	return client.ModelSelection{
		ProviderID:      m.resolvedSessionModel.OverrideProviderID,
		ModelID:         m.resolvedSessionModel.OverrideModelID,
		ReasoningEffort: m.resolvedSessionModel.OverrideReasoningEffort,
	}, true
}

// pickerModelCatalog returns the modelCatalog snapshot shown in /models. For an
// adopted/resumed session on a server advertising session_model_reset, its
// active marker reflects the live session's authoritative model overrides rather
// than the workspace's launch-time pick.
func (m Model) pickerModelCatalog() modelCatalog {
	cat := m.modelCatalog
	if m.sessionSelectionAdopted {
		if overrides, ok := m.serverReportedOverrides(); ok {
			cat.active = overrides
		}
	}
	return cat
}

// reduceModelCatalog records a successful catalog response and reconciles the
// next session selection against its available providers. It is independent of
// whether the /models picker is open.
func (m Model) reduceModelCatalog(msg client.ModelsMsg) Model {
	m.modelCatalog.models = msg.Models
	m.modelCatalog.statuses = msg.Statuses
	m.modelCatalog.configProvenanceProviderIDs = configProvenanceProviderSet(msg.Statuses)
	m.modelCatalog.active = m.createModelSelection
	return m.reconcileSelection()
}

// updateModelsMsg handles catalog responses that bypass a closed picker and
// selection-persistence receipts. An open picker handles its response first and
// forwards it here through modelsCatalogIntent.
func (m Model) updateModelsMsg(msg tea.Msg) (tea.Model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case client.ModelsMsg:
		return m.applyModelsCatalog(msg)
	case selectionSavedMsg:
		if msg.err != nil {
			m.statusMsg = m.deps.Theme.Style("warning").Render(
				"model set for this run, but could not persist: " + terminaltext.Sanitize(msg.err.Error()))
			return m, nil, true
		}
		if msg.workspace {
			m.modelCatalog.persistedWorkspace = msg.sel
			m.modelCatalog.persistedWorkspaceSet = true
		}
		return m, nil, true
	case switchLineageSavedMsg:
		return m, nil, true
	default:
		return m, nil, false
	}
}

// syncModelsProvenance refreshes an open /models picker's resolved model and
// structured provenance fields together so narrow-width rendering can elide the
// tuple without re-parsing the formatted line.
func (m Model) syncModelsProvenance(surface *modelsState) {
	surface.resolved = m.resolvedSessionModel
	tuple, tail := m.modelProvenanceParts()
	surface.provenanceTuple = tuple
	surface.provenanceTail = tail
	if tuple == "" {
		surface.provenance = ""
	} else {
		surface.provenance = "current: " + tuple + tail
	}
}

// refreshOpenModels updates an open /models picker's resolved model and
// provenance line after the live session's resolved model changes.
func (m Model) refreshOpenModels() {
	if surface, ok := m.modal.(*modelsState); ok {
		m.syncModelsProvenance(surface)
	}
}

// applyModelsCatalog applies a root-accepted catalog response to durable Model
// state, mirrors it into an open picker, and continues startup connection after
// either a result or a listing failure. An open models surface consumes every
// ModelsMsg before this method; after it closes, dispatchNonInputMsg compares its
// synchronized token and rejects late responses.
func (m Model) applyModelsCatalog(msg client.ModelsMsg) (tea.Model, tea.Cmd, bool) {
	if m.browsingStartupSessions {
		m.modelsReconciled = true
	}
	if msg.Err != nil {
		m.modelCatalog.statuses = nil
		m.modelCatalog.configProvenanceProviderIDs = nil
		if surface, ok := m.modal.(*modelsState); ok {
			surface.loading = false
			surface.err = msg.Err
			surface.catalog.statuses = nil
			surface.catalog.configProvenanceProviderIDs = nil
		}
		if m.connectsOnCatalog(msg) {
			return m, m.createSessionCmd(), true
		}
		return m, nil, true
	}
	m = m.reduceModelCatalog(msg)
	if surface, ok := m.modal.(*modelsState); ok {
		surface.catalog = m.pickerModelCatalog()
		m.syncModelsProvenance(surface)
	}
	m.refreshOpenEffort()
	if !m.gatewayNoticeShown && !isToolhiveProviderID(m.resolvedSessionModel.ProviderID) {
		if row, ok := availableNotDefaultStatus(msg.Statuses); ok {
			pid := terminaltext.Sanitize(row.ProviderID)
			m.gatewayNotice = pid + " gateway available (" + strconv.Itoa(int(row.ModelCount)) +
				" models, no API key needed) — /models to use it, or --default-provider " + pid
			m.gatewayNoticeShown = true
		}
	}
	if m.connectsOnCatalog(msg) {
		return m, m.createSessionCmd(), true
	}
	return m, nil, true
}

// connectsOnCatalog reports whether msg is the startup listing the startup connect
// waits for before it creates its session. Any other listing (the /effort relist,
// a closed /models picker's late result) can land while a fork or switch is
// connecting; creating a session then would strand the transcript on an empty one.
func (m Model) connectsOnCatalog(msg client.ModelsMsg) bool {
	return m.phase == phaseConnecting && m.startupCatalogToken != 0 && msg.RequestToken == m.startupCatalogToken
}

// reconcileSelection clears the active selection to the server default when its
// provider has no catalog row. A model absent from an available provider is kept:
// the server validates that model string and a live refresh may not have landed.
// This changes only this run's selection; it never rewrites persisted state.
func (m Model) reconcileSelection() Model {
	if m.modelCatalog.active.IsZero() {
		return m
	}
	// An effort-only pick (no provider or model) names nothing the catalog can
	// lack: it rides the server default model, so a listing must not clear it.
	if m.modelCatalog.active.ProviderID == "" && m.modelCatalog.active.ModelID == "" {
		return m
	}
	providerAvailable := false
	for _, mi := range m.modelCatalog.models {
		if m.modelCatalog.active.Matches(mi) {
			return m
		}
		if mi.ProviderID == m.modelCatalog.active.ProviderID {
			providerAvailable = true
		}
	}
	if providerAvailable {
		return m
	}
	gone := modeldisplay.QualifiedID(m.modelCatalog.active.ProviderID, m.modelCatalog.active.ModelID)
	m.modelCatalog.active = client.ModelSelection{}
	m.createModelSelection = client.ModelSelection{}
	m.liveSessionKeepsClearedPick = m.sessionID != ""
	notice := "saved model " + gone +
		" is no longer available (provider key removed?) — using the server default"
	if tuple := m.resolvedModelTuple(); tuple != "" {
		notice += " — now running " + tuple
	}
	m.statusMsg = m.deps.Theme.Style("warning").Render(notice)
	return m
}

func resolvedTuple(rm client.ResolvedModel) string {
	return modeldisplay.Tuple(rm.ProviderID, rm.ModelID, rm.ReasoningEffort, rm.RequestedReasoningEffort)
}

func elideResolvedTuple(rm client.ResolvedModel, maxWidth int) string {
	return modeldisplay.ElideTuple(rm.ProviderID, rm.ModelID, rm.ReasoningEffort, rm.RequestedReasoningEffort, maxWidth)
}

func resolvedMinTupleWidth(rm client.ResolvedModel) int {
	return modeldisplay.MinTupleWidth(rm.ReasoningEffort, rm.RequestedReasoningEffort)
}

func resolvedEffortLabel(rm client.ResolvedModel) string {
	return modeldisplay.EffortLabel(rm.ReasoningEffort, rm.RequestedReasoningEffort)
}

// resolvedModelTuple formats the live session's full provider/model (effort)
// tuple, or "" when no resolved model is known yet.
func (m Model) resolvedModelTuple() string {
	return resolvedTuple(m.resolvedSessionModel)
}

// liveModelLabel returns the live session model's catalog display name, falling
// back to its raw ID and then a neutral placeholder while it is unknown.
func (m Model) liveModelLabel() string {
	rm := m.resolvedSessionModel
	if rm.ModelID == "" {
		return "the current model"
	}
	for _, mi := range m.modelCatalog.models {
		if mi.ProviderID == rm.ProviderID && mi.ID == rm.ModelID && mi.DisplayName != "" {
			return mi.DisplayName
		}
	}
	return rm.ModelID
}

// modelProvenanceParts returns the live model's formatted tuple and provenance
// tail (" · <provenance>[ · <gateway>]"), or ("", "") while the model is unknown.
func (m Model) modelProvenanceParts() (tuple, tail string) {
	eff := client.ModelSelection{ProviderID: m.resolvedSessionModel.ProviderID, ModelID: m.resolvedSessionModel.ModelID}
	if eff.ModelID == "" {
		return "", ""
	}
	tuple = m.resolvedModelTuple()
	tail = " · " + m.modelProvenance(eff)
	if row, ok := availableNotDefaultStatus(m.modelCatalog.statuses); ok {
		if row.ProviderID != eff.ProviderID && !m.modelCatalog.configProvenanceProviderIDs[eff.ProviderID] {
			tail += " · " + terminaltext.Sanitize(row.ProviderID) +
				" gateway also available — outranked by your " + terminaltext.Sanitize(eff.ProviderID) + " key"
		}
	}
	return tuple, tail
}

// modelProvenanceLine builds the picker header's best-effort current-model
// provenance from client-held state. The server remains authoritative.
func (m Model) modelProvenanceLine() string {
	tuple, tail := m.modelProvenanceParts()
	if tuple == "" {
		return ""
	}
	return "current: " + tuple + tail
}

const serverDefaultLabel = "server default"

// modelProvenance returns the best-effort provenance word for an effective model.
func (m Model) modelProvenance(eff client.ModelSelection) string {
	switch {
	case !m.pickedThisSession.IsZero() && m.pickedThisSession.ProviderID == eff.ProviderID && m.pickedThisSession.ModelID == eff.ModelID:
		return "picked this session"
	case m.deps.Model != "" && m.deps.Model == eff.ModelID:
		return "--model flag"
	case m.modelCatalog.workspaceDefaultSet && !m.modelCatalog.workspaceDefault.IsZero() && m.modelCatalog.workspaceDefault.SameModel(eff):
		return "workspace default"
	case m.modelCatalog.workspaceDefaultSet && m.modelCatalog.workspaceDefault.IsZero():
		return serverDefaultLabel
	case !m.deps.GlobalDefault.IsZero() && m.deps.GlobalDefault.SameModel(eff):
		return "global default"
	case statusAutoSelected(m.modelCatalog.statuses, eff.ProviderID):
		return "auto-selected"
	default:
		return serverDefaultLabel
	}
}

// statusAutoSelected reports whether the provider's status says the server chose
// its default model automatically rather than from an operator configuration.
func statusAutoSelected(statuses []client.ProviderStatus, providerID string) bool {
	for _, s := range statuses {
		if s.ProviderID == providerID {
			return s.DefaultModelAutoSelected
		}
	}
	return false
}

// configProvenanceProviderSet projects config-detected provider IDs from the broader
// operator-status list. This local catalog-provenance classification is ToolHive-only.
func configProvenanceProviderSet(statuses []client.ProviderStatus) map[string]bool {
	var out map[string]bool
	for _, s := range statuses {
		if isToolhiveProviderID(s.ProviderID) {
			if out == nil {
				out = make(map[string]bool, 1)
			}
			out[s.ProviderID] = true
		}
	}
	return out
}

func isToolhiveProviderID(providerID string) bool {
	return providerID == "toolhive" || providerID == "toolhive-anthropic"
}

// availableNotDefaultStatus returns the first reachable intent-driven provider
// that is available but not the active default.
func availableNotDefaultStatus(statuses []client.ProviderStatus) (client.ProviderStatus, bool) {
	for _, s := range statuses {
		if s.AvailableNotDefault {
			return s, true
		}
	}
	return client.ProviderStatus{}, false
}
