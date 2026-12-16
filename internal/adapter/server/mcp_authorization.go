package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// MCPAuthorizationControl is safe caller correlation. It carries no success
// assertion, browser code, credential, binding, or tool arguments.
type MCPAuthorizationControl struct {
	SessionID       session.SessionID
	AuthorizationID string

	// releaseByCaller leaves the Config.LeaseReleaseWhenIdle release of a control that
	// resolved with no continuation to the caller, which appends the control's
	// status event first: an append is refused once the lease is released. The
	// caller then calls releaseResolvedAuthorization. A control that returns an
	// error releases here, as before: only then is it known to have passed the
	// owner check and taken the lease.
	releaseByCaller bool
}

// MCPAuthorizationResult is the concrete domain outcome observed by a control.
// Run is non-nil only when that control won and registered a continuation.
type MCPAuthorizationResult struct {
	Status session.AuthorizationStatus
	Event  session.Event
	Run    *agent.Run
}

const (
	maxAuthorizationExpiryRetries = 3
	authorizationExpiryRetryDelay = time.Second
	authorizationSchemaMismatch   = "authorization continuation arguments no longer conform to the authenticated tool schema"
)

// The MCP authorization controls refuse at four distinct gates that all map to
// codes.NotFound. They name the actual reason instead of reusing ErrNotFound's
// bare "session not found", which pointed every prior debugger at session
// lookup when the real cause was an expired or already-resolved authorization.
// The session gate deliberately covers absent and foreign sessions with ONE
// message, so ownership stays undisclosed.
var (
	errAuthorizationSessionUnavailable = fmt.Errorf("%w: session is unavailable to this caller", ErrNotFound)
	errAuthorizationNoPending          = fmt.Errorf("%w: no pending MCP authorization matches this request", ErrNotFound)
	errAuthorizationExpired            = fmt.Errorf("%w: the pending MCP authorization has expired", ErrNotFound)
	errAuthorizationNotPending         = fmt.Errorf("%w: the MCP authorization is no longer pending", ErrNotFound)
	errAuthorizationUnclaimable        = fmt.Errorf("%w: the pending MCP authorization could not be claimed", ErrNotFound)
	errMCPAuthorizationPending         = errors.New("server: MCP authorization is pending; complete the browser authorization or cancel it before sending another message")
)

// brokerStateLost reports a genuinely unavailable broker transaction, which a
// live control resolves as AuthorizationInterrupted. A binding mismatch is
// excluded: the broker is present but is a different incarnation, which is a
// hard precondition failure the caller must see, not a soft interruption.
func brokerStateLost(err error) bool {
	return errors.Is(err, brokercontract.ErrStateUnavailable) && !errors.Is(err, ErrBrokerBindingMismatch)
}

type authorizationExpiry struct {
	timer   AuthorizationTimer
	retries int
}

// MCPAuthorizationPresentation returns a live browser URL only after owner
// authorization and an authoritative lock/lease protected reload.
func (s *Service) MCPAuthorizationPresentation(ctx context.Context, id session.SessionID, control MCPAuthorizationControl) (string, error) {
	if _, err := s.GetSession(ctx, id); err != nil { // before caller-selected lock
		return "", errAuthorizationSessionUnavailable
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	// Presenting settles nothing: give back a lease that only this call took.
	defer s.releaseLeaseIfSettledLocked(id)
	if err := s.acquireLease(ctx, id); err != nil {
		return "", err
	}
	sess, pending, err := s.loadMatchingAuthorization(ctx, id, control)
	if err != nil {
		return "", err
	}
	if !pending.Authorization.ExpiresAt.After(s.cfg.Now()) {
		return "", errAuthorizationExpired
	}
	attachment, release, err := s.authorizationAttachment(ctx, sess)
	if err != nil {
		return "", err
	}
	defer release()
	url, err := brokercontract.PresentPendingAuthorization(ctx, attachment, pending.Authorization)
	if errors.Is(err, brokercontract.ErrAuthorizationNotPending) {
		return "", errAuthorizationNotPending
	}
	if err != nil {
		return "", err
	}
	return url, nil
}

// RecheckMCPAuthorization observes the exact broker transaction. Pending is
// inert; granted and terminal outcomes have exactly one continuation winner.
func (s *Service) RecheckMCPAuthorization(ctx context.Context, id session.SessionID, control MCPAuthorizationControl) (result MCPAuthorizationResult, err error) {
	recheckStart := time.Now()
	if _, err := s.GetSession(ctx, id); err != nil { // owner check before lock
		return MCPAuthorizationResult{}, errAuthorizationSessionUnavailable
	}
	lockWaitStart := time.Now()
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	defer func() {
		if control.releaseByCaller && err == nil && result.Run == nil {
			return // the caller appends the status first, then releases
		}
		s.releaseResolvedAuthorizationLocked(id, nil, &result, &err)
	}()
	s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization recheck: lock acquired",
		"session", string(id), "authorization", control.AuthorizationID, "lock_wait", time.Since(lockWaitStart).String())
	if err := s.acquireLease(ctx, id); err != nil {
		return MCPAuthorizationResult{}, err
	}
	sess, pending, err := s.loadMatchingAuthorization(ctx, id, control)
	if err != nil {
		s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization recheck: no matching pending authorization",
			"session", string(id), "authorization", control.AuthorizationID, "err", err.Error())
		return MCPAuthorizationResult{}, err
	}
	s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization recheck: pending authorization loaded",
		"session", string(id), "authorization", pending.Authorization.ID, "call", string(pending.Call.ID),
		"expires_at", pending.Authorization.ExpiresAt.String())
	attachment, release, err := s.authorizationAttachment(ctx, sess)
	if err != nil {
		s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization recheck: attachment unavailable",
			"session", string(id), "authorization", pending.Authorization.ID, "err", err.Error(), "broker_state_lost", brokerStateLost(err))
		if brokerStateLost(err) {
			// Settling saves and appends: open the identity broker session
			// first, so a refused token leaves the authorization pending.
			if oerr := s.openIdentityBrokerSession(ctx, sess); oerr != nil {
				return MCPAuthorizationResult{}, oerr
			}
			return s.resolveAuthorizationWithoutContinuationLocked(ctx, sess, pending)
		}
		return MCPAuthorizationResult{}, err
	}
	statusCallStart := time.Now()
	status, statusErr := attachment.AuthorizationStatus(ctx, pending.Authorization)
	s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization recheck: broker status observed",
		"session", string(id), "authorization", pending.Authorization.ID, "status", string(status),
		"broker_call_elapsed", time.Since(statusCallStart).String(), "err", errString(statusErr))
	if statusErr != nil {
		release()
		if brokerStateLost(statusErr) {
			if oerr := s.openIdentityBrokerSession(ctx, sess); oerr != nil {
				return MCPAuthorizationResult{}, oerr
			}
			return s.resolveAuthorizationWithoutContinuationLocked(ctx, sess, pending)
		}
		return MCPAuthorizationResult{}, statusErr
	}
	expired := status == session.AuthorizationPending && !pending.Authorization.ExpiresAt.After(s.cfg.Now())
	if status != session.AuthorizationPending || expired {
		// Every outcome from here settles the authorization and may start its
		// continuation. Open the identity broker session first, converting the
		// request's access token, so a refused token leaves the authorization
		// pending and the session as it was. A pending poll opens nothing.
		if err := s.openIdentityBrokerSession(ctx, sess); err != nil {
			release()
			return MCPAuthorizationResult{}, err
		}
	}
	if expired {
		s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization recheck: pending authorization expired locally, cancelling",
			"session", string(id), "authorization", pending.Authorization.ID)
		// Not ExpireAuthorization: the identity broker session must open between
		// the status read above and this settlement.
		status, statusErr = brokercontract.SettleAuthorization(ctx, attachment, pending.Authorization, session.AuthorizationExpired)
	}
	release()
	if statusErr != nil {
		return MCPAuthorizationResult{}, authorizationOutcomeError(statusErr)
	}
	result, err = s.applyAuthorizationStatusLocked(ctx, sess, pending, status)
	s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization recheck: complete",
		"session", string(id), "authorization", pending.Authorization.ID, "final_status", string(status),
		"total_elapsed", time.Since(recheckStart).String(), "err", errString(err))
	return result, err
}

