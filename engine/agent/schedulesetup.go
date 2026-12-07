package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// schedulesetup.go asks a schedule's owner, in the conversation, to set up a
// schedule the agent just created (credentials-and-lifecycle.md, "Schedule
// setup"). A schedule's runs act for its owner only once the owner sets up its
// grant, with the owner's own access token, from the owner's client. So the
// Schedule tool, after a create, raises an ask through the ordinary ask spine
// and waits: the owner's client shows what would be authorized, sets the
// schedule up itself on approval, and then answers the ask. The verdict only
// reports the owner's answer. What the tool tells the model comes from reading
// the schedule's setup status again after the answer, never from the verdict,
// so no answer (an old client's approve, an automated resolver) can make the
// tool claim a schedule is set up when it is not.
//
// The model has no path to either step: the Schedule tool has no setup verb,
// the ask is answered only through the run's client controls, and setup
// needs the owner's access token, which the engine never holds.

// scheduleSetupAsking marks a tool whose Execute may ask the owner to set up a
// schedule (scheduleSetupAskerFromContext). timeExecute installs the asker only
// for these tools. Every marked tool must dispatch serially (ReadOnly false, or
// tool.DispatchSerial), because an own ask pauses the session and two own asks
// never surface at once.
type scheduleSetupAsking interface {
	asksScheduleSetup()
}

// scheduleSetupResumer settles a schedule-setup ask restored after a restart:
// the schedule exists, so the resumed call is never executed again; its result
// is what the schedule's setup status says now.
type scheduleSetupResumer interface {
	resumeScheduleSetup(ctx context.Context, call session.ToolCall, scope session.ScheduleSetupPendingScope, verdict session.ApprovalVerdict) session.ToolResult
}

// scheduleSetupAnswer is the owner's answer to a schedule-setup ask.
type scheduleSetupAnswer struct {
	// asked is false when no ask could be raised; the other fields are zero.
	asked bool
	// answered is false when the run was cancelled before the owner answered.
	answered bool
	verdict  session.ApprovalVerdict
}

// scheduleSetupAsker raises one schedule-setup ask and waits for its answer.
type scheduleSetupAsker func(ctx context.Context, scope session.ScheduleSetupPendingScope) scheduleSetupAnswer

type scheduleSetupAskerContextKey struct{}

// withScheduleSetupAsker returns a child context carrying asker. Unexported for
// the reason withSessionMode is: only timeExecute may install it, for a call the
// engine is executing on a run that can present the ask.
func withScheduleSetupAsker(ctx context.Context, asker scheduleSetupAsker) context.Context {
	return context.WithValue(ctx, scheduleSetupAskerContextKey{}, asker)
}

// scheduleSetupAskerFromContext returns the installed asker, or nil when no
// client can be asked: a child run, or a run whose transport cannot present the
// ask.
func scheduleSetupAskerFromContext(ctx context.Context) scheduleSetupAsker {
	asker, _ := ctx.Value(scheduleSetupAskerContextKey{}).(scheduleSetupAsker)
	return asker
}

// scheduleSetupAskerFor is the asker for call, or nil when this run has no
// owner's client to ask. A main run started by a transport that can present
// interactive authorization (the same gate as gateway sign-in,
// RunRequest.CanPresentAuthorization) can ask, on a headless deployment too:
// Deps.Interactive governs child asks, not the main run's client. A child and a
// run started by the scheduler or another non-interactive entry cannot: their
// schedule stays not set up, and its owner sets it up later from the schedule
// list.
func (e *Engine) scheduleSetupAskerFor(r *Run, sess *session.Session, turnIdx int, call session.ToolCall) scheduleSetupAsker {
	if r == nil || sess == nil || e.deps.Role != "" || !r.req.CanPresentAuthorization {
		return nil
	}
	return func(ctx context.Context, scope session.ScheduleSetupPendingScope) scheduleSetupAnswer {
		ask := session.PendingAsk{
			AskID:         r.issueAskID(sess.ID, sess.Counters.ToolCalls, call.ID),
			Tool:          call.Name,
			Args:          call.Args,
			Reason:        scheduleSetupAskReason(scope.Name),
			Call:          call.ID,
			Origin:        session.ApprovalOriginScheduleSetup,
			ScheduleSetup: &scope,
		}
		res, ok, paused := e.surfaceAsk(ctx, r, sess, turnIdx, ask)
		if !paused {
			return scheduleSetupAnswer{}
		}
		return scheduleSetupAnswer{asked: true, answered: ok, verdict: res.verdict}
	}
}

// scheduleSetupAskReason is the ask's reason, shown to the owner.
func scheduleSetupAskReason(name string) string {
	return fmt.Sprintf("The agent created the schedule %q. Its runs can act for you with your gateway tools only once your client sets it up; answering this ask does not set it up by itself.", name)
}

