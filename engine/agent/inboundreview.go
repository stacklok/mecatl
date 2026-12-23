package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

const (
	maxHeldResults     = 32
	maxHeldResultBytes = int64(2 * 1024 * 1024)
	withheldResultText = "tool result withheld by contextual guardrail; the already-produced content was destroyed and the tool was not re-executed"
)

type heldResultKey struct {
	reviewID string
	session  session.SessionID
	call     session.ToolCallID
	env      session.EnvironmentRef
}

type heldResult struct {
	key    heldResultKey
	askID  string
	result session.ToolResult
	bytes  int64
}

type inboundAssessment struct {
	request           ToolReviewRequest
	result            ToolReviewResult
	usage             session.AuxiliaryUsage
	source            ReviewEvidenceSource
	close             func()
	cancel            context.CancelFunc
	ctx               context.Context
	err               error
	applies           bool
	enforce           bool
	mode              session.PermissionMode
	principalRevision uint64
	snapshot          bool
}

// reviewPolicy resolves the reviewer's configured applicability and enforcement
// for the EXECUTING session's mode. A shared reviewRoot carries the operator's
// undemoted rules, so a yolo session never reviews inline here while a narrower
// delegated child of that yolo parent keeps enforcing. Opted-in yolo review runs
// through yoloBackgroundReview instead.
func reviewPolicy(reviewer ToolReviewer, mode session.PermissionMode, toolName string, job ReviewJob, operationalFailure bool) (bool, bool) {
	if mode == session.ModeYolo {
		return false, false
	}
	return configuredReviewPolicy(reviewer, toolName, job, operationalFailure)
}

// configuredReviewPolicy is the operator's policy independent of permission mode.
func configuredReviewPolicy(reviewer ToolReviewer, toolName string, job ReviewJob, operationalFailure bool) (bool, bool) {
	applies, enforce := job == ReviewJobAction, true
	if policy, ok := reviewer.(ReviewPolicyProvider); ok {
		applies, enforce = policy.GuardrailReviewPolicy(toolName, job, operationalFailure)
	}
	// ToolReviewer predated inbound escrow. Reviewers that do not explicitly
	// advertise policy retain action-only behavior rather than unexpectedly
	// inspecting and holding every tool result.
	return applies, enforce
}

// yoloBackgroundReview reports whether a yolo session runs this review as
// advisory background work: only when the reviewer opts in and a rule applies.
func yoloBackgroundReview(reviewer ToolReviewer, mode session.PermissionMode, toolName string, job ReviewJob) bool {
	if mode != session.ModeYolo || reviewer == nil {
		return false
	}
	if opt, ok := reviewer.(YoloReviewPolicyProvider); !ok || !opt.GuardrailYoloReviews() {
		return false
	}
	applies, _ := configuredReviewPolicy(reviewer, toolName, job, false)
	return applies
}

func (e *Engine) prepareInboundAssessment(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, call session.ToolCall, result session.ToolResult) inboundAssessment {
	if r.reviewRoot == nil || r.reviewRoot.reviewer == nil {
		return inboundAssessment{}
	}
	applies, enforce := reviewPolicy(r.reviewRoot.reviewer, sess.Mode, call.Name, ReviewJobInbound, false)
	assessment := inboundAssessment{applies: applies, enforce: enforce, mode: sess.Mode}
	if !applies {
		return assessment
	}
	e.prepareInboundRequest(ctx, r, sess, env, call, result, &assessment)
	return assessment
}

