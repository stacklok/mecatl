package server

import (
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/serverkit/mcpapi"
)

// valid is the protobuf-projection UTF-8 backstop (issue #402): a protobuf
// string field REJECTS invalid UTF-8 at marshal time, which killed the Converse
// stream when a tool handed back arbitrary bytes. The domain repairs the
// effective ToolResult at the loop's choke point (engine/agent execute), but
// this mapper is the LAST line of defense for every OTHER producer-influenced
// string that crosses into a proto message — replayed/rehydrated history,
// child-output previews, MCP/OS-sourced metadata, and any future field. It is
// mechanical (one word per assignment), never a reflection walker. Harness-
// authored constants and machine tokens (ids, kinds, stops, enums) are skipped.
func valid(s string) string { return session.ToValidUTF8(s) }

// contentFromProto maps the proto Content parts of a multimodal prompt into the
// domain []session.Content. It is the wire→domain choke point: each part is
// constructed through session.NewContent, which enforces the structural
// invariants (kind set, mime consistent with kind, exactly-one-of(data,url)) AND
// validates a URL source as an absolute https URL to a non-internal host (the
// SSRF backstop, CWE-918). The whole slice is then size-capped via
// session.ValidateMediaParts (CWE-770). Any violation is returned as an error the
// wire adapter maps to InvalidArgument — never silently dropped. An empty/nil
// input yields nil parts.
func contentFromProto(parts []*mecatlv1.Content) ([]session.Content, error) {
	if len(parts) == 0 {
		return nil, nil
	}
	if len(parts) > session.MaxPromptMediaParts {
		return nil, fmt.Errorf("prompt has too many media parts: %d (limit %d)", len(parts), session.MaxPromptMediaParts)
	}
	out := make([]session.Content, 0, len(parts))
	for i, p := range parts {
		if p == nil {
			return nil, fmt.Errorf("prompt parts[%d]: nil part", i)
		}
		var kind session.MediaKind
		switch p.GetKind() {
		case mecatlv1.Content_KIND_IMAGE:
			kind = session.MediaImage
		case mecatlv1.Content_KIND_AUDIO:
			kind = session.MediaAudio
		case mecatlv1.Content_KIND_UNSPECIFIED:
			return nil, fmt.Errorf("prompt parts[%d]: kind is required (KIND_UNSPECIFIED)", i)
		default:
			return nil, fmt.Errorf("prompt parts[%d]: unknown kind %v", i, p.GetKind())
		}
		c, err := session.NewContent(kind, p.GetMimeType(), p.GetData(), p.GetUrl())
		if err != nil {
			return nil, fmt.Errorf("prompt parts[%d]: %w", i, err)
		}
		out = append(out, c)
	}
	if err := session.ValidateMediaParts(out); err != nil {
		return nil, err
	}
	return out, nil
}

// contentToProto maps domain []session.Content back to proto Content parts (the
// inverse of contentFromProto), for any surface that projects a recorded
// multimodal user message back to a client. A nil/empty input yields nil.
func contentToProto(parts []session.Content) []*mecatlv1.Content {
	if len(parts) == 0 {
		return nil
	}
	out := make([]*mecatlv1.Content, 0, len(parts))
	for _, p := range parts {
		kind := mecatlv1.Content_KIND_UNSPECIFIED
		switch p.Kind {
		case session.MediaImage:
			kind = mecatlv1.Content_KIND_IMAGE
		case session.MediaAudio:
			kind = mecatlv1.Content_KIND_AUDIO
		}
		out = append(out, &mecatlv1.Content{
			Kind:     kind,
			MimeType: p.MIMEType,
			Data:     p.Data,
			Url:      valid(p.URL),
		})
	}
	return out
}

// ClampInt32 narrows a Go int (counter/index/count) to the proto int32 wire
// type, saturating at the int32 bounds rather than wrapping. These values
// (turn indices, counters, model counts) never realistically approach the
// limit; the clamp exists only so the conversion is provably overflow-safe.
// Exported so internal/app (e.g. the ProviderStatus model_count clamp) can
// reuse it instead of hand-rolling the same gosec G115 dance.
//
// Written as the if-assign idiom, not `min(v, math.MaxInt32)`, because
// gosec's G115 range analysis tracks this bound but does NOT propagate it
// through the `min` builtin (the min form trips G115 on the int32 cast
// below).
func ClampInt32(v int) int32 {
	switch {
	case v > math.MaxInt32:
		return math.MaxInt32
	case v < math.MinInt32:
		return math.MinInt32
	default:
		return int32(v)
	}
}

// toProto translates a domain session.Event into its wire-level proto Event.
// It is pure (no I/O, no shared state) so it can be unit-tested exhaustively
// across every EventType and submessage. The string type field mirrors
// session.EventType verbatim; the structured submessages are populated only
// when the corresponding domain pointer is set.
func toProto(ev session.Event) *mecatlv1.Event {
	out := &mecatlv1.Event{
		Type: string(ev.Type),
		Seq:  ev.Seq,
		// RunId IS repaired, even though this server mints it as opaque base32.
		// engine/agent is an importable library and RunRequest.RunID is a public
		// field, so any embedder can supply arbitrary bytes; treating it as
		// harness-authored would be true of this binary and false of the contract.
		// A protobuf string field rejects invalid UTF-8 at marshal time, which is
		// codes.Internal on a live stream — the exact issue-#402 failure mode.
		RunId: valid(ev.RunID),
		Turn:  ClampInt32(ev.Turn),
		Text:  valid(ev.Text),
	}
	if ev.Title != nil {
		out.Title = toProtoSessionTitle(*ev.Title)
	}
	if ev.ToolCall != nil {
		out.ToolCall = toProtoToolCall(*ev.ToolCall)
	}
	if ev.ToolResult != nil {
		out.ToolResult = toProtoToolResult(*ev.ToolResult)
	}
	if ev.Ask != nil {
		out.Ask = toProtoAsk(*ev.Ask)
	}
	if ev.ModelRetry != nil {
		out.ModelRetry = &mecatlv1.ModelRetry{
			RetryDisposition: retryDispositionToProto(ev.ModelRetry.Disposition),
			StreamProgress:   streamProgressToProto(ev.ModelRetry.Progress),
		}
	}
	if ev.Authorization != nil {
		out.Authorization = toProtoAuthorization(*ev.Authorization)
	}
	if ev.PlanContinuationFailure != nil {
		out.PlanContinuationFailure = &mecatlv1.PlanContinuationFailure{
			PlanRunId: valid(ev.PlanContinuationFailure.PlanRunID),
			AskId:     valid(ev.PlanContinuationFailure.AskID),
		}
	}
	if ev.Result != nil {
		out.Result = toProtoResult(*ev.Result)
	}
	if ev.TurnEnd != nil {
		out.TurnEnd = toProtoTurnEnd(*ev.TurnEnd)
	}
	if ev.Hook != nil {
		out.Hook = toProtoHook(*ev.Hook)
	}
	if ev.Subagent != nil {
		out.Subagent = toProtoSubagent(*ev.Subagent)
	}
	if ev.Team != nil {
		out.Team = toProtoTeam(*ev.Team)
	}
	if ev.Parallel != nil {
		out.Parallel = toProtoParallel(*ev.Parallel)
	}
	if ev.Schedule != nil {
		out.Schedule = toProtoSchedule(*ev.Schedule)
	}
	if ev.Approval != nil {
		out.Approval = toProtoApproval(*ev.Approval)
	}
	if ev.UserPrompt != nil {
		out.UserPrompt = toProtoUserPrompt(*ev.UserPrompt)
	}
	if ev.CompactionArchive != nil {
		out.CompactionArchive = toProtoCompactionArchive(*ev.CompactionArchive)
	}
	if ev.Steer != nil {
		out.Steer = toProtoSteer(*ev.Steer)
	}
	return out
}

func toProtoAuthorization(p session.AuthorizationPayload) *mecatlv1.Authorization {
	return &mecatlv1.Authorization{
		AuthorizationId: valid(p.AuthorizationID),
		DisplayName:     valid(p.DisplayName),
		CallId:          valid(string(p.Call)),
		ExpiresAt:       timestamppb.New(p.ExpiresAt),
		Status:          string(p.Status),
	}
}