// errString renders err as a string for structured debug logging, "" for nil.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// CancelMCPAuthorization precisely cancels and resolves one pending control.
func (s *Service) CancelMCPAuthorization(ctx context.Context, id session.SessionID, control MCPAuthorizationControl) (result MCPAuthorizationResult, err error) {
	if _, err := s.GetSession(ctx, id); err != nil { // owner check before lock
		return MCPAuthorizationResult{}, errAuthorizationSessionUnavailable
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	defer func() {
		if control.releaseByCaller && err == nil && result.Run == nil {
			return // the caller appends the status first, then releases
		}
		s.releaseResolvedAuthorizationLocked(id, nil, &result, &err)
	}()
	if err := s.acquireLease(ctx, id); err != nil {
		return MCPAuthorizationResult{}, err
	}
	sess, pending, err := s.loadMatchingAuthorization(ctx, id, control)
	if err != nil {
		return MCPAuthorizationResult{}, err
	}
	attachment, release, attachErr := s.authorizationAttachment(ctx, sess)
	if attachErr != nil {
		if brokerStateLost(attachErr) {
			// Settling saves and appends: open the identity broker session
			// first, so a refused token leaves the authorization pending.
			if oerr := s.openIdentityBrokerSession(ctx, sess); oerr != nil {
				return MCPAuthorizationResult{}, oerr
			}
			return s.resolveAuthorizationWithoutContinuationLocked(ctx, sess, pending)
		}
		return MCPAuthorizationResult{}, attachErr
	}
	// Open the identity broker session, converting the request's access token,
	// before the cancel reaches the MCP broker: a refused token must leave the
	// authorization pending and the session as it was.
	if err := s.openIdentityBrokerSession(ctx, sess); err != nil {
		release()
		return MCPAuthorizationResult{}, err
	}
	status, cancelErr := brokercontract.SettleAuthorization(ctx, attachment, pending.Authorization, session.AuthorizationCancelled)
	release()
	if cancelErr != nil {
		// Only a failed cancellation on lost state resolves as interrupted; a
		// failed status read after an already-resolved cancellation surfaces.
		var cancelFailed *brokercontract.CancelFailedError
		if errors.As(cancelErr, &cancelFailed) && brokerStateLost(cancelErr) {
			return s.resolveAuthorizationWithoutContinuationLocked(ctx, sess, pending)
		}
		return MCPAuthorizationResult{}, authorizationOutcomeError(cancelErr)
	}
	return s.applyAuthorizationStatusLocked(ctx, sess, pending, status)
}

// releaseResolvedAuthorizationLocked is the Config.LeaseReleaseWhenIdle policy for the
// end of an authorization control or expiry, which took the lease through
// acquireLease before it knew what the control would find. A continuation run
// that it started releases the lease when it settles. An authorization that
// resolved without a run (cancelled, denied or expired with no continuation) has
// no run left to do so: forget its expiry timer, then release. Every other end
// (a stale or replayed decision, a broker or status error, a poll that finds the
// authorization still pending) leaves the session as it was and releases only
// what this replica has no use for: releaseLeaseIfSettledLocked keeps the lease
// while a run is live or an expiry timer is armed here, so a run parked on this
// replica stays safe, and gives it up otherwise. The caller holds runEntryMu for
// id; entry is the expiry entry the caller is running for, or nil.
func (s *Service) releaseResolvedAuthorizationLocked(id session.SessionID, entry *authorizationExpiry, result *MCPAuthorizationResult, err *error) {
	if !s.cfg.LeaseReleaseWhenIdle || result.Run != nil {
		return
	}
	if *err == nil && result.Status != session.AuthorizationPending {
		s.forgetAuthorizationExpiryAndRelease(id, entry)
		return
	}
	s.releaseLeaseIfSettledLocked(id)
}

// releaseResolvedAuthorization is releaseResolvedAuthorizationLocked for a caller
// that asked a control to leave the release to it (releaseByCaller) and holds no
// lock. It is called only for a control that returned a result.
func (s *Service) releaseResolvedAuthorization(id session.SessionID, result *MCPAuthorizationResult, err *error) {
	if !s.cfg.LeaseReleaseWhenIdle {
		return
	}
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	s.releaseResolvedAuthorizationLocked(id, nil, result, err)
}

// forgetAuthorizationExpiryAndRelease forgets the expiry of a session whose
// authorization is settled and releases the session lease. The entry the caller
// is running for has fired already, so it needs no stop; without one, the
// session's armed timer is stopped.
func (s *Service) forgetAuthorizationExpiryAndRelease(id session.SessionID, entry *authorizationExpiry) {
	if entry != nil {
		s.clearAuthorizationExpiry(id, entry)
	} else {
		s.stopAuthorizationExpiry(id)
	}
	s.releaseLeaseIfSettledLocked(id)
}

// authorizationOutcomeError reports a broker's invalid cancellation outcome as
// a precondition failure.
func authorizationOutcomeError(err error) error {
	var invalid *brokercontract.InvalidAuthorizationOutcomeError
	if errors.As(err, &invalid) {
		return fmt.Errorf("%w: %s", ErrFailedPrecondition, invalid.Reason)
	}
	return err
}

func mcpAuthorizationResult(pending session.PendingAuthorization, status session.AuthorizationStatus, run *agent.Run) MCPAuthorizationResult {
	typ := session.EvAuthorizationResolved
	if status == session.AuthorizationPending {
		typ = session.EvAuthorizationRequired
	}
	return MCPAuthorizationResult{Status: status, Event: session.Event{Type: typ, Authorization: &session.AuthorizationPayload{
		AuthorizationID: pending.Authorization.ID,
		DisplayName:     pending.Authorization.DisplayName,
		Call:            pending.Call.ID,
		ExpiresAt:       pending.Authorization.ExpiresAt,
		Status:          status,
	}}, Run: run}
}

func (s *Service) applyAuthorizationStatusLocked(ctx context.Context, sess *session.Session, pending session.PendingAuthorization, status session.AuthorizationStatus) (MCPAuthorizationResult, error) {
	if err := ctx.Err(); err != nil {
		return MCPAuthorizationResult{}, err
	}
	switch status {
	case session.AuthorizationPending:
		return mcpAuthorizationResult(pending, status, nil), nil
	case session.AuthorizationGranted:
		return s.continueGrantedAuthorizationLocked(ctx, sess)
	case session.AuthorizationDenied, session.AuthorizationCancelled, session.AuthorizationExpired,
		session.AuthorizationInterrupted, session.AuthorizationFailed, session.AuthorizationClosed:
		return s.resolveAuthorizationLocked(ctx, sess, pending, status)
	default:
		return MCPAuthorizationResult{}, fmt.Errorf("%w: unknown authorization status", ErrFailedPrecondition)
	}
}

func (s *Service) loadMatchingAuthorization(ctx context.Context, id session.SessionID, control MCPAuthorizationControl) (*session.Session, session.PendingAuthorization, error) {
	sess, err := s.GetSession(ctx, id)
	if err != nil {
		return nil, session.PendingAuthorization{}, errAuthorizationSessionUnavailable
	}
	pending, ok := sess.PendingAuthorization()
	if !ok || control.SessionID != id || pending.Authorization.ID != control.AuthorizationID {
		s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization: control does not match session's pending authorization",
			"session", string(id), "control_session", string(control.SessionID), "control_authorization", control.AuthorizationID,
			"session_state", string(sess.State), "has_pending", ok, "pending_authorization", pending.Authorization.ID)
		return nil, session.PendingAuthorization{}, errAuthorizationNoPending
	}
	return sess, pending, nil
}

