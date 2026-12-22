package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	identitybroker "github.com/stacklok/mecatl/identitybroker/contract"
	"github.com/stacklok/mecatl/serverkit/agentcredential"
)

// Schedule setup (credentials-and-lifecycle.md, "Schedule setup"): a
// schedule's owner, present at their client, sets up the grant its
// unattended runs act on. The server converts the request's access token at
// the identity broker into a pending schedule grant, lists the gateway
// servers the schedule's definition may use in a broker session of the
// setup's own, reports the tools each listed, and records the setup in the
// schedule store once the broker stored the grant. Setting a schedule up
// again renews it.

// ScheduleSetupLister lists a schedule setup's gateway servers; the MCP
// broker implements it. See its ListScheduleSetupTools.
type ScheduleSetupLister interface {
	// ListScheduleSetupTools lists each of servers as the main agent of
	// root, the setup's listing session, in run, and returns the real tools
	// each listed, by server. A server left out of the setup is not in the
	// result.
	ListScheduleSetupTools(ctx context.Context, root string, run agentcredential.Run, servers []string) (map[string][]string, error)
}

// ScheduleSetupConfig is what setting a schedule up needs besides the
// identity broker.
type ScheduleSetupConfig struct {
	// Enabled reports that schedule grants can be issued: the identity
	// broker has a hosted authorization server whose schedule grants are not
	// turned off. Where it is false, setup is unavailable, the feature is not
	// advertised, and schedule reads carry no setup status.
	Enabled bool
	// Lister lists the gateway servers in setup's listing session; nil when
	// no gateway routes servers, and then setup lists none.
	Lister ScheduleSetupLister
	// Servers are the gateway servers in the ceiling of the definition a
	// schedule runs, the built-in main: the servers setup lists.
	Servers []string
	// Ceiling is that definition's ceiling: each server it grants, with the
	// tools on it the definition allows. Every setup status reports it, so
	// an owner sees the most a schedule's runs may use before setting it up.
	Ceiling []identitybroker.CeilingServer
	// Horizon is how long a setup asks its grant to last: the authorization
	// server's maximum for schedule grants where it is known, so setup asks
	// for the longest grant the deployment allows. Zero asks for
	// identitybroker.MaxScheduleGrantMaxLifetime, which the authorization
	// server caps at its own maximum.
	Horizon time.Duration
}

// The states of ScheduleSetupStatus. They are open strings on the wire.
//
//   - not_set_up: never set up.
//   - changed_since_setup: set up, then changed in a field that decides what
//     a run does (its trigger is not one).
//   - grant_lost: set up, but the identity broker no longer holds the grant,
//     as after it restarted.
//   - set_up, expired, revoked, ended: the grant is held until its horizon,
//     its horizon has passed, its owner revoked it, or the broker ended it
//     because the schedule was deleted.
const (
	ScheduleSetupNotSetUp          = "not_set_up"
	ScheduleSetupChangedSinceSetup = "changed_since_setup"
	ScheduleSetupGrantLost         = "grant_lost"
	ScheduleSetupSetUp             = port.ScheduleSetupSetUp
	ScheduleSetupExpired           = "expired"
	ScheduleSetupRevoked           = "revoked"
	ScheduleSetupEnded             = "ended"
)

// ScheduleSetupStatus is whether a schedule's runs act for its owner.
type ScheduleSetupStatus struct {
	// State is one of the ScheduleSetup* states.
	State string
	// Horizon is when the grant ends; set for set_up and expired.
	Horizon time.Time
	// LeftOut are the gateway servers setup left out, sorted; set for set_up
	// and expired.
	LeftOut []string
	// Digest names the schedule's current run-defining fields, set in every
	// state (scheduleDigestString). A client sends it back as the digest of
	// the version its owner reviewed when it sets the schedule up.
	Digest string
	// Ceiling is the most the schedule's runs may use: the gateway servers
	// the definition they run allows, with the tools on each, in every state
	// (ScheduleSetupConfig.Ceiling).
	Ceiling []identitybroker.CeilingServer
}

// ScheduleSetupResult is a completed setup.
type ScheduleSetupResult struct {
	Status ScheduleSetupStatus
	// Renewal reports that the setup replaced a grant the schedule held.
	Renewal bool
}

