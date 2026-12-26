package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

// SuccessorPlacement selects exact inheritance when empty or one freshly
// matched source-scoped worktree when Selector is present.
type SuccessorPlacement struct {
	Selector        string
	SelectorPresent bool
}

// ForkSuccessorRequest is the additive internal successor shape used before
// the public contract cutover.
type ForkSuccessorRequest struct {
	Source               session.SessionID
	Placement            SuccessorPlacement
	Title                string
	ProviderID           string
	ModelID              string
	ReasoningEffort      string
	ResetModel           bool
	ResetReasoningEffort bool
}

// ClearSessionSuccessor cancels any exact source lifecycle, waits for its relay
// to deregister, then creates a distinct empty-history peer while preserving
// source ownership, labels, limits, mode, and exact placement unless a current
// source-scoped selector is supplied.
func (s *Service) ClearSessionSuccessor(ctx context.Context, source session.SessionID, placement SuccessorPlacement) (session.SessionID, error) {
	req := ForkSuccessorRequest{Source: source, Placement: placement}
	if err := validateSuccessorRequest(req); err != nil {
		return "", err
	}
	absent, err := s.managementOwnershipPreflight(ctx, source, false)
	if err != nil {
		return "", err
	}
	if absent {
		return "", fmt.Errorf("%w: %q", ErrNotFound, source)
	}

	unlock := s.runEntryMu.lock(source)
	defer unlock()
	lockedSource, absent, err := s.managementSession(ctx, source, false)
	if err != nil || absent {
		return "", err
	}
	// Clear cancels the source below; refuse what this deployment disables first.
	if err := s.refuseDisabledCapabilities(s.enforcedCapabilities(lockedSource)); err != nil {
		return "", err
	}
	// Validate an explicit worktree placement while the source is still untouched.
	// In particular, a stale, foreign, or unavailable selector must not cancel an
	// active run or durable approval. Successor creation revalidates after
	// settlement under its mutation lease; this preflight is only the
	// non-destructive gate. Exact inherited placement stays on the lease-protected
	// path below because reattachment may itself wait for lease loss/cancellation.
	if placement.Selector != "" {
		preflight, placementErr := s.successorPlacement(ctx, lockedSource, placement, "", nil)
		if placementErr != nil {
			return "", placementErr
		}
		rollbackUnpublishedPlacement(s, &preflight)
	}
	// Clear cancels the source's run below, which cannot be undone. Open the
	// successor's identity broker session first, converting the request's
	// access token, so a refused token fails the clear before it cancelled or
	// saved anything. The successor's ID and incarnation are fixed here so the
	// broker session opened now is the one it is created with.
	preset := presetSuccessor{id: s.cfg.NewID(), incarnation: session.NewIncarnationID(), owner: lockedSource.Owner}
	probe := session.New(preset.id, lockedSource.Mode, lockedSource.EnvironmentRef, lockedSource.Limits, s.cfg.Now())
	probe.Owner = preset.owner
	if err := probe.RestoreIncarnation(preset.incarnation); err != nil {
		return "", fmt.Errorf("%w: successor incarnation: %v", ErrInternal, err)
	}
	if preset.brokerSessionID, err = s.preOpenIdentityBrokerSession(ctx, probe); err != nil {
		return "", err
	}
	// The broker session opened here is Clear's to close unless
	// createPlacedSuccessorLocked reports it saved the successor, error or not.
	saved := false
	defer func() {
		if !saved {
			s.closePreOpenedBrokerSession(ctx, string(preset.id), preset.brokerSessionID)
		}
	}()
	if err := s.cancelAndAwaitClearSource(ctx, source); err != nil {
		return "", err
	}
	var successor session.SessionID
	successor, saved, err = s.createPlacedSuccessorLocked(ctx, req, false, true, &preset)
	if err != nil {
		return successor, err
	}
	if s.cfg.SessionCleared != nil {
		s.cfg.SessionCleared(source)
	}
	return successor, nil
}