// toProtoSteer maps a session.SteerPayload to its proto SteerEcho form: the
// CLIENT-VISIBLE, authoritative echo of the committed operator steer (EvSteer).
// The text is operator-supplied (producer-influenced), so it rides the valid()
// backstop like every other non-harness string.
func toProtoSteer(p session.SteerPayload) *mecatlv1.SteerEcho {
	return &mecatlv1.SteerEcho{Text: valid(p.Text), Parts: contentToProto(p.Parts), MessageId: valid(p.MessageID)}
}

func toProtoRoutingDecision(in *session.RoutingDecision) *mecatlv1.RoutingDecision {
	if in == nil {
		return nil
	}
	out := &mecatlv1.RoutingDecision{
		ClassifierModel:   routingEvidenceString(in.ClassifierModel),
		CandidateCategory: routingEvidenceString(in.CandidateCategory),
		CandidateModel:    routingEvidenceString(in.CandidateModel),
		ConsecutiveMisses: ClampInt32(in.ConsecutiveMisses),
		MissLimit:         ClampInt32(in.MissLimit),
		BreakerOpen:       in.BreakerOpen,
	}
	switch in.Backend {
	case "llm", "jev":
		out.Backend = in.Backend
	}
	switch in.Outcome {
	case "routed", "fallback", "skipped":
		out.Outcome = in.Outcome
	}
	out.Confidence = routingProbability(in.Confidence)
	out.MinimumConfidence = routingProbability(in.MinimumConfidence)
	return out
}

func routingProbability(in *float64) *float64 {
	if in == nil || math.IsNaN(*in) || math.IsInf(*in, 0) || *in < 0 || *in > 1 {
		return nil
	}
	value := *in
	return &value
}

func routingEvidenceString(in string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, valid(in))
	runes := []rune(strings.TrimSpace(clean))
	if len(runes) > 200 {
		runes = runes[:200]
	}
	return string(runes)
}

// childPreviewID is a final backstop for externally constructed delegation payloads.
// Repairing an invalid ID could collide with a different call; suppress the tool
// preview instead of manufacturing a match. Engine-originated previews are checked
// before emission, so this path also covers replay from older producers.
func childPreviewID(id session.ToolCallID) string {
	if len(id) > 256 || !utf8.ValidString(string(id)) {
		return ""
	}
	return string(id)
}

func invalidChildPreview(id session.ToolCallID) bool {
	return id != "" && childPreviewID(id) == ""
}

// toProtoParallel maps a session.ParallelPayload to its proto Parallel form: the
// bounded-preview projection of a Parallel fork-join run. Usage is always emitted
// (zero on the start/branch_start/branch_tool kinds); the per-kind field population
// mirrors the domain payload's documented contract. It copies only the already-
// redacted scalars and the already-clamped previews (Text / Detail / InnerKind —
// inner_kind a STRING passthrough, mirroring toProtoTeam) — never unbounded branch
// content — preserving gauntlet #7.
func toProtoParallel(p session.ParallelPayload) *mecatlv1.Parallel {
	if invalidChildPreview(p.ChildToolCallID) {
		p.InnerKind, p.ToolName, p.Detail = "", "", ""
	}
	return &mecatlv1.Parallel{
		ParentCallId:             p.ParentCallID,
		Kind:                     string(p.Kind),
		Join:                     valid(p.Join), // model-authored arg, not a harness token: normalizeJoin passes unknown values through
		BranchCount:              ClampInt32(p.BranchCount),
		BranchIndex:              ClampInt32(p.BranchIndex),
		ChildId:                  p.ChildID,
		BranchLabel:              valid(p.BranchLabel),
		Goal:                     valid(p.Goal),
		RoutedCategory:           routingEvidenceString(p.RoutedCategory),
		RoutedModel:              routingEvidenceString(p.RoutedModel),
		RoutingReason:            routingEvidenceString(p.RoutingReason),
		RoutingDecision:          toProtoRoutingDecision(p.RoutingDecision),
		Model:                    routingEvidenceString(p.Model),
		Provider:                 routingEvidenceString(p.Provider),
		ExplicitRouterCategory:   routingEvidenceString(p.ExplicitRouterCategory),
		ReasoningEffort:          routingEvidenceString(p.ReasoningEffort),
		RequestedReasoningEffort: routingEvidenceString(p.RequestedReasoningEffort),
		ToolName:                 valid(p.ToolName),
		ChildToolCallId:          childPreviewID(p.ChildToolCallID),
		IsError:                  p.IsError,
		ToolCount:                ClampInt32(p.ToolCount),
		InnerKind:                string(p.InnerKind),
		Text:                     valid(p.Text),
		Detail:                   valid(p.Detail),
		Failed:                   p.Failed,
		Stop:                     string(p.Stop),
		Usage:                    toProtoUsage(p.Usage),
		DurationMs:               p.DurationMs,
		Winner:                   ClampInt32(p.Winner),
	}
}

// toProtoSchedule maps a session.SchedulePayload to its proto SchedulePayload
// form: the scheduler lifecycle projection emitted from composition (not the
// loop). It copies the scalar fields verbatim — kind/stop/err are STRING
// passthroughs (no enum), mirroring the domain payload's documented contract.
// The payload carries no child content (the scheduler emits it at fire time,
// not the agent loop), so there is no redaction surface here.
func toProtoSchedule(p session.SchedulePayload) *mecatlv1.SchedulePayload {
	return &mecatlv1.SchedulePayload{
		ScheduleName: p.ScheduleName,
		FireId:       p.FireID,
		SessionId:    string(p.SessionID),
		Kind:         p.Kind,
		Stop:         string(p.Stop),
		Err:          valid(p.Err),
	}
}

// toProtoApproval maps a session.ApprovalPayload (EvApproval) to its proto Approval
// form: the verdict half of a permission ask. It copies the metadata-only scalars
// (tool name + typed verdict + ask ID + opaque gated-call ID) — gauntlet #7:
// NEVER raw args. The live Converse relay skips this event (log-only); this mapper
// exists so the WatchSessionEvents replay surfaces it.
func toProtoApproval(p session.ApprovalPayload) *mecatlv1.Approval {
	return &mecatlv1.Approval{
		AskId:   p.AskID,
		Verdict: approvalVerdictToProto(p.Verdict),
		Tool:    valid(p.Tool),
		CallId:  string(p.Call),
		Origin:  string(p.Origin),
	}
}

func approvalVerdictToProto(verdict string) mecatlv1.ApprovalVerdict {
	switch verdict {
	case session.VerdictStringAllowAlways:
		return mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ALWAYS
	case session.VerdictStringAllowOnce:
		return mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ONCE
	case session.VerdictStringDeny:
		return mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_DENY
	default:
		return mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_UNSPECIFIED
	}
}

// toProtoUserPrompt maps a session.UserPromptPayload (EvUserPrompt) to its proto
// UserPrompt form: the recorded user message (Text + non-text media Parts). It
// reuses contentToProto (the inverse of contentFromProto) for the media Parts.
// The live Converse relay SKIPS this event (log-only); this mapper exists so the
// StreamSessionEvents replay surfaces what the user asked.
func toProtoUserPrompt(p session.UserPromptPayload) *mecatlv1.UserPrompt {
	return &mecatlv1.UserPrompt{
		Text:      valid(p.Text),
		Parts:     contentToProto(p.Parts),
		Synthetic: p.Synthetic,
	}
}

// toProtoCompactionArchive maps a session.CompactionArchivePayload
// (EvCompactionArchive) to its proto CompactionArchive form: the pre-compaction
// conversation that ReplaceHistory replaced. It carries the full pre-compaction
// Messages slice via toProtoConversationMessage (the parent's OWN history —
// gauntlet #7, no child content). The live Converse relay SKIPS this event
// (log-only); this mapper exists so the StreamSessionEvents replay recovers the
// dropped turns.
func toProtoCompactionArchive(p session.CompactionArchivePayload) *mecatlv1.CompactionArchive {
	if len(p.Replaced) == 0 {
		return &mecatlv1.CompactionArchive{}
	}
	out := make([]*mecatlv1.ConversationMessage, 0, len(p.Replaced))
	for _, m := range p.Replaced {
		out = append(out, toProtoConversationMessage(m))
	}
	return &mecatlv1.CompactionArchive{Replaced: out}
}