// SetUpSchedule sets up, or renews, the grant of the caller's schedule name,
// converting the request's access token. It authorizes the caller as the
// other schedule calls do. Failures:
//   - no identity broker, schedule grants turned off (ScheduleSetupConfig's
//     Enabled is false), or no access token on the request:
//     ErrScheduleSetupUnavailable. The first two are refused before anything
//     else, so no token is taken and the broker is not called;
//   - a schedule without an owner, or being deleted: ErrFailedPrecondition;
//   - an empty expectedDigest: ErrInvalidArgument; one that is not the
//     schedule's current digest, because the schedule changed since its
//     owner read it: ErrFailedPrecondition. Both are refused before the
//     access token is taken, so the token is not spent. The check is a
//     precondition against a concurrent writer, not an authenticator;
//   - a refused or spent token (token_used, subject_invalid), or a setup
//     record the broker's audit sink did not accept: ErrBearerRejected, so
//     the client refreshes its token and sets the schedule up again; a
//     record refused again within a minute of the same owner's previous
//     refusal, as for session open: ErrIdentityBrokerUnavailable;
//   - a revoked sign-in: ErrSignInRequired; a pairing refusal
//     (owner_mismatch, session_owned): ErrIdentityBrokerSessionRefused;
//   - a listing that fails other than by leaving a server out: the broker's
//     unavailability or ErrInternal. The pending grant is cancelled, and
//     nothing is recorded.
func (s *Service) SetUpSchedule(ctx context.Context, name, expectedDigest string) (ScheduleSetupResult, error) {
	mgr, broker := s.schedMgr, s.cfg.IdentityBroker
	if mgr == nil {
		return ScheduleSetupResult{}, ErrNoScheduleStore
	}
	if broker == nil {
		return ScheduleSetupResult{}, fmt.Errorf("%w: no identity broker", ErrScheduleSetupUnavailable)
	}
	if !s.cfg.ScheduleSetup.Enabled {
		return ScheduleSetupResult{}, fmt.Errorf("%w: schedule grants are turned off", ErrScheduleSetupUnavailable)
	}
	sched, err := s.GetSchedule(ctx, name)
	if err != nil {
		return ScheduleSetupResult{}, err
	}
	owner, ok := identityBrokerOwner(sched.Spec.Owner)
	if !ok {
		return ScheduleSetupResult{}, fmt.Errorf("%w: a schedule without an owner cannot be set up", ErrFailedPrecondition)
	}
	if sched.State.DeletionID != "" {
		return ScheduleSetupResult{}, fmt.Errorf("%w: schedule deletion is pending", ErrFailedPrecondition)
	}
	stored := mgr.storedForm(ctx, sched)
	id, digest, err := ScheduleGrantRef(stored, "")
	if err != nil {
		return ScheduleSetupResult{}, fmt.Errorf("%w: %v", ErrInternal, err)
	}
	if expectedDigest == "" {
		return ScheduleSetupResult{}, fmt.Errorf("%w: expected_digest is required", ErrInvalidArgument)
	}
	if scheduleDigestString(digest) != expectedDigest {
		return ScheduleSetupResult{}, fmt.Errorf("%w: the schedule changed since it was read; read it again and show its owner the new version", ErrFailedPrecondition)
	}
	token := takeRequestAccessToken(ctx)
	if token.IsZero() {
		return ScheduleSetupResult{}, fmt.Errorf("%w: the request carries no access token", ErrScheduleSetupUnavailable)
	}
	definition, loaded := loadedDefinitionRef(s.cfg.IdentityDefinitions, "", identitybroker.BuiltinMain)
	if !loaded {
		return ScheduleSetupResult{}, fmt.Errorf("%w: the identity broker loaded no built-in main definition", ErrInternal)
	}
	physical := stored.Spec.Name
	horizon := s.cfg.ScheduleSetup.Horizon
	if horizon <= 0 {
		horizon = identitybroker.MaxScheduleGrantMaxLifetime
	}
	setup, err := broker.BeginScheduleSetup(ctx, identitybroker.BeginScheduleSetupRequest{
		ScheduleID: id, Owner: owner, AccessToken: token, Horizon: s.cfg.Now().Add(horizon),
		Definition: definition, Digest: digest,
	})
	if err != nil {
		return ScheduleSetupResult{}, s.scheduleSetupFailure(ctx, callBeginScheduleSetup, id, owner, err)
	}
	listed, err := s.listScheduleSetup(ctx, id, setup.SetupID, owner, definition)
	if err != nil {
		s.cancelScheduleSetup(ctx, id, setup.SetupID)
		return ScheduleSetupResult{}, err
	}
	done, err := broker.CompleteScheduleSetup(ctx, identitybroker.CompleteScheduleSetupRequest{
		ScheduleID: id, SetupID: setup.SetupID, Owner: owner, ListedTools: listed,
	})
	if err != nil {
		s.cancelScheduleSetup(ctx, id, setup.SetupID)
		return ScheduleSetupResult{}, s.scheduleSetupFailure(ctx, callCompleteScheduleSetup, id, owner, err)
	}
	s.openRecordRefusals.succeeded(owner)
	s.logIdentityBroker(ctx, "schedule set up", id, "")
	record := port.ScheduleSetup{Horizon: done.Horizon, DigestVersion: digest.Version, Digest: digest.Value, LeftOut: done.LeftOut}
	if err := mgr.recordScheduleSetup(ctx, physical, sched.Spec.CreatedAt, record); err != nil {
		// The broker holds the grant and is deliberately not told to drop
		// it: that would stop a working renewal. Status reads the store
		// first, so it lags the grant until setup is run again or the
		// broker restarts. Accepted until broker state is durable (#2563).
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "schedule set up, but its setup could not be recorded",
			"schedule", id, "err", err.Error())
		return ScheduleSetupResult{}, scheduleNotFoundErr(err, name)
	}
	return ScheduleSetupResult{
		Status: ScheduleSetupStatus{
			State: ScheduleSetupSetUp, Horizon: done.Horizon, LeftOut: done.LeftOut, Digest: scheduleDigestString(digest),
			Ceiling: s.cfg.ScheduleSetup.Ceiling,
		},
		Renewal: done.Renewal,
	}, nil
}

