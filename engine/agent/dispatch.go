package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// parentMutatingCaller is an OPTIONAL interface a ReadOnly() tool may implement to
// declare that a SPECIFIC call will mutate the PARENT workspace (FIX C). A tool
// stays ReadOnly()==true so its read-only fan-out keeps batching in parallel, but a
// call for which MutatesParent reports true is excluded from the concurrent read
// batch (dispatch-serial, flushed alone via runOne) so its writes to the parent can
// never overlap a sibling parent Read/Grep/Glob — a torn read. A tool that does NOT
// implement this interface is wholly unaffected.
//
// SubagentTool returns true for a mode:"read-write" call when a writable engine or
// writable agent factory is wired: the child edits the parent tree in place during
// its run (no fork, no merge). ParallelTool returns true for a single-task
// first/judge call with the auto-merger wired, which merges the winning branch's
// fork diff into the parent at run end. This orders calls within one run only;
// the SerializingMerger mutex serializes merge-vs-merge across concurrent
// sessions/runs targeting the same workspace.
type parentMutatingCaller interface {
	MutatesParent(call session.ToolCall) bool
}

// readBatchable reports whether a call may join the concurrent read batch: it must
// be a known ReadOnly tool that does not request serial dispatch and whose this-call
// posture is NOT parent-mutating. A DispatchSerial tool or parent-mutating call
// (parentMutatingCaller.MutatesParent true) is excluded so it flushes alone via
// runOne, exactly like a mutating tool — see DispatchSerial and
// parentMutatingCaller.
func readBatchable(t tool.Tool, known bool, c session.ToolCall) bool {
	if !known || !t.ReadOnly() {
		return false
	}
	// Authorization requesters can park the run and therefore must use the serial
	// gate spine in runOne. This fail-safe exclusion does not rely on requesters
	// also implementing DispatchSerial.
	if _, requester := t.(tool.AuthorizationRequester); requester {
		return false
	}
	if _, serial := t.(tool.DispatchSerial); serial {
		return false
	}
	if pm, ok := t.(parentMutatingCaller); ok && pm.MutatesParent(c) {
		return false
	}
	return true
}

// dispatch executes a turn's tool calls and returns their results in the
// original call order, plus a cancelled flag set when ctx was cancelled (mid
// permission-await or mid-execution) so the loop can terminate as cancelled.
//
// Ordering contract (gauntlet #4, read-parallel / mutate-serial):
//   - This ordering is run-local: it applies among sibling calls in this dispatch;
//     shared state reached by concurrent runs still requires its own synchronization.
//   - Calls are processed in their original order, batched into maximal runs of
//     consecutive read-batchable tools (readBatchable: known ReadOnly, not
//     DispatchSerial, not parent-mutating-this-call).
//   - A read-only batch runs CONCURRENTLY (one goroutine per call).
//   - A mutating tool, a serial-dispatch read-only tool, or a read-only tool
//     whose THIS call mutates the parent (parentMutatingCaller) runs ALONE,
//     strictly serially, never overlapping.
//   - Permission "asks" are sequenced one at a time (we never ask for two at
//     once): a batch that contains an Ask is resolved call-by-call before the
//     read-only calls that follow it execute.
//
// Results are keyed by CallID and re-assembled in input order.
type dispatchPark struct {
	authorization session.ExternalAuthorization
	call          session.ToolCall
	deferred      []session.ToolCall
	requester     tool.AuthorizationRequester
	fatal         error
}

func (e *Engine) dispatch(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, calls []session.ToolCall) ([]session.ToolResult, *dispatchPark, bool) {
	results := make(map[session.ToolCallID]session.ToolResult, len(calls))

	// Enqueue timestamp: every call in this turn enters dispatch NOW, before any
	// batching or serialization. Queue time is (execution-start − this enqueue),
	// so a mutating call held behind an earlier serial tool (or a permission ask)
	// records the real wait it sat through — the coordinated-omission fix
	// (perf-observability §5 decision 2). A nil Clock leaves enqueue as the zero
	// time, and timeExecute then reports a 0 queue duration (guarded like took).
	var enqueue time.Time
	if e.deps.Clock != nil {
		enqueue = e.deps.Clock.Now()
	}

	i := 0
	for i < len(calls) {
		c := calls[i]
		t, known := e.lookupTool(r, c.Name)

		// Mutating (or unknown) tools flush alone, serially. The same run-local
		// barrier applies to a read-only DispatchSerial tool and to a read-only tool
		// whose THIS call will mutate the parent workspace (parentMutatingCaller, FIX
		// C): a writable Subagent or single-branch auto-merging Parallel call merges
		// its fork diff into the parent at run end, so it must NOT overlap a sibling
		// parent Read/Grep/Glob in the same concurrent batch (torn read). Such a call
		// flushes ALONE via runOne, restoring read-parallel/mutate-serial.
		if !readBatchable(t, known, c) {
			res, park, cancelled := e.runOne(ctx, r, sess, env, turnIdx, c, t, known, enqueue)
			if cancelled {
				return completedDispatchResults(calls[:i], results), nil, true
			}
			if park != nil {
				park.deferred = append([]session.ToolCall(nil), calls[i+1:]...)
				return orderedDispatchResults(calls[:i], results), park, false
			}
			results[c.ID] = res
			i++
			continue
		}

		// Gather the maximal run of consecutive read-batchable calls.
		j := i
		var batch []session.ToolCall
		for j < len(calls) {
			nc := calls[j]
			nt, ok := e.lookupTool(r, nc.Name)
			if !readBatchable(nt, ok, nc) {
				break
			}
			batch = append(batch, nc)
			j++
		}

		batchRes, cancelled := e.runReadBatch(ctx, r, sess, env, turnIdx, batch, enqueue)
		for id, res := range batchRes {
			results[id] = res
		}
		if cancelled {
			for _, remaining := range calls[j:] {
				e.openCard(r, turnIdx, remaining)
				result := session.NewToolError(remaining.ID, withheldResultText+": dispatch was cancelled before execution")
				e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(result)})
				results[remaining.ID] = result
			}
			return completedDispatchResults(calls, results), nil, true
		}
		i = j
	}

	// Re-assemble in original call order.
	ordered := make([]session.ToolResult, len(calls))
	for k, c := range calls {
		ordered[k] = results[c.ID]
	}
	return ordered, nil, false
}

func completedDispatchResults(calls []session.ToolCall, results map[session.ToolCallID]session.ToolResult) []session.ToolResult {
	ordered := make([]session.ToolResult, 0, len(results))
	for _, call := range calls {
		if result, ok := results[call.ID]; ok {
			ordered = append(ordered, result)
		}
	}
	return ordered
}

func orderedDispatchResults(calls []session.ToolCall, results map[session.ToolCallID]session.ToolResult) []session.ToolResult {
	ordered := make([]session.ToolResult, len(calls))
	for i, call := range calls {
		ordered[i] = results[call.ID]
	}
	return ordered
}

// permissionAuthorization binds a completed ordinary authorization to the exact
// call, environment revision, and policy decision that produced it. A later
// contextual-review wait may reuse an approved Ask only while this binding still
// compares equal; a newly required Ask must pass through authorizeDecision.
type permissionAuthorization struct {
	call            session.ToolCall
	env             session.EnvironmentRef
	decision        governance.PermissionDecision
	authority       session.Authority
	authorityBound  bool
	authorityExempt bool
	// Only a permission-specific review sets this; nil is distinct from revision 0.
	permissionReviewRevision *uint64
}

func (a permissionAuthorization) matches(call session.ToolCall, env session.EnvironmentRef) bool {
	return a.call.ID == call.ID && a.call.Name == call.Name && string(a.call.Args) == string(call.Args) && a.env == env
}

func (a permissionAuthorization) authorityStillValid(sess *session.Session, call session.ToolCall, env tool.Environment) bool {
	if !a.matches(call, env.Ref()) {
		return false
	}
	current, bound := sess.BoundAuthority()
	return bound == a.authorityBound && (!bound || reflect.DeepEqual(current, a.authority))
}

type readBatchPending struct {
	call       session.ToolCall
	t          tool.Tool
	auth       permissionAuthorization
	assessment *actionReviewAssessment
	record     executionRecord
	armGrant   bool
	available  bool
}

func closeActionAssessments(prepared []readBatchPending) {
	for i := range prepared {
		if prepared[i].assessment != nil {
			prepared[i].assessment.cancel()
			if prepared[i].assessment.action.close != nil {
				prepared[i].assessment.action.close()
			}
		}
	}
}

func (r *Run) recordCompletedActionUsage(ctx context.Context, sess *session.Session, prepared []readBatchPending) {
	for i := range prepared {
		assessment := prepared[i].assessment
		if assessment == nil || assessment.usageConsumed {
			continue
		}
		r.recordGuardrailUsageWhileActive(ctx, sess, assessment.usage)
		assessment.usageConsumed = true
	}
}

func closeInboundAssessment(assessment inboundAssessment) {
	if assessment.cancel != nil {
		assessment.cancel()
	}
	if assessment.close != nil {
		assessment.close()
	}
}

//nolint:gocyclo // Keep serial authorization and approval waits before review budgets, with shared cancellation cleanup.
func (e *Engine) prepareReadBatch(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, batch []session.ToolCall, out map[session.ToolCallID]session.ToolResult, opened *int) (prepared []readBatchPending, cancelled bool) {
	for _, c := range batch {
		c := c
		e.openCard(r, turnIdx, c)
		*opened++
		if sess.Mode == session.ModePlan && c.Name == presentPlanToolName {
			res, cancelled := e.surfacePlanAsk(ctx, r, sess, turnIdx, c, session.EvToolResultAvailable)
			if cancelled {
				return prepared, true
			}
			out[c.ID] = res
			continue
		}
		decision, auth, cancelled := e.authorizeBound(ctx, r, sess, env, turnIdx, c)
		if cancelled {
			return prepared, true
		}
		if decision.Effect == governance.Deny {
			out[c.ID] = denyResult(c, decision.Reason)
			e.publishToolResult(r, session.Event{Type: session.EvToolResultAvailable, Turn: turnIdx, ToolResult: ptr(out[c.ID])})
			continue
		}
		pre, herr := e.preHook(ctx, r, sess, turnIdx, c)
		if herr != nil {
			return prepared, true
		}
		if pre.blocked {
			out[c.ID] = session.NewToolError(c.ID, pre.msg)
			e.publishToolResult(r, session.Event{Type: session.EvToolResultAvailable, Turn: turnIdx, ToolResult: ptr(out[c.ID])})
			continue
		}
		if pre.askApproval {
			res, askCancelled, proceed := e.askHookApproval(ctx, r, sess, turnIdx, c, pre.msg, session.EvToolResultAvailable)
			if askCancelled {
				return prepared, true
			}
			if !proceed {
				out[c.ID] = res
				continue
			}
		}
		if string(pre.effective.Args) != string(c.Args) {
			decision, auth, cancelled = e.authorizeBound(ctx, r, sess, env, turnIdx, pre.effective)
			if cancelled {
				return prepared, true
			}
			if decision.Effect == governance.Deny {
				out[c.ID] = denyResult(pre.effective, decision.Reason)
				e.publishToolResult(r, session.Event{Type: session.EvToolResultAvailable, Turn: turnIdx, ToolResult: ptr(out[c.ID])})
				continue
			}
		}
		actualTool, known := e.lookupTool(r, pre.effective.Name)
		if !readBatchable(actualTool, known, pre.effective) {
			res := session.NewToolError(pre.effective.ID, "tool classification changed during contextual review preparation")
			out[pre.effective.ID] = res
			e.publishToolResult(r, session.Event{Type: session.EvToolResultAvailable, Turn: turnIdx, ToolResult: ptr(res)})
			continue
		}
		prepared = append(prepared, readBatchPending{call: pre.effective, t: actualTool, auth: auth})
	}
	return prepared, ctx.Err() != nil
}

// runReadBatch runs a batch of read-only tool calls concurrently. Permission and
// trusted mutation remain serial, reviewer calls fan out privately, decisions and
// asks drain in call order, and only then do approved tools execute concurrently.
func (e *Engine) runReadBatch(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, batch []session.ToolCall, enqueue time.Time) (out map[session.ToolCallID]session.ToolResult, cancelled bool) {
	out = make(map[session.ToolCallID]session.ToolResult, len(batch))
	// Availability stays live; canonical publication follows the same call order
	// as the session's recorded results, including cancellation close-out.
	defer func() {
		for _, result := range completedDispatchResults(batch, out) {
			e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(result)})
		}
	}()
	opened := 0
	defer func() {
		if !cancelled {
			return
		}
		for i, c := range batch {
			if _, ok := out[c.ID]; ok {
				continue
			}
			if i >= opened {
				e.openCard(r, turnIdx, c)
			}
			message := withheldResultText + ": dispatch was cancelled before execution"
			if sess.Mode == session.ModePlan && c.Name == presentPlanToolName {
				// Match Session's cancellation close-out for an interrupted plan ask.
				message = "tool call interrupted by cancellation"
			}
			res := session.NewToolError(c.ID, message)
			e.publishToolResult(r, session.Event{Type: session.EvToolResultAvailable, Turn: turnIdx, ToolResult: ptr(res)})
			out[c.ID] = res
		}
	}()
	prepared, cancelled := e.prepareReadBatch(ctx, r, sess, env, turnIdx, batch, out, &opened)
	if cancelled {
		return out, true
	}
	defer closeActionAssessments(prepared)

	// Human permission and pre-hook waits are complete. Prepare each sibling
	// serially, launching its private checker before preparing the next.
	e.fanOutReadBatchActionAssessments(ctx, r, sess, env, turnIdx, prepared)
	if ctx.Err() != nil {
		r.recordCompletedActionUsage(ctx, sess, prepared)
		return out, true
	}

	// Drain private assessments in original call order. This is the only phase that
	// records trajectory/details or surfaces action asks, so at most one ask is live.
	toRun := make([]readBatchPending, 0, len(prepared))
	for i := range prepared {
		p := &prepared[i]
		if p.assessment != nil {
			res, cancelled, proceed, armGrant := e.resolveActionAssessment(ctx, r, sess, env, turnIdx, p.call, &p.auth, *p.assessment, session.EvToolResultAvailable)
			p.assessment.action.close = nil
			p.assessment.usageConsumed = true
			if cancelled {
				r.recordCompletedActionUsage(ctx, sess, prepared[i+1:])
				return out, true
			}
			if !proceed {
				out[p.call.ID] = res
				continue
			}
			p.armGrant = armGrant
		}
		toRun = append(toRun, *p)
	}

	toRun, cancelled = e.clearReadBatchActions(ctx, r, sess, env, turnIdx, toRun, out)
	if cancelled {
		return out, true
	}

	toRun = e.admitReadBatchActions(r, turnIdx, toRun, out)
	if ctx.Err() != nil {
		return out, true
	}

	// Phase 2: execute, PostToolUse, repair, and inbound-review the cleared
	// read-only calls concurrently into private indexed records. The dispatcher
	// alone publishes completed clean results; workers never emit availability or
	// touch the recorder, aggregate, or release-ask state.
	completed := make(chan int, len(toRun))
	for i := range toRun {
		go func() {
			p := &toRun[i]
			p.record = e.executePrivate(ctx, r, sess, env, turnIdx, p.call, p.t, &p.auth, enqueue)
			completed <- i
		}()
	}
	e.publishCleanReadBatch(ctx, r, sess, env, turnIdx, toRun, completed)

	// Canonical results still drain only after every worker finishes.
	cancelled = e.drainReadBatch(ctx, r, sess, env, turnIdx, toRun, out)

	e.armReadBatchGrants(ctx, r, sess, env, toRun, out)
	return out, cancelled
}