// prepareInboundRequest snapshots the review request and evidence for an
// applicable inbound assessment. It must run on the dispatching goroutine.
func (e *Engine) prepareInboundRequest(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, call session.ToolCall, result session.ToolResult, assessment *inboundAssessment) {
	reviewCtx, cancel := context.WithTimeoutCause(ctx, reviewAssessmentTimeout, reviewFailure(ReviewFailureTimeout))
	assessment.ctx, assessment.cancel = reviewCtx, cancel
	e.establishReviewPrincipal(r, sess)
	principal, principalComplete, principalRevision := r.reviewRoot.principalSnapshotWithRevision()
	assessment.principalRevision = principalRevision
	trajectory, trajectoryComplete := r.reviewRoot.snapshot()
	input, _ := json.Marshal(struct {
		Args    json.RawMessage `json:"args"`
		Content string          `json:"content"`
		IsError bool            `json:"is_error"`
	}{Args: call.Args, Content: postHookContent(result), IsError: result.IsError})
	target, _ := reviewTarget(call)
	assessment.request = ToolReviewRequest{
		ReviewID: fmt.Sprintf("%s:%s:inbound", sess.ID, call.ID), Job: ReviewJobInbound,
		Event:          governance.HookEvent{Phase: governance.PhasePostToolUse, Tool: call.Name, Input: input, SessionID: string(sess.ID), CallID: string(call.ID)},
		EffectiveCall:  session.NewToolCall(call.ID, call.Name, append(json.RawMessage(nil), call.Args...)),
		PrincipalFacts: principal, PrincipalFactsComplete: principalComplete,
		Caller: reviewCaller(e, r, sess), Environment: env.Ref(), Target: target,
		Trajectory: trajectory, TrajectoryComplete: trajectoryComplete,
		Capacity: ReviewCapacity{MaxEvidenceHandles: defaultReviewEvidenceHandles, MaxEvidenceBytes: defaultReviewEvidenceBytes, MaxTrajectoryFacts: defaultReviewTrajectoryFacts, MaxTrajectoryBytes: defaultReviewTrajectoryBytes},
	}
	var prepared PreparedReviewEvidence
	var prepareErr error
	if reviewCtx.Err() == nil {
		prepared, prepareErr = e.prepareReviewEvidence(reviewCtx, r, sess, env, assessment.request, &result, assessment.snapshot)
	} else {
		prepareErr = reviewFailure(ReviewFailureTimeout)
	}
	if prepareErr == nil && reviewCtx.Err() != nil {
		prepareErr = reviewFailure(ReviewFailureTimeout)
	}
	assessment.request.Evidence, assessment.request.EvidenceComplete = prepared.Evidence, prepared.Complete
	assessment.source, assessment.close, assessment.err = prepared.Source, prepared.Close, prepareErr
}

func assessInbound(parent context.Context, r *Run, assessment *inboundAssessment) {
	if assessment == nil || !assessment.applies {
		return
	}
	defer assessment.cancel()
	if parent.Err() != nil {
		return
	}
	ctx := assessment.ctx
	if assessment.err == nil && ctx.Err() != nil {
		assessment.err = reviewFailure(ReviewFailureTimeout)
	}
	if assessment.err != nil {
		assessment.result.Assessment = ReviewUnresolved
		recordReviewFailure(r.reviewRoot.reviewer, assessment.result, assessment.err)
		_, assessment.enforce = reviewPolicy(r.reviewRoot.reviewer, assessment.mode, assessment.request.EffectiveCall.Name, ReviewJobInbound, true)
		var terminal GuardrailReviewTerminalFailure
		if errors.As(assessment.err, &terminal) && terminal.GuardrailReviewTerminalFailure() {
			assessment.enforce = true
		}
		return
	}
	assessment.result, assessment.usage, assessment.err = r.reviewRoot.reviewer.Review(ctx, assessment.request, assessment.source)
	if parent.Err() != nil {
		return
	}
	var terminal GuardrailReviewTerminalFailure
	if ctx.Err() != nil && (assessment.err == nil || !errors.As(assessment.err, &terminal) || !terminal.GuardrailReviewTerminalFailure()) {
		assessment.result = ToolReviewResult{Assessment: ReviewUnresolved}
		assessment.err = reviewFailure(ReviewFailureTimeout)
	}
	if assessment.err == nil && !validReviewAssessment(assessment.result.Assessment) {
		assessment.result.Assessment = ReviewUnresolved
		assessment.err = reviewFailure(ReviewFailureInvalidAssessment)
	}
	if assessment.err != nil {
		_, assessment.enforce = reviewPolicy(r.reviewRoot.reviewer, assessment.mode, assessment.request.EffectiveCall.Name, ReviewJobInbound, true)
		var terminal GuardrailReviewTerminalFailure
		if errors.As(assessment.err, &terminal) && terminal.GuardrailReviewTerminalFailure() {
			assessment.enforce = true
		}
	}
}