// listScheduleSetup runs setup's listing: it opens the setup's own broker
// session from its pending grant, registers the definition's root instance
// in it, and lists the gateway servers in a run started for the setup. The
// broker closes the session when the setup completes or is cancelled; the
// credential held for its instance is dropped here.
func (s *Service) listScheduleSetup(ctx context.Context, scheduleID, setupID string, owner identitybroker.Owner, definition identitybroker.DefinitionRef) (map[string][]string, error) {
	broker := s.cfg.IdentityBroker
	listing, err := broker.OpenSession(ctx, identitybroker.OpenSessionRequest{Owner: owner, ScheduleID: scheduleID, SetupID: setupID})
	if err != nil {
		return nil, s.identityBrokerFailure(ctx, "open schedule setup listing", scheduleID, "", err)
	}
	host := listing.HostSessionID
	defer s.cfg.IdentityAgents.Drop(host)
	err = s.cfg.IdentityAgents.Ensure(ctx, agentcredential.Key{RootSessionID: host, AgentSessionID: host}, identitybroker.RegisterAgentRequest{
		SessionID: listing.ID, HostSessionID: host, Owner: owner, Incarnation: listing.Incarnation, Definition: definition,
	}, func() error { return nil })
	if err != nil {
		return nil, s.identityBrokerFailure(ctx, "register schedule setup listing", scheduleID, listing.ID, err)
	}
	lister := s.cfg.ScheduleSetup.Lister
	if lister == nil {
		return map[string][]string{}, nil
	}
	listed, err := lister.ListScheduleSetupTools(ctx, host, agentcredential.Run{ID: newRunID(), Owner: owner}, s.cfg.ScheduleSetup.Servers)
	if err != nil {
		var brokerErr *identitybroker.Error
		if errors.As(err, &brokerErr) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, s.identityBrokerFailure(ctx, "schedule setup listing", scheduleID, listing.ID, err)
		}
		// The gateway did not answer the listing: an infrastructure failure
		// the owner can retry, with a refreshed token.
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "schedule setup listing failed",
			"schedule", scheduleID, "broker_session", listing.ID, "err", err.Error())
		return nil, fmt.Errorf("%w: the gateway's servers could not be listed", ErrIdentityBrokerUnavailable)
	}
	return listed, nil
}

// cancelScheduleSetup cancels a setup that failed after it began, so its
// pending grant is dropped and its listing session closed. A failure is
// logged: the pending setup lapses on its own.
func (s *Service) cancelScheduleSetup(ctx context.Context, scheduleID, setupID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), engineCloseTimeout)
	defer cancel()
	if err := s.cfg.IdentityBroker.CancelScheduleSetup(ctx, identitybroker.CancelScheduleSetupRequest{ScheduleID: scheduleID, SetupID: setupID}); err != nil {
		_ = s.identityBrokerFailure(ctx, "cancel schedule setup", scheduleID, "", err)
	}
}