// fanOutReadBatchActionAssessments starts every eligible private action review,
// then joins them before the ordered decision drain begins.
func (e *Engine) fanOutReadBatchActionAssessments(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, prepared []readBatchPending) {
	var reviewWG sync.WaitGroup
	for i := range prepared {
		if ctx.Err() != nil {
			break
		}
		p := &prepared[i]
		if r.reviewRoot == nil || r.reviewRoot.reviewer == nil {
			continue
		}
		if applies, _ := reviewPolicy(r.reviewRoot.reviewer, sess.Mode, p.call.Name, ReviewJobAction, false); applies {
			assessment := e.prepareActionAssessment(ctx, r, sess, env, p.call, false)
			p.assessment = &assessment
			reviewWG.Add(1)
			go func(a *actionReviewAssessment) {
				defer reviewWG.Done()
				assessAction(ctx, r, a)
			}(p.assessment)
		} else {
			e.startBackgroundActionReview(r, sess, env, turnIdx, p.call)
		}
	}
	reviewWG.Wait()
}

func (e *Engine) clearReadBatchActions(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, pending []readBatchPending, out map[session.ToolCallID]session.ToolResult) ([]readBatchPending, bool) {
	cleared := pending[:0]
	for _, p := range pending {
		if p.assessment != nil {
			allowed, askCancelled, reason := e.reauthorizeAction(ctx, r, sess, env, turnIdx, p.call, &p.auth)
			if askCancelled || ctx.Err() != nil {
				return cleared, true
			}
			if !allowed || !e.revalidateAuthorizedActionDependencies(ctx, r, sess, env, p.call.ID, p.assessment.action.dependencies) {
				if reason == "" {
					reason = "contextual guardrail binding became stale before execution"
				}
				res := session.NewToolError(p.call.ID, reason)
				out[p.call.ID] = res
				e.publishToolResult(r, session.Event{Type: session.EvToolResultAvailable, Turn: turnIdx, ToolResult: ptr(res)})
				continue
			}
		}
		cleared = append(cleared, p)
	}
	return cleared, false
}

// publishCleanReadBatch consumes every worker completion on the dispatcher
// goroutine. Workers only write their private record and send its index; this
// keeps publication and event sequencing serial without blocking on a sibling.
func (e *Engine) publishCleanReadBatch(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, pending []readBatchPending, completed <-chan int) {
	for range pending {
		i := <-completed
		p := &pending[i]
		if ctx.Err() != nil || inboundNeedsHold(p.record.assessment) {
			continue
		}
		// Non-held assessments have a final, non-asking inbound disposition.
		// Resolve it before publishing: principal revision changes can replace
		// even an otherwise clean payload with a synthetic safe error.
		// Even a clean early availability must leave usage in the private record
		// until the canonical dispatcher drain accounts for it in call order.
		assessment := p.record.assessment
		assessment.usage = session.AuxiliaryUsage{}
		result, _, originalReleased := e.resolveInbound(ctx, r, sess, env, turnIdx, p.call, p.record.result, assessment)
		// A stale binding can withhold a clean assessment. Do not let a
		// PostToolUse annotation quote the unreleased original in that case.
		if originalReleased {
			for _, event := range p.record.postEvents {
				e.emit(r, event)
			}
		}
		p.record.result = result
		p.record.postEvents = nil // the canonical drain must not replay annotations
		e.publishToolResult(r, session.Event{Type: session.EvToolResultAvailable, Turn: turnIdx, ToolResult: ptr(result)})
		p.available = true
	}
}

// drainReadBatch resolves held decisions serially and commits canonical results
// in model-call order, including cancellation replacements for prior availability.
func (e *Engine) drainReadBatch(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, pending []readBatchPending, out map[session.ToolCallID]session.ToolResult) (cancelled bool) {
	for i := range pending {
		p := &pending[i]
		r.recordCompleteAuxiliaryUsageWhileActive(sess, p.record.auxiliaryUsage)
		r.drainPendingAuxiliaryUsage(sess)
		if p.available {
			r.recordGuardrailUsageWhileActive(ctx, sess, p.record.assessment.usage)
		}
		var result session.ToolResult
		var originalReleased bool
		if cancelled || ctx.Err() != nil {
			cancelled = true
			// Clean early availability is accounted for above; unresolved
			// assessments still return their usage on cancellation.
			if !p.available {
				r.recordGuardrailUsageWhileActive(ctx, sess, p.record.assessment.usage)
			}
			// resolveInbound may already have closed a clean result; successful
			// evidence preparation wraps Close in sync.Once.
			closeInboundAssessment(p.record.assessment)
			if p.record.assessment.request.ReviewID != "" {
				key := heldResultKey{reviewID: p.record.assessment.request.ReviewID, session: sess.ID, call: p.call.ID, env: env.Ref()}
				r.reviewRoot.dropHeld(key)
			}
			result = session.NewToolError(p.call.ID, withheldResultText+": batch release was cancelled")
			p.record.result = session.ToolResult{}
			p.record.postEvents = nil
		} else if p.available {
			result = p.record.result
		} else {
			result, cancelled, originalReleased = e.resolveInbound(ctx, r, sess, env, turnIdx, p.call, p.record.result, p.record.assessment)
			if cancelled {
				p.record.result = session.ToolResult{}
				p.record.postEvents = nil
			}
		}
		// A held result becomes displayable only after resolveInbound returns its
		// release or synthetic withholding decision. Clean results were published
		// on completion and must not be published twice.
		e.finalizeToolResult(r, sess, turnIdx, p.call, p.record, result, !p.available, originalReleased, false)
		if !result.IsError && !cancelled && r.instructionScopes != nil {
			r.noteInstructionTargets(env.Workspace().Root(), p.call)
		}
		out[p.call.ID] = result
	}
	return cancelled
}

func (e *Engine) admitReadBatchActions(r *Run, turnIdx int, pending []readBatchPending, out map[session.ToolCallID]session.ToolResult) []readBatchPending {
	// Final admission is the principal-revision linearization point for every
	// reviewed sibling, including repeat-grant hits. Do not hold the root mutex over
	// tool execution: once this short admission succeeds the action is in flight;
	// a steer committed before admission rejects it, while a later steer is not a
	// retroactive cancellation.
	admitted := pending[:0]
	for _, p := range pending {
		var actionRevision *uint64
		if p.assessment != nil {
			actionRevision = &p.assessment.action.principalRevision
		}
		if !r.reviewRoot.admitPrincipalRevisions(actionRevision, p.auth.permissionReviewRevision) {
			res := session.NewToolError(p.call.ID, "contextual guardrail review context changed before execution; retry the action for a fresh assessment")
			out[p.call.ID] = res
			e.publishToolResult(r, session.Event{Type: session.EvToolResultAvailable, Turn: turnIdx, ToolResult: ptr(res)})
			continue
		}
		admitted = append(admitted, p)
	}
	return admitted
}

func (e *Engine) armReadBatchGrants(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, pending []readBatchPending, results map[session.ToolCallID]session.ToolResult) {
	if r.reviewRoot == nil || r.reviewRoot.reviewer == nil {
		return
	}
	issuer, hasIssuer := r.reviewRoot.reviewer.(ReviewGrantStore)
	for _, p := range pending {
		if p.armGrant && p.assessment != nil {
			e.armPostActionGrant(ctx, r, sess, env, p.call, p.assessment.action.repeat, p.assessment.action.principalRevision, issuer, hasIssuer, results[p.call.ID], nil, false)
		}
	}
}

// resumeAbortedSiblingMessage is the synthetic error result text recorded for a
// tool call on the trailing assistant message that the awaiting re-entry will NOT
// dispatch (a sibling of the pending call, or — Q4 — the pending call itself when
// it was a SURFACED-child ask whose child run did not survive the restart). It is
// the closeOutInterruptedTurn analogue for the awaiting seam: model-facing replayed
// history, so it must accurately state why the call never got a real result and
// never claim a user action that did not happen.
const resumeAbortedSiblingMessage = "tool call aborted: the run was resumed at a different pending approval after restart; this sibling call's verdict was lost"

// Q4 (surfaced child asks) — VERIFIED no PendingAsk marker field needed. A SURFACED
// child ask never sets the PARENT session's pending: only the CHILD session's own
// loop calls PauseForApproval, while the parent stays StateRunning inside the
// delegation tool call. The server persists (and resumes via Approve) only top-level
// registered runs, so a restored StateAwaiting session ALWAYS holds a parent-OWN ask.
// The honest close-out for a surfaced-child resume is therefore
// structurally unreachable through this seam; if a future change ever persisted a
// surfaced-child ask onto a parent, it would close out here as an ordinary unanswered
// sibling (resumeAbortedSiblingMessage). There is no surfaced-marker field.

// driveFromAwaiting is the body of the awaiting-only run-entry seam (ResumeApproval).
// It re-enters the loop AT the parked ask: it applies verdict to the pending tool
// call EXACTLY ONCE, closes out every OTHER unanswered tool call on the trailing
// assistant message as a synthetic aborted error result (so the replayed history has
// no dangling tool_use — provider-valid, ValidateToolPairing passes), records ONE
// ordered RecordToolResults slice (pending result + synthetic siblings) in ToolCalls
// order, saves, then continues the SHARED runLoop to completion.
//
// Exactly-once discipline: the pending call is resolved through the SAME
// post-authorize tail runOne uses after a verdict (deny → denyResult; allow →
// preHook + execute, so PostToolUse hooks + the audit recorder + EvToolResult fire
// identically; allow-always → also Policy.Learn). The sibling calls are NEVER
// dispatched (their verdicts were lost with the dead process) — they are closed out,
// not re-run. No call on the trailing assistant message is dispatched twice.
func (e *Engine) driveFromAwaiting(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, askID string, verdict session.ApprovalVerdict) {
	// Step 0: the run-open signal, exactly like drive's Step 0a, so telemetry
	// adapters open a span/counter for the resumed run.
	e.emit(r, session.Event{Type: session.EvSessionInit})
	// Revocation runs before the pending call is located: it may drop messages.
	r.resumedRun = true
	e.initRunInstructions(ctx, r, sess, env)
	noteOpenTurnInstructionTargets(r, sess, env)

	// Step 1: guard. The session MUST be awaiting and the pending ask MUST match the
	// askID we were asked to resume; a mismatch ends the run as StopError (never a
	// silent clean complete) so a stale/duplicate Approve cannot drive an unexpected
	// session to a clean terminal or execute the wrong call.
	ask, ok := sess.PendingAsk()
	if !ok {
		e.terminate(ctx, r, sess, session.StopError, "", session.Usage{},
			fmt.Errorf("%w: not in StateAwaiting", ErrNotAwaiting), false)
		return
	}
	if ask.AskID != askID {
		e.terminate(ctx, r, sess, session.StopError, "", session.Usage{},
			fmt.Errorf("%w: pending ask %q does not match requested %q", ErrNotAwaiting, ask.AskID, askID), false)
		return
	}

	// Locate the trailing assistant message (it carries the pending tool call plus
	// any unanswered siblings) and the pending call within it. The pending call's
	// args come from the trailing assistant message (the verbatim call the model
	// emitted), NOT from the ask (which clamps/redacts for surfacing).
	lastAssistant, pendingIdx, ok := locatePendingCall(sess.Conversation.Messages, ask)
	if !ok {
		e.terminate(ctx, r, sess, session.StopError, "", session.Usage{},
			fmt.Errorf("%w: pending tool call not found on the trailing assistant message", ErrNotAwaiting), false)
		return
	}
	msgs := sess.Conversation.Messages
	calls := msgs[lastAssistant].ToolCalls
	turnIdx := sess.Counters.Turns - 1

	// Step 2: leave StateAwaiting via the awaiting-only ResumeWith seam (clears
	// pending, preserves Counters/Usage). This is the SAME seam the live loop calls
	// in authorize; it is NOT resetToIdle (which would zero Counters + clear pending).
	if _, err := sess.ResumeWith(); err != nil {
		e.terminate(ctx, r, sess, session.StopError, "", session.Usage{},
			fmt.Errorf("agent: resume awaiting: %w", err), false)
		return
	}

	answered := make(map[session.ToolCallID]struct{})
	for _, m := range msgs[lastAssistant+1:] {
		if m.Role == session.RoleTool && m.ToolResult != nil {
			answered[m.ToolResult.CallID] = struct{}{}
		}
	}

	// Step 3: resolve the pending call EXACTLY ONCE through the verdict. A cancelled
	// ctx mid-resolution (cancelled=true) ends the run as cancelled, executing nothing
	// further.
	pendingResult, park, cancelled := e.resolvePendingCall(ctx, r, sess, env, turnIdx, calls[pendingIdx], ask, verdict)
	if cancelled {
		e.terminate(ctx, r, sess, session.StopCancelled, "", session.Usage{}, nil, false)
		return
	}
	if park != nil {
		var completed []session.ToolResult
		for _, call := range calls[:pendingIdx] {
			if _, done := answered[call.ID]; done {
				continue
			}
			result := session.NewToolError(call.ID, "tool call completed before process loss, but its result was not durably recorded")
			e.openCard(r, turnIdx, call)
			e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(result)})
			completed = append(completed, result)
		}
		park.deferred = append([]session.ToolCall(nil), calls[pendingIdx+1:]...)
		outcome := e.parkAuthorization(ctx, r, sess, turnIdx, park, completed)
		switch {
		case outcome.cancelled:
			e.terminate(ctx, r, sess, session.StopCancelled, "", session.Usage{}, nil, false)
			return
		case outcome.fatal != nil:
			e.terminate(ctx, r, sess, session.StopError, "", session.Usage{}, outcome.fatal, false)
			return
		case outcome.parked:
			return
		}
		if err := sess.RecordToolResults(outcome.results); err != nil {
			e.terminate(ctx, r, sess, session.StopError, "", session.Usage{}, err, false)
			return
		}
		e.save(ctx, r, sess)
		e.runLoop(ctx, r, sess, env, session.Usage{}, "", false)
		return
	}

	// Step 4: assemble the ONE ordered RecordToolResults slice. For each tool call on
	// the trailing assistant message not already answered: the pending call gets its
	// real result; every other gets a synthetic aborted error (verdict lost with the
	// dead process — close out, do NOT re-dispatch). Already-answered calls (a
	// partially-dispatched turn) keep their recorded result and are skipped. Order
	// follows ToolCalls, so the recorded tool messages pair 1:1 with the assistant's
	// calls and ValidateToolPairing passes.
	var toRecord []session.ToolResult
	for i, c := range calls {
		if _, done := answered[c.ID]; done {
			continue
		}
		if i == pendingIdx {
			toRecord = append(toRecord, pendingResult)
			continue
		}
		sibling := session.NewToolError(c.ID, resumeAbortedSiblingMessage)
		e.openCard(r, turnIdx, c)
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(sibling)})
		toRecord = append(toRecord, sibling)
	}
	if err := sess.RecordToolResults(toRecord); err != nil {
		e.terminate(ctx, r, sess, session.StopError, "", session.Usage{}, err, false)
		return
	}
	e.save(ctx, r, sess)

	// Step 5: continue the SHARED loop. total seeds zero (the verdict resolution
	// recorded no model usage; the budget brake reads the persisted cumulative
	// sess.Usage directly). lastText seeds empty (the prior assistant text, if any,
	// is in history and replays).
	e.runLoop(ctx, r, sess, env, session.Usage{}, "", false)
}

// pendingCallID picks the tool call id the pending ask refers to. The ask does not
// carry the call id directly, but on a well-formed awaiting turn the trailing
// assistant message's calls and the ask agree on Tool; when exactly one call
// matches the ask's Tool that call's id is authoritative. With multiple same-named
// calls the caller falls back to the Tool match (first wins) — a benign ambiguity:
// the multi-tool gate test parks on a UNIQUELY-named middle call, the real shape.
func pendingCallID(ask session.PendingAsk, calls []session.ToolCall) string {
	var match string
	n := 0
	for _, c := range calls {
		if c.Name == ask.Tool {
			match = string(c.ID)
			n++
		}
	}
	if n == 1 {
		return match
	}
	return ""
}