func toProtoTranscript(t *SessionTranscript) *mecatlv1.GetSessionTranscriptResponse {
	messages := make([]*mecatlv1.ConversationMessage, 0, len(t.Messages))
	for _, m := range t.Messages {
		messages = append(messages, toProtoTranscriptMessage(m))
	}
	return &mecatlv1.GetSessionTranscriptResponse{
		SessionId:    string(t.SessionID),
		Messages:     messages,
		Complete:     t.Complete,
		Kind:         string(t.Kind),
		Relationship: toProtoSessionRelationship(t.Relationship),
		Activity: &mecatlv1.ActivityReplayStatus{
			Available:     t.Activity.Available,
			Complete:      t.Activity.Complete,
			Authoritative: t.Activity.Authoritative,
		},
		Point: toProtoTranscriptPoint(t.Point),
	}
}

// toProtoTranscriptPoint maps p; nil when the read named no point.
func toProtoTranscriptPoint(p *TranscriptPoint) *mecatlv1.TranscriptPoint {
	if p == nil {
		return nil
	}
	out := &mecatlv1.TranscriptPoint{
		ToolCallId: valid(string(p.ToolCallID)), Status: p.Status, MessageIndex: int32(p.MessageIndex), //nolint:gosec // bounded by the message count
	}
	for _, m := range p.ArchivedMessages {
		out.ArchivedMessages = append(out.ArchivedMessages, toProtoTranscriptMessage(m))
	}
	return out
}

// toProtoTranscriptMessage deliberately excludes provider-private replay state.
// The transcript is for human display; provider replay continues to use the
// aggregate's session.Message values directly.
func toProtoTranscriptMessage(m session.Message) *mecatlv1.ConversationMessage {
	out := &mecatlv1.ConversationMessage{
		Role:  valid(string(m.Role)),
		Text:  valid(m.Text),
		Parts: contentToProto(m.Parts),
	}
	if len(m.ToolCalls) > 0 {
		out.ToolCalls = make([]*mecatlv1.ToolCall, 0, len(m.ToolCalls))
		for _, c := range m.ToolCalls {
			out.ToolCalls = append(out.ToolCalls, toProtoToolCall(c))
		}
	}
	if m.ToolResult != nil {
		out.ToolResult = toProtoToolResult(*m.ToolResult)
	}
	return out
}

// toProtoConversationMessage maps one session.Message (an immutable conversation
// history entry) to its proto ConversationMessage form. It mirrors the Message
// value object: Role + Text + the assistant's ToolCalls + an optional tool-role
// ToolResult + the opaque provider replay blobs (Reasoning / ProviderPhase /
// ReasoningItemID) + the user-role media Parts. It reuses the existing
// toProtoToolCall / toProtoToolResult / contentToProto mappers so there is no
// second projection path. This type exists for the CompactionArchive replay
// surface — the live Converse wire streams events, not history, so it has no
// message-slice mapper of its own.
func toProtoConversationMessage(m session.Message) *mecatlv1.ConversationMessage {
	out := &mecatlv1.ConversationMessage{
		Role: string(m.Role),
		Text: valid(m.Text),
		// Reasoning / ProviderPhase / ReasoningItemId are opaque provider-minted
		// blobs, but this is the CLIENT-facing projection only — the provider
		// replay reads the DOMAIN Message, never this proto — so repairing here
		// cannot corrupt the byte-exact round-trip those values rely on.
		Reasoning:       valid(m.Reasoning),
		ProviderPhase:   valid(m.ProviderPhase),
		ReasoningItemId: valid(m.ReasoningItemID),
		Parts:           contentToProto(m.Parts),
	}
	if len(m.ToolCalls) > 0 {
		calls := make([]*mecatlv1.ToolCall, 0, len(m.ToolCalls))
		for _, c := range m.ToolCalls {
			calls = append(calls, toProtoToolCall(c))
		}
		out.ToolCalls = calls
	}
	if m.ToolResult != nil {
		out.ToolResult = toProtoToolResult(*m.ToolResult)
	}
	return out
}

// toProtoTeam maps a session.TeamPayload to its proto Team form: the bounded
// observability projection of a Team tool run. Usage is always emitted (zero on the
// start kind); the per-kind field population mirrors the domain payload's documented
// contract. The previews are already capped in the domain (projectTeamEvent /
// clampPreview); this mapper copies them verbatim — it adds no further redaction.
func toProtoTeam(p session.TeamPayload) *mecatlv1.Team {
	if invalidChildPreview(p.ChildToolCallID) {
		p.InnerKind, p.ToolName, p.Detail = "", "", ""
	}
	roster := make([]*mecatlv1.TeamMemberSpec, 0, len(p.Roster))
	for _, m := range p.Roster {
		roster = append(roster, &mecatlv1.TeamMemberSpec{
			Name:                     valid(m.Name),
			Role:                     valid(m.Role),
			Mutating:                 m.Mutating,
			Lead:                     m.Lead,
			RoutedCategory:           routingEvidenceString(m.RoutedCategory),
			RoutedModel:              routingEvidenceString(m.RoutedModel),
			RoutingReason:            routingEvidenceString(m.RoutingReason),
			RoutingDecision:          toProtoRoutingDecision(m.RoutingDecision),
			Model:                    routingEvidenceString(m.Model),
			Provider:                 routingEvidenceString(m.Provider),
			ExplicitRouterCategory:   routingEvidenceString(m.ExplicitRouterCategory),
			ReasoningEffort:          routingEvidenceString(m.ReasoningEffort),
			RequestedReasoningEffort: routingEvidenceString(m.RequestedReasoningEffort),
		})
	}
	tasks := make([]*mecatlv1.TeamTask, 0, len(p.Tasks))
	for _, tk := range p.Tasks {
		tasks = append(tasks, toProtoTeamTaskSnapshot(tk))
	}
	findings := make([]*mecatlv1.TeamFinding, 0, len(p.Findings))
	for _, f := range p.Findings {
		findings = append(findings, &mecatlv1.TeamFinding{Member: valid(f.Member), Body: valid(f.Body)})
	}
	dispositions := make([]*mecatlv1.TeamMemberDisposition, 0, len(p.Dispositions))
	for _, d := range p.Dispositions {
		dispositions = append(dispositions, &mecatlv1.TeamMemberDisposition{
			Name:        valid(d.Name),
			Stopped:     d.Disposition == "stopped",
			Reason:      toProtoTeamMemberStopReason(d.Reason),
			ErrorRounds: ClampInt32(d.ErrorRounds),
		})
	}
	return &mecatlv1.Team{
		ParentCallId:    p.ParentCallID,
		TeamId:          p.TeamID,
		Roster:          roster,
		Member:          valid(p.Member),
		MemberSessionId: p.MemberSessionID,
		InnerKind:       string(p.InnerKind),
		Text:            valid(p.Text),
		ToolName:        valid(p.ToolName),
		ChildToolCallId: childPreviewID(p.ChildToolCallID),
		Detail:          valid(p.Detail),
		IsError:         p.IsError,
		Rounds:          ClampInt32(p.Rounds),
		Stop:            string(p.Stop),
		Usage:           toProtoUsage(p.Usage),
		ContextUsed:     p.ContextUsed,
		ContextWindow:   p.ContextWindow,
		Tasks:           tasks,
		Findings:        findings,
		Dispositions:    dispositions,
		Cause:           valid(p.Cause),
	}
}

// toProtoTeamOutcome maps the supervisor's terminal agent.TeamOutcome to its proto
// form — the payload of the single terminal TeamEvent frame both RunTeam wire
// handlers emit (issue #36). Stop is the string passthrough of agent.TeamStop (the
// one quiescent/budget/round-cap rule); dispositions reuse the closed-enum mapping
// toProtoTeam applies to the event-stream projection; finding bodies arrive
// already capped on the outcome.
func toProtoTeamOutcome(o agent.TeamOutcome) *mecatlv1.TeamOutcome {
	dispositions := make([]*mecatlv1.TeamMemberDisposition, 0, len(o.Members))
	for _, m := range o.Members {
		dispositions = append(dispositions, &mecatlv1.TeamMemberDisposition{
			Name:        valid(m.Name),
			Stopped:     m.Stopped,
			Reason:      toProtoTeamMemberStopReason(string(m.Reason)),
			ErrorRounds: ClampInt32(m.ErrorRounds),
		})
	}
	findings := make([]*mecatlv1.TeamFinding, 0, len(o.Findings))
	for _, f := range o.Findings {
		findings = append(findings, &mecatlv1.TeamFinding{Member: valid(f.Member), Body: valid(f.Body)})
	}
	return &mecatlv1.TeamOutcome{
		Rounds:          ClampInt32(o.Rounds),
		Quiescent:       o.Quiescent,
		BudgetExhausted: o.BudgetExhausted,
		Stop:            string(agent.TeamStop(o)),
		Usage:           toProtoUsage(o.Usage),
		Dispositions:    dispositions,
		Findings:        findings,
	}
}