func matchingAuthorization(sess *session.Session, control MCPAuthorizationControl) (session.PendingAuthorization, bool) {
	pending, ok := sess.PendingAuthorization()
	return pending, ok && control.SessionID == sess.ID && pending.Authorization.ID == control.AuthorizationID
}

func (s *Service) recheckExpiredAuthorizationLocked(ctx context.Context, sess *session.Session, pending session.PendingAuthorization) (MCPAuthorizationResult, error) {
	attachment, release, err := s.authorizationAttachment(ctx, sess)
	if err != nil {
		if brokerStateLost(err) {
			return s.resolveAuthorizationWithoutContinuationLocked(ctx, sess, pending)
		}
		return MCPAuthorizationResult{}, err
	}
	status, err := brokercontract.ExpireAuthorization(ctx, attachment, pending.Authorization)
	release()
	if err != nil {
		if brokerStateLost(err) {
			return s.resolveAuthorizationWithoutContinuationLocked(ctx, sess, pending)
		}
		return MCPAuthorizationResult{}, authorizationOutcomeError(err)
	}
	return s.applyAuthorizationStatusLocked(ctx, sess, pending, status)
}

// authorizationAttachment returns a committed exact-binding attachment while
// holding brokerMu until release. Callers must release before engine rebuilding.
func (s *Service) authorizationAttachment(ctx context.Context, sess *session.Session) (brokercontract.Attachment, func(), error) {
	unlock := s.brokerMu.lock(sess.ID)
	local, err := s.openBrokerAttachment(ctx, sess.ID, sess.ExternalBinding, true)
	if err != nil {
		unlock()
		return nil, func() {}, err
	}
	committed := false
	if err := s.commitBrokerAttachment(ctx, sess.ID, local); err != nil {
		s.finalizeBrokerAttachment(local, &committed)
		unlock()
		return nil, func() {}, err
	}
	committed = true
	return local.attachment, unlock, nil
}

// refusedModeAuthorizationResult is the parked call's result when a granted
// authorization settles without running it because the session's stored mode is
// one this server does not admit.
const refusedModeAuthorizationResult = "authorization granted, but the call was not run: the session's permission mode is not admitted by this server; switch the session to an admitted mode and retry"

// settleRefusedModeGrantLocked handles a grant for a session whose stored mode
// this server refuses. The grant must not run the parked call, or resume its
// turn, in that mode. Refusing while leaving the authorization pending would
// strand the session (SetMode is illegal while authorizing, and a cancel of a
// granted authorization can reconcile back to granted), so it settles the parked
// call unrun and returns the refusal: the session is idle afterwards and its
// owner can switch it to an admitted mode.
func (s *Service) settleRefusedModeGrantLocked(ctx context.Context, sess *session.Session, pending session.PendingAuthorization) error {
	if _, err := s.resolveAuthorizationWithFailureLocked(ctx, sess, pending, session.AuthorizationInterrupted, refusedModeAuthorizationResult, false); err != nil {
		return err
	}
	return s.admitStoredMode(sess)
}

func (s *Service) continueGrantedAuthorizationLocked(ctx context.Context, sess *session.Session) (MCPAuthorizationResult, error) {
	s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization: granted, starting continuation", "session", string(sess.ID), "state", string(sess.State))
	resolution, err := session.NewAuthorizationResolution(session.AuthorizationGranted)
	if err != nil {
		return MCPAuthorizationResult{}, fmt.Errorf("%w: construct granted authorization resolution", ErrInternal)
	}
	// Reconcile BEFORE ClaimAuthorization consumes pending — same ordering as
	// every terminal path; see ensureAuthorizationRequiredLogged's doc.
	pending, ok := sess.PendingAuthorization()
	if !ok {
		return MCPAuthorizationResult{}, errAuthorizationNoPending
	}
	if s.admitStoredMode(sess) != nil {
		return MCPAuthorizationResult{}, s.settleRefusedModeGrantLocked(ctx, sess, pending)
	}
	if err := s.ensureAuthorizationRequiredLogged(ctx, sess.ID, pending); err != nil {
		return MCPAuthorizationResult{}, err
	}
	claimed, err := sess.ClaimAuthorization()
	if err != nil {
		s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization: claim failed", "session", string(sess.ID), "state", string(sess.State), "err", err.Error())
		return MCPAuthorizationResult{}, errAuthorizationUnclaimable
	}
	if err := s.saveSession(ctx, sess); err != nil {
		_ = sess.RestoreAuthorizationClaim(claimed)
		return MCPAuthorizationResult{}, fmt.Errorf("%w: persist authorization claim", ErrInternal)
	}
	s.stopAuthorizationExpiry(sess.ID)
	// A lazy bundle grant changes the attachment's model-visible metadata, but the
	// parked session engine still owns its pre-authorization catalog. Publish the
	// declared-only authenticated snapshot and rebuild from that exact snapshot
	// before resuming the parked call.
	attachment, release, err := s.authorizationAttachment(ctx, sess)
	if err != nil {
		if restoreErr := s.restoreAuthorizationClaimOrSettle(ctx, sess.ID, sess, claimed); restoreErr != nil {
			return MCPAuthorizationResult{}, fmt.Errorf("%w: continuation attachment: %v; restore claim: %v", ErrInternal, err, restoreErr)
		}
		return MCPAuthorizationResult{}, fmt.Errorf("%w: continuation attachment", ErrInternal)
	}
	granted, refreshErr := attachment.PrepareGrantedAuthorization(ctx, claimed)
	release()
	if refreshErr != nil {
		if restoreErr := s.restoreAuthorizationClaimOrSettle(ctx, sess.ID, sess, claimed); restoreErr != nil {
			return MCPAuthorizationResult{}, fmt.Errorf("%w: refresh granted authorization catalogue: %v; restore claim: %v", ErrInternal, refreshErr, restoreErr)
		}
		return MCPAuthorizationResult{}, fmt.Errorf("%w: refresh granted authorization catalogue", ErrInternal)
	}
	if err := s.rebuildGrantedAuthorizationEngine(ctx, sess, claimed, granted.Tools); err != nil {
		return MCPAuthorizationResult{}, err
	}
	if err := granted.ArgumentsErr; err != nil {
		if restoreErr := s.restoreAuthorizationClaimOrSettle(ctx, sess.ID, sess, claimed); restoreErr != nil {
			return MCPAuthorizationResult{}, fmt.Errorf("%w: reject authorization continuation arguments: %v; restore claim: %v", ErrInternal, err, restoreErr)
		}
		// The authorization itself succeeded, but the authenticated replacement
		// refuses the parked arguments. Resolve through the existing terminal path
		// so the original call and every deferred sibling stay paired.
		return s.resolveAuthorizationWithFailureLocked(ctx, sess, claimed, session.AuthorizationGranted, authorizationSchemaMismatch, true)
	}
	engine, env, governanceRoot, err := s.lateEngineAndEnvironmentFor(ctx, sess)
	if err != nil {
		if restoreErr := s.restoreAuthorizationClaimOrSettle(ctx, sess.ID, sess, claimed); restoreErr != nil {
			return MCPAuthorizationResult{}, fmt.Errorf("%w: continuation engine: %v; restore claim: %v", ErrInternal, err, restoreErr)
		}
		return MCPAuthorizationResult{}, fmt.Errorf("%w: continuation engine", ErrInternal)
	}
	continuationCtx := s.rootedRunContext(ctx, sess, governanceRoot)
	prepared, err := engine.PrepareAuthorizationContinuation(continuationCtx, sess, env, claimed, resolution)
	if err != nil {
		if restoreErr := s.restoreAuthorizationClaimOrSettle(ctx, sess.ID, sess, claimed); restoreErr != nil {
			return MCPAuthorizationResult{}, fmt.Errorf("%w: prepare granted authorization continuation: %v; restore claim: %v", ErrInternal, err, restoreErr)
		}
		return MCPAuthorizationResult{}, fmt.Errorf("%w: prepare granted authorization continuation", ErrInternal)
	}
	if err := s.registerAndStartGrantedAuthorization(ctx, sess, claimed, prepared); err != nil {
		return MCPAuthorizationResult{}, err
	}
	return mcpAuthorizationResult(claimed, session.AuthorizationGranted, prepared.Run()), nil
}

