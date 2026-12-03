package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/agentcredential"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// WorkspaceEnrollmentProjection is the presentation-safe state returned to a client.
type WorkspaceEnrollmentProjection struct {
	Ref    brokercontract.WorkspaceEnrollmentRef
	Status brokercontract.WorkspaceEnrollmentStatus
	URL    string
}

// ConnectWorkspaceServices begins or observes the one pre-prompt enrollment bundle.
func (s *Service) ConnectWorkspaceServices(ctx context.Context, id session.SessionID) (WorkspaceEnrollmentProjection, error) {
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	if err := s.acquireLease(ctx, id); err != nil {
		return WorkspaceEnrollmentProjection{}, err
	}
	return s.connectWorkspaceServicesLocked(ctx, id)
}

// connectWorkspaceServicesLocked is ConnectWorkspaceServices' body. The caller
// must already hold runEntryMu for id and have acquired the session lease.
// RetryWorkspaceEnrollment composes this with cancelWorkspaceEnrollmentLocked
// under ONE lock/lease acquisition so a prompt can never enter between the
// cancellation and the replacement begin.
func (s *Service) connectWorkspaceServicesLocked(ctx context.Context, id session.SessionID) (WorkspaceEnrollmentProjection, error) {
	sess, enroller, release, err := s.workspaceEnrollmentTarget(ctx, id, enrollmentConnect)
	if err != nil {
		if sess != nil && errors.Is(err, brokercontract.ErrStateUnavailable) {
			return s.settleTerminalWorkspaceEnrollment(ctx, sess, brokercontract.WorkspaceEnrollmentFailed)
		}
		return WorkspaceEnrollmentProjection{}, err
	}
	defer func() { release() }()

	pending, exists := sess.PendingWorkspaceEnrollment()
	// presentURL is the browser address returned while the enrollment stays
	// pending: the begun one's, when it is observed at once, or one the
	// broker presents again on any observation.
	var presentURL string
	if !exists {
		begun, observeNow, err := s.beginWorkspaceEnrollment(ctx, id, sess, enroller)
		if err != nil || !observeNow {
			return begun, err
		}
		pending, presentURL = pendingEnrollment(begun.Ref), begun.URL
	}

	expectedRef := enrollmentRef(pending)
	result, err := enroller.ObserveWorkspaceEnrollment(ctx, expectedRef)
	if err != nil || !result.Valid() || !sameWorkspaceEnrollmentRef(result.Ref, expectedRef) {
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: observe workspace enrollment", ErrFailedPrecondition)
	}
	if result.Status != brokercontract.WorkspaceEnrollmentConnected {
		projection, err := s.recordObservedWorkspaceEnrollment(ctx, sess, pending, result)
		if err == nil && projection.Status == brokercontract.WorkspaceEnrollmentPending {
			projection.URL = cmp.Or(presentURL, s.presentAgain(ctx, enroller, expectedRef))
		}
		return projection, err
	}

	// The authenticated result is the single snapshot for both executable wrappers
	// and durable authority. Never re-read Attachment.Tools during this rebuild: a
	// remote attachment may advance between observation and engine construction.
	// Read the names from the catalogue's own frozen ToolNames(), never by
	// re-calling Spec() per tool: the catalogue is the one authoritative source.
	exactTools := result.Catalogue.Tools()
	toolNames := result.Catalogue.ToolNames()
	release()
	release = func() {}
	sel := ProviderSelector{ProviderID: sess.ProviderID, ModelID: sess.ModelID, ReasoningEffort: sess.ReasoningEffort}
	_, err = s.buildAndRegisterSessionEngineWithBrokerTools(ctx, sess, sel, profileForSession(sess), sess.Mode, true, exactTools, toolNames, true)
	if err != nil {
		s.withdrawBrokerEngine(sess.ID)
		var collision *WorkspaceEnrollmentCollisionError
		if errors.As(err, &collision) {
			if _, settleErr := s.settleTerminalWorkspaceEnrollment(ctx, sess, brokercontract.WorkspaceEnrollmentFailed); settleErr != nil {
				return WorkspaceEnrollmentProjection{}, settleErr
			}
			return WorkspaceEnrollmentProjection{}, collision
		}
		return WorkspaceEnrollmentProjection{}, err
	}
	if err := sess.CompleteWorkspaceEnrollment(pending, toolNames); err != nil {
		s.withdrawBrokerEngine(sess.ID)
		if _, settleErr := s.settleTerminalWorkspaceEnrollment(ctx, sess, brokercontract.WorkspaceEnrollmentFailed); settleErr != nil {
			return WorkspaceEnrollmentProjection{}, settleErr
		}
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: complete workspace enrollment", ErrFailedPrecondition)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		s.withdrawBrokerEngine(sess.ID)
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: persist workspace enrollment completion", ErrInternal)
	}
	return WorkspaceEnrollmentProjection{Ref: result.Ref, Status: result.Status}, nil
}