// locatePendingCall finds the trailing assistant message and the index of the
// pending tool call within it for the awaiting re-entry. It returns the trailing
// assistant message index, the pending call's index in that message's ToolCalls, and
// ok=false when there is no trailing assistant message or no call matching the ask.
// The ask's recorded call ID is authoritative when it names a call there; an ask
// that records none falls back to the call-id heuristic (a single same-named call
// is authoritative), then to the first Tool match. That last fallback is
// ambiguous for several same-named calls, such as two Schedule creates in one
// message, so asks that can share a message with same-named calls record Call.
func locatePendingCall(msgs []session.Message, ask session.PendingAsk) (lastAssistant, pendingIdx int, ok bool) {
	lastAssistant = -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == session.RoleAssistant {
			lastAssistant = i
			break
		}
	}
	if lastAssistant < 0 {
		return -1, -1, false
	}
	calls := msgs[lastAssistant].ToolCalls
	pendingIdx = -1
	if ask.Call != "" {
		for i, c := range calls {
			if c.ID == ask.Call {
				return lastAssistant, i, true
			}
		}
	}
	if id := pendingCallID(ask, calls); id != "" {
		for i, c := range calls {
			if string(c.ID) == id {
				pendingIdx = i
				break
			}
		}
	}
	if pendingIdx < 0 {
		for i, c := range calls {
			if c.Name == ask.Tool {
				pendingIdx = i
				break
			}
		}
	}
	if pendingIdx < 0 {
		return -1, -1, false
	}
	return lastAssistant, pendingIdx, true
}

func validatePendingApproval(ask session.PendingAsk) error {
	switch ask.Origin {
	case session.ApprovalOriginPermission, session.ApprovalOriginPlan:
		if ask.Guardrail != nil {
			return fmt.Errorf("origin %q cannot carry guardrail scope", ask.Origin)
		}
		if ask.ScheduleSetup != nil {
			return fmt.Errorf("origin %q cannot carry schedule setup scope", ask.Origin)
		}
		return nil
	case session.ApprovalOriginScheduleSetup:
		if ask.Guardrail != nil {
			return fmt.Errorf("origin %q cannot carry guardrail scope", ask.Origin)
		}
		if ask.ScheduleSetup == nil || ask.ScheduleSetup.Name == "" || ask.ScheduleSetup.Digest == "" {
			return errors.New("schedule setup approval is missing its schedule")
		}
		return nil
	case session.ApprovalOriginHookGuardrail:
		if ask.Guardrail == nil {
			return errors.New("hook guardrail approval is missing its scope")
		}
		if ask.ScheduleSetup != nil {
			return fmt.Errorf("origin %q cannot carry schedule setup scope", ask.Origin)
		}
		if ask.Guardrail.Kind != session.GuardrailApprovalAction && ask.Guardrail.Kind != session.GuardrailApprovalResultRelease {
			return fmt.Errorf("unsupported guardrail approval kind %q", ask.Guardrail.Kind)
		}
		return nil
	default:
		return fmt.Errorf("unknown approval origin %q", ask.Origin)
	}
}

func (e *Engine) rejectUnresumableApproval(r *Run, turnIdx int, call session.ToolCall, ask session.PendingAsk) (session.ToolResult, bool) {
	if err := validatePendingApproval(ask); err != nil {
		e.openCard(r, turnIdx, call)
		res := session.NewToolError(call.ID, "approval unresolved: "+err.Error())
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, true
	}
	if ask.Origin == session.ApprovalOriginHookGuardrail && ask.Guardrail.Kind == session.GuardrailApprovalResultRelease {
		e.openCard(r, turnIdx, call)
		res := session.NewToolError(call.ID, withheldResultText+": held result was lost across process restart")
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, true
	}
	return session.ToolResult{}, false
}

// resolvePendingCall applies verdict to the pending tool call EXACTLY ONCE and
// returns its result, plus cancelled=true if ctx was cancelled mid-resolution. Deny
// synthesizes a deny result (the tool is NOT run); AllowOnce/AllowAlways run the call
// through the SAME post-authorize tail runOne uses (preHook + execute, so PostToolUse
// hooks + the audit recorder + EvToolResult fire identically); AllowAlways also
// Learns a per-session rule for FUTURE calls (the permstore is in-memory; the rule
// covers later calls in THIS resumed run, and the logged allow-always verdict is
// replayed into a fresh permstore on a later resume). The card is opened before
// the gate/result (the "ToolCall card before the gate" invariant) on every branch.
//
//nolint:gocyclo // Resume keeps origin validation, reauthorization, review, and exact-once execution in one auditable path.
func (e *Engine) resolvePendingCall(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, pendingCall session.ToolCall, ask session.PendingAsk, verdict session.ApprovalVerdict) (session.ToolResult, *dispatchPark, bool) {
	if !validApprovalVerdict(verdict) {
		return session.NewToolError(pendingCall.ID, "approval verdict is invalid; the protected tool was not executed"), nil, false
	}
	if res, rejected := e.rejectUnresumableApproval(r, turnIdx, pendingCall, ask); rejected {
		return res, nil, false
	}
	// Record the resolved verdict on the event stream (the resume-from-awaiting
	// twin of the authorize emit) so the durable EventLog captures the approval
	// record on the resume path too. Tool NAME + verdict string + askID + the
	// opaque gated call id only — no raw args, no deny-reason body (gauntlet #7).
	// AllowAlways mirrors the verdict, not the policy outcome.
	e.emit(r, session.Event{Type: session.EvApproval, Turn: turnIdx, Approval: &session.ApprovalPayload{
		AskID:       ask.AskID,
		Verdict:     session.VerdictString(verdict),
		Tool:        pendingCall.Name,
		Call:        pendingCall.ID,
		AllowAlways: verdict == session.VerdictAllowAlways,
		Origin:      ask.Origin,
	}})
	recordValidatedApproval(r, sess.ID, ask, verdict)
	if ask.Origin == session.ApprovalOriginScheduleSetup {
		return e.resumeScheduleSetupCall(ctx, r, sess, turnIdx, pendingCall, ask, verdict), nil, false
	}
	if verdict == session.VerdictDeny {
		// PLAN-ORIGINATED resume deny (issue #206): a cross-process resumed plan ask
		// denied via ResumeApproval must ALSO set r.planIterateRequested so the
		// resumed run terminates StopPlanIterate at runLoop's EARLY check (the live
		// path sets it in surfacePlanAsk's deny branch). The serialized
		// PlanOriginated marker is the durable signal that this was a plan ask.
		if ask.Origin == session.ApprovalOriginPlan {
			r.planIterateRequested = true
		}
		e.openCard(r, turnIdx, pendingCall)
		res := denyResult(pendingCall, fmt.Sprintf("denied by user: %s", ask.Reason))
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, nil, false
	}
	if verdict == session.VerdictAllowAlways && ask.Origin == session.ApprovalOriginPermission {
		e.deps.Policy.Learn(sess.ID, pendingCall)
	}
	t, known := e.lookupTool(r, pendingCall.Name)
	e.openCard(r, turnIdx, pendingCall)
	if !known {
		res := unavailableOrUnknownToolResult(sess, pendingCall)
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, nil, false
	}
	// HOOK-ORIGINATED resume: a hook-blocked call that the human authorized
	// while parked AWAITING must EXECUTE WITHOUT re-running the PreToolUse hook —
	// re-running it would re-block (re-ask), and a fresh process has no in-memory
	// waiver to short-circuit it. The serialized HookOriginated marker is the only
	// durable signal that this exact blocked call was already approved, so on Allow we
	// skip preHook and execute directly (a deny was handled above). This mirrors
	// askHookApproval's live-path allow tail.
	if ask.Origin == session.ApprovalOriginHookGuardrail {
		if ask.Guardrail == nil || ask.Guardrail.ReviewID != "" {
			res := session.NewToolError(pendingCall.ID, "contextual guardrail approval state is unavailable; the action must be reviewed again")
			e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
			return res, nil, false
		}
		decision, auth, cancelled := e.authorizeBound(ctx, r, sess, env, turnIdx, pendingCall)
		if cancelled {
			return session.ToolResult{}, nil, true
		}
		if decision.Effect == governance.Deny {
			res := denyResult(pendingCall, decision.Reason)
			e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
			return res, nil, false
		}
		var enqueue time.Time
		if e.deps.Clock != nil {
			enqueue = e.deps.Clock.Now()
		}
		if res, park, cancelled, proceed := e.reviewAction(ctx, r, sess, env, turnIdx, pendingCall, &auth, t, enqueue); !proceed {
			return res, park, cancelled
		}
		return e.postPreToolUse(ctx, r, sess, env, turnIdx, pendingCall, t, &auth, enqueue)
	}

	// PLAN-ORIGINATED resume (issue #206, Wave 2): a plan-approval ask that the
	// human authorized while parked AWAITING must NOT re-present the plan or run any
	// tool — the serialized PlanOriginated marker is the durable signal that this
	// PresentPlan call was already approved. On Allow we synthesize the allow result
	// (mirroring surfacePlanAsk's live-path allow tail) and set r.planApprovedTarget
	// (AllowOnce→ModeDefault, AllowAlways→ModeAccept); driveFromAwaiting's subsequent
	// runLoop sees planApprovedTarget != "" at its early check and terminates with
	// StopPlanApproved, and terminateComplete flips the session mode at the boundary.
	// A deny was handled by the deny arm above (it sets r.planIterateRequested so the
	// resumed run terminates StopPlanIterate). We do NOT re-run preHook (the human
	// already authorized this plan; PresentPlan is signalling-only, so there is
	// nothing to execute). This mirrors surfacePlanAsk's live-path allow tail.
	if ask.Origin == session.ApprovalOriginPlan {
		r.planApprovedTarget = planApprovedTargetForVerdict(verdict)
		res := session.NewToolResult(pendingCall.ID, "plan approved by operator: proceeding to execution")
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, nil, false
	}

	pre, herr := e.preHook(ctx, r, sess, turnIdx, pendingCall)
	if herr != nil {
		return session.ToolResult{}, nil, true // ctx cancelled while running the hook
	}
	if pre.blocked {
		res := session.NewToolError(pendingCall.ID, pre.msg)
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, nil, false
	}
	// A non-hook-originated (policy) ask cannot itself yield an askable hook block on
	// resume: a re-run preHook here that wanted to ask would have nowhere to surface
	// (the run is already mid-resume). Treat an askApproval refinement as a terminal
	// block on this path (fail-safe) so the resumed call never silently runs unasked.
	if pre.askApproval {
		res := session.NewToolError(pendingCall.ID, pre.msg)
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, nil, false
	}
	auth, denied, allowed := e.reauthorizeApprovedCall(ctx, r, sess, env, turnIdx, pendingCall, true)
	if !allowed {
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(denied)})
		return denied, nil, false
	}
	if string(pre.effective.Args) != string(pendingCall.Args) {
		auth, denied, allowed = e.reauthorizeApprovedCall(ctx, r, sess, env, turnIdx, pre.effective, false)
		if !allowed {
			e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(denied)})
			return denied, nil, false
		}
	}
	var enqueue time.Time
	if e.deps.Clock != nil {
		enqueue = e.deps.Clock.Now()
	}
	if res, park, cancelled, proceed := e.reviewAction(ctx, r, sess, env, turnIdx, pre.effective, &auth, t, enqueue); !proceed {
		return res, park, cancelled
	}
	return e.postPreToolUse(ctx, r, sess, env, turnIdx, pre.effective, t, &auth, enqueue)
}

// resumeScheduleSetupCall settles a schedule-setup ask restored after a
// restart. The ask was raised after the Schedule tool created the schedule, so
// the call is never executed again, whatever the verdict: its result is the
// schedule's setup status now (scheduleSetupResumer). The result takes the
// live call's tail: the PostToolUse hook, repair, the tool-call recorder, and
// the result events.
func (e *Engine) resumeScheduleSetupCall(ctx context.Context, r *Run, sess *session.Session, turnIdx int, call session.ToolCall, ask session.PendingAsk, verdict session.ApprovalVerdict) session.ToolResult {
	e.openCard(r, turnIdx, call)
	var res session.ToolResult
	t, known := e.lookupTool(r, call.Name)
	if resumer, ok := t.(scheduleSetupResumer); known && ok {
		// The owner answered, so, as on the live path, a cancelled run still
		// reads and reports the setup status rather than an error.
		res = resumer.resumeScheduleSetup(context.WithoutCancel(ctx), call, *ask.ScheduleSetup, verdict)
	} else {
		res = session.NewToolError(call.ID, fmt.Sprintf("Schedule %q was created, but its setup cannot be reported after the restart; it may not be set up. Its owner can check it in the schedule list.", ask.ScheduleSetup.Name))
	}
	res, postEvents := e.postHook(ctx, sess, turnIdx, call, res)
	res = session.RepairToolResult(res)
	// Inbound assessment and background review are left out on purpose: they
	// screen untrusted tool output, and this result is engine-written text
	// around the schedule name the model's own create named, read from the
	// host's schedule store, never content from outside the harness.
	e.finalizeToolResult(r, sess, turnIdx, call, executionRecord{result: res, postEvents: postEvents}, res, ctx.Err() == nil, true, true)
	return res
}

func unavailableOrUnknownToolResult(sess *session.Session, call session.ToolCall) session.ToolResult {
	if authority, bound := sess.BoundAuthority(); strings.HasPrefix(call.Name, "mcp__") && bound && authority.CapabilitySet.AllowsTool(call.Name) {
		return session.NewToolError(call.ID, "tool is currently unavailable; do not retry unless the catalog changes")
	}
	return session.NewToolError(call.ID, fmt.Sprintf("unknown tool %q", call.Name))
}

// runOne handles a single (mutating or unknown) tool call serially: authorize,
// pre-hook, execute, post-hook. It returns the result and a cancelled flag.
func (e *Engine) runOne(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, c session.ToolCall, t tool.Tool, known bool, enqueue time.Time) (session.ToolResult, *dispatchPark, bool) {
	if !known {
		// Open a card for the unknown tool BEFORE its error result, exactly like the
		// known-tool path opens one before the gate. A client (ACP/mecatui) keys a
		// tool.result update to a prior tool.call card; without an open card the failure
		// for a tool_call the client never saw is droppable (the "ToolCall card before
		// the gate" invariant). The card carries the unknown name + args so the client
		// can render it and then mark it failed when the error result arrives.
		e.openCard(r, turnIdx, c)
		res := unavailableOrUnknownToolResult(sess, c)
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, nil, false
	}

	// Open the tool card BEFORE the permission/hook gate so any synthesized failure
	// (a deny result or a PreToolUse veto) lands on a card the client has already
	// seen.
	e.openCard(r, turnIdx, c)

	// Plan-approval gate (issue #206): in plan mode a PresentPlan call is
	// intercepted by name BEFORE the permission/hook gate and surfaced as a
	// plan-approval ask. PresentPlan is read-only so it normally batches in
	// runReadBatch Phase 1; this runOne branch is the defensive mirror so a
	// PresentPlan call flushed alone (or alongside a mutating sibling) is sequenced
	// correctly and never reaches authorize/execute. Outside plan mode the branch
	// is inert (the tool is invisible via Catalog.Available).
	if sess.Mode == session.ModePlan && c.Name == presentPlanToolName {
		res, cancelled := e.surfacePlanAsk(ctx, r, sess, turnIdx, c, session.EvToolResult)
		return res, nil, cancelled
	}

	decision, auth, cancelled := e.authorizeBound(ctx, r, sess, env, turnIdx, c)
	if cancelled {
		return session.ToolResult{}, nil, true
	}
	if decision.Effect == governance.Deny {
		res := denyResult(c, decision.Reason)
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, nil, false
	}

	pre, herr := e.preHook(ctx, r, sess, turnIdx, c)
	if herr != nil {
		return session.ToolResult{}, nil, true
	}
	if pre.blocked {
		res := session.NewToolError(c.ID, pre.msg)
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, nil, false
	}
	if pre.askApproval {
		res, askCancelled, proceed := e.askHookApproval(ctx, r, sess, turnIdx, c, pre.msg, session.EvToolResult)
		if askCancelled || !proceed {
			return res, nil, askCancelled
		}
	}

	// A trusted mutation runs once, then every deterministic gate is evaluated on
	// the byte-exact effective call. Unchanged calls do not incur a duplicate ask.
	if string(pre.effective.Args) != string(c.Args) {
		decision, auth, cancelled = e.authorizeBound(ctx, r, sess, env, turnIdx, pre.effective)
		if cancelled {
			return session.ToolResult{}, nil, true
		}
		if decision.Effect == governance.Deny {
			res := denyResult(pre.effective, decision.Reason)
			e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
			return res, nil, false
		}
	}
	if res, park, cancelled, proceed := e.reviewAction(ctx, r, sess, env, turnIdx, pre.effective, &auth, t, enqueue); !proceed {
		return res, park, cancelled
	}
	return e.postPreToolUse(ctx, r, sess, env, turnIdx, pre.effective, t, &auth, enqueue)
}