// scheduleSetupFailure is identityBrokerFailure for owner's setup of
// scheduleID, call being its begin or completion. It maps the token reasons
// as for a session open, and counts a record the broker's sink did not
// accept toward owner's window of repeated refusals (openFailure). A begin
// the broker refuses for want of schedule grants, and a schedule deleted
// meanwhile, get their own errors.
func (s *Service) scheduleSetupFailure(ctx context.Context, call brokerCall, scheduleID string, owner identitybroker.Owner, err error) error {
	mapped := s.identityBrokerFailure(ctx, call, scheduleID, "", err)
	var brokerErr *identitybroker.Error
	if !errors.As(err, &brokerErr) || ctx.Err() != nil {
		return mapped
	}
	switch {
	case unrecordedConversion(brokerErr.Code, brokerErr.Reason):
		if s.openRecordRefusals.refused(owner, s.cfg.Now()) {
			return fmt.Errorf("%w: the identity broker could not record the schedule setup", ErrIdentityBrokerUnavailable)
		}
	case brokerErr.Reason == identitybroker.ReasonScheduleEnded:
		return fmt.Errorf("%w: the schedule was deleted during its setup", port.ErrScheduleNotFound)
	case brokerErr.Code == identitybroker.CodeFailedPrecondition && brokerErr.Reason == "":
		if call == callBeginScheduleSetup {
			return fmt.Errorf("%w: the authorization server issues no schedule grants", ErrScheduleSetupUnavailable)
		}
		return fmt.Errorf("%w: the setup was replaced or lapsed; set the schedule up again", ErrFailedPrecondition)
	}
	return mapped
}

// RevokeScheduleGrant revokes the grant of the caller's schedule name at the
// identity broker, so its runs no longer act for its owner until it is set
// up again, and records the revocation in the schedule store. The broker
// takes no owner: the caller is authorized against the schedule here, as the
// other schedule calls do.
func (s *Service) RevokeScheduleGrant(ctx context.Context, name string) error {
	mgr, broker := s.schedMgr, s.cfg.IdentityBroker
	if mgr == nil {
		return ErrNoScheduleStore
	}
	if broker == nil {
		return fmt.Errorf("%w: no identity broker", ErrScheduleSetupUnavailable)
	}
	if !s.cfg.ScheduleSetup.Enabled {
		return fmt.Errorf("%w: schedule grants are turned off", ErrScheduleSetupUnavailable)
	}
	sched, err := s.GetSchedule(ctx, name)
	if err != nil {
		return err
	}
	stored := mgr.storedForm(ctx, sched)
	id := storedScheduleGrantID(stored)
	physical := stored.Spec.Name
	if err := broker.RevokeSchedule(ctx, identitybroker.RevokeScheduleRequest{ScheduleID: id}); err != nil {
		return s.identityBrokerFailure(ctx, "revoke schedule", id, "", err)
	}
	s.logIdentityBroker(ctx, "schedule grant revoked", id, "")
	return scheduleNotFoundErr(mgr.recordScheduleSetup(ctx, physical, sched.Spec.CreatedAt, port.ScheduleSetup{Revoked: true}), name)
}

// revokeScheduleForDelete is the schedule manager's hook (see
// scheduleManager.revokeGrant) that ends the grants of the schedule known to
// the identity broker as id. Before the record is removed (deleted false) the
// revoke is plain and its failure is returned, mapped as for the other broker
// calls; after (deleted true) it marks the schedule ended and reports nothing.
func (s *Service) revokeScheduleForDelete(ctx context.Context, id string, deleted bool) error {
	if deleted {
		s.revokeDeletedSchedule(ctx, id)
		return nil
	}
	if err := s.cfg.IdentityBroker.RevokeSchedule(ctx, identitybroker.RevokeScheduleRequest{ScheduleID: id}); err != nil {
		return s.identityBrokerFailure(ctx, "revoke schedule", id, "", err)
	}
	s.logIdentityBroker(ctx, "schedule grant revoked", id, "")
	return nil
}