// cancelAndAwaitClearSource captures and cancels the exact lifecycle registered
// while runEntryMu excludes replacement admission. Settlement is awaited without
// s.mu so the relay can call FinishRun and close the captured signal.
func (s *Service) cancelAndAwaitClearSource(ctx context.Context, id session.SessionID) error {
	s.mu.Lock()
	// This is Clear's irreversible cancellation boundary. Retire every request
	// that captured the source generation before this point, including callers
	// already queued on runEntryMu. A request received later snapshots the new
	// generation and may deliberately address the old id again.
	s.runEntryGenerations[id]++
	st := s.runs[id]
	if st == nil {
		s.mu.Unlock()
		return nil
	}
	settled := st.settled
	st.cancelling = true
	s.mu.Unlock()

	s.cancelRegisteredRunState(id, st, nil, false)
	select {
	case <-settled:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ForkSessionSuccessor creates a history-carrying peer on inherited exact
// placement or a freshly matched source-scoped worktree.
func (s *Service) ForkSessionSuccessor(ctx context.Context, req ForkSuccessorRequest) (session.SessionID, error) {
	return s.createPlacedSuccessor(ctx, req, true)
}

func validateSuccessorRequest(req ForkSuccessorRequest) error {
	if req.Placement.SelectorPresent && req.Placement.Selector == "" {
		return fmt.Errorf("%w: worktree_selector must not be empty when present", ErrInvalidArgument)
	}
	return nil
}

//nolint:gocyclo // Successor creation keeps validation, exact placement, engine setup, and publication atomic.
func (s *Service) createPlacedSuccessor(ctx context.Context, req ForkSuccessorRequest, copyHistory bool) (session.SessionID, error) {
	if err := validateSuccessorRequest(req); err != nil {
		return "", err
	}
	absent, err := s.managementOwnershipPreflight(ctx, req.Source, false)
	if err != nil {
		return "", err
	}
	if absent {
		return "", fmt.Errorf("%w: %q", ErrNotFound, req.Source)
	}
	unlock := s.runEntryMu.lock(req.Source)
	defer unlock()
	if _, absent, err = s.managementTarget(ctx, req.Source, false); err != nil || absent {
		return "", err
	}
	id, _, err := s.createPlacedSuccessorLocked(ctx, req, copyHistory, false, nil)
	return id, err
}

// presetSuccessor fixes a successor's ID and incarnation before it is built,
// with the identity broker session already opened for them and owner, if any.
type presetSuccessor struct {
	id              session.SessionID
	incarnation     session.IncarnationID
	owner           *session.Principal
	brokerSessionID string
}

// createPlacedSuccessorLocked builds and saves a successor of req.Source. With
// preset nil it mints the successor's ID and opens its identity broker session
// before saving, and closes that broker session if the successor is then not
// saved; with preset, the caller did both and owns that close. saved reports
// whether it saved the successor, with or without an error; id is the
// successor's ID exactly when saved. Every return passes saved through, so the
// deferred close and the caller see the same answer.
//
//nolint:gocyclo // Successor creation keeps validation, exact placement, engine setup, and publication atomic.
func (s *Service) createPlacedSuccessorLocked(ctx context.Context, req ForkSuccessorRequest, copyHistory, clearSource bool, preset *presetSuccessor) (id session.SessionID, saved bool, err error) {
	release, err := s.acquireMutationLease(ctx, req.Source)
	if err != nil {
		return "", saved, err
	}
	defer release()
	mutationCtx, stopMutation, stillHeld := s.mutationLeaseContext(ctx, req.Source)
	defer stopMutation()
	var (
		source *session.Session
		absent bool
	)
	if clearSource {
		source, absent, err = s.managementSession(mutationCtx, req.Source, false)
	} else {
		source, absent, err = s.managementTarget(mutationCtx, req.Source, false)
	}
	if err != nil || absent {
		return "", saved, err
	}
	if preset != nil {
		// The broker session was opened for the owner Clear loaded before this
		// reload; a source that changed owner since must not be cancelled below.
		want, _ := identityBrokerOwner(preset.owner)
		got, _ := identityBrokerOwner(source.Owner)
		if want != got {
			return "", saved, fmt.Errorf("%w: the clear source's owner changed", ErrInternal)
		}
	}
	// The successor inherits source.Mode, so it must be admissible under the
	// current deployment before anything (including clearing the source) happens.
	if err := s.admitStoredMode(source); err != nil {
		return "", saved, err
	}
	if copyHistory {
		if err := s.attachLiveInstructions(source, false); err != nil {
			return "", saved, err
		}
	}
	var destinationID session.SessionID
	// preOpened is the broker session this call opened, so this call closes;
	// a preset's is the caller's.
	preOpened := ""
	if preset != nil {
		destinationID = preset.id
	} else {
		destinationID = s.cfg.NewID()
	}
	defer func() {
		if !saved {
			s.closePreOpenedBrokerSession(ctx, string(destinationID), preOpened)
		}
	}()
	if s.cfg.MCPBroker != nil && !brokercontract.ValidLogicalSessionID(destinationID) {
		return "", saved, fmt.Errorf("%w: session id is not admissible for broker", ErrInvalidArgument)
	}
	releaseDestination, reserveErr := s.reserveGeneratedSessionID(mutationCtx, destinationID)
	if reserveErr != nil {
		return "", saved, reserveErr
	}
	defer releaseDestination()
	selector, err := successorProviderSelector(source, req)
	if err != nil {
		return "", saved, err
	}
	requested := s.enforcedCapabilities(source)
	if err := s.refuseDisabledCapabilities(requested); err != nil {
		return "", saved, err
	}
	binding, err := s.successorPlacement(
		mutationCtx,
		source,
		req.Placement,
		destinationID,
		requested,
	)
	if err != nil {
		return "", saved, err
	}
	publishedPlacement := false
	defer func() {
		if !publishedPlacement {
			if s.cfg.Commands != nil {
				s.cfg.Commands.Retire(destinationID)
			}
			rollbackUnpublishedPlacement(s, &binding)
		}
	}()
	// A successor of an enforcing placement requests its source's recorded
	// capabilities and keeps exactly those once admitted.
	admitted := binding.AdmittedCapabilities
	if requested != nil {
		if err := checkAdmittedCapabilities(requested, admitted); err != nil {
			return "", saved, err
		}
		admitted = requested
	}
	// Durable awaiting sessions have no registered relay for the preflight to
	// settle. Cancel them only after placement has been revalidated under the
	// mutation lease, so a failed successor cannot consume the pending ask.
	if clearSource && (source.State == session.StateRunning || source.State == session.StateAwaiting) {
		if err := source.Cancel(); err != nil {
			return "", saved, fmt.Errorf("server: cancel clear source: %w", err)
		}
		if err := s.saveSession(mutationCtx, source); err != nil {
			return "", saved, fmt.Errorf("server: persist cancelled clear source: %w", err)
		}
	}

	created := session.New(destinationID, source.Mode, binding.Ref, source.Limits, s.cfg.Now())
	if preset != nil {
		if err := created.RestoreIncarnation(preset.incarnation); err != nil {
			return "", saved, fmt.Errorf("%w: successor incarnation: %v", ErrInternal, err)
		}
	}
	created.Placement = canonicalPlacementMetadata(binding)
	if admitted != nil {
		created.ExecutionCapabilities = capabilityFacts(admitted)
	}
	brokerKeys, brokerKeysPresent := source.WorkspaceEnrollmentBrokerKeys()
	authority, bound := source.BoundAuthority()
	if !bound {
		authority = session.Authority{}
	}
	// agent_definition_name is a fixed, session-lifetime label (ADR 0353) —
	// Fork/Clear always inherit it unconditionally, Profile-style, with no
	// request-side override field (AC2.3). setSessionLabels (used above by the
	// create path's newCreatedSession) deliberately does not stamp it; this
	// successor path never goes through newCreatedSession, so it is stamped
	// directly here instead.
	created.AgentDefinitionName = source.AgentDefinitionName
	if err := setSessionLabels(created, selector, profileForSession(source), source.Owner, authority, brokerKeys, brokerKeysPresent); err != nil {
		return "", saved, err
	}
	if preset != nil {
		// The broker session was opened for the owner the source had before
		// its run was cancelled; a successor with another owner must not take it.
		want, _ := identityBrokerOwner(preset.owner)
		got, _ := identityBrokerOwner(created.Owner)
		if want != got {
			return "", saved, fmt.Errorf("%w: the clear source's owner changed", ErrInternal)
		}
	}
	created.ExecutionTemplateID, created.ExecutionTemplateRevision = source.ExecutionTemplateID, source.ExecutionTemplateRevision
	created.EnvironmentRef = binding.Ref
	if copyHistory {
		if err := created.SeedHistory(s.providerCarryoverSnapshot(source, selector.ProviderID, created.EnvironmentRef)); err != nil {
			return "", saved, fmt.Errorf("server: seed fork history: %w", err)
		}
		if req.Title == "" {
			created.Title, created.TitleProvenance = source.Title, source.TitleProvenance
		}
	}
	if req.Title != "" {
		if err := created.RenameTitle(req.Title); err != nil {
			return "", saved, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
		}
	}
	// A fork opens its successor's identity broker session here, before the
	// engine, broker attachment, and save below, so a refused access token
	// fails the fork before it built or saved anything. Clear opened it before
	// cancelling the source (preset).
	if preset == nil {
		if preOpened, err = s.preOpenIdentityBrokerSession(mutationCtx, created); err != nil {
			return "", saved, err
		}
	}
	// A same-placement fork starts with the source's live examined guidance, not
	// the store's history. A new placement (or process with no cached source)
	// discovers independently on its first run.
	var inheritedSource session.SessionID
	if copyHistory && source.EnvironmentRef == created.EnvironmentRef {
		snap := source.InstructionSnapshot()
		if len(snap.Entries) > 0 || len(snap.VisitedScopes) > 0 || snap.DiscoveryExhausted {
			s.mu.Lock()
			if s.draining.Load() {
				s.mu.Unlock()
				return "", saved, ErrUnavailable
			}
			if len(s.instructionSnapshots) >= s.cfg.MaxSessionEngines {
				s.mu.Unlock()
				return "", saved, fmt.Errorf("%w: live instruction capacity %d", ErrTooManySessionEngines, s.cfg.MaxSessionEngines)
			}
			created.ReplaceInstructionSnapshot(snap)
			inheritedSource = source.ID
			s.instructionSnapshots[created.ID] = liveInstructionSnapshot{incarnation: created.Incarnation(), snapshot: created.InstructionSnapshot()}
			s.mu.Unlock()
			defer func() {
				if !publishedPlacement {
					s.mu.Lock()
					delete(s.instructionSnapshots, created.ID)
					s.mu.Unlock()
				}
			}()
		}
	}
	profile := profileForSession(created)
	// An agent-bound successor (ADR 0353) gets an MCPBroker incarnation only
	// for its gateway tools, as at create (#2938): the def's own resolved
	// mcpServers: is the exclusive MCP scope, never widened by the deployment's
	// other broker-granted tools (AC2.4).
	agentBound := created.AgentDefinitionName != ""
	var (
		builtEngine     *sessionEngine
		broker          *localBrokerAttachment
		brokerCommitted bool
	)
	// A successor is a new broker incarnation, never a reattachment of the
	// source. Build it before the engine so the exact tools belonging to this
	// id are the ones the factory receives. The binding is stamped on the
	// successor before its first durable publication; broker commit happens only
	// after that publication succeeds.
	if s.attachesBroker(agentBound) {
		broker, err = s.openBrokerAttachment(mutationCtx, created.ID, "", false)
		if err != nil {
			return "", saved, err
		}
		defer s.finalizeBrokerAttachment(broker, &brokerCommitted)
		created.ExternalBinding = broker.attachment.Binding()
	}
	governanceRoot, err := PlacementGovernanceRoot(binding)
	if err != nil {
		return "", saved, err
	}
	// An agent-bound successor ALWAYS needs its own per-session engine rebuild
	// (mirroring createSession's definitelyPerSession/needPerSession checks),
	// even when neither MCPBroker nor sessionNeedsPerFactory would otherwise
	// trigger one (e.g. no selector, default profile, workspace == the shared
	// engine root) — otherwise the successor would carry NO per-session engine
	// at all and would fall back to the deployment's default catalog the first
	// time it runs, never the def's own restricted one (AC2.3).
	perSession := agentBound || s.cfg.MCPBroker != nil || s.sharedEngineExceeds(admitted) ||
		s.sessionNeedsPerFactory(selector, nil, profile, governanceRoot)
	if perSession {
		switch {
		case agentBound:
			if s.cfg.AgentDefSessionEngine == nil {
				return "", saved, fmt.Errorf("%w: session-scoped agent identity is not supported (no agent-def session-engine factory configured)", ErrInvalidArgument)
			}
		default:
			if s.cfg.MCPBroker == nil && s.cfg.SessionEngine == nil {
				return "", saved, fmt.Errorf("%w: per-session engine not supported (no session-engine factory configured)", ErrInvalidArgument)
			}
		}
		if broker != nil {
			builtEngine, err = s.buildAndRegisterSessionEngineWithBrokerTools(mutationCtx, created, selector, profile, created.Mode, false, brokerTools(broker), nil, true, inheritedSource)
		} else {
			builtEngine, err = s.buildAndRegisterSessionEngine(mutationCtx, created, selector, profile, created.Mode, false, inheritedSource)
		}
		if err != nil {
			return "", saved, err
		}
	}
	cleanupEngine := func() {
		if builtEngine == nil {
			return
		}
		s.mu.Lock()
		delete(s.sessionEngines, created.ID)
		s.mu.Unlock()
		if builtEngine.close != nil {
			_ = builtEngine.close()
		}
	}
	// The lease context covers provider binding and engine construction. Recheck
	// ownership immediately before the only publication point.
	//
	// TODO: SessionStore has no lease-token CAS Save. A lease
	// can therefore be lost after stillHeld and before/while Save publishes. Context
	// cancellation is advisory because supported stores may already be committing;
	// closing this residual window requires a new token-fenced store seam.
	if !stillHeld() {
		cleanupEngine()
		return "", saved, ErrSessionLeasedElsewhere
	}
	engine := s.cfg.Engine
	if builtEngine != nil {
		engine = builtEngine.engine
	}
	stampExecutionCapabilities(created, engine, binding.Environment, admitted)
	if err := checkRecordedCapabilities(requested, created); err != nil {
		cleanupEngine()
		return "", saved, err
	}
	if err := s.persistNewSession(mutationCtx, created); err != nil {
		cleanupEngine()
		if errors.Is(err, port.ErrSessionAlreadyExists) {
			return "", saved, err
		}
		s.logDiscoveryError(ctx, "persist successor placement", err)
		return "", saved, fmt.Errorf("%w: placement storage failed", ErrInternal)
	}
	saved = true
	if binding.Commit != nil {
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(mutationCtx), 10*time.Second)
		commitErr := binding.Commit(commitCtx)
		cancelCommit()
		if commitErr != nil {
			publishedPlacement = true
			s.logPlacementProviderError(ctx, "commit successor reference", commitErr)
			return created.ID, saved, fmt.Errorf("%w: session %q persisted but reference publication must be retried", ErrInternal, created.ID)
		}
	}
	s.installSessionPlacement(created.ID, binding, false)
	publishedPlacement = true
	if broker != nil {
		commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(mutationCtx), engineCloseTimeout)
		commitErr := s.commitBrokerAttachment(commitCtx, created.ID, broker)
		cancelCommit()
		if commitErr != nil {
			cleanupEngine()
			// Saved already: report the ID with the error, as the reference
			// commit failure above does.
			return created.ID, saved, fmt.Errorf("%w: %v", ErrInternal, commitErr)
		}
		brokerCommitted = true
	}
	// A fork or clear starts a new session tree. The broker session was opened
	// before the save; this registers the successor's agent. A failure is
	// logged, not returned: the successor is saved, so an error would make the
	// client's retry create another, and registration is retried before the
	// successor's first run. The source's mutation lease is still held, so the
	// call is bounded like the MCP broker commit above. It loads the successor
	// under its runEntryMu, so a close or delete of it cannot race the
	// registration.
	openCtx, cancelOpen := context.WithTimeout(context.WithoutCancel(mutationCtx), engineCloseTimeout)
	_ = s.openSavedIdentityBrokerSession(openCtx, created.ID)
	cancelOpen()
	return created.ID, saved, nil
}