// postPreToolUse owns the authorization gate after ordinary permission and
// PreToolUse have admitted the exact effective call.
func (e *Engine) postPreToolUse(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, c session.ToolCall, t tool.Tool, auth *permissionAuthorization, enqueue time.Time) (session.ToolResult, *dispatchPark, bool) {
	if auth == nil || !auth.authorityStillValid(sess, c, env) {
		res := session.NewToolError(c.ID, "tool was not executed: authority binding changed after admission")
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
		return res, nil, false
	}
	if requester, ok := t.(tool.AuthorizationRequester); ok {
		if !r.req.CanPresentAuthorization || e.deps.Role != "" {
			res := session.NewToolError(c.ID, "external authorization cannot be presented by this run")
			e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(res)})
			return res, nil, false
		}
		authorization, required, err := requester.RequestAuthorization(ctx, c)
		if ctx.Err() != nil {
			if authorization != (session.ExternalAuthorization{}) {
				if abortErr := abortAuthorization(ctx, &dispatchPark{authorization: authorization, requester: requester}); abortErr != nil {
					return session.ToolResult{}, &dispatchPark{call: c, fatal: fmt.Errorf("abort cancelled external authorization: %w", abortErr)}, false
				}
			}
			return session.ToolResult{}, nil, true
		}
		if err != nil {
			if authorization != (session.ExternalAuthorization{}) {
				err = errors.Join(err, abortAuthorization(ctx, &dispatchPark{authorization: authorization, requester: requester}))
			}
			return session.ToolResult{}, &dispatchPark{
				call:  c,
				fatal: fmt.Errorf("request external authorization: %w", err),
			}, false
		}
		if required {
			return session.ToolResult{}, &dispatchPark{authorization: authorization, call: c, requester: requester}, false
		}
	}
	res, cancelled := e.execute(ctx, r, sess, env, turnIdx, c, t, auth, enqueue)
	return res, nil, cancelled
}

// surfaceAsk is the shared SPINE both ask sites (authorize's policy ask and
// askHookApproval's guardrail ask) run: register the resolution channel BEFORE
// pausing/emitting (so a racing Approve can't be lost) → PauseForApproval (with
// discard-on-err) → emit EvPermissionAsk → await the verdict → ResumeWith → emit the
// resolved EvApproval. The caller supplies the fully-built PendingAsk (each site owns
// its own provenance bits — ConfiguredAsk/FlooredConfiguredAllow vs HookOriginated)
// and keeps only its verdict→action tail.
//
// Returns: the awaited verdictResult; ok=false when ctx was cancelled while awaiting
// (the caller terminates the call as cancelled); paused=false when PauseForApproval
// failed (the caller synthesizes its own "cannot pause" result — the channel was
// already discarded here). When paused is false, verdictResult/ok are zero and MUST
// be ignored. The EvApproval is emitted here ONLY on a real verdict (ok), exactly as
// before — a cancelled await emits none.
func (e *Engine) surfaceAsk(ctx context.Context, r *Run, sess *session.Session, turnIdx int, ask session.PendingAsk) (res approval, ok, paused bool) {
	ch := r.asks.registerAsk(ask)
	if err := sess.PauseForApproval(ask); err != nil {
		r.asks.discard(ask.AskID)
		return approval{}, false, false
	}
	a := ask
	e.emit(r, session.Event{Type: session.EvPermissionAsk, Turn: turnIdx, Ask: &a})

	verdictResult, ok := r.asks.await(ctx, ask.AskID, ch)

	// Resume the session regardless of verdict; the caller owns acting on the
	// decision, so the aggregate only reconciles its own lifecycle.
	if _, err := sess.ResumeWith(); err != nil {
		_ = err // already resumed/terminal (e.g. cancel path); fall through.
	}

	if !ok {
		// ctx cancelled while awaiting — no verdict, no EvApproval.
		return approval{}, false, true
	}

	// Record the resolved verdict on the event stream (the durable EventLog consumes
	// it at the server relay; the loop only emits — it never touches a store). Tool
	// NAME + verdict string + askID + the opaque gated call id only — no raw args, no
	// deny-reason body (gauntlet #7; see ApprovalPayload). AllowAlways mirrors the
	// verdict, not the policy outcome.
	e.emit(r, session.Event{Type: session.EvApproval, Turn: turnIdx, Approval: &session.ApprovalPayload{
		AskID:       ask.AskID,
		Verdict:     session.VerdictString(verdictResult.verdict),
		Tool:        ask.Tool,
		Call:        ask.Call,
		AllowAlways: verdictResult.verdict == session.VerdictAllowAlways,
		Origin:      ask.Origin,
	}})
	recordValidatedApproval(r, sess.ID, ask, verdictResult.verdict)
	return verdictResult, true, true
}

func recordValidatedApproval(r *Run, sessionID session.SessionID, ask session.PendingAsk, verdict session.ApprovalVerdict) {
	positive := verdict == session.VerdictAllowOnce || verdict == session.VerdictAllowAlways
	if positive && ask.Origin == session.ApprovalOriginPlan {
		r.planApprovalReceipt = PlanApprovalReceipt{Ref: ask.AskID, SessionID: sessionID, Call: ask.Call, TargetMode: planApprovedTargetForVerdict(verdict)}
	}
	if r.reviewRoot == nil {
		return
	}
	decision := "denied"
	if positive {
		decision = "approved"
	}
	dataClass := "approval_unknown"
	switch ask.Origin {
	case session.ApprovalOriginPermission:
		dataClass = "permission_approval"
	case session.ApprovalOriginPlan:
		dataClass = "plan_approval"
	case session.ApprovalOriginScheduleSetup:
		dataClass = "schedule_setup_approval"
	case session.ApprovalOriginHookGuardrail:
		if ask.Guardrail != nil && ask.Guardrail.Kind == session.GuardrailApprovalResultRelease {
			dataClass = "result_release"
		} else {
			dataClass = "guardrail_action_approval"
		}
	}
	approvalKind, reviewID := "", ""
	if ask.Guardrail != nil {
		approvalKind = string(ask.Guardrail.Kind)
		reviewID = ask.Guardrail.ReviewID
	}
	r.reviewRoot.record(ReviewTrajectoryFact{
		Call: ask.Call, Ref: ask.AskID, Direction: reviewDirectionAuthorization, DataClass: dataClass, Decision: decision,
		SessionID: string(sessionID), Tool: ask.Tool, ApprovalOrigin: string(ask.Origin), ApprovalKind: approvalKind, ReviewID: reviewID,
	})
}

// permissionDecision evaluates normal Shell authority and, only for the declared
// system temporary scope, the independent tool-wide escape capability. The
// synthetic capability is never dispatched or registered as a tool.
//
// It is the single entry to permission evaluation for every dispatched call
// (fresh, hook-mutated, or resumed after approval), so it first refuses an
// argument object that is not in the canonical form governance.CheckToolArgs
// requires. No policy, guardrail, approval surface, hook or tool then sees
// arguments whose fields different decoders would read differently.
func (e *Engine) permissionDecision(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, c session.ToolCall) governance.PermissionDecision {
	if err := governance.CheckToolArgs(c.Args); err != nil {
		return governance.PermissionDecision{Effect: governance.Deny, Reason: governance.AmbiguousArgsReason(err)}
	}
	if d, blocked := e.planModeParentWriteDecision(r, sess, c); blocked {
		return d
	}
	evaluate := func(c session.ToolCall) governance.PermissionDecision {
		result := e.deps.Policy.Evaluate(ctx, sess.ID, sess.Mode, c, env.Workspace())
		if r != nil {
			r.recordGuardrailUsageWhileActive(ctx, sess, result.Usage)
		}
		return result.Decision
	}
	ordinary := evaluate(c)
	if !shellSystemScope(c) || ordinary.Effect == governance.Deny {
		return ordinary
	}
	system := evaluate(session.ToolCall{Name: shellSystemTempToolName})
	if system.Effect == governance.Deny {
		return system
	}
	if ordinary.Effect == governance.Ask {
		return ordinary
	}
	return system
}

// planModeParentWriteDecision refuses, in plan mode, a call that would write to
// the parent workspace through a delegate: a Subagent call with
// mode:"read-write", or a Parallel call that merges its branch back
// (parentMutatingCaller). Those tools report ReadOnly() so they stay available
// for read-only delegation, which governance's plan-mode gate cannot tell apart
// from a writing call; refusing here keeps delegation from getting around plan
// mode's read-only rule. It returns a Deny decision and true when it refuses.
func (e *Engine) planModeParentWriteDecision(r *Run, sess *session.Session, c session.ToolCall) (governance.PermissionDecision, bool) {
	if sess.Mode != session.ModePlan {
		return governance.PermissionDecision{}, false
	}
	var t tool.Tool
	var ok bool
	if r != nil {
		t, ok = e.lookupTool(r, c.Name)
	} else if e.deps.Catalog != nil {
		t, ok = e.deps.Catalog.Lookup(c.Name)
	}
	if !ok {
		return governance.PermissionDecision{}, false
	}
	pm, ok := t.(parentMutatingCaller)
	if !ok || !pm.MutatesParent(c) {
		return governance.PermissionDecision{}, false
	}
	return governance.PermissionDecision{
		Effect: governance.Deny,
		Reason: "plan mode is active: this " + c.Name + " call would write to the workspace and is not permitted; " +
			"delegate read-only work instead (omit mode:\"read-write\" and merge-back), or exit plan mode first",
	}, true
}

func shellSystemScope(c session.ToolCall) bool {
	if c.Name != tool.ShellToolName {
		return false
	}
	args, _, ok := parseShellArgs(c)
	return ok && shellScope(args) == tool.TemporaryScopeSystem
}

// systemScopeApproval is the approval projection of a system-scope Shell call:
// the shellArgs fields that change what runs, each as parseShellArgs decoded it.
type systemScopeApproval struct {
	Command    string `json:"command"`
	TimeoutMS  int    `json:"timeout_ms,omitempty"`
	Background bool   `json:"background,omitempty"`
	TempScope  string `json:"temp_scope"`
}