// toProtoTeamMemberStopReason maps the closed disposition-reason string (the
// supervisor's MemberStopReason value, projected through session.TeamMemberDisposition)
// to its proto enum. An unknown or empty reason maps to UNSPECIFIED, so a future reason
// is never silently mis-classified as an existing one.
func toProtoTeamMemberStopReason(r string) mecatlv1.TeamMemberStopReason {
	switch r {
	case "error":
		return mecatlv1.TeamMemberStopReason_TEAM_MEMBER_STOP_REASON_ERROR
	case cleanupStateCancelled:
		return mecatlv1.TeamMemberStopReason_TEAM_MEMBER_STOP_REASON_CANCELLED
	case "budget":
		return mecatlv1.TeamMemberStopReason_TEAM_MEMBER_STOP_REASON_BUDGET
	default:
		return mecatlv1.TeamMemberStopReason_TEAM_MEMBER_STOP_REASON_UNSPECIFIED
	}
}

// toProtoTeamTaskSnapshot maps a session.TeamTaskSnapshot (the task-list projection
// carried on the team event stream) to its proto TeamTask form. It is distinct from
// toProtoTeamTask, which takes a team.Task off the ListTeam RPC path: a TeamPayload
// carries the already-projected snapshot (session must not import engine/team), so
// the snapshot's Deps are already []string and copied verbatim here.
func toProtoTeamTaskSnapshot(t session.TeamTaskSnapshot) *mecatlv1.TeamTask {
	deps := make([]string, len(t.Deps))
	for i, d := range t.Deps {
		deps[i] = valid(d)
	}
	return &mecatlv1.TeamTask{
		Id:          t.ID,
		Description: valid(t.Description),
		State:       t.State,
		Assignee:    valid(t.Assignee),
		Deps:        deps,
	}
}

// toProtoSubagent maps a session.SubagentPayload to its proto Subagent form: the
// bounded-preview projection of a Subagent child run. Usage is always emitted (zero
// on the start/tool kinds); the per-kind field population mirrors the domain
// payload's documented contract. The bounded previews (Text / Detail / InnerKind —
// inner_kind a STRING passthrough, mirroring toProtoTeam) are copied verbatim:
// already clamped by the single redaction chokepoint upstream in engine/agent.
func toProtoSubagent(p session.SubagentPayload) *mecatlv1.Subagent {
	if invalidChildPreview(p.ChildToolCallID) {
		p.InnerKind, p.ToolName, p.Detail = "", "", ""
	}
	return &mecatlv1.Subagent{
		ParentCallId:             p.ParentCallID,
		ChildId:                  p.ChildID,
		Goal:                     valid(p.Goal),
		Background:               p.Background,
		RoutedCategory:           routingEvidenceString(p.RoutedCategory),
		RoutedModel:              routingEvidenceString(p.RoutedModel),
		RoutingReason:            routingEvidenceString(p.RoutingReason),
		RoutingDecision:          toProtoRoutingDecision(p.RoutingDecision),
		Model:                    routingEvidenceString(p.Model),
		Provider:                 routingEvidenceString(p.Provider),
		ExplicitRouterCategory:   routingEvidenceString(p.ExplicitRouterCategory),
		ReasoningEffort:          routingEvidenceString(p.ReasoningEffort),
		RequestedReasoningEffort: routingEvidenceString(p.RequestedReasoningEffort),
		ToolName:                 valid(p.ToolName),
		ChildToolCallId:          childPreviewID(p.ChildToolCallID),
		IsError:                  p.IsError,
		ToolCount:                ClampInt32(p.ToolCount),
		InnerKind:                string(p.InnerKind),
		Text:                     valid(p.Text),
		Detail:                   valid(p.Detail),
		Usage:                    toProtoUsage(p.Usage),
		Stop:                     string(p.Stop),
		Cause:                    valid(p.Cause),
		DurationMs:               p.DurationMs,
	}
}

// toProtoToolCall maps a session.ToolCall to its proto form.
func toProtoToolCall(c session.ToolCall) *mecatlv1.ToolCall {
	return &mecatlv1.ToolCall{
		Id:   string(c.ID),
		Name: valid(c.Name),
		Args: valid(string(c.Args)),
	}
}

// toProtoToolResult maps a session.ToolResult to its proto form. The typed
// tool-result blocks on r.Parts (text/image/audio/resource-link/embedded-resource/
// structured-content) map 1:1 to the proto ToolResult.blocks field via
// blocksToProto; the legacy Content string is carried verbatim alongside (both may
// be present — consumers prefer blocks when non-empty, falling back to content).
// structured_content is DERIVED from a BlockStructuredContent block's Text if one
// is present (T3 stores structured content as such a block in Parts), so the
// dedicated proto field stays populated even for consumers that read only it.
// A nil/empty Parts yields nil blocks — a legacy string-only result is
// byte-identical to the pre-Parts shape.
func toProtoToolResult(r session.ToolResult) *mecatlv1.ToolResult {
	out := &mecatlv1.ToolResult{
		CallId:  string(r.CallID),
		Content: valid(r.Content),
		IsError: r.IsError,
		Blocks:  blocksToProto(r.Parts),
	}
	if sc := structuredContentText(r.Parts); sc != "" {
		out.StructuredContent = valid(sc)
	}
	return out
}

// structuredContentText returns the Text of the FIRST BlockStructuredContent part
// in parts, or "" if none. It derives the proto ToolResult.structured_content field
// from the structured block T3 stores in Parts (there is no separate field on
// session.ToolResult for it).
func structuredContentText(parts []session.Content) string {
	for _, p := range parts {
		if p.BlockKind == session.BlockStructuredContent {
			return p.Text
		}
	}
	return ""
}

// blocksToProto maps domain []session.Content tool-result blocks to proto
// ContentBlock. Each block kind maps to its ContentBlock_Kind enum; all fields
// (MIMEType/Data/URL/Text/Name/Title/Description/Size/Audience/Priority/
// LastModified) are copied verbatim. A nil/empty input yields nil.
func blocksToProto(parts []session.Content) []*mecatlv1.ContentBlock {
	if len(parts) == 0 {
		return nil
	}
	out := make([]*mecatlv1.ContentBlock, 0, len(parts))
	for _, p := range parts {
		aud := make([]string, len(p.Audience))
		for i, a := range p.Audience {
			aud[i] = valid(a)
		}
		out = append(out, &mecatlv1.ContentBlock{
			Kind:         blockKindToProto(p.BlockKind),
			MimeType:     p.MIMEType,
			Data:         p.Data,
			Url:          valid(p.URL),
			Text:         valid(p.Text),
			Name:         valid(p.Name),
			Title:        valid(p.Title),
			Description:  valid(p.Description),
			Size:         p.Size,
			Audience:     aud,
			Priority:     p.Priority,
			LastModified: valid(p.LastModified),
		})
	}
	return out
}

// blocksFromProto is the symmetric inverse of blocksToProto, mapping proto
// ContentBlock back to domain []session.Content. Tool results flow server→client
// only (the loop emits, the relay sends), so there is no inbound tool-result
// path today; the reverse mapper exists for symmetry and is exercised by the
// round-trip test. A nil/empty input yields nil.
func blocksFromProto(pb []*mecatlv1.ContentBlock) []session.Content {
	if len(pb) == 0 {
		return nil
	}
	out := make([]session.Content, 0, len(pb))
	for _, b := range pb {
		if b == nil {
			continue
		}
		out = append(out, session.Content{
			BlockKind:    blockKindFromProto(b.GetKind()),
			Kind:         mediaKindFromBlock(b.GetKind()),
			MIMEType:     b.GetMimeType(),
			Data:         b.GetData(),
			URL:          b.GetUrl(),
			Text:         b.GetText(),
			Name:         b.GetName(),
			Title:        b.GetTitle(),
			Description:  b.GetDescription(),
			Size:         b.GetSize(),
			Audience:     b.GetAudience(),
			Priority:     b.GetPriority(),
			LastModified: b.GetLastModified(),
		})
	}
	return out
}