func successorProviderSelector(source *session.Session, req ForkSuccessorRequest) (ProviderSelector, error) {
	if req.ResetModel && (req.ProviderID != "" || req.ModelID != "") {
		return ProviderSelector{}, fmt.Errorf("%w: reset_model cannot be combined with provider_id or model_id", ErrInvalidArgument)
	}
	if req.ResetReasoningEffort && req.ReasoningEffort != "" {
		return ProviderSelector{}, fmt.Errorf("%w: reset_reasoning_effort cannot be combined with reasoning_effort", ErrInvalidArgument)
	}
	selector := storedProviderSelector(source)
	if req.ResetModel {
		// An agent-bound session's definition owns its model (SetModel refuses it
		// too), so a reset leaves the inherited provider and model in place. It
		// also keeps carryover from reading "" as the server default provider and
		// stripping replay state for a successor that stays on the agent's provider.
		if source.AgentDefinitionName == "" {
			selector.ProviderID = ""
			selector.ModelID = ""
		}
	} else {
		if req.ProviderID != "" {
			selector.ProviderID = req.ProviderID
		}
		if req.ModelID != "" {
			if req.ProviderID == "" {
				return ProviderSelector{}, fmt.Errorf("%w: model_id requires provider_id", ErrInvalidArgument)
			}
			selector.ModelID = req.ModelID
		}
	}
	if req.ResetReasoningEffort {
		selector.ReasoningEffort = ""
	} else if req.ReasoningEffort != "" {
		selector.ReasoningEffort = req.ReasoningEffort
	}
	return selector, nil
}