// rebuildGrantedAuthorizationEngine rebuilds the parked session from the exact
// authenticated snapshot and compensates a failed handoff by restoring its claim.
func (s *Service) rebuildGrantedAuthorizationEngine(ctx context.Context, sess *session.Session, claimed session.PendingAuthorization, exactTools []tool.Tool) error {
	if sess.AgentDefinitionName != "" {
		// ADR 0353 (AC3.6): an agent-bound session gets only its definition's
		// gateway tools from Config.MCPBroker (#2938), and a gateway call never
		// parks for the broker's OAuth (the identity broker authorizes it when
		// it runs), so only a non-gateway route reaches a lazy broker-OAuth
		// grant continuation. That is never legitimate for this session — this
		// is defense-in-depth against exactly that regression, failing closed
		// rather than widening the session's catalog with a freshly
		// authenticated broker tool the def's own Ceiling may not include.
		if restoreErr := s.restoreAuthorizationClaimOrSettle(ctx, sess.ID, sess, claimed); restoreErr != nil {
			return fmt.Errorf("%w: restore unregistered authorization claim: %v", ErrInternal, restoreErr)
		}
		return fmt.Errorf("%w: broker-OAuth grant continuation is not supported for an agent-bound session %q", ErrInvalidArgument, sess.ID)
	}
	sel := ProviderSelector{ProviderID: sess.ProviderID, ModelID: sess.ModelID, ReasoningEffort: sess.ReasoningEffort}
	if _, err := s.buildAndRegisterSessionEngineWithBrokerTools(ctx, sess, sel, profileForSession(sess), sess.Mode, true, exactTools, nil, true); err != nil {
		if errors.Is(err, ErrInvalidArgument) {
			// Some OTHER run raced onto this session's slot between the parked run's
			// admission and this rebuild — the same race registerAndStartGrantedAuthorization
			// handles below via registerPrepared. Compensate identically.
			if restoreErr := s.restoreAuthorizationClaimOrSettle(ctx, sess.ID, sess, claimed); restoreErr != nil {
				return fmt.Errorf("%w: restore unregistered authorization claim: %v", ErrInternal, restoreErr)
			}
			return ErrNoActiveRun
		}
		if restoreErr := s.restoreAuthorizationClaimOrSettle(ctx, sess.ID, sess, claimed); restoreErr != nil {
			return fmt.Errorf("%w: rebuild session engine with authenticated tools: %v; restore claim: %v", ErrInternal, err, restoreErr)
		}
		return fmt.Errorf("%w: rebuild session engine with authenticated tools", ErrInternal)
	}
	return nil
}

// registerAndStartGrantedAuthorization keeps a prepared continuation inert until
// it is registered. Stopping the cancellation callback is the irreversible
// handoff: cancellation that reaches that point first aborts and restores the
// claim; cancellation after it loses to the registered continuation.
func (s *Service) registerAndStartGrantedAuthorization(ctx context.Context, sess *session.Session, claimed session.PendingAuthorization, prepared *agent.PreparedRun) error {
	var handoff sync.Mutex
	abortOnCancel := context.AfterFunc(ctx, func() {
		handoff.Lock()
		prepared.Abort()
		handoff.Unlock()
	})
	waitForCancellation := func() {
		abortOnCancel()
		handoff.Unlock()
		handoff.Lock()
		handoff.Unlock() //nolint:staticcheck // deliberate empty critical section: wait for the AfterFunc callback's own lock/unlock to complete
		prepared.Abort()
	}

	handoff.Lock()
	if err := ctx.Err(); err != nil {
		waitForCancellation()
		if restoreErr := s.restoreAuthorizationClaimOrSettle(context.WithoutCancel(ctx), sess.ID, sess, claimed); restoreErr != nil {
			return fmt.Errorf("%w: restore cancelled authorization claim: %v", ErrInternal, restoreErr)
		}
		return err
	}
	if !s.registerPrepared(sess.ID, prepared.Run(), sess) {
		waitForCancellation()
		s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization: granted continuation registration lost (an active run already owns the session)",
			"session", string(sess.ID))
		if err := s.restoreAuthorizationClaimOrSettle(context.WithoutCancel(ctx), sess.ID, sess, claimed); err != nil {
			return fmt.Errorf("%w: restore unregistered authorization claim: %v", ErrInternal, err)
		}
		return ErrNoActiveRun
	}
	if hook := s.beforeAuthorizationContinuationStart; hook != nil {
		hook()
	}
	if !abortOnCancel() {
		// The cancellation callback is either running or has run. Release the
		// handoff lock and reacquire it to wait for its inert abort before cleanup.
		handoff.Unlock()
		handoff.Lock()
		handoff.Unlock() //nolint:staticcheck // deliberate empty critical section: wait for the AfterFunc callback's own lock/unlock to complete
		s.deregister(sess.ID, prepared.Run())
		s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization: granted continuation aborted by caller cancellation before start",
			"session", string(sess.ID))
		if restoreErr := s.restoreAuthorizationClaimOrSettle(context.WithoutCancel(ctx), sess.ID, sess, claimed); restoreErr != nil {
			return fmt.Errorf("%w: restore cancelled authorization claim: %v", ErrInternal, restoreErr)
		}
		return ctx.Err()
	}
	_, transition := prepared.Start()
	handoff.Unlock()
	if transition != agent.PreparedRunStarted {
		s.deregister(sess.ID, prepared.Run())
		s.repairAuthorizationRegistration(ctx, sess)
		s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization: granted continuation failed to start",
			"session", string(sess.ID), "transition", string(transition))
		return fmt.Errorf("%w: start authorization continuation: %s", ErrInternal, transition)
	}
	s.stopAuthorizationExpiry(sess.ID)
	s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization: granted continuation started", "session", string(sess.ID))
	return nil
}

func (s *Service) resolveAuthorizationLocked(ctx context.Context, sess *session.Session, pending session.PendingAuthorization, status session.AuthorizationStatus) (MCPAuthorizationResult, error) {
	return s.resolveAuthorizationWithFailureLocked(ctx, sess, pending, status, "", true)
}

func (s *Service) resolveAuthorizationWithoutContinuationLocked(ctx context.Context, sess *session.Session, pending session.PendingAuthorization) (MCPAuthorizationResult, error) {
	return s.resolveAuthorizationWithFailureLocked(ctx, sess, pending, session.AuthorizationInterrupted, "", false)
}

