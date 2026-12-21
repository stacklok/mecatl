package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	identitybroker "github.com/stacklok/mecatl/identitybroker/contract"
	"github.com/stacklok/mecatl/serverkit/agentcredential"
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

// A scheduled run's gateway tools (mcp-authorization.md, "Tool discovery";
// credentials-and-lifecycle.md, "Scheduled-run session open"): a scheduled
// run has no workspace enrollment. When it starts, after its broker session
// opened from the schedule's grant and before the model's first turn, its
// main agent lists the gateway servers in its root's ceiling that the
// schedule's tool list names, and its catalogue keeps only the tools setup
// recorded. A run without a grant, or running a named definition, lists
// nothing and has no gateway tools. Nobody is present, so a lapse the owner
// can fix ends the run as needing owner action, before or during it, and
// the model never sees a sign-in tool or a connect link.

// prepareScheduledRunCatalogue lists sess's scheduled run's gateway servers
// in run runID, owned by runOwner, installs the run's catalogue on the
// session's MCP broker attachment, and returns the engine rebuilt over it,
// or nil to keep engine: sess is not a scheduled run's, schedule grants are
// off, or no MCP broker serves it. An attachment that cannot install a
// scheduled run's catalogue fails closed, since its static declarations are
// not limited to the tools setup recorded. The caller holds the run's
// admission, so no run of sess is live. A lapse the owner can fix fails with
// ErrScheduleNeedsOwnerAction; any other listing failure fails the fire.
func (s *Service) prepareScheduledRunCatalogue(ctx context.Context, sess *session.Session, runID string, runOwner *session.Principal) (*agent.Engine, error) {
	run, err := s.scheduledRunFor(sess)
	if err != nil || run == nil {
		return nil, err
	}
	s.mu.Lock()
	attachment := s.brokerAttachments[sess.ID]
	s.mu.Unlock()
	if attachment == nil {
		return nil, nil
	}
	installer, ok := attachment.(brokercontract.ScheduledRunAttachment)
	if !ok {
		return nil, fmt.Errorf("%w: the session's MCP broker attachment cannot install a scheduled run's catalogue", ErrFailedPrecondition)
	}
	owner, _ := identityBrokerOwner(runOwner)
	listing := brokercontract.ScheduledRunListing{
		Root: sess.ID, Run: agentcredential.Run{ID: runID, Owner: owner},
		OnLapse: run.lapsed,
	}
	// A named definition's run lists nothing, as a session created with one.
	if sess.AgentDefinitionName == "" {
		// Shortcut: the servers a run lists are the deployment's schedule-setup servers, not the ceiling the broker recorded for the run's root; removed by #2548 (the harness builds agents from the broker's records).
		listing.Tools, listing.Servers = run.listed(s.cfg.ScheduleSetup.Servers)
	}
	listed, err := installer.InstallScheduledRunCatalogue(ctx, listing)
	if err != nil {
		failure := run.listingFailure(ctx, err)
		if server, ok := brokercontract.LapsedServer(err); ok && ctx.Err() == nil {
			run.report(ctx, identitybroker.ReportScheduleRunRequest{Stage: identitybroker.ScheduleRunListing, LapsedServer: server})
		}
		return nil, failure
	}
	missing := listed.MissingTools()
	run.setMissing(missing)
	if len(missing) > 0 {
		s.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "scheduled run's listing lacks tools its setup recorded; the run goes on without them",
			"session", string(sess.ID), "schedule", run.scheduleID, "missing", len(missing))
		run.report(ctx, identitybroker.ReportScheduleRunRequest{Stage: identitybroker.ScheduleRunListing, MissingTools: missing})
	}
	return s.rebuildScheduledRunEngine(ctx, sess, listed)
}

// rebuildScheduledRunEngine rebuilds sess's engine over listed, the frozen
// catalogue its run's listing installed on its broker attachment; the
// attachment is never read again. A session with bound authority adopts
// listed's tools in place of its prior broker tools, as a completed
// workspace enrollment does, so its carried authority discloses the listed
// tools and no others; the session is saved.
func (s *Service) rebuildScheduledRunEngine(ctx context.Context, sess *session.Session, listed brokercontract.ScheduledRunCatalogue) (*agent.Engine, error) {
	tools, names := listed.Tools(), listed.ToolNames()
	_, bound := sess.BoundAuthority()
	var exactNames []string
	if bound {
		exactNames = names
	}
	sel := ProviderSelector{ProviderID: sess.ProviderID, ModelID: sess.ModelID, ReasoningEffort: sess.ReasoningEffort}
	se, err := s.buildAndRegisterSessionEngineWithBrokerTools(ctx, sess, sel, profileForSession(sess), sess.Mode, true, tools, exactNames, true)
	if err != nil {
		s.withdrawBrokerEngine(sess.ID)
		return nil, err
	}
	if !bound {
		return se.engine, nil
	}
	if err := sess.AdoptBrokerCatalogue(names); err != nil {
		s.withdrawBrokerEngine(sess.ID)
		return nil, fmt.Errorf("%w: take in the scheduled run's catalogue: %v", ErrFailedPrecondition, err)
	}
	if err := s.saveSession(ctx, sess); err != nil {
		s.withdrawBrokerEngine(sess.ID)
		return nil, fmt.Errorf("%w: persist the scheduled run's catalogue", ErrInternal)
	}
	return se.engine, nil
}

// listed returns the run's tool list and the servers its listing lists:
// those of gatewayServers, the gateway servers in the ceiling of the
// definition the schedule runs as it stands, that the tool list names. A
// server setup left out, or one the definition no longer names, is not
// listed. Without a grant both are nil.
func (r *ScheduledRun) listed(gatewayServers []string) (*identitybroker.ToolList, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		return nil, nil
	}
	var servers []string
	for _, s := range r.tools.Servers() {
		if slices.Contains(gatewayServers, s.Server) {
			servers = append(servers, s.Server)
		}
	}
	return r.tools, servers
}