// scheduleSetupLine is the setup line the Schedule tool appends to a create's
// result. It reads the schedule's setup status, asks the owner when a client
// can be asked, and reports what the status says after the answer.
func (t *ScheduleTool) scheduleSetupLine(ctx context.Context, name string) string {
	reader, ok := t.mgr.(port.ScheduleSetupReader)
	if !ok {
		return ""
	}
	before, available, err := reader.ScheduleSetupStatus(ctx, name)
	if err != nil {
		return "setup: unknown; its setup status could not be read (" + err.Error() + "). " + scheduleSetupNotReadyAdvice
	}
	if !available {
		return ""
	}
	if before.State == port.ScheduleSetupSetUp {
		return "setup: set up."
	}
	asker := scheduleSetupAskerFromContext(ctx)
	if asker == nil {
		return "setup: not set up; it awaits its owner's approval, and no client is here to ask. " + scheduleSetupNotReadyAdvice
	}
	if before.Digest == "" {
		// Nothing the owner could approve exactly: setup needs the digest.
		return "setup: not set up; it awaits its owner's approval, and the server named no version to approve. " + scheduleSetupNotReadyAdvice
	}
	answer := asker(ctx, session.ScheduleSetupPendingScope{Name: name, Digest: before.Digest})
	if !answer.asked {
		return "setup: not set up; it awaits its owner's approval, and the owner could not be asked. " + scheduleSetupNotReadyAdvice
	}
	if !answer.answered {
		return "setup: not set up; the owner did not answer before the run stopped. " + scheduleSetupNotReadyAdvice
	}
	return t.scheduleSetupOutcome(context.WithoutCancel(ctx), name, before.Digest, answer.verdict)
}

// scheduleSetupOutcome reads name's setup status after the owner answered a
// setup ask for digest and renders what is true. The verdict only chooses the
// wording of a schedule that is not set up; the status alone says whether it is.
func (t *ScheduleTool) scheduleSetupOutcome(ctx context.Context, name, digest string, verdict session.ApprovalVerdict) string {
	reader, ok := t.mgr.(port.ScheduleSetupReader)
	if !ok {
		return "setup: unknown; this server no longer reports schedule setup. " + scheduleSetupNotReadyAdvice
	}
	after, available, err := reader.ScheduleSetupStatus(ctx, name)
	switch {
	case errors.Is(err, port.ErrScheduleNotFound):
		return "setup: not set up; the schedule no longer exists."
	case err != nil:
		return "setup: unknown; its setup status could not be read (" + err.Error() + "). " + scheduleSetupNotReadyAdvice
	case !available:
		return "setup: unknown; this server no longer reports schedule setup. " + scheduleSetupNotReadyAdvice
	case after.State == port.ScheduleSetupSetUp && after.Digest == digest:
		return "setup: set up; its owner approved it, so its runs act for its owner with the gateway tools of the servers the owner had connected at setup. A server the owner had not connected is left out until they renew it."
	case after.State == port.ScheduleSetupSetUp:
		return "setup: set up, but the schedule changed after its owner was asked; it is set up as it is now."
	case verdict == session.VerdictDeny:
		return "setup: not set up; its owner declined. " + scheduleSetupNotReadyAdvice
	default:
		return "setup: not set up; its owner's approval did not complete its setup. " + scheduleSetupNotReadyAdvice
	}
}

// scheduleSetupNotReadyAdvice is the model-visible advice for a schedule that
// is not set up.
const scheduleSetupNotReadyAdvice = "Until its owner sets it up from the schedule list in their client, its runs have no gateway tools. Do not tell the user it is ready."

// resumeScheduleSetup settles a schedule-setup ask restored after a restart.
func (t *ScheduleTool) resumeScheduleSetup(ctx context.Context, call session.ToolCall, scope session.ScheduleSetupPendingScope, verdict session.ApprovalVerdict) session.ToolResult {
	return session.NewToolResult(call.ID, fmt.Sprintf("Schedule %q created.\n%s", scope.Name, t.scheduleSetupOutcome(ctx, scope.Name, scope.Digest, verdict)))
}

// asksScheduleSetup marks ScheduleTool as a scheduleSetupAsking tool. It is
// ReadOnly false, so it always dispatches serially.
func (*ScheduleTool) asksScheduleSetup() {}

// asksScheduleSetup forwards the base's marker, so a create passed through the
// plan-mode wrapper can still ask. The wrapper dispatches serially
// (DispatchSerialTool) for that reason.
func (*planAwareScheduleTool) asksScheduleSetup() {}

// DispatchSerialTool keeps the plan-mode wrapper out of the concurrent read
// batch: it reports ReadOnly true so plan mode advertises it, but its create
// may pause the session on the owner's setup ask.
func (*planAwareScheduleTool) DispatchSerialTool() {}

// resumeScheduleSetup forwards a restored schedule-setup ask to the base tool.
func (t *planAwareScheduleTool) resumeScheduleSetup(ctx context.Context, call session.ToolCall, scope session.ScheduleSetupPendingScope, verdict session.ApprovalVerdict) session.ToolResult {
	if base, ok := t.base.(scheduleSetupResumer); ok {
		return base.resumeScheduleSetup(ctx, call, scope, verdict)
	}
	return session.NewToolError(call.ID, "Schedule: this tool cannot report schedule setup")
}