// presentAgain is the browser address of the pending enrollment ref, when
// its broker lists gateway routes: the connect link, the same for every
// user, which a client whose begin answer was lost could not otherwise get
// back. Begin presents the pending enrollment again without starting
// another. An OAuth enrollment's address is presented only by its begin.
func (s *Service) presentAgain(ctx context.Context, enroller brokercontract.WorkspaceEnrollmentAttachment, ref brokercontract.WorkspaceEnrollmentRef) string {
	if !s.cfg.IdentityBrokerListings {
		return ""
	}
	presentation, err := enroller.BeginWorkspaceEnrollment(ctx)
	if err != nil || !presentation.Valid() || !presentation.ObserveNow || !sameWorkspaceEnrollmentRef(presentation.Ref, ref) {
		return ""
	}
	return presentation.URL
}

// beginWorkspaceEnrollment begins and records a new enrollment. observeNow
// reports that the broker asks for it to be observed at once, before its URL
// is presented. With the identity broker, the enrollment's gateway listings
// run as the session's main agent in a run started here for it, owned by
// the caller.
func (s *Service) beginWorkspaceEnrollment(ctx context.Context, id session.SessionID, sess *session.Session, enroller brokercontract.WorkspaceEnrollmentAttachment) (projection WorkspaceEnrollmentProjection, observeNow bool, err error) {
	if len(sess.Conversation.Messages) != 0 {
		if err := enroller.ResetWorkspaceEnrollment(ctx); err != nil {
			return WorkspaceEnrollmentProjection{}, false, fmt.Errorf("%w: reset workspace enrollment", ErrFailedPrecondition)
		}
		s.withdrawBrokerEngine(id)
	}
	if owner, ok := identityBrokerOwner(s.newRunOwner(ctx, sess, runPurposeChat)); ok && s.cfg.IdentityBroker != nil {
		ctx = agentcredential.WithRun(ctx, agentcredential.Run{ID: newRunID(), Owner: owner})
	}
	presentation, err := enroller.BeginWorkspaceEnrollment(ctx)
	if err != nil || !presentation.Valid() {
		return WorkspaceEnrollmentProjection{}, false, fmt.Errorf("%w: begin workspace enrollment", ErrFailedPrecondition)
	}
	pending := pendingEnrollment(presentation.Ref)
	if err := sess.BeginWorkspaceEnrollment(pending); err != nil {
		cancelWorkspaceEnrollmentDetached(ctx, enroller, presentation.Ref)
		return WorkspaceEnrollmentProjection{}, false, fmt.Errorf("%w: record workspace enrollment", ErrFailedPrecondition)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		cancelWorkspaceEnrollmentDetached(ctx, enroller, presentation.Ref)
		return WorkspaceEnrollmentProjection{}, false, fmt.Errorf("%w: persist workspace enrollment", ErrInternal)
	}
	return WorkspaceEnrollmentProjection{Ref: presentation.Ref, Status: brokercontract.WorkspaceEnrollmentPending, URL: presentation.URL}, presentation.ObserveNow, nil
}

func (s *Service) recordObservedWorkspaceEnrollment(ctx context.Context, sess *session.Session, pending session.PendingWorkspaceEnrollment, result brokercontract.WorkspaceEnrollmentResult) (WorkspaceEnrollmentProjection, error) {
	if result.Status != brokercontract.WorkspaceEnrollmentPending {
		if err := sess.AbortWorkspaceEnrollment(pending.ID); err != nil {
			return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: clear terminal workspace enrollment", ErrFailedPrecondition)
		}
		if err := s.saveSession(ctx, sess); err != nil {
			return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: persist terminal workspace enrollment", ErrInternal)
		}
	}
	return WorkspaceEnrollmentProjection{Ref: result.Ref, Status: result.Status}, nil
}

// RetryWorkspaceEnrollment cancels one exact bundle before beginning a
// replacement, holding runEntryMu continuously across both so no prompt can
// enter between the cancellation and the replacement begin (a single
// acquire-then-release pair per call, rather than composing the two public
// methods, each of which independently acquires and releases the lock).
func (s *Service) RetryWorkspaceEnrollment(ctx context.Context, id session.SessionID, enrollmentID session.WorkspaceEnrollmentID) (WorkspaceEnrollmentProjection, error) {
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	if err := s.acquireLease(ctx, id); err != nil {
		return WorkspaceEnrollmentProjection{}, err
	}
	if _, err := s.cancelWorkspaceEnrollmentLocked(ctx, id, enrollmentID, enrollmentRetry); err != nil {
		return WorkspaceEnrollmentProjection{}, err
	}
	return s.connectWorkspaceServicesLocked(ctx, id)
}