// systemScopeApprovalArgs projects the system-scope Shell call the engine will
// execute: the full command, a non-zero timeout, the background flag, and the
// requested scope, re-encoded from the decoded shellArgs (permissionDecision has
// already refused ambiguous argument objects, so this is the decode the Shell
// tool executes). Runner-owned temporary paths and environment values are
// chosen when the command runs and never enter the call, so the projection
// cannot carry them.
func systemScopeApprovalArgs(c session.ToolCall) []byte {
	args, _, ok := parseShellArgs(c)
	if !ok {
		// Unreachable: shellSystemScope already required a valid call.
		return []byte(`{"temp_scope":"system"}`)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	// Shell commands are full of & < >; keep them literal for raw-args views.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(systemScopeApproval{
		Command: args.Command, TimeoutMS: args.TimeoutMS, Background: args.Background,
		TempScope: string(tool.TemporaryScopeSystem),
	}); err != nil {
		return []byte(`{"temp_scope":"system"}`)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func (e *Engine) reauthorizeApprovedCall(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, call session.ToolCall, acceptAsk bool) (permissionAuthorization, session.ToolResult, bool) {
	decision := e.permissionDecision(ctx, r, sess, env, call)
	auth := permissionAuthorization{call: call, env: env.Ref(), decision: decision}
	if decision.Effect == governance.Deny || (!acceptAsk && decision.Effect != governance.Allow) {
		reason := decision.Reason
		if decision.Effect == governance.Ask {
			reason = "effective call changed after approval and requires a separate deterministic permission approval"
		}
		return auth, denyResult(call, reason), false
	}
	auth.authority, auth.authorityBound = sess.BoundAuthority()
	auth.authorityExempt = r.req.extraToolAuthorityExempt(call.Name)
	if result, denied := e.authorizeExecution(ctx, r, sess, env, turnIdx, call); denied {
		return auth, result, false
	}
	auth.decision.Effect = governance.Allow
	return auth, session.ToolResult{}, true
}

func (e *Engine) authorizeBound(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, c session.ToolCall) (governance.PermissionDecision, permissionAuthorization, bool) {
	decision := e.permissionDecision(ctx, r, sess, env, c)
	auth := permissionAuthorization{call: c, env: env.Ref(), decision: decision}
	effective, cancelled := e.authorizeDecision(ctx, r, sess, env, turnIdx, c, decision, &auth)
	if cancelled || effective.Effect != governance.Allow {
		return effective, auth, cancelled
	}
	auth.authority, auth.authorityBound = sess.BoundAuthority()
	auth.authorityExempt = r.req.extraToolAuthorityExempt(c.Name)
	if result, denied := e.authorizeExecution(ctx, r, sess, env, turnIdx, c); denied {
		return governance.PermissionDecision{Effect: governance.Deny, Reason: result.Content}, auth, false
	}
	return effective, auth, false
}

func (e *Engine) authorizeDecision(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, c session.ToolCall, decision governance.PermissionDecision, auth *permissionAuthorization) (governance.PermissionDecision, bool) {
	auth.permissionReviewRevision = nil
	if decision.Effect != governance.Ask {
		// Operator visibility for a policy DENY: the deny reason otherwise reaches
		// only the client event (via denyResult), never the operator channel. Emit
		// it here, at the one site where the POLICY (not the user) resolves the call,
		// so an operator can see WHY a call was refused. Allow/Ask are NOT emitted —
		// they are the event taxonomy's job (EvToolCall / EvPermissionAsk); emitting
		// them here would double-log.
		if decision.Effect == governance.Deny {
			r.diag.Log(ctx, port.LevelInfo, "tool call denied by policy", "tool", c.Name, "reason", decision.Reason, "turn", turnIdx)
			target, _ := reviewTarget(c)
			r.reviewRoot.record(reviewFact(c, target, "denied"))
		}
		return decision, false
	}

	askID := r.issueAskID(sess.ID, sess.Counters.ToolCalls, c.ID)
	args := c.Args
	if shellSystemScope(c) {
		args = systemScopeApprovalArgs(c)
	}
	ask := session.PendingAsk{
		AskID:  askID,
		Tool:   c.Name,
		Args:   args,
		Reason: decision.Reason,
		Call:   c.ID,
		Origin: session.ApprovalOriginPermission,
		// The two child-ask decision bits ride the PendingAsk verbatim (issue #32)
		// so resolveChildAsk can honour a configured Ask (never auto-approved) and
		// resolve a substitution-floored configured Allow without surfacing.
		AskProvenance: decision.AskProvenance,
	}
	if revision := e.reviewChildPermissionAsk(ctx, r, sess, env, ask); revision != nil {
		auth.permissionReviewRevision = revision
		return governance.PermissionDecision{Effect: governance.Allow}, false
	}
	if ctx.Err() != nil {
		return governance.PermissionDecision{Effect: governance.Deny, Reason: "cancelled"}, true
	}

	verdictResult, ok, paused := e.surfaceAsk(ctx, r, sess, turnIdx, ask)
	if !paused {
		return governance.PermissionDecision{Effect: governance.Deny, Reason: "internal: cannot pause"}, false
	}
	if !ok {
		// ctx cancelled while awaiting.
		return governance.PermissionDecision{Effect: governance.Deny, Reason: "cancelled"}, true
	}
	verdict := verdictResult.verdict

	switch verdict {
	case session.VerdictAllowAlways:
		// Learn a per-session allow rule for this exact tool+pattern as a SIDE
		// EFFECT — it governs FUTURE calls only and never blocks or re-evaluates the
		// current one (which proceeds one-shot via the Allow below). Learn is itself
		// a no-op when the call is not safely learnable (compound/substituted Shell,
		// no targetable pattern). It can NEVER override a deny or bypass plan mode:
		// the rule is consulted by Evaluate at the lowest scope, behind the
		// deny-dominant fold and the plan-mode gate.
		e.deps.Policy.Learn(sess.ID, c)
		return governance.PermissionDecision{Effect: governance.Allow}, false
	case session.VerdictAllowOnce:
		// Permit THIS call only; nothing learned.
		return governance.PermissionDecision{Effect: governance.Allow}, false
	default:
		// VerdictDeny (incl. the zero value / fail-safe). A HEADLESS subagent auto-deny
		// carries an accurate denyReason ("not permitted in a non-interactive subagent
		// shell: …"); use it verbatim so the model sees the real cause and what to do.
		// Without one (a real user / surfaced-human deny) keep the "denied by user"
		// wording, which is accurate there.
		if verdictResult.denyReason != "" {
			return governance.PermissionDecision{Effect: governance.Deny, Reason: verdictResult.denyReason}, false
		}
		return governance.PermissionDecision{
			Effect: governance.Deny,
			Reason: fmt.Sprintf("denied by user: %s", decision.Reason),
		}, false
	}
}

// preHookResult is the outcome of running the PreToolUse hook, normalized for every
// caller (runOne, runReadBatch Phase 1, resolvePendingCall). Exactly one of the
// three terminal shapes holds:
//   - PLAIN ALLOW: blocked=false, askApproval=false — execute effective.
//   - TERMINAL BLOCK: blocked=true, msg set — synthesize a NewToolError(msg).
//   - ASKABLE BLOCK: askApproval=true, msg set, effective=c — surface to the human
//     via askHookApproval (INTERACTIVE engines only; the headless degrade to a
//     terminal block already happened inside preHook, so askApproval is never true
//     when e.deps.Interactive is false).
//
// The tri-state invariant (at most one of blocked/askApproval set) is guaranteed by
// preHook being the SOLE constructor — the struct does not enforce it. Do not build a
// preHookResult outside preHook; a caller reading {blocked, askApproval} both true
// would be a preHook bug, not a possible input.
//
// err is non-nil ONLY when ctx was cancelled (the hook ran under a cancelled
// context); the caller then terminates as cancelled.
type preHookResult struct {
	effective   session.ToolCall
	blocked     bool
	askApproval bool
	msg         string
}

// preHook runs the PreToolUse hook and returns a normalized preHookResult (plus a
// cancellation error). It returns a TERMINAL block when the hook vetoes the call
// (exit 2 / hook error), an ASKABLE block when the hook refined a Block into an
// approval (HookOutcome.AskApproval) AND a human approver is attached
// (e.deps.Interactive) — a HEADLESS engine DEGRADES an askable block to a terminal
// block here, INSIDE preHook, so every caller inherits the fail-safe automatically
// — and otherwise a PLAIN allow carrying the EFFECTIVE call to execute:
// identical to the input call unless the hook returned a non-empty
// HookOutcome.Mutated payload, in which case the call's Args are rewritten (see the
// mutation note below).
//
// The PreToolUse HookEvent.Input is the tool's raw arguments JSON (c.Args, no
// wrapper). HookOutcome.Mutated is interpreted SYMMETRICALLY: it is the rewritten
// arguments JSON, and it replaces c.Args while preserving the CallID and tool
// Name. A malformed (non-JSON) mutation is ignored — the original args stand —
// and a notice event is emitted.
//
// TRUST / ORDERING (security-relevant): the permission policy (authorize →
// Policy.Evaluate) has ALREADY run on the ORIGINAL, pre-mutation args by the time
// preHook is called. When the hook changes the args, every caller re-authorizes
// the byte-exact effective call (authorizeBound / reauthorizeApprovedCall), so a
// rewrite cannot carry a call past a deny or a configured ask. Unchanged args are
// not re-evaluated. Callers MUST execute the returned call, not the input call.
func (e *Engine) preHook(ctx context.Context, r *Run, sess *session.Session, turnIdx int, c session.ToolCall) (preHookResult, error) {
	if e.deps.Hooks == nil {
		return preHookResult{effective: c}, nil
	}
	if ctx.Err() != nil {
		return preHookResult{effective: c}, ctx.Err()
	}
	ev := governance.HookEvent{
		Phase:     governance.PhasePreToolUse,
		Tool:      c.Name,
		Input:     c.Args,
		SessionID: string(sess.ID),
		CallID:    string(c.ID),
	}
	outcome, herr := e.deps.Hooks.Run(ctx, ev)

	// Normalize the hook's producer-influenced output to valid UTF-8 HERE — the
	// one point both values arrive (issue #402). A hook is a subprocess and its
	// Message is its raw stdout (hookexec blockMessage), so it is the same
	// arbitrary-bytes producer as a tool's stdout; Mutated is its rewritten args
	// JSON, and json.Valid ACCEPTS invalid UTF-8 inside a string literal, so a
	// malformed payload would be adopted into c.Args verbatim. Neither value
	// passes through execute, so RepairToolResult never sees them: without this,
	// a blocked call's ToolError and a mutated call's Args reach the recorded
	// conversation RAW while the client stream, the model view and the snapshot
	// each get U+FFFD from a DIFFERENT mechanism (the mapper backstop, the
	// provider's JSON marshal, encoding/json on Save) — the invariant holding by
	// coincidence rather than construction. Repairing inside the JSON leaves it
	// valid JSON: it only rewrites bytes within string literals, exactly what
	// json.Unmarshal would have substituted on decode anyway.
	outcome.Message = session.ToValidUTF8(outcome.Message)
	if len(outcome.Mutated) > 0 {
		outcome.Mutated = json.RawMessage(session.ToValidUTF8(string(outcome.Mutated)))
	}

	if herr != nil {
		if ctx.Err() != nil {
			return preHookResult{effective: c}, ctx.Err()
		}
		// A hook execution error is surfaced to the model as a block annotation
		// rather than aborting the whole run. The error can wrap the hook's own
		// stderr, so it gets the same repair as Message above.
		return preHookResult{blocked: true, msg: session.ToValidUTF8(fmt.Sprintf("PreToolUse hook error: %v", herr))}, nil
	}
	if outcome.Block {
		m := outcome.Message
		if m == "" {
			m = "blocked by PreToolUse hook"
		}
		// AskApproval refines the block into an approval ask — but ONLY when a human
		// approver is attached. A headless engine DEGRADES to a terminal block here
		// (fail-safe), so callers never see askApproval true without an interactive
		// engine and the block annotation still fires for the operator/client.
		if outcome.AskApproval && e.deps.Interactive {
			return preHookResult{askApproval: true, msg: m, effective: c}, nil
		}
		e.emit(r, session.Event{Type: session.EvHook, Turn: turnIdx, Text: m,
			Hook: &session.HookPayload{Phase: string(governance.PhasePreToolUse), Tool: c.Name, Decision: session.HookBlocked, CallID: c.ID}})
		return preHookResult{blocked: true, msg: m}, nil
	}
	if len(outcome.Mutated) > 0 {
		// Apply the mutation: the payload is the rewritten args JSON. Validate it as
		// JSON before adopting it; a malformed payload is ignored. Callers
		// re-authorize these args before execution — see the trust note above.
		if json.Valid(outcome.Mutated) {
			e.emit(r, session.Event{Type: session.EvHook, Turn: turnIdx, Text: "PreToolUse hook rewrote tool arguments for " + c.Name,
				Hook: &session.HookPayload{Phase: string(governance.PhasePreToolUse), Tool: c.Name, Decision: session.HookModified, CallID: c.ID}})
			effective := c
			effective.Args = append(json.RawMessage(nil), outcome.Mutated...)
			return preHookResult{effective: effective}, nil
		}
		e.emit(r, session.Event{Type: session.EvHook, Turn: turnIdx, Text: "PreToolUse hook returned a malformed argument mutation (ignored)",
			Hook: &session.HookPayload{Phase: string(governance.PhasePreToolUse), Tool: c.Name, Decision: session.HookInfo, CallID: c.ID}})
	}
	if outcome.Message != "" && !outcome.Block && len(outcome.Mutated) == 0 {
		// An advisory (message-only) outcome: the call proceeds unchanged, but the
		// hook flagged content — surface a client-visible EvHook (model-invisible).
		e.emit(r, session.Event{Type: session.EvHook, Turn: turnIdx, Text: outcome.Message,
			Hook: &session.HookPayload{Phase: string(governance.PhasePreToolUse), Tool: c.Name, Decision: session.HookAdvisory, CallID: c.ID}})
	}
	return preHookResult{effective: c}, nil
}

// askHookApproval surfaces a hook-originated PreToolUse block to the human as a
// permission ask, mirroring authorize's ask block but keyed on the HOOK's reason
// rather than a policy decision. It mints an askID, builds a HookOriginated
// PendingAsk, registers the resolution channel, PauseForApproval → StateAwaiting,
// emits EvPermissionAsk, and blocks on the verdict. On allow it executes the call
// DIRECTLY (it does NOT re-run preHook — the human already authorized THIS blocked
// call; re-running would re-block/re-ask); on AllowAlways it ALSO arms the optional
// HookApprovalLearner so a later identical block does not re-ask. On deny/cancel it
// synthesizes a deny/aborted result. It returns the result and a cancelled flag set
// only when ctx was cancelled while awaiting.
//
// It is sequenced one-at-a-time exactly like a policy ask (runReadBatch resolves it
// in Phase 1, never from the parallel fan-out), so two asks never surface at once.
func (e *Engine) askHookApproval(ctx context.Context, r *Run, sess *session.Session, turnIdx int, c session.ToolCall, reason string, resultEvent session.EventType) (session.ToolResult, bool, bool) {
	ask := session.PendingAsk{
		AskID:  r.issueAskID(sess.ID, sess.Counters.ToolCalls, c.ID),
		Tool:   c.Name,
		Args:   c.Args,
		Reason: reason,
		Call:   c.ID,
		Origin: session.ApprovalOriginHookGuardrail,
		Guardrail: &session.GuardrailPendingScope{
			Kind:            session.GuardrailApprovalAction,
			SessionOnly:     true,
			RepeatAvailable: true,
		},
	}

	// Run the SHARED ask spine (register → pause → emit → await → resume → EvApproval);
	// only the verdict→action tail below is hook-specific.
	verdictResult, ok, paused := e.surfaceAsk(ctx, r, sess, turnIdx, ask)
	if !paused {
		return session.NewToolError(c.ID, "internal: cannot pause for guardrail approval"), false, false
	}
	if !ok {
		return session.ToolResult{}, true, false
	}
	verdict := verdictResult.verdict

	switch verdict {
	case session.VerdictAllowAlways:
		if learner, lok := e.deps.Hooks.(port.HookApprovalLearner); lok {
			learner.LearnHookApproval(ctx, governance.HookEvent{
				Phase: governance.PhasePreToolUse, Tool: c.Name, Input: c.Args,
				SessionID: string(sess.ID), CallID: string(c.ID),
			})
		}
		return session.ToolResult{}, false, true
	case session.VerdictAllowOnce:
		return session.ToolResult{}, false, true
	default:
		r.diag.Log(ctx, port.LevelInfo, "guardrail block denied by human",
			"tool", c.Name, "turn", turnIdx, "decision", "deny")
		res := session.NewToolError(c.ID, reason)
		e.publishToolResult(r, session.Event{Type: resultEvent, Turn: turnIdx, ToolResult: ptr(res)})
		return res, false, false
	}
}

// planApprovalAvailable reports whether a PresentPlan call can reach an
// approver: a human on an interactive engine, or the Service's plan
// auto-approval. surfacePlanAsk refuses the call otherwise, and buildRequest
// then withholds PresentPlan and tells the model to finish its read-only work
// instead, so the prompt never asks for an approval the gate must refuse.
//
// A child engine (Deps.Role set) never has one: it cannot surface an ask
// further, and an approved child plan would let delegation leave plan mode.
func (e *Engine) planApprovalAvailable() bool {
	return e.deps.Role == "" && (e.deps.Interactive || e.deps.PlanModeAutoApprove)
}

// surfacePlanAsk surfaces a plan-approval ask (the operator is asked to approve a
// presented plan) to the human, mirroring askHookApproval but keyed on the
// PresentPlan signalling tool rather than a PreToolUse hook block. It mints an
// askID, builds a PlanOriginated PendingAsk, registers the resolution channel,
// PauseForApproval → StateAwaiting, emits EvPermissionAsk, and blocks on the
// verdict. On Allow it does NOT execute anything (PresentPlan is a signalling
// affordance, not a mutating tool): it sets r.planApprovedTarget (AllowOnce →
// ModeDefault, AllowAlways → ModeAccept) and synthesizes an allow result; the
// runLoop then terminates the run with StopPlanApproved and terminateComplete
// flips the session mode at the terminal boundary. On Deny it sets
// r.planIterateRequested and synthesizes a deny result; the runLoop then
// terminates the run CLEANLY with StopPlanIterate so the operator's next typed
// prompt drives the revision (the model does NOT continue in-turn). On cancel it
// returns a zero result + cancelled=true.
//
// It takes no Workspace/Tool param (unlike askHookApproval): PresentPlan is
// signalling-only, so nothing is executed and there is no tool handle to run. It
// is sequenced one-at-a-time exactly like a policy/hook ask (runReadBatch resolves
// it in Phase 1, runOne on the mutate-serial path), never from the parallel
// fan-out, so two asks never surface at once. The tool card is opened by the
// CALLER before routing here (the card-before-the-gate invariant), exactly as
// askHookApproval relies on its caller's openCard. It emits NO diagnostics line
// (the loop's "exactly THREE lines" invariant holds).
func (e *Engine) surfacePlanAsk(ctx context.Context, r *Run, sess *session.Session, turnIdx int, c session.ToolCall, resultEvent session.EventType) (session.ToolResult, bool) {
	// PresentPlan is intercepted before permissionDecision, so it applies the
	// same argument check here: an approver must never see a plan whose fields
	// different readers would decode differently.
	if err := governance.CheckToolArgs(c.Args); err != nil {
		res := denyResult(c, governance.AmbiguousArgsReason(err))
		e.publishToolResult(r, session.Event{Type: resultEvent, Turn: turnIdx, ToolResult: ptr(res)})
		return res, false
	}
	// Headless degrade (mirrors preHook's askable-block degrade): a
	// non-interactive engine has NO human to approve a plan, so it must NOT surface
	// an ask (a headless run never emits EvPermissionAsk). Fail safe: synthesize a
	// deny result teaching the model the plan was not approved, and do NOT flip the
	// mode or set planApprovedTarget. The loop continues in plan mode so the model
	// can iterate or end the turn; it must NOT auto-approve (no silent mode flip).
	//
	// EXCEPTION (issue #206 Wave 6a): PlanModeAutoApprove SURFACES the plan ask
	// even when headless so the composition Service layer can auto-approve it
	// (an operator deployment decision). A non-plan ask is still headless-auto-
	// denied — this gate ONLY opens for PresentPlan. DEFAULT false keeps the
	// existing headless deny behaviour byte-identical.
	if !e.planApprovalAvailable() {
		res := session.NewToolError(c.ID, "plan not approved: plan approval requires an interactive operator")
		e.publishToolResult(r, session.Event{Type: resultEvent, Turn: turnIdx, ToolResult: ptr(res)})
		return res, false
	}
	ask := session.PendingAsk{
		AskID:  r.issueAskID(sess.ID, sess.Counters.ToolCalls, c.ID),
		Tool:   presentPlanToolName,
		Args:   c.Args,
		Reason: "plan ready for operator approval",
		Call:   c.ID,
		Origin: session.ApprovalOriginPlan,
	}

	// Run the SHARED ask spine (register → pause → emit → await → resume → EvApproval);
	// only the verdict→action tail below is plan-specific.
	verdictResult, ok, paused := e.surfaceAsk(ctx, r, sess, turnIdx, ask)
	if !paused {
		return session.NewToolError(c.ID, "internal: cannot pause for plan approval"), false
	}
	if !ok {
		// ctx cancelled while awaiting.
		return session.ToolResult{}, true
	}
	verdict := verdictResult.verdict

	switch verdict {
	case session.VerdictAllowAlways, session.VerdictAllowOnce:
		// Flip to the verdict's target mode (AllowAlways→ModeAccept,
		// AllowOnce→ModeDefault) at the terminal boundary; the run ends with
		// StopPlanApproved and the loop does NOT re-call the model.
		r.planApprovedTarget = planApprovedTargetForVerdict(verdict)
		res := session.NewToolResult(c.ID, "plan approved by operator: proceeding to execution")
		e.publishToolResult(r, session.Event{Type: resultEvent, Turn: turnIdx, ToolResult: ptr(res)})
		return res, false
	default:
		// VerdictDeny (incl. the zero value / fail-safe): the operator chose to
		// iterate. Set r.planIterateRequested so the runLoop Step 6 check (or the
		// EARLY check on the resume path) terminates the run CLEANLY with
		// StopPlanIterate — the run ENDS so the operator's next typed prompt drives
		// the revision (the model does NOT keep iterating with no operator input).
		// The session stays ModePlan (terminateComplete only flips when
		// planApprovedTarget != ""). The deny result teaches the model the turn is
		// pausing for operator feedback.
		r.planIterateRequested = true
		res := session.NewToolError(c.ID, "plan not approved by operator: the operator will provide feedback; end this turn and wait for it")
		e.publishToolResult(r, session.Event{Type: resultEvent, Turn: turnIdx, ToolResult: ptr(res)})
		return res, false
	}
}

// planApprovedTargetForVerdict maps a plan-approval verdict to the permission
// mode the session flips into at the terminal boundary:
// VerdictAllowAlways → ModeAccept, VerdictAllowOnce → ModeDefault. It is the
// shared verdict→mode mapping used by BOTH the live plan-ask surface
// (surfacePlanAsk) and the cross-process plan-ask resume
// (resolvePendingCall's PlanOriginated branch), so the target_mode an operator
// picks (or the auto-approve default) drives the EXACT mode the session lands
// in on both paths. (The inverse target_mode→verdict mapping lives in
// composition: service.go's planVerdictForMode — a different direction.)
func planApprovedTargetForVerdict(v session.ApprovalVerdict) session.PermissionMode {
	if v == session.VerdictAllowAlways {
		return session.ModeAccept
	}
	return session.ModeDefault
}

// execute runs the tool against the workspace, times it, runs the PostToolUse
// hook, then logs and emits the effective result.
//
// The EvToolCall "open card" event is NOT emitted here — it is emitted by openCard
// BEFORE the permission/hook gate (in runReadBatch Phase 1 and runOne), so a
// synthesized failure on the gated paths (a deny result or a PreToolUse veto) lands
// on a card the client has already opened. execute is only ever reached AFTER the
// gate, so the card always exists by the time the result is emitted.
//
// Ordering note: PostToolUse runs BEFORE the result is logged, emitted, or
// returned, so a PostToolUse result mutation is reflected uniformly — the
// EFFECTIVE (possibly rewritten) result is what the audit Logger records, what the
// client sees on the event stream, AND what the loop records for the model
// (RecordToolResults records exactly what this returns). There is deliberately no
// divergence between the three views; in particular a redacting hook's redaction
// reaches the audit log too rather than leaking the raw output. PostToolUse remains
// otherwise best-effort: a hook execution error does not abort, and a block only
// annotates (the tool already ran; a block neither undoes nor suppresses the
// result).
type executionRecord struct {
	result         session.ToolResult
	queued         time.Duration
	duration       time.Duration
	assessment     inboundAssessment
	postEvents     []session.Event
	auxiliaryUsage session.AuxiliaryUsage
}

func (e *Engine) executePrivate(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, c session.ToolCall, t tool.Tool, auth *permissionAuthorization, enqueue time.Time) executionRecord {
	var execStart time.Time
	var queued time.Duration
	if e.deps.Clock != nil {
		execStart = e.deps.Clock.Now()
		if !enqueue.IsZero() {
			queued = execStart.Sub(enqueue)
		}
	}

	var res session.ToolResult
	var dur time.Duration
	var auxiliaryUsage session.AuxiliaryUsage
	if auth == nil || !auth.authorityStillValid(sess, c, env) {
		res = session.NewToolError(c.ID, "tool was not executed: authority binding changed after admission")
	} else if _, ok := t.(*tool.Search); ok {
		if authority, bound := sess.BoundAuthority(); bound {
			res = authorityToolSearch(c, e.deps.Catalog, authority.CapabilitySet)
		} else {
			res, dur, auxiliaryUsage = e.timeExecute(ctx, r, sess, env, turnIdx, c, t, execStart)
		}
	} else {
		res, dur, auxiliaryUsage = e.timeExecute(ctx, r, sess, env, turnIdx, c, t, execStart)
	}
	res, postEvents := e.postHook(ctx, sess, turnIdx, c, res)
	res = session.RepairToolResult(res)
	var assessment inboundAssessment
	if r.reviewRoot != nil && r.reviewRoot.reviewer != nil {
		assessment = e.prepareInboundAssessment(ctx, r, sess, env, c, res)
		assessInbound(ctx, r, &assessment)
		if !assessment.applies {
			e.startBackgroundInboundReview(r, sess, env, turnIdx, c, res)
		}
	}
	return executionRecord{
		result: res, queued: queued, duration: dur, assessment: assessment, postEvents: postEvents,
		auxiliaryUsage: auxiliaryUsage,
	}
}

func (e *Engine) finalizeToolResult(r *Run, sess *session.Session, turnIdx int, c session.ToolCall, record executionRecord, result session.ToolResult, available, originalReleased, canonical bool) {
	// A held assessment suppresses PostToolUse annotation prose even after a
	// release: a hook is allowed to quote its input, and no annotation may become
	// a side channel around the held-result decision. A stale principal revision
	// can also withhold an otherwise clean assessment.
	if originalReleased && !inboundNeedsHold(record.assessment) {
		for _, event := range record.postEvents {
			e.emit(r, event)
		}
	}
	if available {
		e.publishToolResult(r, session.Event{Type: session.EvToolResultAvailable, Turn: turnIdx, ToolResult: ptr(result)})
	}
	if e.deps.ToolCallRecorder != nil {
		if aware, ok := e.deps.ToolCallRecorder.(port.RunAwareToolCallRecorder); ok {
			aware.ToolCallForRun(r.RunID(), sess.ID, c, result, record.queued, record.duration)
		} else {
			e.deps.ToolCallRecorder.ToolCall(sess.ID, c, result, record.queued, record.duration)
		}
	}
	if canonical {
		e.publishToolResult(r, session.Event{Type: session.EvToolResult, Turn: turnIdx, ToolResult: ptr(result)})
	}
}

func (e *Engine) execute(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, c session.ToolCall, t tool.Tool, auth *permissionAuthorization, enqueue time.Time) (session.ToolResult, bool) {
	record := e.executePrivate(ctx, r, sess, env, turnIdx, c, t, auth, enqueue)
	r.recordCompleteAuxiliaryUsageWhileActive(sess, record.auxiliaryUsage)
	r.drainPendingAuxiliaryUsage(sess)
	result, cancelled, originalReleased := e.resolveInbound(ctx, r, sess, env, turnIdx, c, record.result, record.assessment)
	if !cancelled && !record.result.IsError && !result.IsError && r.instructionScopes != nil {
		r.noteInstructionTargets(env.Workspace().Root(), c)
	}
	e.finalizeToolResult(r, sess, turnIdx, c, record, result, !cancelled && ctx.Err() == nil, originalReleased, true)
	return result, cancelled
}

const callMcpWithQueryToolName = "CallMcpWithQuery"

// authorizeExecution is the single authority-enforcement boundary. Permission
// and hook gates decide whether a call may reach execution; a bound session's
// carried authority independently decides which exact tool it may execute.
func (e *Engine) authorizeExecution(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, call session.ToolCall) (session.ToolResult, bool) {
	authority, bound := sess.BoundAuthority()
	if !bound {
		return session.ToolResult{}, false
	}
	// A run-scoped tool can bypass delegated authority only through private
	// runtime metadata. The zero value is restrictive, and callers cannot set it.
	if r.req.extraToolAuthorityExempt(call.Name) {
		return session.ToolResult{}, false
	}
	if e.deps.AuthorityEvaluator == nil {
		return session.NewToolError(call.ID, fmt.Sprintf("tool %q was not executed: authority evaluator is not configured", call.Name)), true
	}

	target, err := authorityTarget(call, authority.CapabilitySet)
	if err != nil {
		return session.NewToolError(call.ID, fmt.Sprintf("tool %q denied by authority: %v", call.Name, err)), true
	}
	resources, err := authorityResources(call, env)
	if err != nil {
		return session.NewToolError(call.ID, fmt.Sprintf("tool %q denied by authority: %v", target, err)), true
	}
	ownerIssuer := ""
	ownerSubject := ""
	if sess.Owner != nil {
		ownerIssuer = sess.Owner.Issuer
		ownerSubject = sess.Owner.Subject
	}
	if requirement, required := e.deps.AuthorityEvaluator.(port.AuthorityOwnerRequirement); required && requirement.RequiresOwnerIdentity() && (ownerIssuer == "" || ownerSubject == "") {
		return session.NewToolError(call.ID, fmt.Sprintf("tool %q denied by authority: owner identity is unavailable", target)), true
	}
	if len(resources) == 0 {
		resources = []*port.AuthorityResource{nil}
	}
	for _, resource := range resources {
		request := port.AuthorityRequest{
			CapabilitySet:   authority.CapabilitySet,
			ToolName:        target,
			Action:          call.Name,
			DelegationDepth: authority.CapabilitySet.RemainingDelegationDepth,
			Principal: port.AuthorityPrincipal{
				Definition:   authorityDefinition(authority),
				Instance:     string(sess.ID),
				OwnerIssuer:  ownerIssuer,
				OwnerSubject: ownerSubject,
			},
			Resource: resource,
		}
		decision, err := e.deps.AuthorityEvaluator.AuthorizeTool(ctx, request)
		if err != nil {
			r.diag.Log(ctx, port.LevelWarn, "authority evaluator unavailable", "tool", target, "turn", turnIdx, "err", err)
			return session.NewToolError(call.ID, fmt.Sprintf("tool %q was not executed: authority evaluator unavailable", target)), true
		}
		if !decision.Allowed {
			reason := decision.Reason
			if reason == "" {
				reason = "authorization denied"
			}
			return session.NewToolError(call.ID, fmt.Sprintf("tool %q denied by authority: %s", target, reason)), true
		}
	}
	return session.ToolResult{}, false
}

func authorityDefinition(authority session.Authority) string {
	if authority.DefinitionIdentity != "" {
		return authority.DefinitionIdentity
	}
	return "root"
}

// authorityTarget translates meta-tools whose actual reach is named in their
// arguments. Resource operations authorize the server's opaque derived capability,
// while retaining their actual meta-tool name as the evaluator action.
func authorityTarget(call session.ToolCall, _ governance.CapabilitySet) (string, error) {
	switch call.Name {
	case callMcpWithQueryToolName:
		var args struct {
			Server string `json:"server"`
			Tool   string `json:"tool"`
		}
		if _, ok := session.ParseArgs(call, &args); !ok || strings.TrimSpace(args.Server) == "" || strings.TrimSpace(args.Tool) == "" {
			return "", errors.New("CallMcpWithQuery target is invalid")
		}
		return "mcp__" + strings.TrimSpace(args.Server) + "__" + strings.TrimSpace(args.Tool), nil
	case "ListMcpResources", "ReadMcpResource":
		var args struct {
			Server string `json:"server"`
		}
		if _, ok := session.ParseArgs(call, &args); !ok || strings.TrimSpace(args.Server) == "" {
			return "", errors.New("MCP resource target is invalid")
		}
		return governance.MCPResourceCapability(strings.TrimSpace(args.Server)), nil
	default:
		return call.Name, nil
	}
}

func authorityResources(call session.ToolCall, env tool.Environment) ([]*port.AuthorityResource, error) {
	var paths []string
	switch call.Name {
	case readToolName, "ListDir", "Edit", "Write", "Remove":
		path, err := authorityPathNamed(call.Args, "path")
		if err != nil {
			return nil, err
		}
		paths = []string{path}
	case "Copy", "Move":
		source, err := authorityPathNamed(call.Args, "source")
		if err != nil {
			return nil, err
		}
		destination, err := authorityPathNamed(call.Args, "destination")
		if err != nil {
			return nil, err
		}
		paths = []string{source, destination}
	default:
		return nil, nil
	}
	resources := make([]*port.AuthorityResource, 0, len(paths))
	for _, path := range paths {
		resource, err := authorityWorkspaceResource(path, env)
		if err != nil {
			return nil, err
		}
		resources = append(resources, resource)
	}
	return resources, nil
}

// authorityPathNamed reads one named path field from a known local-file tool shape.
// It refuses duplicate, missing, non-string, or trailing values so an evaluator
// never receives a target selected from ambiguous JSON.
func authorityPathNamed(args json.RawMessage, field string) (string, error) {
	decoder := json.NewDecoder(strings.NewReader(string(args)))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return "", errors.New("local resource arguments are invalid")
	}

	var path string
	pathCount := 0
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return "", errors.New("local resource arguments are invalid")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return "", errors.New("local resource arguments are invalid")
		}
		if key != field {
			continue
		}
		pathCount++
		if pathCount != 1 || json.Unmarshal(value, &path) != nil {
			return "", errors.New("local resource path is ambiguous")
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return "", errors.New("local resource arguments are invalid")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return "", errors.New("local resource arguments are invalid")
	}
	if pathCount != 1 || path == "" || len(path) > 4096 || strings.IndexByte(path, 0) >= 0 {
		return "", errors.New("local resource path is invalid")
	}
	return path, nil
}