// revokeDeletedSchedule ends the grants of a schedule whose record was just
// deleted, identified by id, at the identity broker, so a setup or run of it
// under way fails. A failure is logged, not returned: the schedule is gone,
// and its runs cannot fire.
func (s *Service) revokeDeletedSchedule(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), engineCloseTimeout)
	defer cancel()
	if err := s.cfg.IdentityBroker.RevokeSchedule(ctx, identitybroker.RevokeScheduleRequest{ScheduleID: id, Deleted: true}); err != nil {
		_ = s.identityBrokerFailure(ctx, "revoke deleted schedule", id, "", err)
		return
	}
	s.logIdentityBroker(ctx, "deleted schedule's grants revoked", id, "")
}

// scheduleSetupStatus is sched's setup status, nil without the identity
// broker. sched is one the caller read, under its literal name. It asks the
// broker what it holds for the schedule; when the broker cannot answer, the
// status is the store's alone.
func (s *Service) scheduleSetupStatus(ctx context.Context, sched port.Schedule) *ScheduleSetupStatus {
	broker, mgr := s.cfg.IdentityBroker, s.schedMgr
	if broker == nil || mgr == nil || !s.cfg.ScheduleSetup.Enabled {
		return nil
	}
	id := storedScheduleGrantID(mgr.storedForm(ctx, sched))
	var held *identitybroker.ScheduleStatus
	if found, err := broker.FindSchedule(ctx, identitybroker.FindScheduleRequest{ScheduleID: id}); err != nil {
		_ = s.identityBrokerFailure(ctx, "find schedule", id, "", err)
	} else {
		held = &found
	}
	status := scheduleSetupStatusOf(sched.Spec, held, s.cfg.Now())
	status.Ceiling = s.cfg.ScheduleSetup.Ceiling
	return &status
}

// RecordScheduleHorizon asks the identity broker about stored, a schedule as
// the store holds it whose setup grant reached its horizon, so the broker,
// which runs no timer, records the grant's expiry now. It reports whether
// the broker answered; with no identity broker or schedule grants off there
// is nothing to record and it reports true.
func (s *Service) RecordScheduleHorizon(ctx context.Context, stored port.Schedule) bool {
	broker := s.cfg.IdentityBroker
	if broker == nil || !s.cfg.ScheduleSetup.Enabled {
		return true
	}
	id := storedScheduleGrantID(stored)
	if _, err := broker.FindSchedule(ctx, identitybroker.FindScheduleRequest{ScheduleID: id}); err != nil {
		_ = s.identityBrokerFailure(ctx, "find schedule", id, "", err)
		return false
	}
	return true
}

// scheduleSetupStatusOf derives a schedule's setup status from its stored
// spec and held, what the identity broker holds for it, or nil when that is
// not known. A schedule recorded as set up reads as changed_since_setup when
// it changed since in a field the setup's digest covers, and as grant_lost
// when the broker holds no grant for it, as after the broker restarted: its
// runs would act without the owner's grant.
func scheduleSetupStatusOf(spec port.ScheduleSpec, held *identitybroker.ScheduleStatus, now time.Time) ScheduleSetupStatus {
	var digest string
	if current, err := scheduleDigest(spec, ScheduleDigestVersion); err == nil {
		digest = scheduleDigestString(current)
	}
	status := scheduleSetupStatusUndigested(spec, held, now)
	status.Digest = digest
	return status
}

// scheduleSetupStatusUndigested is the state, horizon and left-out servers of
// scheduleSetupStatusOf, without the digest.
func scheduleSetupStatusUndigested(spec port.ScheduleSpec, held *identitybroker.ScheduleStatus, now time.Time) ScheduleSetupStatus {
	setup := spec.Setup
	switch {
	case held != nil && held.Ended != "":
		return ScheduleSetupStatus{State: ScheduleSetupEnded}
	case setup.Revoked || held != nil && held.Revoked:
		return ScheduleSetupStatus{State: ScheduleSetupRevoked}
	case setup.Digest == "":
		return ScheduleSetupStatus{State: ScheduleSetupNotSetUp}
	}
	if d, err := scheduleDigest(spec, setup.DigestVersion); err != nil || d.Value != setup.Digest {
		return ScheduleSetupStatus{State: ScheduleSetupChangedSinceSetup}
	}
	if !now.Before(setup.Horizon) {
		return ScheduleSetupStatus{State: ScheduleSetupExpired, Horizon: setup.Horizon, LeftOut: setup.LeftOut}
	}
	if held != nil && held.Grant == nil {
		return ScheduleSetupStatus{State: ScheduleSetupGrantLost}
	}
	return ScheduleSetupStatus{State: ScheduleSetupSetUp, Horizon: setup.Horizon, LeftOut: setup.LeftOut}
}