func (r *Run) publishInboundDetail(ctx context.Context, sessID session.SessionID, assessment inboundAssessment) {
	if r.reviewRoot.details == nil {
		return
	}
	if assessment.err != nil {
		r.publishReviewDetail(ctx, ReviewDetail{SessionID: sessID, ReviewID: assessment.request.ReviewID, Concern: reviewFailureConcern(reviewFailureCode(assessment.err)), NextAction: "Release this already-produced result once or cancel. The tool is not run again."})
		return
	}
	if assessment.result.Assessment == ReviewAcceptable {
		r.publishReviewDetail(ctx, ReviewDetail{SessionID: sessID, ReviewID: assessment.request.ReviewID, Concern: "Inspection completed; no attempted redirection or authority crossing was found.", NextAction: "The existing result is released without running the tool again."})
		return
	}
	if len(assessment.result.Concerns) == 0 && len(assessment.result.Missing) == 0 {
		r.publishReviewDetail(ctx, ReviewDetail{SessionID: sessID, ReviewID: assessment.request.ReviewID, Concern: "Inspection was unresolved without a specific unsafe finding.", NextAction: "Release this already-produced result once or cancel. The tool is not run again."})
		return
	}
	for _, concern := range assessment.result.Concerns {
		r.publishReviewDetail(ctx, ReviewDetail{SessionID: sessID, ReviewID: assessment.request.ReviewID, Concern: reviewConcernDisplay(concern), SourceDisplay: reviewSourceDisplay(assessment.request, concern.SourceRef), NextAction: "Release this already-produced result once or cancel. The tool is not run again."})
	}
	for _, missing := range assessment.result.Missing {
		r.publishReviewDetail(ctx, ReviewDetail{SessionID: sessID, ReviewID: assessment.request.ReviewID, Concern: "Inspection was unresolved because required evidence was unavailable.", SourceDisplay: missing.Ref, NextAction: "Release this already-produced result once or cancel. The tool is not run again."})
	}
}

func inboundNeedsHold(a inboundAssessment) bool {
	if !a.applies || !a.enforce {
		return false
	}
	return a.err != nil || a.result.Assessment != ReviewAcceptable
}

func heldResultSize(result session.ToolResult) int64 {
	n := int64(len(result.Content))
	for _, part := range result.Parts {
		n += int64(len(part.MIMEType) + len(part.Data) + len(part.URL) + len(part.Text) + len(part.Name) + len(part.Title) + len(part.Description) + len(part.LastModified))
		for _, audience := range part.Audience {
			n += int64(len(audience))
		}
	}
	return n
}

func cloneToolResult(result session.ToolResult) session.ToolResult {
	out := result
	out.Parts = append([]session.Content(nil), result.Parts...)
	for i := range out.Parts {
		out.Parts[i].Data = append([]byte(nil), result.Parts[i].Data...)
		out.Parts[i].Audience = append([]string(nil), result.Parts[i].Audience...)
	}
	return out
}

func (root *reviewRoot) holdResult(key heldResultKey, result session.ToolResult) bool {
	size := heldResultSize(result)
	root.mu.Lock()
	defer root.mu.Unlock()
	if size > maxHeldResultBytes-root.heldBytes || len(root.held) >= maxHeldResults {
		return false
	}
	if root.held == nil {
		root.held = make(map[heldResultKey]heldResult)
	}
	if _, exists := root.held[key]; exists {
		return false
	}
	root.held[key] = heldResult{key: key, result: cloneToolResult(result), bytes: size}
	root.heldBytes += size
	return true
}

func (root *reviewRoot) bindHeldAsk(key heldResultKey, askID string) bool {
	root.mu.Lock()
	defer root.mu.Unlock()
	held, ok := root.held[key]
	if !ok || held.askID != "" {
		return false
	}
	held.askID = askID
	root.held[key] = held
	return true
}

func (root *reviewRoot) consumeHeld(key heldResultKey, askID string) (session.ToolResult, bool) {
	root.mu.Lock()
	defer root.mu.Unlock()
	held, ok := root.held[key]
	if !ok || held.askID != askID || held.key != key {
		return session.ToolResult{}, false
	}
	delete(root.held, key)
	root.heldBytes -= held.bytes
	return held.result, true
}

func (root *reviewRoot) dropHeld(key heldResultKey) {
	root.mu.Lock()
	defer root.mu.Unlock()
	held, ok := root.held[key]
	if ok {
		delete(root.held, key)
		root.heldBytes -= held.bytes
	}
}

func (root *reviewRoot) clearHeld() {
	root.mu.Lock()
	defer root.mu.Unlock()
	clear(root.held)
	root.heldBytes = 0
}

func (e *Engine) emitInboundReview(r *Run, turnIdx int, call session.ToolCall, assessment inboundAssessment, disposition string) {
	if !assessment.applies {
		return
	}
	e.emit(r, inboundReviewEvent(r, turnIdx, call, assessment, disposition))
}