// resolveAuthorizationWithFailureLocked retains the authorization status while
// allowing a closed local continuation failure to replace only the primary result.
func (s *Service) resolveAuthorizationWithFailureLocked(ctx context.Context, sess *session.Session, pending session.PendingAuthorization, status session.AuthorizationStatus, primaryFailure string, allowContinuation bool) (MCPAuthorizationResult, error) {
	s.cfg.Diagnostics.Log(ctx, port.LevelDebug, "MCP authorization: resolving to terminal status",
		"session", string(sess.ID), "authorization", pending.Authorization.ID, "status", string(status), "state", string(sess.State))
	if allowContinuation && s.admitStoredMode(sess) != nil {
		// The continuation would resume the parked turn in a mode this server
		// refuses. Settle without it, like every other restored execution
		// refuses a stored mode; the session ends idle so its owner can SetMode.
		allowContinuation = false
	}
	reason := string(status)
	if status == session.AuthorizationClosed {
		reason = string(session.AuthorizationInterrupted)
		status = session.AuthorizationInterrupted
	}
	resolution, err := session.NewAuthorizationResolution(status)
	if err != nil {
		return MCPAuthorizationResult{}, fmt.Errorf("%w: invalid terminal authorization status %q", ErrInternal, status)
	}
	// Reconcile BEFORE consuming pending: AbortAuthorization clears the
	// session's only durable PendingAuthorization, and the very next save
	// durably persists that cleared state. A failure here, before any of that,
	// leaves pending fully intact for a retry — see ensureAuthorizationRequiredLogged.
	if err := s.ensureAuthorizationRequiredLogged(ctx, sess.ID, pending); err != nil {
		return MCPAuthorizationResult{}, err
	}
	results, err := sess.AbortAuthorization(reason)
	if err != nil {
		return MCPAuthorizationResult{}, ErrNotFound
	}
	if primaryFailure != "" {
		results[0] = session.NewToolError(pending.Call.ID, primaryFailure)
	}
	if err := sess.RecordToolResults(results); err != nil {
		return MCPAuthorizationResult{}, fmt.Errorf("%w: record authorization resolution", ErrInternal)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		return MCPAuthorizationResult{}, fmt.Errorf("%w: persist authorization resolution", ErrInternal)
	}
	// From here, sess is durably StateRunning with no owning run yet — correct
	// ONLY because a real Engine.Run is either about to start (the continuation
	// branch below) or the fallback branch is about to settle it itself. EVERY
	// return between here and one of those two outcomes — including an append
	// failure, a prepare failure, or a registration failure — would otherwise
	// strand sess StateRunning forever. owned flips true only at the genuine
	// continuation handoff; the fallback branch never sets it, so this defer
	// settles it there unconditionally too (success or failure), replacing the
	// fallback's own narrower "only after a successful append" repair.
	owned := false
	defer func() {
		if !owned {
			if err := sess.Abandon(); err == nil {
				_ = s.saveSession(context.WithoutCancel(ctx), sess)
			}
		}
	}()
	s.stopAuthorizationExpiry(sess.ID)
	if !allowContinuation {
		if err := s.appendAuthorizationResolution(ctx, sess.ID, pending, results, status); err != nil {
			return MCPAuthorizationResult{}, fmt.Errorf("%w: persist terminal authorization lifecycle", ErrInternal)
		}
		return mcpAuthorizationResult(pending, status, nil), nil
	}
	engine, env, governanceRoot, err := s.lateEngineAndEnvironmentFor(ctx, sess)
	if err != nil {
		// Engine/environment reconstruction is not required to make a terminal
		// authorization lifecycle reconstructable. The snapshot is already settled;
		// append its exact results and resolution in order without replaying the
		// protected mutation. A future remote attachment can avoid this fallback.
		if appendErr := s.appendAuthorizationResolution(ctx, sess.ID, pending, results, status); appendErr != nil {
			s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "persist terminal authorization lifecycle failed",
				"session", string(sess.ID), "status", string(status), "continuation_err", err.Error(), "err", appendErr.Error())
			return MCPAuthorizationResult{}, fmt.Errorf("%w: continuation unavailable (%v); persist terminal authorization lifecycle: %v", ErrInternal, err, appendErr)
		}
		return mcpAuthorizationResult(pending, status, nil), nil
	}
	continuationCtx := s.rootedRunContext(ctx, sess, governanceRoot)
	prepared, err := engine.PrepareAfterAuthorization(continuationCtx, sess, env, pending.Authorization, pending.Call.ID, results, resolution)
	if err != nil {
		return MCPAuthorizationResult{}, fmt.Errorf("%w: prepare terminal authorization continuation", ErrInternal)
	}
	if err := s.registerAndStartAuthorizationResolution(ctx, sess, prepared, pending, results, status); err != nil {
		return MCPAuthorizationResult{}, err
	}
	owned = true
	return mcpAuthorizationResult(pending, status, prepared.Run()), nil
}

// registerAndStartAuthorizationResolution registers and starts the prepared
// continuation run. The caller's snapshot save has already settled the
// terminal authorization; every pre-start failure path here therefore also
// appends the same terminal EvToolResult/EvAuthorizationResolved events
// appendAuthorizationResolution would append on the no-continuation fallback,
// so a later event-sourced fold never sees the authorization as still
// pending. Its own append failure is reported but does not change the
// caller's returned error class — the settlement itself already succeeded.
func (s *Service) registerAndStartAuthorizationResolution(ctx context.Context, sess *session.Session, prepared *agent.PreparedRun, pending session.PendingAuthorization, results []session.ToolResult, status session.AuthorizationStatus) error {
	appendTerminal := func(cause error) error {
		if appendErr := s.appendAuthorizationResolution(ctx, sess.ID, pending, results, status); appendErr != nil {
			s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "persist terminal authorization lifecycle after aborted continuation failed",
				"session", string(sess.ID), "status", string(status), "err", appendErr.Error())
		}
		return cause
	}

	var handoff sync.Mutex
	abortOnCancel := context.AfterFunc(ctx, func() {
		handoff.Lock()
		prepared.Abort()
		handoff.Unlock()
	})
	waitForCancellation := func() {
		abortOnCancel()
		handoff.Unlock()
		handoff.Lock()
		handoff.Unlock() //nolint:staticcheck // deliberate empty critical section: wait for the AfterFunc callback's own lock/unlock to complete
		prepared.Abort()
	}

	handoff.Lock()
	if err := ctx.Err(); err != nil {
		waitForCancellation()
		return appendTerminal(err)
	}
	if !s.registerPrepared(sess.ID, prepared.Run(), sess) {
		waitForCancellation()
		s.repairAuthorizationRegistration(ctx, sess)
		return appendTerminal(ErrNoActiveRun)
	}
	if hook := s.beforeAuthorizationContinuationStart; hook != nil {
		hook()
	}
	if !abortOnCancel() {
		// See the granted path: this waits for the abort that won the handoff
		// before removing the relay-visible run.
		handoff.Unlock()
		handoff.Lock()
		handoff.Unlock() //nolint:staticcheck // deliberate empty critical section: wait for the AfterFunc callback's own lock/unlock to complete
		s.deregister(sess.ID, prepared.Run())
		s.repairAuthorizationRegistration(ctx, sess)
		return appendTerminal(ctx.Err())
	}
	_, transition := prepared.Start()
	handoff.Unlock()
	if transition != agent.PreparedRunStarted {
		s.deregister(sess.ID, prepared.Run())
		s.repairAuthorizationRegistration(ctx, sess)
		return appendTerminal(fmt.Errorf("%w: start authorization resolution: %s", ErrInternal, transition))
	}
	return nil
}