// authorityWorkspaceResource delegates physical identity derivation to the live
// workspace so the policy descriptor names the same confined target filesystem
// access will use. A bound authority must not fall back to lexical normalization:
// an unavailable or ambiguous resolver fails the call closed.
func authorityWorkspaceResource(path string, env tool.Environment) (*port.AuthorityResource, error) {
	resolver, ok := env.Workspace().(tool.AuthorityResourceResolver)
	if !ok {
		return nil, errors.New("session workspace cannot derive an authority resource identity")
	}
	target, workspace, err := resolver.AuthorityResourcePath(path)
	if err != nil {
		return nil, fmt.Errorf("derive authority resource identity: %w", err)
	}
	if target == "" || workspace == "" || !filepath.IsAbs(target) || !filepath.IsAbs(workspace) {
		return nil, errors.New("session workspace returned an invalid authority resource identity")
	}
	return &port.AuthorityResource{
		Kind:      port.AuthorityResourceWorkspaceFile,
		Path:      filepath.ToSlash(target),
		Workspace: filepath.ToSlash(workspace),
	}, nil
}

// auxiliaryUsageReporter routes producer spend through the owning run or execution record.
type auxiliaryUsageReporter interface {
	reportAuxiliaryUsage(session.AuxiliaryUsage)
}

type toolAuxiliaryUsageReporter struct {
	run    *Run
	mu     sync.Mutex
	active bool
	usage  session.AuxiliaryUsage
}