// CancelWorkspaceEnrollment cancels one exact bundle and clears its prompt gate.
func (s *Service) CancelWorkspaceEnrollment(ctx context.Context, id session.SessionID, enrollmentID session.WorkspaceEnrollmentID) (WorkspaceEnrollmentProjection, error) {
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	if err := s.acquireLease(ctx, id); err != nil {
		return WorkspaceEnrollmentProjection{}, err
	}
	return s.cancelWorkspaceEnrollmentLocked(ctx, id, enrollmentID, enrollmentCancel)
}

// cancelWorkspaceEnrollmentLocked is the shared cancel body for
// RetryWorkspaceEnrollment and CancelWorkspaceEnrollment. The caller must
// already hold runEntryMu for id and have acquired the session lease.
func (s *Service) cancelWorkspaceEnrollmentLocked(ctx context.Context, id session.SessionID, enrollmentID session.WorkspaceEnrollmentID, step enrollmentStep) (WorkspaceEnrollmentProjection, error) {
	sess, enroller, release, err := s.workspaceEnrollmentTarget(ctx, id, step)
	if err != nil {
		if sess != nil && errors.Is(err, brokercontract.ErrStateUnavailable) {
			pending, ok := sess.PendingWorkspaceEnrollment()
			if !ok || pending.ID != enrollmentID {
				return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: stale workspace enrollment", ErrFailedPrecondition)
			}
			return s.settleTerminalWorkspaceEnrollment(ctx, sess, brokercontract.WorkspaceEnrollmentFailed)
		}
		return WorkspaceEnrollmentProjection{}, err
	}
	defer func() { release() }()
	pending, ok := sess.PendingWorkspaceEnrollment()
	if !ok || pending.ID != enrollmentID {
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: stale workspace enrollment", ErrFailedPrecondition)
	}
	expectedRef := enrollmentRef(pending)
	result, err := enroller.CancelWorkspaceEnrollment(ctx, expectedRef)
	if err != nil {
		if errors.Is(err, brokercontract.ErrAuthorizationNotFound) {
			// The broker's transaction is already gone (a prior terminal Observe
			// already tore it down): there is nothing left to cancel, but the
			// aggregate's own pending record must still be cleared, or this
			// session stays wedged behind a cancel that can never succeed on the
			// broker side again.
			return s.settleTerminalWorkspaceEnrollment(ctx, sess, brokercontract.WorkspaceEnrollmentCancelled)
		}
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: cancel workspace enrollment", ErrFailedPrecondition)
	}
	if !result.Valid() || !sameWorkspaceEnrollmentRef(result.Ref, expectedRef) {
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: cancel workspace enrollment", ErrFailedPrecondition)
	}
	if err := sess.AbortWorkspaceEnrollment(enrollmentID); err != nil {
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: clear workspace enrollment", ErrFailedPrecondition)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: persist workspace enrollment cancellation", ErrInternal)
	}
	return WorkspaceEnrollmentProjection{Ref: result.Ref, Status: result.Status}, nil
}

// settleTerminalWorkspaceEnrollment clears the aggregate's pending record for
// any terminal outcome the broker can no longer confirm (its own transaction
// is already gone) or that the caller has already determined — never leaving
// PendingWorkspaceEnrollment set with nothing left able to resolve it.
func (s *Service) settleTerminalWorkspaceEnrollment(ctx context.Context, sess *session.Session, status brokercontract.WorkspaceEnrollmentStatus) (WorkspaceEnrollmentProjection, error) {
	pending, ok := sess.PendingWorkspaceEnrollment()
	if !ok {
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: workspace enrollment is not pending", ErrFailedPrecondition)
	}
	if err := sess.AbortWorkspaceEnrollment(pending.ID); err != nil {
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: clear terminal workspace enrollment", ErrFailedPrecondition)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		return WorkspaceEnrollmentProjection{}, fmt.Errorf("%w: persist terminal workspace enrollment", ErrInternal)
	}
	return WorkspaceEnrollmentProjection{Ref: enrollmentRef(pending), Status: status}, nil
}

// enrollmentStep is the control a workspaceEnrollmentTarget call serves.
type enrollmentStep int

const (
	// enrollmentConnect begins an enrollment when none is pending, and
	// observes the pending one otherwise.
	enrollmentConnect enrollmentStep = iota
	// enrollmentRetry cancels the pending enrollment, then begins another.
	enrollmentRetry
	// enrollmentCancel cancels the pending enrollment.
	enrollmentCancel
)

// begins reports whether step begins an enrollment for sess.
func (step enrollmentStep) begins(sess *session.Session) bool {
	_, pending := sess.PendingWorkspaceEnrollment()
	return step == enrollmentRetry || step == enrollmentConnect && !pending
}