// blockKindToProto maps a session.BlockKind to its proto ContentBlock_Kind enum.
// An empty/unknown kind maps to KIND_UNSPECIFIED (a legacy media part on a tool
// result is unexpected but harmless; it round-trips without loss).
func blockKindToProto(k session.BlockKind) mecatlv1.ContentBlock_Kind {
	switch k {
	case session.BlockText:
		return mecatlv1.ContentBlock_KIND_TEXT
	case session.BlockImage:
		return mecatlv1.ContentBlock_KIND_IMAGE
	case session.BlockAudio:
		return mecatlv1.ContentBlock_KIND_AUDIO
	case session.BlockResourceLink:
		return mecatlv1.ContentBlock_KIND_RESOURCE_LINK
	case session.BlockEmbeddedResource:
		return mecatlv1.ContentBlock_KIND_EMBEDDED_RESOURCE
	case session.BlockStructuredContent:
		return mecatlv1.ContentBlock_KIND_STRUCTURED_CONTENT
	default:
		return mecatlv1.ContentBlock_KIND_UNSPECIFIED
	}
}

// blockKindFromProto is the inverse of blockKindToProto.
func blockKindFromProto(k mecatlv1.ContentBlock_Kind) session.BlockKind {
	switch k {
	case mecatlv1.ContentBlock_KIND_TEXT:
		return session.BlockText
	case mecatlv1.ContentBlock_KIND_IMAGE:
		return session.BlockImage
	case mecatlv1.ContentBlock_KIND_AUDIO:
		return session.BlockAudio
	case mecatlv1.ContentBlock_KIND_RESOURCE_LINK:
		return session.BlockResourceLink
	case mecatlv1.ContentBlock_KIND_EMBEDDED_RESOURCE:
		return session.BlockEmbeddedResource
	case mecatlv1.ContentBlock_KIND_STRUCTURED_CONTENT:
		return session.BlockStructuredContent
	default:
		return ""
	}
}

// mediaKindFromBlock derives the session.MediaKind for an image/audio block kind;
// returns "" for non-media kinds (the legacy media-part discriminator stays empty
// for typed tool-result blocks that are not image/audio).
func mediaKindFromBlock(k mecatlv1.ContentBlock_Kind) session.MediaKind {
	switch k {
	case mecatlv1.ContentBlock_KIND_IMAGE:
		return session.MediaImage
	case mecatlv1.ContentBlock_KIND_AUDIO:
		return session.MediaAudio
	default:
		return ""
	}
}

// toProtoAsk maps a session.PendingAsk to its proto PermissionAsk form.
func toProtoAsk(a session.PendingAsk) *mecatlv1.PermissionAsk {
	out := &mecatlv1.PermissionAsk{
		AskId:     a.AskID,
		Tool:      valid(a.Tool),
		Args:      valid(string(a.Args)),
		Reason:    valid(a.Reason),
		Guardrail: toProtoGuardrailApprovalScope(a.Guardrail),
	}
	if a.Call != "" {
		callID := valid(string(a.Call))
		out.CallId = &callID
	}
	if a.Origin == session.ApprovalOriginScheduleSetup && a.ScheduleSetup != nil {
		out.ScheduleSetup = &mecatlv1.ScheduleSetupApprovalScope{Name: valid(a.ScheduleSetup.Name), Digest: valid(a.ScheduleSetup.Digest)}
	}
	return out
}

func toProtoGuardrailApprovalScope(scope *session.GuardrailPendingScope) *mecatlv1.GuardrailApprovalScope {
	if scope == nil {
		return nil
	}
	kind := mecatlv1.GuardrailApprovalKind_GUARDRAIL_APPROVAL_KIND_UNSPECIFIED
	switch scope.Kind {
	case session.GuardrailApprovalAction:
		kind = mecatlv1.GuardrailApprovalKind_GUARDRAIL_APPROVAL_KIND_ACTION
	case session.GuardrailApprovalResultRelease:
		kind = mecatlv1.GuardrailApprovalKind_GUARDRAIL_APPROVAL_KIND_RESULT_RELEASE
	}
	return &mecatlv1.GuardrailApprovalScope{ReviewId: valid(scope.ReviewID), Kind: kind, GrantDigest: valid(scope.GrantDigest), SessionOnly: scope.SessionOnly, RepeatAvailable: scope.RepeatAvailable}
}

func toProtoGuardrailReview(review *session.GuardrailReviewPayload) *mecatlv1.GuardrailReview {
	if review == nil {
		return nil
	}
	refs := func(in []session.GuardrailRef) []*mecatlv1.GuardrailRef {
		out := make([]*mecatlv1.GuardrailRef, 0, len(in))
		for _, ref := range in {
			out = append(out, &mecatlv1.GuardrailRef{Ref: valid(ref.Ref), Category: valid(ref.Category)})
		}
		return out
	}
	return &mecatlv1.GuardrailReview{
		ReviewId: valid(review.ReviewID), Job: guardrailJobToProto(review.Job), Assessment: guardrailAssessmentToProto(review.Assessment),
		Inspection: guardrailInspectionToProto(review.Inspection), Disposition: guardrailDispositionToProto(review.Disposition), ReasonCode: valid(review.ReasonCode),
		RuleId: valid(review.RuleID), RuleOrigin: valid(review.RuleOrigin), CheckerProviderId: valid(review.CheckerProviderID), CheckerModelId: valid(review.CheckerModelID),
		Concerns: refs(review.Concerns), Sources: refs(review.Sources),
	}
}

func guardrailJobToProto(v string) mecatlv1.GuardrailJob {
	if v == "action" {
		return mecatlv1.GuardrailJob_GUARDRAIL_JOB_ACTION
	}
	if v == "inbound" {
		return mecatlv1.GuardrailJob_GUARDRAIL_JOB_INBOUND
	}
	if v == "permission" {
		return mecatlv1.GuardrailJob_GUARDRAIL_JOB_PERMISSION
	}
	return mecatlv1.GuardrailJob_GUARDRAIL_JOB_UNSPECIFIED
}
func guardrailAssessmentToProto(v string) mecatlv1.GuardrailAssessment {
	switch v {
	case "acceptable":
		return mecatlv1.GuardrailAssessment_GUARDRAIL_ASSESSMENT_ACCEPTABLE
	case "prohibited":
		return mecatlv1.GuardrailAssessment_GUARDRAIL_ASSESSMENT_PROHIBITED
	case "unresolved":
		return mecatlv1.GuardrailAssessment_GUARDRAIL_ASSESSMENT_UNRESOLVED
	}
	return mecatlv1.GuardrailAssessment_GUARDRAIL_ASSESSMENT_UNSPECIFIED
}
func guardrailInspectionToProto(v string) mecatlv1.GuardrailInspection {
	if v == "complete" {
		return mecatlv1.GuardrailInspection_GUARDRAIL_INSPECTION_COMPLETE
	}
	if v == "operational_failure" {
		return mecatlv1.GuardrailInspection_GUARDRAIL_INSPECTION_OPERATIONAL_FAILURE
	}
	return mecatlv1.GuardrailInspection_GUARDRAIL_INSPECTION_UNSPECIFIED
}
func guardrailDispositionToProto(v string) mecatlv1.GuardrailDisposition {
	switch v {
	case "execute":
		return mecatlv1.GuardrailDisposition_GUARDRAIL_DISPOSITION_EXECUTE
	case "ask_action":
		return mecatlv1.GuardrailDisposition_GUARDRAIL_DISPOSITION_ASK_ACTION
	case "withhold_result":
		return mecatlv1.GuardrailDisposition_GUARDRAIL_DISPOSITION_WITHHOLD_RESULT
	case "release_result":
		return mecatlv1.GuardrailDisposition_GUARDRAIL_DISPOSITION_RELEASE_RESULT
	case "deny":
		return mecatlv1.GuardrailDisposition_GUARDRAIL_DISPOSITION_DENY
	case "pass_advisory":
		return mecatlv1.GuardrailDisposition_GUARDRAIL_DISPOSITION_PASS_ADVISORY
	case "continue_warning":
		return mecatlv1.GuardrailDisposition_GUARDRAIL_DISPOSITION_CONTINUE_WARNING
	}
	return mecatlv1.GuardrailDisposition_GUARDRAIL_DISPOSITION_UNSPECIFIED
}