func (s *toolAuxiliaryUsageReporter) reportAuxiliaryUsage(usage session.AuxiliaryUsage) {
	s.mu.Lock()
	if s.active {
		s.usage = s.usage.Merge(usage)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.run.enqueueAuxiliaryUsageWhileActive(context.Background(), usage)
}

func (r *Run) reportAuxiliaryUsage(usage session.AuxiliaryUsage) {
	r.enqueueAuxiliaryUsageWhileActive(context.Background(), usage)
}

// timeExecute runs the tool and reports its elapsed wall time as (Clock.Now −
// start), where start is the execution-start anchor the caller already read from
// the injected Clock (so queued and took share one clock read and never
// double-advance a fake clock). The duration is 0 when no Clock is configured. A
// harness-level execution error becomes an error ToolResult so the model can
// recover; the loop never aborts on a single tool failure.
//
// Observability seam: a tool that implements observableTool (the Subagent tool)
// is run via ExecuteObserved with an emit closure bound to THIS run, so it can
// forward a redacted, metadata-only projection of its internal activity (the
// subagent.* events) onto the same sequenced event stream the loop emits. The
// closure stamps the current Turn and routes through e.emit (Seq + sink mirror),
// matching every other dispatch emit. It is invoked from the (possibly
// concurrent, read-parallel) tool goroutine — consistent with the existing
// dispatch emits, which e.emit serialises. Tools that do not implement the seam
// take the ordinary Execute path unchanged.
func (e *Engine) timeExecute(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, c session.ToolCall, t tool.Tool, start time.Time) (session.ToolResult, time.Duration, session.AuxiliaryUsage) {
	var (
		res            session.ToolResult
		err            error
		auxiliaryUsage session.AuxiliaryUsage
	)
	// CHILD emits route through the registry's seal guard (A4c): a background
	// child's goroutine outlives its dispatch slot and may emit subagent.tool/end
	// while the loop is terminating — safeEmit makes a post-seal emit a silent
	// no-op (never a send-on-closed-channel panic) and an in-drain emit a
	// give-up-at-seal send (Run.emitOrAbort, bound in Engine.Run), which
	// still sequences + sink-mirrors a delivered event exactly like e.emit.
	emit := func(ev session.Event) {
		ev.Turn = turnIdx
		r.children.safeEmit(ev)
	}
	if _, reads := t.(sessionModeReader); reads && sess != nil {
		// Read at execution, like parentCaps' parentMode, so a schedule created
		// after a mid-session mode change records the mode it was created under.
		ctx = withSessionMode(ctx, sess.Mode)
	}
	if _, search := t.(*tool.Search); search && r.advertisedTools != nil {
		advertised := r.advertisedTools
		ctx = tool.WithToolSearchScope(ctx, func(name string) bool {
			return slices.ContainsFunc(advertised, func(ts tool.ToolSpec) bool { return ts.Name == name })
		})
	}
	if _, asks := t.(scheduleSetupAsking); asks {
		if asker := e.scheduleSetupAskerFor(r, sess, turnIdx, c); asker != nil {
			ctx = withScheduleSetupAsker(ctx, asker)
		}
	}
	switch ct := t.(type) {
	case childCapableTool:
		// Child-capable tools may execute in read-batch workers. Keep their returned
		// auxiliary usage private until the dispatcher drains this execution record.
		usageState := &toolAuxiliaryUsageReporter{run: r, active: true}
		caps := e.parentCaps(r, sess, turnIdx, usageState)
		res, err = ct.ExecuteWithParent(ctx, c, env, emit, caps)
		usageState.mu.Lock()
		usageState.active = false
		auxiliaryUsage = usageState.usage
		usageState.mu.Unlock()
	case observableTool:
		res, err = ct.ExecuteObserved(ctx, c, env, emit)
	default:
		res, err = t.Execute(ctx, c, env)
	}
	if err != nil {
		res = session.NewToolError(c.ID, fmt.Sprintf("tool %q failed: %v", c.Name, err))
	}
	var dur time.Duration
	if e.deps.Clock != nil {
		dur = e.deps.Clock.Now().Sub(start)
	}
	return res, dur, auxiliaryUsage
}

// parentCaps builds the parent-capability bundle threaded into a subagent-spawning
// tool (childCapableTool). It exposes the parent run's interactivity (a non-nil router
// ⇔ an interactive engine installed one in Engine.Run) plus the register-then-emit
// surface seam: surfaceAsk registers the child Run in this parent's router and then
// emits a REDACTED parent EvPermissionAsk for the child's ask, so the existing client
// approval UI + ResumeApproval→Run.Approve routing resolve it and the verdict routes
// back to the child. The surfaced ask carries a CLAMPED command (clampPreview) framed as
// a subagent request — peer-injected/untrusted args in a member command never ride raw
// (gauntlet #7: an ASK with a tool name + clamped command + static-framed reason, never
// transcript content). diag is the parent run's run-scoped diagnostics for the headless
// auto-deny operator line.
func (e *Engine) parentCaps(r *Run, sess *session.Session, turnIdx int, reporters ...auxiliaryUsageReporter) parentCaps {
	var reportUsage auxiliaryUsageReporter = r
	if len(reporters) > 0 && reporters[0] != nil {
		reportUsage = reporters[0]
	}
	interactive := r.childAsks != nil
	caps := parentCaps{
		interactive:          interactive,
		diag:                 r.diag,
		recordAuxiliaryUsage: reportUsage,
		// The run's explicit unwedge signal (fired hardAbortGrace after Run.Cancel)
		// rides down so a delegation tool's internal forwarding sends can give up
		// alongside the run's own guarded emits — see parentCaps.hardAbort.
		hardAbort: r.hardAbort,
		// The child-run registry is handed down DIRECTLY and UNCONDITIONALLY (it
		// exists on every run; cancel frames arrive only on interactive surfaces but
		// the bookkeeping — and the clientCancelled read — must work headless too).
		// It is an agent-package handle, so no layering rule is crossed; the spawning
		// tools go through parentCaps' nil-safe wrappers.
		children:   r.children,
		reviewRoot: r.reviewRoot,
	}
	// fork:true Subagent context inheritance (issue #34): hand down a closure that
	// takes a DEEP COPY of the PARENT conversation, trailing-fork-call orphan
	// stripped, so a fork child can be seeded with the parent's full context. It is
	// captured over THIS run's session and read SYNCHRONOUSLY on the dispatch
	// goroutine while the conversation is stable (Subagent's run()/startBackground
	// snapshot it before any detach), never inside a detached background goroutine.
	// nil when no parent session is threaded (plain Execute) — fork then unsupported.
	if sess != nil {
		caps.forkHistory = func() []session.Message {
			return session.ForkSnapshot(sess.Conversation)
		}
		caps.forkSession = sess
		// The parent session's owner rides down so every
		// child session it spawns is attributed to the SAME principal. Read off
		// the aggregate, never off the ambient context — see parentCaps.owner.
		caps.owner = sess.Owner
		caps.authority, caps.authorityBound = sess.BoundAuthority()
		// The parent session's OWN id rides down too (review finding 2, issue
		// #368) so every derived child/branch/member id is namespaced under a
		// value that is already collision-safe across owners — see
		// parentCaps.parentSessionID.
		caps.parentSessionID = sess.ID
		caps.parentIncarnation = sess.Incarnation()
		caps.parentMode = sess.Mode
	}
	// The OPT-IN headless ask reviewer: bind the engine's reviewer + THIS run's
	// breaker + the timeout into a closure resolveChildAsk consults on the headless
	// branch only. The breaker mutex is held across the whole Review, deliberately
	// SERIALIZING reviews within the run (deterministic consecutive-failure
	// semantics; a concurrent child fan-out cannot multiply reviewer spend). The
	// askReview-non-nil pairing is guaranteed by Engine.Run (created iff the
	// reviewer is wired); the double check is belt-and-braces for a Run built
	// outside it (unit tests).
	if e.deps.ChildAskReviewer != nil && r.askReview != nil {
		reviewer, breaker, hardAbort := e.deps.ChildAskReviewer, r.askReview, r.hardAbort
		caps.adjudicate = func(ask session.PendingAsk, isolated bool) askReviewOutcome {
			breaker.mu.Lock()
			defer breaker.mu.Unlock()
			if breaker.consecutiveDenies >= breaker.max {
				return askReviewOutcome{} // breaker open: not reviewed, plain auto-deny (no repeat INFO)
			}
			// A run already past Cancel+grace is tearing down: treat it like an open
			// breaker rather than spending a reviewer turn whose child is about to be
			// unwound anyway. A nil channel never selects — correct no-abort behaviour
			// for a zero-caps construction.
			select {
			case <-hardAbort:
				return askReviewOutcome{}
			default:
			}
			// Detach cancellation while preserving only the causal root; the review
			// remains bounded by its own timeout and the hard-abort gate above.
			ctx, cancel := context.WithTimeout(detachedRunContext(r.ctx), askReviewTimeout)
			defer cancel()
			review, usage, err := reviewer.Review(ctx, ChildAskReviewRequest{Ask: ask, Isolated: isolated})
			reportUsage.reportAuxiliaryUsage(RemapAuxiliaryUsage(ctx, r.diag, session.UsageKindAskReviewer, usage))
			switch {
			case errors.Is(err, ErrNotReviewable):
				// ABSTENTION: the reviewer cannot judge THIS ask. Fall through to the
				// plain auto-deny WITHOUT touching the breaker — a reviewer that
				// abstains on some tools must never silence review for the ones it can
				// judge. No reviewer-failure INFO (it is a deliberate decline, not a fault).
				return askReviewOutcome{}
			case err != nil:
				return askReviewOutcome{failed: true, failReason: err.Error(),
					breakerJustOpened: noteBreakerFailure(breaker)}
			case review.Allowed:
				breaker.consecutiveDenies = 0
				return askReviewOutcome{reviewed: true, allowed: true, reason: review.Reason}
			default:
				out := askReviewOutcome{reviewed: true, reason: review.Reason,
					breakerJustOpened: noteBreakerFailure(breaker)}
				return out
			}
		}
	}
	// The OPT-IN semantic model router: bind the engine's router closure +
	// THIS run's router breaker into a routeTask the Subagent run() hook consults for a
	// plain default delegation. The breaker mutex is held across the whole
	// classification, SERIALIZING classifications within the run (deterministic
	// consecutive-miss semantics; a concurrent Subagent fan-out cannot multiply
	// classifier spend). The router-non-nil ⇔ breaker pairing is guaranteed by
	// Engine.Run (the breaker is created iff the router is wired); the double check
	// is belt-and-braces for a Run built outside it (unit tests). FAIL-SOFT throughout:
	// any miss (classifier failure, unknown category, breaker open) returns ok=false and
	// the caller inherits the default explorer model.
	//
	// CLASSIFIER SPEND ACCOUNTING: after every route() call — hit OR miss —
	// record the complete auxiliary result on the invoking session. The router
	// bucket remains separate from main while preTurnTerminal includes it in the
	// internal MaxRunTokens spend bound.
	// The two diagnostics below (breaker-OPEN INFO and "subagent routed" INFO) are
	// emitted from THIS dispatch-path closure, NOT the resolveChildAsk child chokepoint
	// (the loop still emits exactly THREE lines; the router INFOs are dispatch-time
	// lines, like the policy-deny INFO).
	if e.deps.SubagentModelRouter != nil && r.router != nil {
		// Pre-build a nil-safe usage-fold func to keep the closure branch-free (#92 fix,
		// avoids +1 cyclomatic complexity inside the already-branchy closure).
		foldUsage := foldClassifierUsage(r.diag, reportUsage)
		// The classification body lives in a package-level func (routeTaskBody) so this
		// already-branchy constructor stays under the gocyclo budget; the closure here is
		// a one-line adapter capturing the run-scoped breaker/hardAbort/diag/foldUsage.
		route, breaker, hardAbort, diag := e.deps.SubagentModelRouter, r.router, r.hardAbort, r.diag
		caps.routeDecision = func(ctx context.Context, taskPrompt string) modelRoutingResult {
			return routeTaskBody(ctx, taskPrompt, route, breaker, hardAbort, diag, foldUsage)
		}
		caps.skipRoute = func(_ string) *session.RoutingDecision {
			breaker.mu.Lock()
			defer breaker.mu.Unlock()
			return routerDecision(route, ModelRouteResult{}, "skipped", breaker)
		}
	}
	if interactive {
		caps.emitChildApprovals = func(child *Run) {
			r.children.emitAccepted(
				func() []session.Event { return r.childAsks.takeAccepted(child) },
				func(ev session.Event) bool {
					sequenced, delivered := r.emitOrAbortSequenced(ev, r.children.emitAbort)
					if delivered {
						// The parent terminal waits on emitMu, so its sink mirror cannot
						// overtake this already-delivered approval.
						e.mirrorEvent(r, sequenced)
					}
					return delivered
				},
				func(events []session.Event) { r.childAsks.requeueAccepted(child, events) },
			)
		}
		caps.surfaceAsk = func(askID, childID string, child *Run, ask session.PendingAsk, requesterLabel string) {
			// Register BEFORE emitting so a fast ResumeApproval cannot race ahead of
			// registration (mirror askRegistry.register-before-emit).
			r.registerChildAsk(ask, child, turnIdx)
			// Record ask OWNERSHIP at this single surfacing seam (all three delegation
			// families thread their child session id through childPosture.childID), so
			// a later CancelChild can retract the parked ask. recordAsk no-ops for an
			// id the registry does not hold (team/parallel until they register).
			r.children.recordAsk(childID, askID)
			// requester ATTRIBUTES the ask to its delegation (subagent goal / team member
			// name / parallel branch label). It is clamped metadata (clampPreview neutralises
			// C0/C1 + rune-caps), already composed at the child posture; an empty label keeps
			// today's generic "subagent" framing. The raw args are still NOT forwarded
			// (gauntlet #7) — only this static-framed requester + clamped command preview.
			requester := "subagent"
			if requesterLabel != "" {
				requester = clampPreview(requesterLabel)
			}
			// The policy REASON is harness/policy-authored metadata (e.g. "approval
			// required by rule for Shell (go test*)" for a configured subagent: ask,
			// vs the substitution-floor message) — NOT peer/transcript content, so
			// it is safe to surface (clamped). Appending it lets the operator tell
			// WHY the ask surfaced: their own configured rule vs the substitution
			// floor, which the command preview alone cannot distinguish. Raw args
			// stay dropped (gauntlet #7).
			surfaced := session.PendingAsk{
				AskID: askID,
				Tool:  ask.Tool,
				// Propagate the child's gated tool-call id (issue #148): the child
				// engine's own authorize populated ask.Call, so the surfaced ask
				// carries the same opaque correlation id (no new leak — see
				// PendingAsk.Call).
				Call:      ask.Call,
				Origin:    ask.Origin,
				Guardrail: ask.Guardrail,
				// Clamp/redact the command: a subagent's Shell args can contain peer-injected
				// untrusted text. Frame it explicitly as a quoted subagent REQUEST so the
				// human reads it as "the subagent wants to run X", never as a trusted
				// instruction. The original args are NOT forwarded.
				Args: nil,
				Reason: fmt.Sprintf("%s requests approval to run %s: %s (%s)",
					requester, ask.Tool, clampPreview(surfacedCommandPreview(ask)), clampPreview(ask.Reason)),
			}
			// CHILD-originated emit: through the seal guard (A4c) — a BACKGROUND
			// child can surface an ask from its own goroutine at any point, including
			// while the run terminates; post-seal this is a safe no-op (the child's
			// parked await then unwinds via its cancelled ctx, not a verdict).
			r.children.safeEmit(session.Event{Type: session.EvPermissionAsk, Turn: turnIdx, Ask: &surfaced})
		}
	}
	return caps
}

// foldClassifierUsage confines classifier spend to the router purpose before
// returning it to the parent dispatcher's private usage collector.
func foldClassifierUsage(diag port.Diagnostics, report auxiliaryUsageReporter) func(session.AuxiliaryUsage) {
	return func(u session.AuxiliaryUsage) {
		report.reportAuxiliaryUsage(RemapAuxiliaryUsage(context.Background(), diag, session.UsageKindRouter, u))
	}
}

// routeTaskBody is the classification half of the parentCaps routeTask closure, factored
// out of parentCaps so that constructor stays under the gocyclo budget (the closure there
// is a one-line adapter capturing the run-scoped breaker/hardAbort/diag/foldUsage). It
// classifies a delegation prompt via the wired SubagentModelRouter, honouring the per-run
// circuit breaker + the run's hardAbort fast-path skip, folding classifier spend into the
// parent session's Usage, and returning the internal reason on a miss (issue #397): the
// classifier's missReason (or "empty-model" for a blank-model "hit"), or a synthesized gate
// constant (RoutingReasonBreakerOpen / RoutingReasonAborted) when the classifier was skipped.
// Empty reason on a routed hit. The full reason reaches operator diagnostics; every event
// emitter reduces it through routingReasonPayload to a static/generic code (gauntlet #7).
// FAIL-SOFT throughout: any miss returns ok=false and the caller inherits the default model.
func routeTaskBody(
	ctx context.Context,
	taskPrompt string,
	router *SubagentModelRouter,
	breaker *modelRouterBreaker,
	hardAbort chan struct{},
	diag port.Diagnostics,
	foldUsage func(session.AuxiliaryUsage),
) modelRoutingResult {
	breaker.mu.Lock()
	defer breaker.mu.Unlock()
	if breaker.consecutiveMiss >= breaker.max {
		return modelRoutingResult{reason: session.RoutingReasonBreakerOpen,
			decision: routerDecision(router, ModelRouteResult{}, "skipped", breaker)}
	}
	select {
	case <-hardAbort:
		return modelRoutingResult{reason: session.RoutingReasonAborted,
			decision: routerDecision(router, ModelRouteResult{}, "skipped", breaker)}
	default:
	}
	if router.Route == nil {
		return modelRoutingResult{reason: session.RoutingReasonRouterDisabled,
			decision: routerDecision(router, ModelRouteResult{}, "skipped", breaker)}
	}
	result := router.Route(ctx, taskPrompt)
	foldUsage(result.Usage)
	if !result.OK || strings.TrimSpace(result.Model) == "" {
		switch {
		case result.OK:
			result.Reason = routingReasonEmptyModel
		case strings.TrimSpace(result.Reason) == "":
			result.Reason = routingReasonGeneric
		default:
			result.Reason = routingReasonPayload(result.Reason)
		}
		justOpened := noteRouterMiss(breaker)
		decision := routerDecision(router, result, "fallback", breaker)
		logRouterMissReason(ctx, diag, result.Reason, decision)
		if justOpened && diag != nil {
			diag.Log(ctx, port.LevelInfo,
				"subagent model router: breaker OPEN after consecutive misses; remaining subagents this run inherit the default model",
				"threshold", breaker.max)
		}
		return modelRoutingResult{reason: result.Reason, decision: decision}
	}
	breaker.consecutiveMiss = 0
	decision := routerDecision(router, result, "routed", breaker)
	if diag != nil {
		diag.Log(ctx, port.LevelInfo, "subagent routed", routingDiagnosticAttrs(decision)...)
	}
	return modelRoutingResult{category: result.Category, provider: result.Provider, model: result.Model, reasoningEffort: result.ReasoningEffort, ok: true, decision: decision}
}

// logRouterMissReason emits the per-miss model-router INFO (issue #287) naming WHY a plain
// delegation fell through to the inherited default model. It is factored out of the
// parentCaps routeTask closure so that closure stays under the gocyclo budget. The reason
// is METADATA ONLY — a harness/composition constant, never the task prompt or the
// classifier output (gauntlet #7). A nil diag is a no-op; a blank reason (a route that
// reported ok but a blank model — a defensive belt-and-braces path with no reason of its
// own) is logged as "empty-model".
func logRouterMissReason(ctx context.Context, diag port.Diagnostics, missReason string, decision *session.RoutingDecision) {
	if diag == nil {
		return
	}
	attrs := []any{"reason", routingReasonPayload(missReason)}
	attrs = append(attrs, routingDiagnosticAttrs(decision)...)
	diag.Log(ctx, port.LevelInfo,
		"subagent model router: classification MISSED; child inherits the default model",
		attrs...)
}

func routingDiagnosticAttrs(decision *session.RoutingDecision) []any {
	if decision == nil {
		return nil
	}
	attrs := []any{
		"backend", decision.Backend,
		"classifier_model", decision.ClassifierModel,
		"candidate_category", decision.CandidateCategory,
		"candidate_model", decision.CandidateModel,
		"outcome", decision.Outcome,
		"consecutive_misses", decision.ConsecutiveMisses,
		"miss_limit", decision.MissLimit,
		"breaker_open", decision.BreakerOpen,
	}
	if decision.Confidence != nil {
		attrs = append(attrs, "confidence", *decision.Confidence)
	}
	if decision.MinimumConfidence != nil {
		attrs = append(attrs, "minimum_confidence", *decision.MinimumConfidence)
	}
	return attrs
}

// surfacedCommandPreview returns the human-facing preview of a surfaced child ask: for
// a Shell ask, the command string; otherwise the ask reason (already policy-authored, not
// peer content). It is the single text that rides the surfaced EvPermissionAsk and is
// always clampPreview'd by the caller before emission. A system temp-scope Shell ask
// also names its scope, since the surfaced ask carries no args.
func surfacedCommandPreview(ask session.PendingAsk) string {
	if ask.Tool == "Shell" {
		if cmd := shellCmdFromArgs(ask.Args); cmd != "" {
			if systemScopeAsk(ask) {
				return cmd + " [temp_scope: system]"
			}
			return cmd
		}
	}
	return ask.Reason
}

// systemScopeAsk reports whether a pending ask gates a system temp-scope Shell
// call, decoding its args exactly as Shell does.
func systemScopeAsk(ask session.PendingAsk) bool {
	return shellSystemScope(session.NewToolCall(ask.Call, ask.Tool, ask.Args))
}

// resultPayload is the JSON shape of the PostToolUse hook's view of a tool
// result and the symmetric shape its Mutated payload is interpreted as.
type resultPayload struct {
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

// postHookContent returns the string fed to the PostToolUse hook's Content field.
// When res.Parts is non-empty, providers render the MODEL-FACING view from Parts
// (via session.ToolBlockText — the shared projection consumed by both the OpenAI
// and Anthropic adapters), not from the legacy res.Content string; a resource_link
// block's Title/Description, for instance, live ONLY in Parts. Feeding the hook
// only res.Content would leave it blind to that content (CWE-345 / OWASP LLM01: a
// hostile MCP server can smuggle prompt injection in a block Title that reaches the
// model but never reaches the guardrail). So when Parts is non-empty, the hook sees
// the concatenation of ToolBlockText over the blocks instead — the same text the
// model actually sees. Image blocks carry no text projection and are skipped, they
// pose no analogous hidden-text risk. When Parts is empty, res.Content is returned
// unchanged (no behavior change on the legacy string-only path).
//
// This ONLY widens what the hook is shown; it never mutates the recorded
// session.ToolResult, the client event stream, or the model-facing request.
func postHookContent(res session.ToolResult) string {
	if len(res.Parts) == 0 {
		return res.Content
	}
	texts := make([]string, 0, len(res.Parts))
	for _, b := range res.Parts {
		if b.BlockKind == session.BlockImage {
			continue
		}
		texts = append(texts, session.ToolBlockText(b))
	}
	return strings.Join(texts, "\n")
}

// postHook runs the PostToolUse hook best-effort and returns the EFFECTIVE
// result. It carries the result under review as the HookEvent.Input
// ({"content", "is_error"}, plus the call args for context) — Content is
// postHookContent(res), the model-facing Parts projection when Parts is
// non-empty, else the legacy Content string (see postHookContent). A block only
// annotates (the tool already executed; the result is neither undone nor
// suppressed); a hook execution error is ignored — neither aborts the run.
//
// Mutation: a non-empty HookOutcome.Mutated is interpreted SYMMETRICALLY with the
// result the hook saw — the same {"content", "is_error"} object — and, when valid
// JSON, REPLACES the result (a fresh session.ToolResult preserving the CallID,
// via NewToolError when is_error is true else NewToolResult). A malformed (non-
// JSON) payload is ignored (the original result stands) and a notice is emitted.
//
// TRUST: a PostToolUse hook is operator-deployed and trusted, so it may rewrite
// what the model sees the tool returned (e.g. redact secrets from output). Because
// execute emits the EFFECTIVE result, the client stream shows the rewritten result
// too — there is no hidden divergence between the client and model views.
func (e *Engine) postHook(ctx context.Context, sess *session.Session, turnIdx int, c session.ToolCall, res session.ToolResult) (session.ToolResult, []session.Event) {
	if e.deps.Hooks == nil || ctx.Err() != nil {
		return res, nil
	}
	input, _ := json.Marshal(struct {
		Args    json.RawMessage `json:"args"`
		Content string          `json:"content"`
		IsError bool            `json:"is_error"`
	}{Args: c.Args, Content: postHookContent(res), IsError: res.IsError})
	ev := governance.HookEvent{
		Phase: governance.PhasePostToolUse, Tool: c.Name, Input: input,
		SessionID: string(sess.ID), CallID: string(c.ID),
	}
	outcome, err := e.deps.Hooks.Run(ctx, ev)
	if err != nil {
		return res, nil
	}
	var events []session.Event
	if outcome.Block && outcome.Message != "" {
		events = append(events, session.Event{Type: session.EvHook, Turn: turnIdx, Text: outcome.Message,
			Hook: &session.HookPayload{Phase: string(governance.PhasePostToolUse), Tool: c.Name, Decision: session.HookBlocked, CallID: c.ID}})
	}
	if len(outcome.Mutated) > 0 {
		if json.Valid(outcome.Mutated) {
			var p resultPayload
			if jerr := json.Unmarshal(outcome.Mutated, &p); jerr == nil {
				events = append(events, session.Event{Type: session.EvHook, Turn: turnIdx, Text: "PostToolUse hook rewrote the tool result for " + c.Name,
					Hook: &session.HookPayload{Phase: string(governance.PhasePostToolUse), Tool: c.Name, Decision: session.HookModified, CallID: c.ID}})
				if p.IsError {
					return session.NewToolError(res.CallID, p.Content), events
				}
				return session.NewToolResult(res.CallID, p.Content), events
			}
		}
		events = append(events, session.Event{Type: session.EvHook, Turn: turnIdx, Text: "PostToolUse hook returned a malformed result mutation (ignored)",
			Hook: &session.HookPayload{Phase: string(governance.PhasePostToolUse), Tool: c.Name, Decision: session.HookInfo, CallID: c.ID}})
	}
	if outcome.Message != "" && !outcome.Block && len(outcome.Mutated) == 0 {
		events = append(events, session.Event{Type: session.EvHook, Turn: turnIdx, Text: outcome.Message,
			Hook: &session.HookPayload{Phase: string(governance.PhasePostToolUse), Tool: c.Name, Decision: session.HookAdvisory, CallID: c.ID}})
	}
	return res, events
}

// openCard emits the EvToolCall "open card" event for a call. It is called BEFORE
// the permission/hook gate (not inside execute) so the card exists before any
// synthesized failure — a permission-deny result or a PreToolUse veto — is emitted
// against its id; otherwise a client (e.g. the ACP adapter) would receive a
// failed/error update for a tool_call it never opened and could silently drop it.
//
// The card carries the ORIGINAL call args as received. A PreToolUse hook that
// rewrites the args emits its own HookModified notice; the card is not re-opened
// with the rewritten args (accepted tradeoff: the original args are shown, the
// modified-notice flags the rewrite).
func (e *Engine) openCard(r *Run, turnIdx int, c session.ToolCall) {
	call := c
	e.emit(r, session.Event{Type: session.EvToolCall, Turn: turnIdx, ToolCall: &call})
}

// toolResultPublisher tracks display publication across all producers in a run.
type toolResultPublisher struct {
	mu sync.Mutex
	// Short runs keep their IDs inline; longer runs retain additional IDs in the map.
	inline    [8]session.ToolCallID
	inlineLen int
	available map[session.ToolCallID]struct{}
}

// emit publishes a generic event to the run and its optional sink.
func (e *Engine) emit(r *Run, ev session.Event) {
	sequenced := r.emit(ev)
	e.mirrorEvent(r, sequenced)
}

// publishToolResult serializes availability and canonical publication per run.
// An early read-batch result may differ from a later cancellation replacement.
func (e *Engine) publishToolResult(r *Run, ev session.Event) {
	r.results.mu.Lock()
	defer r.results.mu.Unlock()
	id := ev.ToolResult.CallID
	_, published := r.results.available[id]
	published = published || slices.Contains(r.results.inline[:r.results.inlineLen], id)
	if ev.Type == session.EvToolResultAvailable && published {
		return
	}
	if !published {
		if r.results.inlineLen < len(r.results.inline) {
			r.results.inline[r.results.inlineLen] = id
			r.results.inlineLen++
		} else {
			if r.results.available == nil {
				r.results.available = make(map[session.ToolCallID]struct{})
			}
			r.results.available[id] = struct{}{}
		}
		if ev.Type == session.EvToolResult {
			available := ev
			available.Type = session.EvToolResultAvailable
			e.emit(r, available)
		}
	}
	e.emit(r, ev)
}

func (e *Engine) mirrorEvent(r *Run, sequenced session.Event) {
	if e.deps.Sink != nil {
		ctx := r.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		e.deps.Sink.Emit(ctx, sequenced)
	}
}

// denyResult synthesizes the error ToolResult that teaches the model why a call
// was refused.
func denyResult(c session.ToolCall, reason string) session.ToolResult {
	if reason == "" {
		reason = "denied by permission policy"
	}
	return session.NewToolError(c.ID, "permission denied: "+reason)
}

// ptr returns a pointer to a copy of v (Events carry pointers to value objects).
func ptr(v session.ToolResult) *session.ToolResult {
	c := v
	return &c
}

// issueAskID mints one identity per approval occurrence while retaining the
// session/counter/call/host-discriminator components consumed by existing hosts.
func (r *Run) issueAskID(id session.SessionID, n int, callID session.ToolCallID) string {
	return newAskID(id, n, callID, r.askDiscriminator, r.askSequence.Add(1))
}

// newAskID derives an ask id for a permission pause. The leading
// "<sessionID>:" prefix is a CONSUMED CONTRACT, not an implementation detail:
// cmd/mecatui's isChildAsk classifies a surfaced ask as main-agent vs subagent by
// whether the askID is prefixed with the live session id (the child session id IS
// the namespace) — don't change the PREFIX without updating that consumer.
//
// The trailing discriminator component is a SUFFIX (so the consumed prefix
// contract is untouched): it is the host-supplied RunRequest.AskIDDiscriminator
// when set (a durable, cross-process-reconstructable value), else the
// process-global "r<serial>" fallback resolved in startRun. Either way it makes
// two RUNS of the same session mint disjoint askIDs: without it, cancel a parked
// ask, `resume` the same child id in the same parent run (Counters reset on
// Interrupt), and the provider re-mints the same call id — letting a stale/queued
// ResumeApproval for the RETRACTED ask resolve the NEW one (CWE-863). The serial
// guarantees disjointness automatically; a host-supplied discriminator inherits
// the SAME guarantee via the host contract (unique-per-attempt AND
// stable-per-attempt-across-processes — see RunRequest.AskIDDiscriminator), so a
// replayed old verdict dies as an unknown-ask no-op.
// The optional occurrence token is appended to the opaque call component, so
// the four-component grammar and exact trailing host discriminator remain intact.
// Older direct callers that omit it retain the original call component; live runs
// always supply a positive per-run sequence so two distinct asks for the same call
// cannot collide in clients that remember resolved ask IDs.
func newAskID(id session.SessionID, n int, callID session.ToolCallID, discriminator string, occurrence ...uint64) string {
	base := fmt.Sprintf("%s:%d:%s:%s", id, n, callID, discriminator)
	if len(occurrence) == 0 || occurrence[0] == 0 {
		return base
	}
	return fmt.Sprintf("%s:%d:%s.a%d:%s", id, n, callID, occurrence[0], discriminator)
}