func (s *Service) workspaceEnrollmentTarget(ctx context.Context, id session.SessionID, step enrollmentStep) (*session.Session, brokercontract.WorkspaceEnrollmentAttachment, func(), error) {
	sess, err := s.cfg.Store.Load(ctx, id)
	if err != nil || sess == nil || sess.ID != id || s.authorizeSession(ctx, sess) != nil {
		return nil, nil, nil, ErrNotFound
	}
	if sess.AgentDefinitionName != "" {
		return nil, nil, nil, fmt.Errorf("%w: workspace/bundle enrollment is not supported for an agent-bound session %q", ErrInvalidArgument, id)
	}
	if _, present := sess.WorkspaceEnrollmentBrokerKeys(); !present {
		return sess, nil, nil, fmt.Errorf("%w: workspace enrollment provenance is unavailable; create a fresh session", ErrFailedPrecondition)
	}
	// An enrollment's gateway listings run as the session's main agent,
	// registered in its broker session, so one that begins opens it, before
	// anything is saved (requireEarlierOpen): a retry's cancel saves first.
	// Observing or cancelling needs no broker.
	if s.cfg.IdentityBrokerListings && step.begins(sess) {
		if err := s.openIdentityBrokerSession(ctx, sess); err != nil {
			return nil, nil, nil, err
		}
	}
	if sess.State == session.StateCompleted {
		if err := sess.Reopen(); err != nil {
			return sess, nil, nil, fmt.Errorf("%w: reopen workspace enrollment session", ErrFailedPrecondition)
		}
		if err := s.saveSession(ctx, sess); err != nil {
			return sess, nil, nil, fmt.Errorf("%w: persist workspace enrollment reopen", ErrInternal)
		}
	}
	if s.cfg.MCPBroker == nil || sess.State != session.StateIdle || sess.Conversation == nil {
		return nil, nil, nil, fmt.Errorf("%w: workspace enrollment requires an idle session", ErrFailedPrecondition)
	}
	if _, live := s.LookupRun(id); live {
		return nil, nil, nil, fmt.Errorf("%w: session has an active run", ErrFailedPrecondition)
	}
	brokerUnlock := s.brokerMu.lock(id)
	local, err := s.openBrokerAttachment(ctx, id, sess.ExternalBinding, true)
	if err != nil {
		if !errors.Is(err, ErrBrokerBindingMismatch) {
			brokerUnlock()
			return sess, nil, nil, err
		}
		// This seam is reached only from an explicit refresh:
		// a binding lost to broker-process restart can never match again, so
		// adopt a fresh live attachment rather than strand the session behind it.
		// Ordinary run rehydration never calls rebind — a restored session with a
		// mismatched binding simply builds its engine without broker tools.
		if local, err = s.rebindBrokerAttachment(ctx, sess); err != nil {
			brokerUnlock()
			return sess, nil, nil, err
		}
	}
	return sess, local.attachment, brokerUnlock, nil
}

// withdrawBrokerEngine removes only the broker-bearing session engine. It is
// deliberately narrower than closeSessionLocal: the logical broker attachment,
// session placement, and unrelated session state remain available for retry.
func (s *Service) withdrawBrokerEngine(id session.SessionID) {
	s.mu.Lock()
	engine, ok := s.sessionEngines[id]
	delete(s.sessionEngines, id)
	s.mu.Unlock()
	if ok && engine.close != nil {
		if err := engine.close(); err != nil {
			s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "broker session engine withdrawal failed")
		}
	}
}
func cancelWorkspaceEnrollmentDetached(ctx context.Context, enroller brokercontract.WorkspaceEnrollmentAttachment, ref brokercontract.WorkspaceEnrollmentRef) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), engineCloseTimeout)
	defer cancel()
	_, _ = enroller.CancelWorkspaceEnrollment(cleanupCtx, ref)
}

func sameWorkspaceEnrollmentRef(left, right brokercontract.WorkspaceEnrollmentRef) bool {
	return left.ID == right.ID &&
		left.RequiredServices == right.RequiredServices &&
		left.ExpiresAt.Equal(right.ExpiresAt)
}

func pendingEnrollment(ref brokercontract.WorkspaceEnrollmentRef) session.PendingWorkspaceEnrollment {
	return session.PendingWorkspaceEnrollment{ID: ref.ID, RequiredServices: ref.RequiredServices, ExpiresAt: ref.ExpiresAt}
}

func enrollmentRef(pending session.PendingWorkspaceEnrollment) brokercontract.WorkspaceEnrollmentRef {
	return brokercontract.WorkspaceEnrollmentRef{ID: pending.ID, RequiredServices: pending.RequiredServices, ExpiresAt: pending.ExpiresAt}
}