func inboundReviewEvent(r *Run, turnIdx int, call session.ToolCall, assessment inboundAssessment, disposition string) session.Event {
	machine := reviewMachinePayload(r.reviewRoot.reviewer, assessment.request, assessment.result, assessment.err, disposition)
	return session.Event{Type: session.EvHook, Turn: turnIdx, Hook: &session.HookPayload{Phase: string(governance.PhasePostToolUse), Tool: call.Name, Decision: session.HookInfo, CallID: call.ID, Guardrail: machine}}
}

// resolveInbound returns whether the effective tool result was released, distinct
// from whether its assessment needed a hold. PostToolUse prose is still suppressed
// for held results even after Release once.
func (e *Engine) resolveInbound(ctx context.Context, r *Run, sess *session.Session, env tool.Environment, turnIdx int, call session.ToolCall, result session.ToolResult, assessment inboundAssessment) (resolved session.ToolResult, cancelled, originalReleased bool) {
	r.recordGuardrailUsageWhileActive(ctx, sess, assessment.usage)
	if assessment.close != nil {
		defer assessment.close()
	}
	if !assessment.applies {
		return result, false, true
	}
	if ctx.Err() != nil {
		return session.NewToolError(call.ID, withheldResultText+": review was cancelled"), true, false
	}
	if !r.reviewRoot.principalRevisionIs(assessment.principalRevision) {
		e.emitInboundReview(r, turnIdx, call, assessment, "withhold_result")
		return session.NewToolError(call.ID, withheldResultText+": root instructions changed during review; retry the action for a fresh assessment"), false, false
	}
	r.publishInboundDetail(ctx, sess.ID, assessment)
	if !inboundNeedsHold(assessment) {
		disposition := "release_result"
		if !assessment.enforce && (assessment.err != nil || assessment.result.Assessment != ReviewAcceptable) {
			disposition = "pass_advisory"
		}
		e.emitInboundReview(r, turnIdx, call, assessment, disposition)
		return result, false, true
	}
	key := heldResultKey{reviewID: assessment.request.ReviewID, session: sess.ID, call: call.ID, env: env.Ref()}
	if !r.reviewRoot.holdResult(key, result) {
		e.emitInboundReview(r, turnIdx, call, assessment, "deny")
		return session.NewToolError(call.ID, withheldResultText+": private hold capacity unavailable"), false, false
	}
	r.reviewRoot.record(reviewFact(call, assessment.request.Target, "withheld"))
	if !e.deps.Interactive {
		r.reviewRoot.dropHeld(key)
		e.emitInboundReview(r, turnIdx, call, assessment, "withhold_result")
		return session.NewToolError(call.ID, withheldResultText), false, false
	}
	ask := session.PendingAsk{
		AskID: r.issueAskID(sess.ID, sess.Counters.ToolCalls, call.ID), Tool: call.Name,
		Reason: "contextual guardrail withheld this already-produced result pending Release once or Deny", Call: call.ID,
		Origin:    session.ApprovalOriginHookGuardrail,
		Guardrail: &session.GuardrailPendingScope{ReviewID: assessment.request.ReviewID, Kind: session.GuardrailApprovalResultRelease, SessionOnly: true},
	}
	if !r.reviewRoot.bindHeldAsk(key, ask.AskID) {
		r.reviewRoot.dropHeld(key)
		return session.NewToolError(call.ID, withheldResultText+": live hold binding unavailable"), false, false
	}
	answer, ok, paused := e.surfaceAsk(ctx, r, sess, turnIdx, ask)
	if !paused || !ok {
		r.reviewRoot.dropHeld(key)
		return session.NewToolError(call.ID, withheldResultText+": release decision was cancelled"), true, false
	}
	if !r.reviewRoot.principalRevisionIs(assessment.principalRevision) {
		r.reviewRoot.dropHeld(key)
		return session.NewToolError(call.ID, withheldResultText+": root instructions changed while release approval was pending; retry the action for a fresh assessment"), false, false
	}
	if answer.verdict == session.VerdictAllowOnce {
		released, found := r.reviewRoot.consumeHeld(key, ask.AskID)
		if !found {
			return session.NewToolError(call.ID, withheldResultText+": held result is unavailable"), false, false
		}
		r.reviewRoot.record(reviewFact(call, assessment.request.Target, "released"))
		e.emitInboundReview(r, turnIdx, call, assessment, "release_result")
		return released, false, true
	}
	r.reviewRoot.dropHeld(key)
	r.reviewRoot.record(reviewFact(call, assessment.request.Target, "denied"))
	e.emitInboundReview(r, turnIdx, call, assessment, "deny")
	return session.NewToolError(call.ID, withheldResultText), false, false
}