// ensureAuthorizationRequiredLogged closes the crash-window gap between
// PauseForAuthorization's durable snapshot save and this session's
// EvAuthorizationRequired reaching the EventLog: a process failure in that
// narrow interval leaves a durably-awaiting session with no matching required
// record, so the resolved event this call is about to append (via either the
// continuation-run relay or appendAuthorizationResolution) would make
// eventsource.Fold reject the whole session ("resolved has no matching open
// lifecycle"). It reads this session's log ONCE for an existing required event
// carrying pending's exact AuthorizationID and backfills one, built from the
// same durable pending state, only when genuinely absent — never blindly, since
// a duplicate required for an ID that already has one is its own Fold error
// ("reused authorization call id"). A read failure is fail-safe: it leaves the
// (unchanged, pre-existing) gap rather than risk a duplicate from an uncertain
// read, and WARNs once.
// ensureAuthorizationRequiredLogged closes the crash-window gap between
// PauseForAuthorization's durable snapshot save and this session's
// EvAuthorizationRequired reaching the EventLog: a process failure in that
// narrow interval leaves a durably-awaiting session with no matching required
// record, so a resolved event appended later would make eventsource.Fold
// reject the whole session ("resolved has no matching open lifecycle"). It
// reads this session's log ONCE for an existing required event carrying
// pending's exact AuthorizationID and backfills one, built from the same
// durable pending state, only when genuinely absent — never blindly, since a
// duplicate required for an ID that already has one is its own Fold error
// ("reused authorization call id").
//
// MUST be called BEFORE the caller consumes pending (AbortAuthorization /
// InterruptAuthorization clear the session's only durable PendingAuthorization
// and the caller then saves that cleared snapshot): once that save lands, the
// source data needed to backfill required is gone, so a crash or a failed
// backfill AFTER it would strand the same unfoldable gap permanently instead
// of just narrowly. Calling this first, before any mutation, means a failure
// here aborts the whole resolution with pending still fully intact — the
// caller can simply retry.
func (s *Service) ensureAuthorizationRequiredLogged(ctx context.Context, id session.SessionID, pending session.PendingAuthorization) error {
	if s.cfg.EventLog == nil {
		return nil
	}
	logged, err := authorizationRequiredLogged(ctx, s.cfg.EventLog, id, pending.Authorization.ID)
	if err != nil {
		return fmt.Errorf("%w: check authorization required lifecycle: %v", ErrInternal, err)
	}
	if logged {
		return nil
	}
	ev := session.Event{Type: session.EvAuthorizationRequired, Authorization: &session.AuthorizationPayload{
		AuthorizationID: pending.Authorization.ID,
		DisplayName:     pending.Authorization.DisplayName,
		Call:            pending.Call.ID,
		ExpiresAt:       pending.Authorization.ExpiresAt,
		Status:          session.AuthorizationPending,
	}}
	if err := s.appendEvent(context.WithoutCancel(ctx), id, ev); err != nil {
		return fmt.Errorf("%w: backfill authorization required lifecycle: %v", ErrInternal, err)
	}
	return nil
}

// authorizationRequiredLogged reports whether id's durable EventLog already
// carries an EvAuthorizationRequired for authorizationID.
func authorizationRequiredLogged(ctx context.Context, log port.EventLog, id session.SessionID, authorizationID string) (bool, error) {
	for ev, err := range log.Read(ctx, id) {
		if err != nil {
			return false, err
		}
		if ev.Type == session.EvAuthorizationRequired && ev.Authorization != nil && ev.Authorization.AuthorizationID == authorizationID {
			return true, nil
		}
	}
	return false, nil
}

// recordAuthorizationStatusOnce appends the status event of a control that
// started no continuation, unless the durable log already holds it. The service
// has appended a terminal resolution by then, and the parked run appended the
// required event: a second copy makes the log unreconstructable (eventsource.Fold
// rejects a resolved event with no open lifecycle and a reused authorization id).
// A log that cannot be read is left as it is.
func (s *Service) recordAuthorizationStatusOnce(ctx context.Context, id session.SessionID, ev session.Event) {
	if s.cfg.EventLog == nil || ev.Authorization == nil {
		return
	}
	for got, err := range s.cfg.EventLog.Read(ctx, id) {
		if err != nil {
			s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "authorization status not recorded: event log unreadable",
				"session", string(id), "event", string(ev.Type), "err", err.Error())
			return
		}
		if got.Type == ev.Type && got.Authorization != nil &&
			got.Authorization.AuthorizationID == ev.Authorization.AuthorizationID && got.Authorization.Status == ev.Authorization.Status {
			return
		}
	}
	if err := s.appendEvent(ctx, id, ev); err != nil {
		s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "event log append failed",
			"session", string(id), "event", string(ev.Type), "err", err.Error())
	}
}

// appendAuthorizationResolution is the no-continuation fallback for an already
// settled snapshot. It follows ordinary relay persistence semantics: each event
// is appended at most once, in order, on a cancellation-detached context. It
// deliberately does not retry because EventLog.Append may report a post-write
// failure; retrying such an ambiguous append could duplicate a lifecycle event.
// Snapshot and event-log persistence are not transactional, so callers must
// surface and diagnose any failure rather than report settled success.
func (s *Service) appendAuthorizationResolution(ctx context.Context, id session.SessionID, pending session.PendingAuthorization, results []session.ToolResult, status session.AuthorizationStatus) error {
	appendCtx := context.WithoutCancel(ctx)
	// A post-write append failure is ambiguous (port.EventLog.Append: the event
	// may already be durably committed) — the caller must not retry THAT event.
	// But aborting the whole sequence on the first failure would leave every
	// LATER event unattempted too: required + a partial result
	// prefix + no resolved is a permanently non-foldable log (eventsource.Fold
	// requires the primary call answered before accepting resolved, and
	// requires every open authorization closed). Attempting every remaining
	// event regardless bounds the damage to the one ambiguous event instead of
	// the whole tail, and costs nothing extra when nothing fails. The first
	// error is still returned so the caller's existing failure handling
	// (settling the session, diagnostics) is unchanged.
	var firstErr error
	allAppended := true
	for i := range results {
		ev := session.Event{Type: session.EvToolResult, ToolResult: &results[i]}
		if err := s.appendEvent(appendCtx, id, ev); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			allAppended = false
			continue
		}
		s.PublishSessionEvent(id, ev)
	}
	// eventsource.Fold's resolveAuthorization hard-rejects (ErrReconstruct) an
	// EvAuthorizationResolved whose primary call was never answered by a folded
	// EvToolResult, and SeedHistory separately hard-rejects any OTHER dangling
	// tool call — so a deferred sibling's result is just as load-bearing for
	// foldability as the primary's. If ANY result append ambiguously failed, its
	// EvToolResult may genuinely not be durable — appending resolved anyway
	// risks turning a safe, soft "lifecycle still open" outcome
	// (ErrPrivateStateRequired) into that hard, unrecoverable fold failure. Stop
	// here instead: the lifecycle stays open, which Fold already treats as a
	// legitimate (if unresolvable-from-safe-events) terminal state.
	if !allAppended {
		return firstErr
	}
	ev := session.Event{Type: session.EvAuthorizationResolved, Authorization: &session.AuthorizationPayload{
		AuthorizationID: pending.Authorization.ID,
		DisplayName:     pending.Authorization.DisplayName,
		Call:            pending.Call.ID,
		ExpiresAt:       pending.Authorization.ExpiresAt,
		Status:          status,
	}}
	if err := s.appendEvent(appendCtx, id, ev); err != nil {
		if firstErr == nil {
			firstErr = err
		}
		return firstErr
	}
	s.PublishSessionEvent(id, ev)
	return firstErr
}

func (s *Service) restoreAuthorizationClaim(ctx context.Context, sess *session.Session, pending session.PendingAuthorization) error {
	if err := sess.RestoreAuthorizationClaim(pending); err != nil {
		return err
	}
	return s.saveSession(ctx, sess)
}

// restoreAuthorizationClaimOrSettle wraps restoreAuthorizationClaim for the
// granted-continuation compensation paths, where sess's earlier
// ClaimAuthorization save has ALREADY durably landed StateRunning. If the
// restoring save here also fails, sess's in-memory state (now StateAuthorizing,
// via the in-memory-only RestoreAuthorizationClaim step) no longer matches
// what is durably persisted, and there is nothing left for this attempt to
// retry — the prior successful save is the only durable truth. Rather than
// return leaving that snapshot stranded StateRunning with neither a runtime
// owner nor a pending authorization to retry, reload it fresh from the store
// and settle it via the same repairRunningSession the crash-orphan run-entry
// path uses. Best-effort and diagnosed, never escalated: restoreErr is always
// the returned error, matching every existing caller's contract.
func (s *Service) restoreAuthorizationClaimOrSettle(ctx context.Context, id session.SessionID, sess *session.Session, claimed session.PendingAuthorization) error {
	restoreErr := s.restoreAuthorizationClaim(ctx, sess, claimed)
	if restoreErr == nil {
		return nil
	}
	settleCtx := context.WithoutCancel(ctx)
	fresh, loadErr := s.cfg.Store.Load(settleCtx, id)
	if loadErr != nil {
		s.cfg.Diagnostics.Log(settleCtx, port.LevelWarn, "reload stranded granted authorization after failed compensation failed",
			"session", string(id), "restore_err", restoreErr.Error(), "load_err", loadErr.Error())
		return restoreErr
	}
	if repairErr := s.repairRunningSession(settleCtx, fresh); repairErr != nil {
		s.cfg.Diagnostics.Log(settleCtx, port.LevelWarn, "settle stranded granted authorization after failed compensation failed",
			"session", string(id), "restore_err", restoreErr.Error(), "repair_err", repairErr.Error())
	}
	return restoreErr
}