// listingFailure maps the failure of the run's listing, as openFailure maps
// a refused open. A lapse the owner can fix, a refusal at AS-1 that their
// sign-in ended, and the run's broker session closing during the listing, as
// when the schedule's grant is revoked or the schedule deleted, end the run
// as needing owner action (ErrScheduleNeedsOwnerAction); any other broker
// refusal maps as identityBrokerFailure maps it, and a gateway that did not
// answer is unavailable. Each fails the fire.
func (r *ScheduledRun) listingFailure(ctx context.Context, err error) error {
	svc := r.svc
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var brokerErr *identitybroker.Error
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case errors.Is(err, brokercontract.ErrScheduledRunLapsed):
		r.authority = port.FireAuthorityNeedsOwnerAction
		svc.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "scheduled run refused: something its schedule's owner set up has lapsed",
			"session", string(r.id), "schedule", r.scheduleID, "err", err.Error())
		return fmt.Errorf("%w: %v", ErrScheduleNeedsOwnerAction, err)
	case errors.As(err, &brokerErr) && brokerErr.Reason.RequiresSignIn():
		r.authority = port.FireAuthorityNeedsOwnerAction
		_ = svc.identityBrokerFailure(ctx, "scheduled run listing", string(r.id), "", err)
		return fmt.Errorf("%w: the schedule's owner's sign-in ended or was revoked; its owner must sign in and set it up again", ErrScheduleNeedsOwnerAction)
	case errors.As(err, &brokerErr) && brokerErr.Reason == identitybroker.ReasonSessionClosed:
		// The broker session opened from the grant moments ago closed before
		// the run started: the broker drops it when the grant is revoked or
		// the schedule deleted.
		r.authority = port.FireAuthorityNeedsOwnerAction
		_ = svc.identityBrokerFailure(ctx, "scheduled run listing", string(r.id), "", err)
		return fmt.Errorf("%w: the run's broker session closed before the run started, as when the schedule's grant is revoked; its owner must set it up again", ErrScheduleNeedsOwnerAction)
	case errors.As(err, &brokerErr):
		return svc.identityBrokerFailure(ctx, "scheduled run listing", string(r.id), "", err)
	}
	svc.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "scheduled run's listing failed",
		"session", string(r.id), "schedule", r.scheduleID, "err", err.Error())
	return fmt.Errorf("%w: the gateway's servers could not be listed for the scheduled run", ErrIdentityBrokerUnavailable)
}

// setMissing records the tools the run's listing lacked.
func (r *ScheduledRun) setMissing(missing []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.missing = slices.Clone(missing)
}

// MissingTools names the tools the schedule's setup recorded that the run's
// listing lacked when it started, each as "<server>.<tool>", for its fire
// record; empty when none was, or no listing ran.
func (r *ScheduledRun) MissingTools() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.missing)
}

// Lapse reports the lapse a gateway call found during the run, which ended
// it as needing owner action (Ending), for its fire record; nil when none
// did.
func (r *ScheduledRun) Lapse() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lapse
}

// lapsed ends the run after a gateway call found a lapse its schedule's
// owner must fix: the run keeps the authority it started under, its fire
// records the ending as needing owner action (Ending), and the live run is
// cancelled before the call returns, so the model takes no further turn.
// Only the first lapse is kept.
func (r *ScheduledRun) lapsed(ctx context.Context, cause error) {
	r.mu.Lock()
	first := r.lapse == nil
	if first {
		r.lapse = cause
	}
	r.mu.Unlock()
	if !first {
		return
	}
	svc := r.svc
	svc.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "scheduled run ended: something its schedule's owner set up has lapsed",
		"session", string(r.id), "schedule", r.scheduleID, "err", cause.Error())
	svc.mu.Lock()
	st := svc.runs[r.id]
	svc.mu.Unlock()
	svc.cancelRegisteredRunState(r.id, st, nil, false)
	// The run is cancelled first, so a slow broker never keeps it running.
	if server, ok := brokercontract.LapsedServer(cause); ok {
		r.report(ctx, identitybroker.ReportScheduleRunRequest{Stage: identitybroker.ScheduleRunCall, LapsedServer: server})
	}
}

// scheduledRunReportTimeout bounds a scheduled run's report to the identity
// broker, which never waits on the broker's audit sink.
const scheduledRunReportTimeout = 10 * time.Second

// report sends req, naming the run's broker session, to the identity broker,
// which records it in the run's audit trail (identitybroker.Service.
// ReportScheduleRun): a lapse with the server that lapsed, or the tools the
// run's listing lacked. The fire record and diagnostics carry the same facts,
// so a failed report is logged and the run goes on as it would. A run with
// no broker session reports nothing.
func (r *ScheduledRun) report(ctx context.Context, req identitybroker.ReportScheduleRunRequest) {
	r.mu.Lock()
	req.SessionID = r.brokerSession
	r.mu.Unlock()
	if req.SessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), scheduledRunReportTimeout)
	defer cancel()
	if err := r.svc.cfg.IdentityBroker.ReportScheduleRun(ctx, req); err != nil {
		var code identitybroker.Code
		var brokerErr *identitybroker.Error
		if errors.As(err, &brokerErr) {
			code = brokerErr.Code
		}
		r.svc.cfg.Diagnostics.Log(context.WithoutCancel(ctx), port.LevelWarn, "scheduled run's report to the identity broker failed; its fire record still carries it",
			"session", string(r.id), "schedule", r.scheduleID, "broker_session", req.SessionID, "stage", string(req.Stage), "code", string(code))
	}
}