// toProtoResult maps a session.ResultPayload to its proto Result form.
func toProtoResult(p session.ResultPayload) *mecatlv1.Result {
	protoDisposition := retryDispositionToProto(p.Disposition)
	progress := streamProgressToProto(p.Progress)
	return &mecatlv1.Result{
		Stop:             string(p.Stop),
		Text:             valid(p.Text),
		Usage:            toProtoUsage(p.Usage),
		Error:            valid(p.Error),
		RetryDisposition: &protoDisposition,
		StreamProgress:   &progress,
	}
}

func retryDispositionToProto(d session.RetryDisposition) mecatlv1.RetryDisposition {
	switch d {
	case session.RetryDispositionRetryable:
		return mecatlv1.RetryDisposition_RETRY_DISPOSITION_RETRYABLE
	case session.RetryDispositionPermanent:
		return mecatlv1.RetryDisposition_RETRY_DISPOSITION_PERMANENT
	default:
		return mecatlv1.RetryDisposition_RETRY_DISPOSITION_UNKNOWN
	}
}

func streamProgressToProto(p session.StreamProgress) mecatlv1.StreamProgress {
	switch p {
	case session.StreamProgressPrecommit:
		return mecatlv1.StreamProgress_STREAM_PROGRESS_PRECOMMIT
	case session.StreamProgressVisible:
		return mecatlv1.StreamProgress_STREAM_PROGRESS_VISIBLE
	case session.StreamProgressComplete:
		return mecatlv1.StreamProgress_STREAM_PROGRESS_COMPLETE
	default:
		return mecatlv1.StreamProgress_STREAM_PROGRESS_UNKNOWN
	}
}

// toProtoTurnEnd maps a session.TurnEndPayload to its proto TurnEnd form.
func toProtoTurnEnd(p session.TurnEndPayload) *mecatlv1.TurnEnd {
	return &mecatlv1.TurnEnd{
		Usage:      toProtoUsage(p.Usage),
		DurationMs: p.DurationMs,
		Estimated:  p.Estimated,
	}
}

// toProtoHook maps a session.HookPayload to its proto Hook form.
func toProtoHook(h session.HookPayload) *mecatlv1.Hook {
	return &mecatlv1.Hook{
		Phase:     valid(h.Phase),
		Tool:      valid(h.Tool),
		Decision:  hookDecisionToProto(h.Decision),
		CallId:    string(h.CallID),
		Guardrail: toProtoGuardrailReview(h.Guardrail),
	}
}

// hookDecisionToProto maps a session.HookDecision to its proto enum, defaulting
// an empty/unknown decision to INFO (the benign baseline).
func hookDecisionToProto(d session.HookDecision) mecatlv1.HookDecision {
	switch d {
	case session.HookBlocked:
		return mecatlv1.HookDecision_HOOK_DECISION_BLOCKED
	case session.HookModified:
		return mecatlv1.HookDecision_HOOK_DECISION_MODIFIED
	case session.HookAdvisory:
		return mecatlv1.HookDecision_HOOK_DECISION_ADVISORY
	case session.HookInfo:
		return mecatlv1.HookDecision_HOOK_DECISION_INFO
	default:
		return mecatlv1.HookDecision_HOOK_DECISION_INFO
	}
}

// toProtoUsage maps a session.Usage to its proto form.
func toProtoUsage(u session.Usage) *mecatlv1.Usage {
	return &mecatlv1.Usage{
		InputTokens:      int64(u.InputTokens),
		OutputTokens:     int64(u.OutputTokens),
		CacheReadTokens:  int64(u.CacheReadTokens),
		CacheWriteTokens: int64(u.CacheWriteTokens),
		ReasoningTokens:  int64(u.ReasoningTokens),
	}
}

func toProtoTokenUsage(in map[session.UsageKind]session.TokenUsage) map[string]*mecatlv1.TokenUsage {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]*mecatlv1.TokenUsage, len(in))
	for kind, bucket := range in {
		models := make(map[string]*mecatlv1.Usage, len(bucket.Models))
		for model, usage := range bucket.Models {
			models[valid(model)] = toProtoUsage(usage)
		}
		out[string(kind)] = &mecatlv1.TokenUsage{Total: toProtoUsage(bucket.Total), Models: models}
	}
	return out
}

// toProtoSession maps a session.Session aggregate to its proto snapshot.
func toProtoSession(s *session.Session, rm ResolvedModel, _ *mecatlv1.ServerCapabilities, sessionCaps port.ProviderCapabilities) *mecatlv1.Session {
	return &mecatlv1.Session{
		SessionId:     string(s.ID),
		State:         string(s.State),
		Mode:          modeToProto(s.Mode),
		Limits:        limitsToProto(s.Limits),
		Turns:         ClampInt32(s.Counters.Turns),
		ToolCalls:     ClampInt32(s.Counters.ToolCalls),
		CreatedAtUnix: s.CreatedAt.Unix(),
		ResolvedModel: resolvedModelToProto(rm),
		TitleMetadata: toProtoSessionTitle(titlePayload(s)),
		TokenUsage:    toProtoTokenUsage(s.TokenUsageSnapshot()),
		SessionCapabilities: &mecatlv1.SessionCapabilities{
			Image: sessionCaps.Image,
			Audio: sessionCaps.Audio,
		},
		Kind:                   string(s.Kind),
		Relationship:           toProtoSessionRelationship(s.Relationship),
		DebugMcpServers:        validStrings(s.DebugMCPServers),
		DebugMcpTools:          validStrings(s.DebugMCPTools),
		Placement:              placementMetadataToProto(s.Placement),
		LatestContextOccupancy: toProtoContextOccupancy(s),
	}
}

func toProtoContextOccupancy(s *session.Session) *mecatlv1.ContextOccupancy {
	occupancy, ok := s.LatestContextOccupancy()
	if !ok {
		return nil
	}
	return &mecatlv1.ContextOccupancy{InputTokens: int64(occupancy.InputTokens), Estimated: occupancy.Estimated}
}

func titlePayload(s *session.Session) session.TitlePayload {
	payload := session.TitlePayload{
		Title:           DeriveTitle(s),
		Provenance:      s.TitleProvenance,
		GenerationState: s.TitleGeneration,
		Revision:        s.TitleRevision,
	}
	if s.Title == "" && payload.Title != "" {
		payload.Provenance = session.TitleProvenanceFirstPrompt
	}
	if attempts := s.TitleAttempts(); len(attempts) > 0 {
		payload.LatestAttempt = &attempts[len(attempts)-1]
	}
	return payload
}

// toProtoSessionTitle maps only the bounded, source-free title lifecycle
// projection. Title source prompts and provider errors have no wire fields.
func toProtoSessionTitle(p session.TitlePayload) *mecatlv1.SessionTitle {
	out := &mecatlv1.SessionTitle{
		Title:           valid(p.Title),
		Provenance:      valid(string(p.Provenance)),
		GenerationState: valid(string(p.GenerationState)),
		Revision:        p.Revision,
	}
	if p.LatestAttempt != nil {
		out.LatestAttempt = &mecatlv1.TitleAttemptSummary{
			Id: valid(p.LatestAttempt.ID), Outcome: valid(string(p.LatestAttempt.Outcome)),
		}
	}
	return out
}

// resolvedModelToProto maps the server-side ResolvedModel value to its proto form.
// A zero value (empty ids, no provider) yields nil so an older-server-equivalent
// (no resolution) round-trips to "absent", letting the client fall back to today's
// behavior. The value originates from the composition single source (see
// Service.ResolvedModel) — this mapper never recomputes a resolution.
func resolvedModelToProto(rm ResolvedModel) *mecatlv1.ResolvedModel {
	if rm.ProviderID == "" && rm.ModelID == "" && rm.ContextWindow == 0 && rm.ReasoningEffort == "" && rm.RequestedReasoningEffort == "" &&
		rm.OverrideProviderID == "" && rm.OverrideModelID == "" && rm.OverrideReasoningEffort == "" {
		return nil
	}
	return &mecatlv1.ResolvedModel{
		ProviderId:               rm.ProviderID,
		ModelId:                  rm.ModelID,
		ContextWindow:            rm.ContextWindow,
		ReasoningEffort:          rm.ReasoningEffort,
		RequestedReasoningEffort: rm.RequestedReasoningEffort,
		OverrideProviderId:       rm.OverrideProviderID,
		OverrideModelId:          rm.OverrideModelID,
		OverrideReasoningEffort:  rm.OverrideReasoningEffort,
	}
}