func (s *Service) repairAuthorizationRegistration(ctx context.Context, sess *session.Session) {
	if err := sess.Abandon(); err == nil {
		_ = s.saveSession(context.WithoutCancel(ctx), sess)
	}
	s.stopAuthorizationExpiry(sess.ID)
}

func (s *Service) registerPrepared(id session.SessionID, run *agent.Run, sess *session.Session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if existing := s.runs[id]; existing != nil && existing.run.Outcome() != agent.RunOutcomeAuthorizationPending {
		return false
	}
	s.runs[id] = &runState{run: run, sess: sess, settled: make(chan struct{})}
	return true
}

// scheduleAuthorizationExpiry arms this session's TTL timer from pending — the
// caller's own in-memory session state (FinishRun already holds it on
// runState.sess), never a fresh Store.Load. A one-shot load here would let a
// single transient store error permanently disable the session's expiry sweep, since nothing else ever re-scheduled it; reading pending from
// state the caller already has removes that failure mode outright rather than
// retrying around it.
func (s *Service) scheduleAuthorizationExpiry(id session.SessionID, pending session.PendingAuthorization, ok bool) {
	unlock := s.runEntryMu.lock(id)
	defer unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	if !ok {
		s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "authorization expiry scheduling skipped: no pending authorization in the finished run's session",
			"session", string(id))
		// Nothing is parked here and no timer will run: do not keep the lease.
		s.releaseLeaseIfSettledLocked(id)
		return
	}
	delay := pending.Authorization.ExpiresAt.Sub(s.cfg.Now())
	if delay < 0 {
		delay = 0
	}
	entry := &authorizationExpiry{}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	old := s.authorizationExpiry[id]
	s.authorizationExpiry[id] = entry
	s.mu.Unlock()
	if old != nil && old.timer != nil {
		old.timer.Stop()
	}
	timer := s.cfg.AuthorizationTimer(delay, func() { s.expireAuthorization(id, pending.Authorization.ID, entry) })
	s.mu.Lock()
	if s.authorizationExpiry[id] == entry && !s.closed {
		entry.timer = timer
		timer = nil
	}
	s.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
}

func (s *Service) stopAuthorizationExpiry(id session.SessionID) {
	s.mu.Lock()
	entry := s.authorizationExpiry[id]
	delete(s.authorizationExpiry, id)
	s.mu.Unlock()
	if entry != nil && entry.timer != nil {
		entry.timer.Stop()
	}
}

func (s *Service) expireAuthorization(id session.SessionID, authorizationID string, entry *authorizationExpiry) {
	s.mu.Lock()
	if s.closed || s.authorizationExpiry[id] != entry {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	unlock := s.runEntryMu.lock(id)
	defer unlock()
	// Whatever way this expiry ends, give back a lease nothing here needs: it
	// keeps the lease while a run is live or an expiry timer is armed.
	defer s.releaseLeaseIfSettledLocked(id)
	if err := s.acquireLease(context.Background(), id); err != nil {
		s.retryAuthorizationExpiry(id, authorizationID, entry, err)
		return
	}
	sess, err := s.cfg.Store.Load(context.Background(), id)
	if err != nil {
		s.retryAuthorizationExpiry(id, authorizationID, entry, err)
		return
	}
	pending, ok := matchingAuthorization(sess, MCPAuthorizationControl{SessionID: id, AuthorizationID: authorizationID})
	if !ok {
		// Resolved elsewhere or already settled: nothing is pending here any more.
		s.clearAuthorizationExpiry(id, entry)
		s.releaseLeaseIfSettledLocked(id)
		return
	}
	if delay := pending.Authorization.ExpiresAt.Sub(s.cfg.Now()); delay > 0 {
		s.replaceAuthorizationExpiryTimer(id, authorizationID, entry, delay)
		return
	}
	result, err := s.recheckExpiredAuthorizationLocked(context.Background(), sess, pending)
	if err != nil {
		s.retryAuthorizationExpiry(id, authorizationID, entry, err)
		return
	}
	if result.Run != nil {
		go s.drainAuthorizationContinuation(id, result.Run)
		return
	}
	s.releaseResolvedAuthorizationLocked(id, entry, &result, &err)
}

func (s *Service) retryAuthorizationExpiry(id session.SessionID, authorizationID string, entry *authorizationExpiry, cause error) {
	s.mu.Lock()
	if s.closed || s.authorizationExpiry[id] != entry {
		s.mu.Unlock()
		return
	}
	if entry.retries >= maxAuthorizationExpiryRetries {
		entry.timer = nil
		s.mu.Unlock()
		s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "external authorization expiry retries exhausted",
			"session", string(id), "err", cause.Error())
		// Nothing local will act on this authorization again; the stored session
		// stays pending for whichever replica rechecks or cancels it, so give the
		// lease back. The caller holds runEntryMu.
		if s.cfg.LeaseReleaseWhenIdle {
			s.forgetAuthorizationExpiryAndRelease(id, entry)
		}
		return
	}
	entry.retries++
	s.mu.Unlock()
	s.replaceAuthorizationExpiryTimer(id, authorizationID, entry, authorizationExpiryRetryDelay)
}

func (s *Service) replaceAuthorizationExpiryTimer(id session.SessionID, authorizationID string, entry *authorizationExpiry, delay time.Duration) {
	timer := s.cfg.AuthorizationTimer(delay, func() { s.expireAuthorization(id, authorizationID, entry) })
	s.mu.Lock()
	if s.closed || s.authorizationExpiry[id] != entry {
		s.mu.Unlock()
		timer.Stop()
		return
	}
	old := entry.timer
	entry.timer = timer
	s.mu.Unlock()
	if old != nil && old != timer {
		old.Stop()
	}
}

func (s *Service) clearAuthorizationExpiry(id session.SessionID, entry *authorizationExpiry) {
	s.mu.Lock()
	if s.authorizationExpiry[id] == entry {
		delete(s.authorizationExpiry, id)
	}
	s.mu.Unlock()
}

func (s *Service) drainAuthorizationContinuation(id session.SessionID, run *agent.Run) {
	ctx := context.Background()
	recorder := NewRunEventRecorder(ctx, s, id)
	for ev := range run.Events() {
		s.relayEvent(ctx, id, ev, false, recorder)
		s.PublishSessionEvent(id, ev)
	}
	// Flush the buffered tail before the run settles: a release of the session
	// lease (Config.LeaseReleaseWhenIdle) would refuse a later append.
	recorder.Close()
	s.FinishRun(id, run)
}

func (s *Service) invalidateLocalAuthorization(ctx context.Context, id session.SessionID) {
	sess, err := s.cfg.Store.Load(ctx, id)
	if err != nil {
		return
	}
	pending, ok := sess.PendingAuthorization()
	if !ok {
		return
	}
	unlock := s.brokerMu.lock(id)
	s.mu.Lock()
	attachment := s.brokerAttachments[id]
	s.mu.Unlock()
	if attachment != nil {
		_, _ = attachment.CancelAuthorization(ctx, pending.Authorization)
	}
	unlock()
}