func (s *Service) successorPlacement(
	ctx context.Context,
	source *session.Session,
	requested SuccessorPlacement,
	destination session.SessionID,
	capabilities []string,
) (PlacementBinding, error) {
	if requested.Selector == "" {
		if destination != "" && s.cfg.ExecutionAccess != nil && s.cfg.ExecutionAccess.Applies(source.EnvironmentRef) {
			reservoir, ok := s.cfg.PlacementProvider.(PlacementSuccessorReservoir)
			if !ok {
				return PlacementBinding{}, ErrPlacementUnavailable
			}
			return reservoir.ReserveSuccessor(ctx, PlacementSuccessorRequest{
				Ref:                  source.EnvironmentRef,
				Principal:            source.Owner,
				SourceBindingID:      source.ID,
				DestinationBindingID: destination,
				Capabilities:         capabilities,
			})
		}
		binding, release, err := s.borrowSessionPlacement(ctx, source)
		if err != nil {
			return PlacementBinding{}, err
		}
		binding.Close = func() error { release(); return nil }
		binding.Rollback = nil
		return binding, nil
	}
	if source.EnvironmentRef.Kind == session.EnvKindNoFS {
		return PlacementBinding{}, ErrPlacementNotFound
	}
	return s.BindPlacement(ctx, SelectWorktree(source.ID, source.EnvironmentRef, requested.Selector), PlacementOperationSuccessor)
}