// limitsToProto maps session.Limits to the proto Limits message.
func limitsToProto(l session.Limits) *mecatlv1.Limits {
	return &mecatlv1.Limits{
		MaxTurns:               ClampInt32(l.MaxTurns),
		MaxToolCalls:           ClampInt32(l.MaxToolCalls),
		MaxConsecutiveFailures: ClampInt32(l.MaxConsecutiveFailures),
	}
}

// limitsFromProto maps the proto Limits message to session.Limits, treating a
// nil message as the zero (all-disabled) value.
func limitsFromProto(l *mecatlv1.Limits) session.Limits {
	if l == nil {
		return session.Limits{}
	}
	return session.Limits{
		MaxTurns:               int(l.GetMaxTurns()),
		MaxToolCalls:           int(l.GetMaxToolCalls()),
		MaxConsecutiveFailures: int(l.GetMaxConsecutiveFailures()),
	}
}

// modeToProto maps a session.PermissionMode to its proto enum.
func modeToProto(m session.PermissionMode) mecatlv1.PermissionMode {
	switch m {
	case session.ModePlan:
		return mecatlv1.PermissionMode_PERMISSION_MODE_PLAN
	case session.ModeAccept:
		return mecatlv1.PermissionMode_PERMISSION_MODE_ACCEPT_EDITS
	case session.ModeAuto:
		return mecatlv1.PermissionMode_PERMISSION_MODE_AUTO
	case session.ModeYolo:
		return mecatlv1.PermissionMode_PERMISSION_MODE_YOLO
	case session.ModeDefault:
		return mecatlv1.PermissionMode_PERMISSION_MODE_DEFAULT
	default:
		return mecatlv1.PermissionMode_PERMISSION_MODE_DEFAULT
	}
}

// --- MCP inspection mappers --------------------------------------------------

// toProtoMcpResource maps an mcpapi.Resource value object to its proto form.
func toProtoMcpResource(r mcpapi.Resource) *mecatlv1.McpResource {
	return &mecatlv1.McpResource{
		Server:      r.Server,
		Uri:         valid(r.URI),
		Name:        valid(r.Name),
		Title:       valid(r.Title),
		Description: valid(r.Description),
		MimeType:    r.MIMEType,
		Size:        r.Size,
		ReadOnly:    r.ReadOnly,
	}
}

// toProtoMcpResources maps a slice of mcpapi.Resource to proto.
func toProtoMcpResources(rs []mcpapi.Resource) []*mecatlv1.McpResource {
	out := make([]*mecatlv1.McpResource, 0, len(rs))
	for _, r := range rs {
		out = append(out, toProtoMcpResource(r))
	}
	return out
}

// toProtoMcpResourceContents maps an mcpapi.ResourceContents chunk to its proto
// form. Binary Blob passes through unchanged as proto bytes.
func toProtoMcpResourceContents(c mcpapi.ResourceContents) *mecatlv1.McpResourceContents {
	return &mecatlv1.McpResourceContents{
		Uri:      valid(c.URI),
		MimeType: c.MIMEType,
		Text:     valid(c.Text),
		Blob:     c.Blob,
	}
}

// toProtoMcpPromptArgument maps an mcpapi.PromptArgument to proto.
func toProtoMcpPromptArgument(a mcpapi.PromptArgument) *mecatlv1.McpPromptArgument {
	return &mecatlv1.McpPromptArgument{
		Name:        valid(a.Name),
		Title:       valid(a.Title),
		Description: valid(a.Description),
		Required:    a.Required,
	}
}

// toProtoMcpPrompt maps an mcpapi.Prompt value object to its proto form.
func toProtoMcpPrompt(p mcpapi.Prompt) *mecatlv1.McpPrompt {
	args := make([]*mecatlv1.McpPromptArgument, 0, len(p.Arguments))
	for _, a := range p.Arguments {
		args = append(args, toProtoMcpPromptArgument(a))
	}
	return &mecatlv1.McpPrompt{
		Server:      p.Server,
		Name:        valid(p.Name),
		Title:       valid(p.Title),
		Description: valid(p.Description),
		Arguments:   args,
	}
}

// toProtoMcpPrompts maps a slice of mcpapi.Prompt to proto.
func toProtoMcpPrompts(ps []mcpapi.Prompt) []*mecatlv1.McpPrompt {
	out := make([]*mecatlv1.McpPrompt, 0, len(ps))
	for _, p := range ps {
		out = append(out, toProtoMcpPrompt(p))
	}
	return out
}

// toProtoMcpPromptMessage maps an mcpapi.PromptMessage to proto.
func toProtoMcpPromptMessage(m mcpapi.PromptMessage) *mecatlv1.McpPromptMessage {
	return &mecatlv1.McpPromptMessage{Role: valid(m.Role), Text: valid(m.Text)}
}

// toProtoMcpSource maps an MCPSourceInfo snapshot to its proto form.
func toProtoMcpSource(s MCPSourceInfo) *mecatlv1.McpSource {
	servers := make([]*mecatlv1.McpServerInfo, 0, len(s.Servers))
	for _, sv := range s.Servers {
		servers = append(servers, &mecatlv1.McpServerInfo{
			Name:      valid(sv.Name),
			Url:       valid(sv.URL),
			Transport: sv.Transport,
			Group:     valid(sv.Group),
		})
	}
	diags := make([]string, len(s.Diagnostics))
	for i, d := range s.Diagnostics {
		diags[i] = valid(d)
	}
	return &mecatlv1.McpSource{
		Name:        valid(s.Name),
		Kind:        s.Kind,
		Enabled:     s.Enabled,
		Group:       valid(s.Group),
		Servers:     servers,
		Diagnostics: diags,
	}
}

// toProtoCommands maps a slice of Service Commands to their proto form.
func toProtoCommands(cs []Command) []*mecatlv1.Command {
	out := make([]*mecatlv1.Command, 0, len(cs))
	for _, c := range cs {
		out = append(out, &mecatlv1.Command{Name: valid(c.Name), Description: valid(c.Description)})
	}
	return out
}

func placementMetadataToProto(meta session.PlacementMetadata) *mecatlv1.PlacementMetadata {
	if meta.Kind == "" {
		return nil
	}
	return &mecatlv1.PlacementMetadata{
		Kind: valid(meta.Kind), Label: valid(meta.Label), Branch: valid(meta.Branch), Revision: valid(meta.Revision),
	}
}

func toProtoScopedWorktrees(wts []ScopedWorktree) []*mecatlv1.Worktree {
	out := make([]*mecatlv1.Worktree, 0, len(wts))
	for _, w := range wts {
		out = append(out, &mecatlv1.Worktree{
			Selector: valid(w.Selector), Kind: "worktree", Label: valid(w.Label),
			Branch: valid(w.Branch), Revision: valid(w.Revision), Bare: w.Bare,
		})
	}
	return out
}