// interruptRestoredAuthorizationLocked repairs authorizing state whose exact
// process-local transaction is unavailable. The caller holds runEntryMu + lease.
func (s *Service) interruptRestoredAuthorizationLocked(ctx context.Context, sess *session.Session) (*session.Session, bool, error) {
	loaded, err := s.cfg.Store.Load(ctx, sess.ID)
	if err != nil {
		return nil, false, ErrNotFound
	}
	sess = loaded
	if sess.State != session.StateAuthorizing {
		return sess, false, nil
	}
	pending, ok := sess.PendingAuthorization()
	if !ok {
		return nil, false, fmt.Errorf("%w: invalid authorizing session", ErrFailedPrecondition)
	}
	// Reconcile BEFORE consuming pending — see resolveAuthorizationLocked's
	// identical ordering comment and ensureAuthorizationRequiredLogged's doc.
	if err := s.ensureAuthorizationRequiredLogged(ctx, sess.ID, pending); err != nil {
		return nil, false, err
	}
	attachment, release, err := s.authorizationAttachment(ctx, sess)
	if err != nil {
		if !errors.Is(err, brokercontract.ErrStateUnavailable) {
			return nil, false, err
		}
	} else {
		_, statusErr := attachment.AuthorizationStatus(ctx, pending.Authorization)
		release()
		if statusErr == nil {
			s.cfg.Diagnostics.Log(ctx, port.LevelInfo, "MCP authorization pending rejection", "event", "mcp_authorization_pending_rejection", "reason", "live_external_authorization", "session", string(sess.ID))
			return nil, false, fmt.Errorf("%w: session %q has a live external authorization", errMCPAuthorizationPending, sess.ID)
		}
		if !errors.Is(statusErr, brokercontract.ErrStateUnavailable) {
			return nil, false, statusErr
		}
	}
	results, err := sess.InterruptAuthorization()
	if err != nil || sess.RecordToolResults(results) != nil {
		return nil, false, fmt.Errorf("%w: interrupt restored authorization", ErrInternal)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		return nil, false, fmt.Errorf("%w: persist interrupted authorization", ErrInternal)
	}
	// From here sess is durably StateRunning, correct ONLY if this function
	// returns (sess, true, nil) — the caller (StartRunContent) then owns
	// settling it back down if the real Engine.Run it's about to start never
	// materializes (its own deferred repair, registered on that signal).
	// A FAILURE below must never surface as (nil, false, err): that would
	// return before the caller's guard could ever be registered, permanently
	// stranding sess StateRunning with no owning run and no pending
	// authorization left to retry. Settle it internally first — best-effort
	// and silent on failure, matching repairAuthorizationRegistration's
	// established pattern — then return the original error.
	if err := s.appendAuthorizationResolution(ctx, sess.ID, pending, results, session.AuthorizationInterrupted); err != nil {
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "persist interrupted authorization lifecycle failed",
			"session", string(sess.ID), "err", err.Error())
		if abandonErr := sess.Abandon(); abandonErr == nil {
			_ = s.saveSession(context.WithoutCancel(ctx), sess)
		}
		return nil, false, fmt.Errorf("%w: persist interrupted authorization lifecycle: %v", ErrInternal, err)
	}
	return sess, true, nil
}

// prepareAuthorizationClose settles every session's parked external
// authorization before shutdown proceeds. A per-session settlement failure is
// reported and skipped: it must never gate the unconditional mandatory
// cleanup (run cancellation, scheduler stop, engine close, lease release)
// that the rest of Close performs for every OTHER session.
func (s *Service) prepareAuthorizationClose() {
	s.mu.Lock()
	s.closed = true
	ids := make(map[session.SessionID]struct{})
	for id := range s.brokerAttachments {
		ids[id] = struct{}{}
	}
	for id := range s.authorizationExpiry {
		ids[id] = struct{}{}
	}
	for id := range s.heldLeases {
		ids[id] = struct{}{}
	}
	s.mu.Unlock()

	for id := range ids {
		unlock := s.runEntryMu.lock(id)
		if err := s.reaffirmLease(context.Background(), id); err != nil {
			s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "service shutdown authorization settlement deferred",
				"session", string(id), "err", err.Error())
		} else if err := s.settleAuthorizationLocked(context.Background(), id); err != nil {
			s.cfg.Diagnostics.Log(context.Background(), port.LevelWarn, "service shutdown authorization settlement failed",
				"session", string(id), "err", err.Error())
		}
		unlock()
	}
	s.mu.Lock()
	expiries := s.authorizationExpiry
	s.authorizationExpiry = make(map[session.SessionID]*authorizationExpiry)
	s.mu.Unlock()
	for _, entry := range expiries {
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
}

// settleAuthorizationLocked pairs a parked call during close/shutdown. The
// caller holds runEntryMu and has acquired the session lease. A failure is
// reported and abandoned by the caller (prepareAuthorizationClose): shutdown
// is a one-shot, once-only sequence, so there is no later Close retry to keep
// the local attachment and lease available for.
func (s *Service) settleAuthorizationLocked(ctx context.Context, id session.SessionID) error {
	sess, err := s.cfg.Store.Load(ctx, id)
	if err != nil {
		if errors.Is(err, port.ErrSessionNotFound) {
			return nil
		}
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "load external authorization for settlement failed",
			"session", string(id), "err", err.Error())
		return err
	}
	if sess.State != session.StateAuthorizing {
		return nil
	}
	pending, ok := sess.PendingAuthorization()
	if !ok {
		return fmt.Errorf("%w: invalid authorizing session", ErrFailedPrecondition)
	}
	// Reconcile BEFORE consuming pending — see resolveAuthorizationLocked's
	// identical ordering comment and ensureAuthorizationRequiredLogged's doc.
	if err := s.ensureAuthorizationRequiredLogged(ctx, id, pending); err != nil {
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "authorization settlement reconciliation failed",
			"session", string(id), "err", err.Error())
		return err
	}
	attachment, release, attachErr := s.authorizationAttachment(ctx, sess)
	if attachErr == nil {
		_, err = attachment.CancelAuthorization(ctx, pending.Authorization)
		release()
		if err != nil && !errors.Is(err, brokercontract.ErrStateUnavailable) {
			s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "cancel external authorization during settlement failed",
				"session", string(id), "err", err.Error())
			return err
		}
	} else if !errors.Is(attachErr, brokercontract.ErrStateUnavailable) {
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "attach external authorization for settlement failed",
			"session", string(id), "err", attachErr.Error())
		return attachErr
	}
	results, err := sess.InterruptAuthorization()
	if err != nil {
		return err
	}
	if err := sess.RecordToolResults(results); err != nil {
		return err
	}
	if err := s.saveSession(context.WithoutCancel(ctx), sess); err != nil {
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "persist external authorization settlement failed",
			"session", string(id), "err", err.Error())
		return err
	}
	// InterruptAuthorization leaves sess StateRunning — correct for the
	// ordinary continuation path, which immediately starts a real Engine.Run.
	// Shutdown settlement starts none, so from here sess is stranded
	// StateRunning forever unless settled — REGARDLESS of what the append
	// below does: a failed append must not return early and skip settlement.
	// Unconditional defer covers both outcomes. Best-effort and
	// silent on failure, matching repairAuthorizationRegistration's
	// established pattern — shutdown is one-shot with no later retry to
	// preserve state for.
	defer func() {
		if err := sess.Abandon(); err == nil {
			_ = s.saveSession(context.WithoutCancel(ctx), sess)
		}
	}()
	if err := s.appendAuthorizationResolution(ctx, id, pending, results, session.AuthorizationInterrupted); err != nil {
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "persist external authorization settlement lifecycle failed",
			"session", string(id), "err", err.Error())
		return err
	}
	return nil
}