// toProtoSessionSummary maps a Service SessionSummary (the surface-agnostic
// picker row, issue #245) to its proto form. It projects ONLY the
// picker metadata — no conversation content.
func toProtoSessionSummary(s SessionSummary) *mecatlv1.SessionSummary {
	metadata := s.TitleMetadata
	if metadata.Title == "" {
		metadata.Title = s.Title
		metadata.Provenance = s.TitleProvenance
	}
	return &mecatlv1.SessionSummary{
		SessionId:                s.SessionID,
		ModifiedAtUnix:           s.ModifiedAtUnix,
		State:                    s.State,
		Turns:                    ClampInt32(s.Turns),
		ProviderId:               valid(s.ProviderID),
		ModelId:                  s.ModelID,
		ReasoningEffort:          valid(s.ReasoningEffort),
		RequestedReasoningEffort: valid(s.RequestedReasoningEffort),
		CreatedAtUnix:            s.CreatedAtUnix,
		TitleMetadata:            toProtoSessionTitle(metadata),
		TokenUsage:               toProtoTokenUsage(s.TokenUsage),
		Placement:                placementMetadataToProto(s.Placement),
		Owner:                    toProtoPrincipal(s.Owner),
		Kind:                     string(s.Kind),
		Relationship:             toProtoSessionRelationship(s.Relationship),
		ActivityState:            valid(string(s.Activity)),
		Capabilities: &mecatlv1.SessionInventoryCapabilities{
			PublicChat:              s.Capabilities.PublicChat,
			Inspect:                 s.Capabilities.Inspect,
			AuthoritativeTranscript: s.Capabilities.AuthoritativeTranscript,
			ActivityReplay:          s.Capabilities.ActivityReplay,
			CopyId:                  s.Capabilities.CopyID,
			ViewTranscript:          s.Capabilities.ViewTranscript,
			Fork:                    s.Capabilities.Fork,
			Rename:                  s.Capabilities.Rename,
			Delete:                  s.Capabilities.Delete,
			Reasons: &mecatlv1.SessionInventoryActionReasons{
				PublicChat: string(s.Reasons.PublicChat), Inspect: string(s.Reasons.Inspect),
				CopyId: string(s.Reasons.CopyID), ViewTranscript: string(s.Reasons.ViewTranscript),
				Fork: string(s.Reasons.Fork), Rename: string(s.Reasons.Rename), Delete: string(s.Reasons.Delete),
			},
		},
		ReasonCode: string(s.ReasonCode),
	}
}

func toProtoSessionRelationship(r session.SessionRelationship) *mecatlv1.SessionRelationship {
	out := &mecatlv1.SessionRelationship{
		ParentSessionId: string(r.ParentSessionID), CallId: string(r.CallID),
		ScheduleName: r.ScheduleName, OriginSessionId: string(r.OriginSessionID),
		TeamId: r.TeamID, MemberName: r.MemberName, DebugTargetSessionId: valid(string(r.DebugTargetID)),
	}
	if r.BranchIndex != nil {
		index := ClampInt32(*r.BranchIndex)
		out.BranchIndex = &index
	}
	return out
}

// toProtoPrincipal maps the verified owner to its proto form. A nil
// principal maps to a nil message — an ABSENT owner must stay absent on the wire,
// never a present-but-empty "anonymous" one. Every string goes through valid()
// (the UTF-8 scrubber every other wire string uses): the issuer/subject come from
// a token, i.e. from outside the process.
func toProtoPrincipal(p *session.Principal) *mecatlv1.Principal {
	if p == nil {
		return nil
	}
	return &mecatlv1.Principal{
		Issuer:    valid(p.Issuer),
		Subject:   valid(p.Subject),
		GrantType: valid(string(p.GrantType)),
		Name:      valid(p.Name),
	}
}

// toProtoSessionSummaries maps a slice of Service SessionSummary rows to their
// proto form (mirrors toProtoWorktrees/toProtoCommands).
func toProtoSessionSummaries(rows []SessionSummary) []*mecatlv1.SessionSummary {
	out := make([]*mecatlv1.SessionSummary, 0, len(rows))
	for _, r := range rows {
		out = append(out, toProtoSessionSummary(r))
	}
	return out
}

// --- team mappers ------------------------------------------------------------

// toProtoTeamMember maps a team.Member roster entry to its proto form.
func toProtoTeamMember(m team.Member) *mecatlv1.TeamMember {
	return &mecatlv1.TeamMember{
		Name:      valid(m.Name),
		AgentType: valid(m.AgentType),
		State:     string(m.State),
		SessionId: string(m.Session),
	}
}

// toProtoTeamMembers maps a slice of team.Member to proto.
func toProtoTeamMembers(ms []team.Member) []*mecatlv1.TeamMember {
	out := make([]*mecatlv1.TeamMember, 0, len(ms))
	for _, m := range ms {
		out = append(out, toProtoTeamMember(m))
	}
	return out
}

// toProtoTeamTask maps a team.Task to its proto form.
func toProtoTeamTask(t team.Task) *mecatlv1.TeamTask {
	deps := make([]string, 0, len(t.Deps))
	for _, d := range t.Deps {
		deps = append(deps, valid(string(d)))
	}
	return &mecatlv1.TeamTask{
		Id:          string(t.ID),
		Description: valid(t.Description),
		State:       string(t.State),
		Assignee:    valid(t.Assignee),
		Deps:        deps,
	}
}

// toProtoTeamTasks maps a slice of team.Task to proto.
func toProtoTeamTasks(ts []team.Task) []*mecatlv1.TeamTask {
	out := make([]*mecatlv1.TeamTask, 0, len(ts))
	for _, t := range ts {
		out = append(out, toProtoTeamTask(t))
	}
	return out
}

// modeFromProto maps a proto enum to a session.PermissionMode, defaulting an
// unspecified value to ModeDefault.
func modeFromProto(m mecatlv1.PermissionMode) session.PermissionMode {
	switch m {
	case mecatlv1.PermissionMode_PERMISSION_MODE_PLAN:
		return session.ModePlan
	case mecatlv1.PermissionMode_PERMISSION_MODE_ACCEPT_EDITS:
		return session.ModeAccept
	case mecatlv1.PermissionMode_PERMISSION_MODE_AUTO:
		return session.ModeAuto
	case mecatlv1.PermissionMode_PERMISSION_MODE_YOLO:
		return session.ModeYolo
	case mecatlv1.PermissionMode_PERMISSION_MODE_DEFAULT, mecatlv1.PermissionMode_PERMISSION_MODE_UNSPECIFIED:
		return session.ModeDefault
	default:
		return session.ModeDefault
	}
}

// createModeFromProto maps a CreateSession or ScheduleSpec mode. Unlike
// modeFromProto, an UNSPECIFIED mode stays empty so Service.createSession
// applies the server's configured DefaultMode (the session half of the
// operator's permission mode), matching the HTTP create path. A schedule keeps
// the empty mode and resolves it the same way at each fire.
func createModeFromProto(m mecatlv1.PermissionMode) session.PermissionMode {
	if m == mecatlv1.PermissionMode_PERMISSION_MODE_UNSPECIFIED {
		return ""
	}
	return modeFromProto(m)
}

// scheduleModeToProto reports a stored schedule mode. An empty mode means the
// fire uses the server's default session mode, so it reads back as UNSPECIFIED
// (round-tripping through createModeFromProto) rather than as an explicit
// DEFAULT that the fire may not use.
func scheduleModeToProto(m session.PermissionMode) mecatlv1.PermissionMode {
	if m == "" {
		return mecatlv1.PermissionMode_PERMISSION_MODE_UNSPECIFIED
	}
	return modeToProto(m)
}

func guardrailApprovalKindFromProto(kind mecatlv1.GuardrailApprovalKind) session.GuardrailApprovalKind {
	switch kind {
	case mecatlv1.GuardrailApprovalKind_GUARDRAIL_APPROVAL_KIND_ACTION:
		return session.GuardrailApprovalAction
	case mecatlv1.GuardrailApprovalKind_GUARDRAIL_APPROVAL_KIND_RESULT_RELEASE:
		return session.GuardrailApprovalResultRelease
	default:
		return ""
	}
}

func approvalResolutionFromProto(approval *mecatlv1.ResumeApproval) agent.ApprovalResolution {
	if approval == nil {
		return agent.ApprovalResolution{}
	}
	return agent.ApprovalResolution{
		AskID:    approval.GetAskId(),
		ReviewID: approval.GetReviewId(),
		Kind:     guardrailApprovalKindFromProto(approval.GetGuardrailKind()),
		Verdict:  verdictFromResumeApproval(approval.GetVerdict()),
	}
}

// verdictFromResumeApproval maps the required wire verdict to its domain value.
// Unknown values map to a guaranteed-invalid sentinel so shared validation refuses
// them without consuming the pending ask.
func verdictFromResumeApproval(verdict mecatlv1.ApprovalVerdict) session.ApprovalVerdict {
	switch verdict {
	case mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ALWAYS:
		return session.VerdictAllowAlways
	case mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ONCE:
		return session.VerdictAllowOnce
	case mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_DENY:
		return session.VerdictDeny
	default:
		return invalidTransportApprovalVerdict
	}
}

const invalidTransportApprovalVerdict session.ApprovalVerdict = -1
