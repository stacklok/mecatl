package server

//revive:disable:exported // RPC methods mirror the generated HarnessService interface

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/contracts/sessionaffinity"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/serverkit/mcpapi"
)

// HarnessServer implements the generated mecatlv1.HarnessServiceServer over the
// shared Service. It is the primary (gRPC) surface; the HTTP/SSE adapter wraps
// the same Service.
type HarnessServer struct {
	mecatlv1.UnimplementedHarnessServiceServer
	svc *Service
}

// NewHarnessServer constructs a HarnessServer over svc.
func NewHarnessServer(svc *Service) *HarnessServer {
	return &HarnessServer{svc: svc}
}

const invalidSessionAffinityMessage = "invalid session affinity metadata"

func validateGRPCCreateSessionAffinity(ctx context.Context, debugTargetID string) error {
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get(sessionaffinity.HeaderName)
	if len(values) == 0 {
		return nil
	}
	if debugTargetID == "" || len(values) != 1 || !sessionaffinity.ValidValue(values[0]) || values[0] != debugTargetID {
		return status.Error(codes.InvalidArgument, invalidSessionAffinityMessage)
	}
	return nil
}

// validateGRPCSessionAffinity validates the optional routing hint without
// granting it authority. An empty authoritativeID validates metadata shape only,
// which lets Converse reject ambiguous metadata before its first Recv.
func validateGRPCSessionAffinity(ctx context.Context, authoritativeID string) error {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil
	}
	values := md.Get(sessionaffinity.HeaderName)
	if len(values) == 0 {
		return nil
	}
	if len(values) != 1 || !sessionaffinity.ValidValue(values[0]) || (authoritativeID != "" && values[0] != authoritativeID) {
		return status.Error(codes.InvalidArgument, invalidSessionAffinityMessage)
	}
	return nil
}

// compile-time assertion that HarnessServer satisfies the generated interface.
var _ mecatlv1.HarnessServiceServer = (*HarnessServer)(nil)

// CreateSession allocates a new session and returns its id.
func (h *HarnessServer) CreateSession(ctx context.Context, req *mecatlv1.CreateSessionRequest) (*mecatlv1.CreateSessionResponse, error) {
	// Fail fast when the shared create path would refuse the caller anyway (the
	// wire never passes WithOwner).
	if err := h.svc.refuseOwnerlessCreate(ctx, createSessionOpts{}); err != nil {
		return nil, toStatus(err)
	}
	if len(req.ProtoReflect().GetUnknown()) != 0 {
		return nil, status.Error(codes.InvalidArgument, "unknown create session fields are unsupported")
	}
	if err := validateGRPCCreateSessionAffinity(ctx, req.GetDebugTargetSessionId()); err != nil {
		return nil, err
	}
	execution, err := executionFromProto(req.GetExecution())
	if err != nil {
		return nil, toStatus(err)
	}
	profile := ProfileDefault
	if execution.Kind == PlacementSelectorNoFS {
		profile = ProfileNoFS
	}
	// Per-session provider/model selector: the two
	// fields map to the neutral ProviderSelector; the zero selector keeps the
	// shared-engine fast path. An unknown/unavailable provider, or model_id without
	// provider_id, surfaces as InvalidArgument via toStatus.
	sel := ProviderSelector{ProviderID: req.GetProviderId(), ModelID: req.GetModelId(), ReasoningEffort: req.GetReasoningEffort()}
	var opts []CreateSessionOption
	opts = append(opts, WithExecutionSelection(execution))
	if target := req.GetDebugTargetSessionId(); target != "" {
		opts = append(opts, WithDebugTarget(session.SessionID(target)))
	}
	if names := req.GetDebugMcpServers(); len(names) > 0 {
		opts = append(opts, WithDebugMCP(names))
	}
	if name := req.GetAgentDefinitionName(); name != "" {
		opts = append(opts, WithAgentDefinitionName(name))
	}
	// Client-provided MCP servers (issue #821). Both wire transports go
	// through the ONE Service seam, which classifies through the same validator the
	// ACP surface uses and then applies the deployment policy — so this handler
	// neither classifies an entry nor decides whether the field is accepted here.
	// An empty repeated field is not a use of the feature and stays byte-identical.
	grant, err := h.svc.ClientMCPFromWire(clientMCPFromProto(req.GetMcpServers()))
	if err != nil {
		return nil, toStatus(err)
	}
	if !grant.IsEmpty() {
		opts = append(opts, WithClientMCP(grant))
	}
	sess, err := h.svc.CreateSessionWithProfile(ctx, createModeFromProto(req.GetMode()), limitsFromProto(req.GetLimits()), sel, profile, opts...)
	if err != nil {
		return nil, toStatus(err)
	}
	// session_capabilities echoes the per-session resolved input capability (catalog
	// ∩ adapter for THIS session's provider+model), which may differ from the
	// server-wide capabilities when a non-default selector was supplied. Both read
	// the composition's single source, so they cannot disagree.
	// The snapshot-aware read keeps the echo exact even if this replica has
	// already released an engine it does not own (session_engine_reclaim.go).
	scaps := h.svc.sessionCapabilitiesFor(sess)
	// resolved_model echoes the EFFECTIVE provider+model THIS session resolved to,
	// read from the composition single source (Service.ResolvedModel) — NEVER from
	// req.GetModelId(), which is empty for a default session and ambiguous for a
	// passthrough id. Same single-source discipline as session_capabilities.
	return &mecatlv1.CreateSessionResponse{
		SessionId: string(sess.ID),
		SessionCapabilities: &mecatlv1.SessionCapabilities{
			Image:     scaps.Image,
			Audio:     scaps.Audio,
			Execution: executionSessionCapabilities(sess),
		},
		ResolvedModel: resolvedModelToProto(h.svc.resolvedModelFor(sess)),
		Placement:     placementMetadataToProto(sess.Placement),
		// resolved_agent_definition_name echoes the bound name VERBATIM off the
		// session aggregate, mirroring resolved_model's single-source discipline.
		ResolvedAgentDefinitionName: sess.AgentDefinitionName,
	}, nil
}

// clientMCPFromProto maps the wire McpServerSpec list onto the transport-neutral
// mcpapi.ClientServer shape the shared classifier consumes. It is a pure field
// mapping and makes NO decisions: no defaulting, no normalisation, no
// classification — those all belong to the host's client MCP classifier, which the ACP
// surface reaches through its own equivalent mapping.
//
// GetHeaders() is passed through as-is; header VALUES are secret-shaped and are
// never logged, echoed, or included in an error from here on.
func clientMCPFromProto(in []*mecatlv1.McpServerSpec) []mcpapi.ClientServer {
	if len(in) == 0 {
		return nil
	}
	out := make([]mcpapi.ClientServer, 0, len(in))
	for _, m := range in {
		out = append(out, mcpapi.ClientServer{
			Name:    m.GetName(),
			Command: m.GetCommand(),
			URL:     m.GetUrl(),
			Type:    m.GetType(),
			Headers: m.GetHeaders(),
		})
	}
	return out
}

// GetServerInfo returns safe build, composition, and the caller-selected provider endpoint projection.
func (h *HarnessServer) GetServerInfo(_ context.Context, req *mecatlv1.GetServerInfoRequest) (*mecatlv1.GetServerInfoResponse, error) {
	return h.svc.serverInfoResponse(req.GetProviderId()), nil
}

func (h *HarnessServer) sessionSnapshot(ctx context.Context, sess *session.Session) *mecatlv1.Session {
	proto := toProtoSession(sess, h.svc.resolvedModelFor(sess), h.svc.capabilitiesFor(ctx), h.svc.sessionCapabilitiesFor(sess))
	proto.SessionCapabilities.Execution = executionSessionCapabilities(sess)
	return proto
}

// GetSession returns a snapshot of the requested session.
func (h *HarnessServer) GetSession(ctx context.Context, req *mecatlv1.GetSessionRequest) (*mecatlv1.GetSessionResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	sess, err := h.svc.GetSession(ctx, session.SessionID(req.GetSessionId()))
	if err != nil {
		return nil, toStatus(err)
	}
	proto := h.sessionSnapshot(ctx, sess)
	// Lazy display-time fallback: a session whose snapshot Title was never seeded
	// (or is empty) gets a derived label so GetSession shows one without a
	// write-on-read — sess.Title is NOT mutated.
	if sess.Title == "" {
		proto.TitleMetadata.Title = DeriveTitle(sess)
	}
	return &mecatlv1.GetSessionResponse{Session: proto}, nil
}

func (h *HarnessServer) ListGuardrailCoverage(ctx context.Context, req *mecatlv1.ListGuardrailCoverageRequest) (*mecatlv1.ListGuardrailCoverageResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	coverage, err := h.svc.ListGuardrailCoverage(ctx, session.SessionID(req.GetSessionId()))
	if err != nil {
		return nil, toStatus(err)
	}
	entries := make([]*mecatlv1.GuardrailCoverageEntry, 0, len(coverage.Entries))
	for _, entry := range coverage.Entries {
		entries = append(entries, &mecatlv1.GuardrailCoverageEntry{
			Tool: valid(entry.Tool), Phase: valid(entry.Phase), Job: guardrailJobToProto(entry.Job), Mode: valid(entry.Mode),
			RuleId: valid(entry.RuleID), RuleOrigin: valid(entry.RuleOrigin), Inspection: guardrailInspectionToProto(entry.Inspection), Reason: valid(entry.Reason),
		})
	}
	return &mecatlv1.ListGuardrailCoverageResponse{Enabled: coverage.Enabled, CheckerProviderId: valid(coverage.CheckerProviderID), CheckerModelId: valid(coverage.CheckerModelID), Entries: entries}, nil
}

func (h *HarnessServer) GetGuardrailReviewDetail(ctx context.Context, req *mecatlv1.GetGuardrailReviewDetailRequest) (*mecatlv1.GetGuardrailReviewDetailResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" || req.GetReviewId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id and review_id are required")
	}
	detail, err := h.svc.GetGuardrailReviewDetail(ctx, session.SessionID(req.GetSessionId()), req.GetReviewId())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.GetGuardrailReviewDetailResponse{ReviewId: valid(detail.ReviewID), Concern: valid(detail.Concern), SourceDisplay: valid(detail.SourceDisplay), NextAction: valid(detail.NextAction)}, nil
}

// GetSessionTranscript returns the owned session's snapshot-derived transcript.
func (h *HarnessServer) GetSessionTranscript(ctx context.Context, req *mecatlv1.GetSessionTranscriptRequest) (*mecatlv1.GetSessionTranscriptResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	ref, err := transcriptReference(req.GetIncarnation(), req.GetToolCallId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	transcript, err := h.svc.GetTranscript(ctx, session.SessionID(req.GetSessionId()), ref)
	if err != nil {
		return nil, toStatus(err)
	}
	return toProtoTranscript(transcript), nil
}

// SetMode changes the permission posture of the requested session.
func (h *HarnessServer) SetMode(ctx context.Context, req *mecatlv1.SetModeRequest) (*mecatlv1.SetModeResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	sess, err := h.svc.SetMode(ctx, session.SessionID(req.GetSessionId()), modeFromProto(req.GetMode()))
	if err != nil {
		return nil, toStatus(err)
	}
	proto := h.sessionSnapshot(ctx, sess)
	return &mecatlv1.SetModeResponse{Session: proto}, nil
}

// SetModel changes the model and/or reasoning effort of the requested idle
// session in place, on the session's own provider.
func (h *HarnessServer) SetModel(ctx context.Context, req *mecatlv1.SetModelRequest) (*mecatlv1.SetModelResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	sess, err := h.svc.SetModel(ctx, session.SessionID(req.GetSessionId()), ModelSwitch{
		ProviderID: req.ProviderId, ModelID: req.ModelId, ReasoningEffort: req.ReasoningEffort,
	})
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.SetModelResponse{Session: h.sessionSnapshot(ctx, sess)}, nil
}

// CloseSession ends a session and releases its server-side resources. It returns
// NotFound only for a never-created id; an already-released session succeeds
// (idempotent). It calls Service.EndSession, NOT the void Service.CloseSession, so
// an unknown id surfaces as NotFound rather than a silent success.
func (h *HarnessServer) CloseSession(ctx context.Context, req *mecatlv1.CloseSessionRequest) (*mecatlv1.CloseSessionResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	if err := h.svc.EndSession(ctx, session.SessionID(req.GetSessionId())); err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.CloseSessionResponse{}, nil
}

// ResolveRunAsk resolves one ordinary permission ask on the exact addressed run.
func (h *HarnessServer) ResolveRunAsk(ctx context.Context, req *mecatlv1.ResolveRunAskRequest) (*mecatlv1.ResolveRunAskResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" || req.GetExpectedRunId() == "" || req.GetAskId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id, expected_run_id, and ask_id are required")
	}
	switch req.GetVerdict() {
	case mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_DENY,
		mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ONCE,
		mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ALWAYS:
	default:
		return nil, status.Error(codes.InvalidArgument, "verdict must be deny, allow_once, or allow_always")
	}
	resolution := agent.ApprovalResolution{
		AskID: req.GetAskId(), ReviewID: req.GetReviewId(), Kind: guardrailApprovalKindFromProto(req.GetGuardrailKind()), Verdict: verdictFromResumeApproval(req.GetVerdict()),
	}
	var ack RunAskAcknowledgement
	var err error
	if req.GetReviewId() != "" || req.GetGuardrailKind() != mecatlv1.GuardrailApprovalKind_GUARDRAIL_APPROVAL_KIND_UNSPECIFIED {
		ack, err = h.svc.ResolveScopedRunAsk(ctx, session.SessionID(req.GetSessionId()), req.GetExpectedRunId(), resolution)
	} else {
		ack, err = h.svc.ResolveRunAsk(ctx, session.SessionID(req.GetSessionId()), req.GetExpectedRunId(), req.GetAskId(), resolution.Verdict)
	}
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ResolveRunAskResponse{RunId: ack.RunID, AskId: ack.AskID}, nil
}

// ResolvePlanAsk resolves one plan-originated permission ask on the exact run.
func (h *HarnessServer) ResolvePlanAsk(ctx context.Context, req *mecatlv1.ResolvePlanAskRequest) (*mecatlv1.ResolvePlanAskResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" || req.GetExpectedRunId() == "" || req.GetAskId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id, expected_run_id, and ask_id are required")
	}
	switch req.GetVerdict() {
	case mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_DENY,
		mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ONCE,
		mecatlv1.ApprovalVerdict_APPROVAL_VERDICT_ALLOW_ALWAYS:
	default:
		return nil, status.Error(codes.InvalidArgument, "verdict must be deny, allow_once, or allow_always")
	}
	ack, err := h.svc.ResolvePlanAsk(ctx, session.SessionID(req.GetSessionId()), req.GetExpectedRunId(), req.GetAskId(), verdictFromResumeApproval(req.GetVerdict()))
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ResolvePlanAskResponse{RunId: ack.RunID, AskId: ack.AskID}, nil
}

// CancelRun cancels the exact addressed live run.
func (h *HarnessServer) CancelRun(ctx context.Context, req *mecatlv1.CancelRunRequest) (*mecatlv1.CancelRunResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" || req.GetExpectedRunId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id and expected_run_id are required")
	}
	ack, err := h.svc.CancelRun(ctx, session.SessionID(req.GetSessionId()), req.GetExpectedRunId())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.CancelRunResponse{RunId: ack.RunID}, nil
}

// SteerRun injects content into the exact addressed live run without promotion.
func (h *HarnessServer) SteerRun(ctx context.Context, req *mecatlv1.SteerRunRequest) (*mecatlv1.SteerRunResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" || req.GetExpectedRunId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id and expected_run_id are required")
	}
	if req.GetText() == "" && len(req.GetParts()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "text or parts is required")
	}
	parts, err := contentFromProto(req.GetParts())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := validateSteerMessageID(req.GetMessageId()); err != nil {
		return nil, toStatus(err)
	}
	ack, err := h.svc.SteerRun(
		ctx,
		session.SessionID(req.GetSessionId()),
		req.GetExpectedRunId(),
		req.GetText(),
		parts,
		req.GetMessageId(),
	)
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.SteerRunResponse{
		Outcome:   steerOutcomeToProto(ack.Outcome),
		RunId:     ack.RunID,
		MessageId: valid(ack.MessageID),
	}, nil
}

// CancelRunSteer retracts pending steering from the exact addressed live run.
func (h *HarnessServer) CancelRunSteer(ctx context.Context, req *mecatlv1.CancelRunSteerRequest) (*mecatlv1.CancelRunSteerResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" || req.GetExpectedRunId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id and expected_run_id are required")
	}
	if err := validateSteerMessageID(req.GetMessageId()); err != nil {
		return nil, toStatus(err)
	}
	ack, err := h.svc.CancelRunSteer(ctx, session.SessionID(req.GetSessionId()), req.GetExpectedRunId(), req.GetMessageId())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.CancelRunSteerResponse{
		Outcome:   steerOutcomeToProto(ack.Outcome),
		RunId:     ack.RunID,
		MessageId: valid(ack.MessageID),
	}, nil
}

// RenameSession explicitly replaces an idle main session's persisted title.
func (h *HarnessServer) RenameSession(ctx context.Context, req *mecatlv1.RenameSessionRequest) (*mecatlv1.RenameSessionResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" || strings.TrimSpace(req.GetTitle()) == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id and non-blank title are required")
	}
	sess, err := h.svc.RenameSession(ctx, session.SessionID(req.GetSessionId()), req.GetTitle())
	if err != nil {
		return nil, toStatus(err)
	}
	proto := h.sessionSnapshot(ctx, sess)
	return &mecatlv1.RenameSessionResponse{Session: proto}, nil
}

// DeleteSession physically removes an idle main session, its store-managed
// sidecars, and its events.
func (h *HarnessServer) DeleteSession(ctx context.Context, req *mecatlv1.DeleteSessionRequest) (*mecatlv1.DeleteSessionResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	if err := h.svc.DeleteSession(ctx, session.SessionID(req.GetSessionId())); err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.DeleteSessionResponse{}, nil
}

// CompactSession applies one out-of-band compaction pass to an owned session.
func (h *HarnessServer) CompactSession(ctx context.Context, req *mecatlv1.CompactSessionRequest) (*mecatlv1.CompactSessionResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	result, err := h.svc.CompactSession(ctx, session.SessionID(req.GetSessionId()), session.PrincipalFromContext(ctx))
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.CompactSessionResponse{Compacted: result.Changed}, nil
}

// ClearSession creates a distinct empty-history successor.
func (h *HarnessServer) ClearSession(ctx context.Context, req *mecatlv1.ClearSessionRequest) (*mecatlv1.ClearSessionResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSourceSessionId()); err != nil {
		return nil, err
	}
	if req.GetSourceSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "source_session_id is required")
	}
	id, err := h.svc.ClearSessionSuccessor(ctx, session.SessionID(req.GetSourceSessionId()), SuccessorPlacement{Selector: req.GetWorktreeSelector(), SelectorPresent: req.WorktreeSelector != nil})
	if err != nil {
		return nil, toStatus(err)
	}
	created, err := h.svc.GetSession(ctx, id)
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ClearSessionResponse{SessionId: string(id), Placement: placementMetadataToProto(created.Placement)}, nil
}

// ForkSession creates a history-carrying successor.
func (h *HarnessServer) ForkSession(ctx context.Context, req *mecatlv1.ForkSessionRequest) (*mecatlv1.ForkSessionResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSourceSessionId()); err != nil {
		return nil, err
	}
	if req.GetSourceSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "source_session_id is required")
	}
	id, err := h.svc.ForkSessionSuccessor(ctx, ForkSuccessorRequest{
		Source: session.SessionID(req.GetSourceSessionId()), Placement: SuccessorPlacement{Selector: req.GetWorktreeSelector(), SelectorPresent: req.WorktreeSelector != nil},
		Title: req.GetTitle(), ProviderID: req.GetProviderId(), ModelID: req.GetModelId(), ReasoningEffort: req.GetReasoningEffort(),
		ResetModel: req.GetResetModel(), ResetReasoningEffort: req.GetResetReasoningEffort(),
	})
	if err != nil {
		return nil, toStatus(err)
	}
	created, err := h.svc.GetSession(ctx, id)
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ForkSessionResponse{SessionId: string(id), Placement: placementMetadataToProto(created.Placement)}, nil
}

func (h *HarnessServer) startConverse(ctx context.Context, first *mecatlv1.ConverseRequest) (session.SessionID, *agent.Run, bool, error) {
	switch {
	case first.GetPrompt() != nil:
		prompt := first.GetPrompt()
		if prompt.GetSessionId() == "" {
			return "", nil, false, status.Error(codes.InvalidArgument, "converse: prompt session_id is required")
		}
		if prompt.GetText() == "" && len(prompt.GetParts()) == 0 {
			return "", nil, false, status.Error(codes.InvalidArgument, "converse: prompt text or parts is required")
		}
		parts, err := contentFromProto(prompt.GetParts())
		if err != nil {
			return "", nil, false, status.Error(codes.InvalidArgument, err.Error())
		}
		id := session.SessionID(prompt.GetSessionId())
		if err := validateGRPCSessionAffinity(ctx, string(id)); err != nil {
			return "", nil, false, err
		}
		var run *agent.Run
		if prompt.GetServerOwnedPlanContinuation() {
			run, err = h.svc.StartInteractiveRunContentWithPlanContinuation(ctx, id, prompt.GetText(), parts)
		} else {
			run, err = h.svc.StartInteractiveRunContent(ctx, id, prompt.GetText(), parts)
		}
		if err != nil {
			return "", nil, false, toStatus(err)
		}
		return id, run, false, nil
	case first.GetRetry() != nil:
		retry := first.GetRetry()
		if retry.GetSessionId() == "" {
			return "", nil, false, status.Error(codes.InvalidArgument, "converse: retry session_id is required")
		}
		id := session.SessionID(retry.GetSessionId())
		if err := validateGRPCSessionAffinity(ctx, string(id)); err != nil {
			return "", nil, false, err
		}
		run, err := h.svc.RetryFailedRun(ctx, id)
		if err != nil {
			return "", nil, false, toStatus(err)
		}
		return id, run, true, nil
	default:
		return "", nil, false, status.Error(codes.InvalidArgument, "converse: first frame must be a prompt or retry")
	}
}

// Converse drives one run over a bidi stream. The first frame MUST be a Prompt
// or RetryStart;
// the server then relays the run's Events while concurrently reading
// ResumeApproval / Cancel control frames, until the events channel closes (the
// terminal result was delivered) or the stream context is cancelled.
func (h *HarnessServer) Converse(stream mecatlv1.HarnessService_ConverseServer) error {
	ctx := stream.Context()
	if err := validateGRPCSessionAffinity(ctx, ""); err != nil {
		return err
	}

	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return status.Error(codes.InvalidArgument, "converse: stream closed before a start frame")
		}
		return err
	}
	id, run, _, err := h.startConverse(ctx, first)
	if err != nil {
		return err
	}
	defer h.svc.finishRelayRun(context.WithoutCancel(ctx), id, run)

	// The single-writer gate for EVERY Send on this bidi stream: a gRPC stream
	// is NOT goroutine-safe — Send called concurrently from the RecoverNotice
	// pre-send below and the run relay would race without it. streamSender
	// serializes every Send behind one mutex, so no two goroutines are ever
	// inside a Send on this stream at once. (The promoted-steer follow-up relay
	// is driven on the relay goroutine itself through this same sender — the
	// sequential handoff below; the gate is the structural guarantee, not a
	// per-goroutine coincidence.)
	snd := &streamSender{stream: stream}

	// The steer-ack lane: readControl enqueues the AUTHORITATIVE outcome of
	// each steer / steer_cancel frame here and the relay interleaves the acks
	// onto the event stream in send order (a client learns what actually
	// happened to its steer — the engine is authoritative on the slot / drain
	// race, never the client's guess). Buffered so a burst of steer frames
	// never blocks the control reader behind a slow client.
	steerAcks := make(chan *mecatlv1.SteerAck, 16)
	controlNotices := make(chan *mecatlv1.Event, 16)

	// The handoff mailbox: a too_late steer the Service PROMOTED to a fresh
	// follow-up run is POSTED here by readControl, and after the original run's
	// relay drains, Converse TAKES it and relays the promoted run SEQUENTIALLY
	// on this same stream (reusing snd + the same relay discipline) — never an
	// orphaned second relay goroutine left running when the RPC returns, and
	// runRelay.sendErr keeps a single owner.
	ho := newSteerHandoff()

	// The control frame target: ResumeApproval / Cancel / CancelChild apply to
	// the ACTIVE run — the original until a promoted steer hands off, then the
	// promoted run (the swap is atomic with the relay handoff, so a control
	// frame never hits the terminal original behind the client's back).
	ct := &controlTarget{run: run}

	controlErrors := make(chan error, 1)
	rl := &runRelay{ctx: ctx, logCtx: context.WithoutCancel(ctx), id: id, acks: steerAcks, notices: controlNotices, controlErr: controlErrors, snd: snd}
	rl.recorder = NewRunEventRecorder(rl.logCtx, h.svc, id)

	// Read subsequent control frames concurrently so an approval/cancel/steer
	// can be delivered while events are still streaming. The reader exits on
	// stream EOF (client closed its send half) or context cancellation; a
	// parked bidi Recv does NOT observe ctx cancellation promptly (it is
	// buffered), so Converse — not the reader's exit — owns the handoff
	// mailbox's seal (see the relay loop below), and stopControl exists to
	// release the reader's non-Recv paths on the RPC's way out.
	controlCtx, stopControl := context.WithCancel(ctx)
	defer stopControl() // every early return releases the reader too
	go h.readControl(controlCtx, id, ct, rl, ho)

	// Inject a pre-flight EvRecoverNotice when the session just recovered from a
	// PERMANENT failure — surface the advisory BEFORE the main event loop burns a
	// provider call on the same unrecoverable error. Emitted ONCE per recovery
	// (RecoverNotice consumes the entry on the first call).
	if notice := h.svc.RecoverNotice(id); notice != "" {
		ev := session.Event{Type: session.EvRecoverNotice, Text: notice}
		// Durable log first (cancel-detached, survives client disconnect).
		rl.recorder.Observe(ev)
		// Forward to the client wire through the same serialized sender.
		if err := snd.Send(&mecatlv1.ConverseResponse{Event: toProto(ev)}); err != nil {
			// The relay goroutine owns Close on normal paths, but it has not been
			// installed yet. Flush the recorder on this sole pre-flight exit.
			rl.recorder.Close()
			return err
		}
	}

	// The sequential active-run handoff: relay the original run, then — while a
	// promoted steer is pending — relay EACH promoted run in turn on this same
	// stream BEFORE the RPC returns. The original's deregister fires before the
	// first take, the promoted run's FinishRun before the next take / the
	// return, so Converse never returns while a run it owns is still registered
	// (no orphaned relay). The relay runs on its own goroutine so the read below
	// can ALSO block on the next handoff post (the
	// promote-grace window — the promote legitimately completes only after the
	// original's relay drained, so readControl cannot have posted before the
	// take without this). relayRes accumulates the per-run results (a
	// mutex-guarded slice — a cap-N results channel could deadlock the producer
	// when a post arrives while an earlier result sits unread).
	var relayRes struct {
		mu   sync.Mutex
		errs []error
	}
	pushErr := func(err error) {
		relayRes.mu.Lock()
		relayRes.errs = append(relayRes.errs, err)
		relayRes.mu.Unlock()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer rl.recorder.Close()
		pushErr(h.relayRun(rl, run))
		// Terminal persistence is owned by RunEventRecorder.Observe(EvResult).
		// Flush any buffered tail before the run settles: settling can release the
		// session lease (Config.LeaseReleaseWhenIdle), after which an append is refused.
		rl.recorder.Close()
		// The terminal original must leave the registry before a steer already
		// being routed can reopen the session. Finish it before sealing the
		// mailbox; a route that began before the seal is allowed to post its
		// promoted run, while a later frame is correctly too late.
		h.svc.finishRelayRun(rl.logCtx, id, run)
		// Seal new routes and wait only for a Steer handler that has already
		// received its frame. This closes the receive→post race without adding a
		// grace delay to ordinary completed runs.
		ho.closeAndWait()
		for {
			p, ok := ho.take()
			if !ok {
				return // sealed AND nothing queued: the RPC ends
			}
			// The control target swaps BEFORE the promoted relay starts, so a
			// control frame received from here on applies to the ACTIVE run —
			// never the terminal original.
			ct.swap(p.run)
			pushErr(h.relayRun(rl, p.run))
			rl.recorder.Close()
			h.svc.finishRelayRun(rl.logCtx, id, p.run)
			// The promoted run's terminal ack is SENT INLINE (never the ack
			// lane — relayRun already returned, so a lane-queued ack could lose
			// the select race to the closed events channel and ride after the
			// RPC returned): the promoted run's terminal EvResult drained
			// strictly before this point (causal order), and the RPC returns
			// only after it (no ack-after-close).
			if rl.sendErr == nil {
				if err := rl.snd.Send(&mecatlv1.ConverseResponse{Event: &mecatlv1.Event{
					Type: "steer.outcome",
					SteerOutcome: &mecatlv1.SteerAck{
						Outcome:   mecatlv1.SteerOutcome_STEER_OUTCOME_TOO_LATE,
						Text:      valid(p.text),
						Promoted:  true,
						MessageId: valid(p.messageID),
					},
				}}); err != nil {
					rl.sendErr = err
				}
			}
		}
	}()
	// Wait out the relay loop: done closes only after the original relay AND
	// every queued promotion's relay (plus its terminal ack) finished — the
	// seal guarantees nothing later can be queued.
	<-done
	relayRes.mu.Lock()
	defer relayRes.mu.Unlock()
	// The promoted-relay terminal ack may have set sendErr after the last
	// pushErr; the sticky relay error is the first non-nil of the recorded
	// results, else the relay's own final state.
	for _, err := range relayRes.errs {
		if err != nil {
			return err // the FIRST Send error, per the relay contract
		}
	}
	return rl.sendErr
}

// streamSender is the single-writer gate every Send on one Converse bidi stream
// goes through. A gRPC stream is NOT goroutine-safe: the RecoverNotice pre-send
// and the run relay reach the same stream, and only the mutex keeps any two of
// them out of a concurrent Send. (The sequential active-run handoff relays the
// promoted run on the SAME goroutine as the original, but the gate stays: it is
// the structural guarantee, not a per-goroutine coincidence.)
type streamSender struct {
	mu     sync.Mutex
	stream mecatlv1.HarnessService_ConverseServer
}

// Send serializes a single Send onto the stream.
func (s *streamSender) Send(m *mecatlv1.ConverseResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stream.Send(m)
}

// relayRun drains run.Events() onto the Converse stream until the channel
// closes (the terminal result was delivered), interleaving any steer.outcome
// acks the control reader produces. It returns the FIRST Send error, if any —
// but only after the run fully drained (see the drain-to-discard contract
// below). Extracted from Converse so the steer too-late→promoted follow-up run
// (the sequential active-run handoff) reuses the EXACT same relay discipline
// rather than growing a second copy.
//
// On the FIRST Send error (the client is gone) the relay cancels the run but
// KEEPS RANGING, discarding events until the channel closes: a run that keeps
// emitting (a busy team / fan-out winding down) must never wedge in its own
// sends behind a dead relay. The error is sticky — no further Send happens
// after it — and is returned once the run has fully drained.
//
// The durable event-log Append is DECOUPLED from the
// client send: it runs for EVERY observed event, BEFORE and independent of the
// drain-to-discard guard, so a disconnected client never stops the log (the
// whole point of a server-side durable log is to survive the client — it must
// record the post-disconnect tail, including the terminal EvResult). It uses a
// cancel-detached context so a cancelled stream ctx (client gone) cannot abort
// the durable write. This is DISTINCT from the EvPermissionAsk Persist below,
// which is snapshot semantics gated to the healthy path: the log is append-only
// history and must record what happened regardless of client liveness.
//
// The select has no priority: a buffered steer ack may be delivered ahead of an
// already-buffered run event (Go picks a ready case at random). That is the
// honest contract — an ack's precise interleave position is unobservable
// ordering across stream latency anyway; the drain echo (EvSteer) is the
// authoritative committed-text surface.
// runRelay carries the one Converse stream's relay state the SHARED relayRun
// consumes: the ctx + cancel-detached logCtx, the session id, the steer-ack
// lane it interleaves, and the first Send error (sticky — drain-to-discard).
// Driving it through the runRelay (never the raw stream) keeps EVERY relay
// send on the stream's single-writer streamSender.
//
// sendErr has a SINGLE OWNER: the relay goroutine is the only reader AND
// writer — the sequential active-run handoff drives the promoted run's relay
// on the SAME goroutine (one relayRun call at a time), so no cross-goroutine
// access exists by construction.
type runRelay struct {
	ctx        context.Context
	logCtx     context.Context
	id         session.SessionID
	acks       chan *mecatlv1.SteerAck
	notices    chan *mecatlv1.Event
	controlErr chan error
	snd        *streamSender
	recorder   *RunEventRecorder
	sendErr    error
}

// sendEvent relays one run event through the streamSender, applying the
// drain-to-discard + first-error contract. It NEVER sends after the first
// error: a client-gone relay appends to the durable log only.
func (h *HarnessServer) sendEvent(rl *runRelay, ev session.Event) {
	if rl.sendErr != nil {
		// drain-to-discard: the client is gone. Still record the durable
		// projection (it must include the post-disconnect tail), but skip Persist /
		// auto-approve / the client send.
		rl.recorder.Observe(ev)
		return
	}
	if !h.svc.relayEvent(rl.ctx, rl.id, ev, true, rl.recorder) {
		return // log-only event: consumed by the durable log, not relayed to the client wire
	}
	proto := toProto(ev)
	if err := rl.snd.Send(&mecatlv1.ConverseResponse{Event: proto}); err != nil {
		rl.sendErr = err
	}
}

// relayRun drains run.Events() onto the Converse stream until the channel
// closes (the terminal result was delivered), interleaving any steer.outcome
// acks the control reader produces. It returns the runRelay's FIRST Send error,
// if any — but only after the run fully drained (see the drain-to-discard
// contract above). Shared by the original run and a promoted-steer follow-up
// run (the sequential active-run handoff drives them ONE AT A TIME on the same
// goroutine), so every send crosses the stream's one single-writer streamSender
// and runRelay.sendErr keeps its single owner.
//
// On the FIRST Send error (the client is gone) the relay cancels the run but
// KEEPS RANGING, discarding events until the channel closes: a run that keeps
// emitting (a busy team / fan-out winding down) must never wedge in its own
// sends behind a dead relay. The error is sticky — no further Send happens after
// it (the sendEvent hard guard) — and is returned once the run has drained.
func (h *HarnessServer) relayRun(rl *runRelay, run *agent.Run) error {
	events := run.Events()
	acks := rl.acks
	notices := rl.notices
	controlErr := rl.controlErr
	for events != nil {
		select {
		case err := <-controlErr:
			controlErr = nil
			if rl.sendErr == nil {
				rl.sendErr = err
			}
			h.svc.cancelRegisteredRun(rl.id, run)
		case ev, ok := <-events:
			if !ok {
				events = nil // the run ended
				continue
			}
			h.sendEvent(rl, ev)
			if rl.sendErr != nil {
				h.svc.cancelRegisteredRun(rl.id, run) // first error: drain-to-discard from here
			}
		case notice := <-notices:
			if rl.sendErr == nil {
				if err := rl.snd.Send(&mecatlv1.ConverseResponse{Event: notice}); err != nil {
					rl.sendErr = err
					run.Cancel()
				}
			}
		case ack, ok := <-acks:
			if !ok {
				acks = nil
				continue
			}
			if rl.sendErr != nil {
				continue // client gone: acks have no durable-log home; drop them
			}
			if err := rl.snd.Send(&mecatlv1.ConverseResponse{Event: &mecatlv1.Event{
				Type:         "steer.outcome",
				SteerOutcome: ack,
			}}); err != nil {
				rl.sendErr = err
				h.svc.cancelRegisteredRun(rl.id, run)
			}
		}
	}
	return rl.sendErr
}

// controlTarget is the ACTIVE run the stream's control frames apply to: the
// original run until a promoted steer hands off, then the promoted run. The
// relay handoff swaps it BEFORE the promoted relay starts, so a ResumeApproval
// / Cancel / CancelChild received after the handoff hits the run actually
// driving — never the terminal original.
type controlTarget struct {
	mu  sync.RWMutex
	run *agent.Run
}

func (c *controlTarget) swap(r *agent.Run) {
	c.mu.Lock()
	c.run = r
	c.mu.Unlock()
}

func (c *controlTarget) active() *agent.Run {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.run
}

// steerHandoff is the promoted-steer mailbox readControl posts into and
// Converse's sequential relay loop drains. It is a channel-based queue: at most
// one promotion is ever in flight per session (the promoted run is REGISTERED
// the moment Service.Steer returns it, so a second promote hits the funnel's
// liveness guard and is refused), so the buffered channel never blocks a
// poster, and take NEVER blocks — the relay loop consumes it only AFTER
// sealing, so a blocking take is never needed.
type steerHandoff struct {
	mu        sync.Mutex
	q         []steerPromotion
	closed    bool
	routing   int
	routeDone chan struct{}
}

// steerPromotion is one posted handoff: the promoted follow-up run plus the
// steer frame fields its terminal ack echoes.
type steerPromotion struct {
	run       *agent.Run
	text      string
	messageID string
}

func newSteerHandoff() *steerHandoff { return &steerHandoff{} }

// beginRoute reserves the handoff for a steer frame already received by the
// control reader. Once the original relay seals the mailbox, only such an
// in-flight route may still post a promotion.
func (h *steerHandoff) beginRoute() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	if h.routing == 0 {
		h.routeDone = make(chan struct{})
	}
	h.routing++
	return true
}

func (h *steerHandoff) endRoute() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.routing--
	if h.routing == 0 {
		close(h.routeDone)
	}
}

// post queues a promoted run for the relay loop. A route that started before
// close is allowed to finish its post; frames received after close are dropped.
func (h *steerHandoff) post(p steerPromotion) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed && h.routing == 0 {
		return
	}
	h.q = append(h.q, p)
}

// take pops the OLDEST queued promotion; the second return is false once the
// mailbox is sealed AND drained (the relay loop's exit condition).
func (h *steerHandoff) take() (steerPromotion, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.q) == 0 {
		return steerPromotion{}, false
	}
	p := h.q[0]
	h.q = h.q[1:]
	return p, true
}

// close seals the handoff against new routes. It is idempotent: Converse seals
// after the original relay drains and readControl seals again on exit.
func (h *steerHandoff) close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
}

// closeAndWait seals the handoff and waits for a steer route that was already
// received to finish posting. No new route may begin after the seal, so the
// captured channel is sufficient and an ordinary terminal run returns at once.
func (h *steerHandoff) closeAndWait() {
	h.mu.Lock()
	h.closed = true
	done := h.routeDone
	h.mu.Unlock()
	if done != nil {
		<-done
	}
}

// readControl reads ResumeApproval / Cancel / CancelChild / Steer / SteerCancel
// frames until the client closes its send half or the context is cancelled.
// Approval / cancel / cancel-child go to the ACTIVE run (ct — the original
// until a promoted steer hands off, then the promoted run, swapped atomically);
// a steer / steer_cancel frame routes through the Service (the single routing
// owner) and produces exactly ONE authoritative ack on the runRelay's ack lane
// (the relay interleaves them onto the stream). A too_late steer the Service
// PROMOTED is posted to the handoff mailbox: Converse relays it SEQUENTIALLY
// after the active run drains, and its terminal outcome is reported back as
// the steer ack. On exit readControl closes the mailbox so the relay loop
// learns no more promotions can arrive.
func controlRefusedEvent(err error, askID, runID string) *mecatlv1.Event {
	return &mecatlv1.Event{
		Type:  "control.refused",
		Text:  valid(err.Error()),
		RunId: valid(runID),
		ControlRefused: &mecatlv1.ControlRefused{
			AskId:    valid(askID),
			Category: classifyError(err).Code,
		},
	}
}

func (h *HarnessServer) handleResumeApprovalFrame(ctx context.Context, id session.SessionID, ct *controlTarget, rl *runRelay, ra *mecatlv1.ResumeApproval) {
	if ra == nil {
		return
	}
	target := ct.active()
	if err := h.staleStreamControl(ctx, id, "resume_approval", ra.GetExpectedRunId(), target); err != nil {
		select {
		case rl.notices <- controlRefusedEvent(err, ra.GetAskId(), target.RunID()):
		default:
		}
		return
	}
	resolution := approvalResolutionFromProto(ra)
	if err := h.svc.resolveLiveRun(id, target, resolution, ra.GetExpectedRunId()); err != nil {
		select {
		case rl.notices <- controlRefusedEvent(err, resolution.AskID, target.RunID()):
		default:
		}
		h.svc.Diagnostics().Log(ctx, port.LevelWarn, "live approval frame refused", "session", string(id), "err", err.Error())
	}
}

func (h *HarnessServer) readControl(ctx context.Context, id session.SessionID, ct *controlTarget, rl *runRelay, ho *steerHandoff) {
	defer ho.close()
	stream := rl.snd.stream
	for {
		if ctx.Err() != nil {
			return
		}
		frame, err := stream.Recv()
		if err != nil {
			// EOF means "no more inputs"; any other error means the stream is
			// gone. Either way stop reading; the relay loop owns termination.
			return
		}
		switch k := frame.GetKind().(type) {
		case *mecatlv1.ConverseRequest_ResumeApproval:
			h.handleResumeApprovalFrame(ctx, id, ct, rl, k.ResumeApproval)
		case *mecatlv1.ConverseRequest_Cancel:
			h.handleCancelFrame(ctx, id, ct, k.Cancel)
		case *mecatlv1.ConverseRequest_CancelChild:
			if k.CancelChild != nil {
				// Per-child cancel, addressed by the child session id. A false return
				// (unknown / already-done child) is ignored by design on the stream: the
				// finished-as-you-pressed race is benign and the observable outcome is the
				// child's terminal event (clients disable the key for done lanes).
				_ = ct.active().CancelChild(k.CancelChild.GetChildId())
			}
		case *mecatlv1.ConverseRequest_Steer:
			if k.Steer != nil && ho.beginRoute() {
				h.handleSteerFrame(ctx, id, k.Steer, rl, ho)
				ho.endRoute()
			}
		case *mecatlv1.ConverseRequest_SteerCancel:
			if k.SteerCancel != nil {
				h.handleSteerCancelFrame(ctx, id, k.SteerCancel, rl)
			}
		case *mecatlv1.ConverseRequest_Prompt, *mecatlv1.ConverseRequest_Retry:
			// A second start frame is always ambiguous and must not replace the
			// identity established by the first frame.
			select {
			case rl.controlErr <- status.Error(codes.InvalidArgument, "converse: unexpected start frame after start"):
			default:
			}
			target := ct.active()
			if err := h.svc.cancelLiveRun(id, target, ""); err != nil {
				h.svc.cancelRegisteredRun(id, target) // protocol-fault backstop: never leave the bad stream running
			}
			return
		default:
			// Preserve protobuf forward compatibility: an unset or future unknown
			// oneof arm carries no understood control and is ignored.
			continue
		}
	}
}

func (h *HarnessServer) handleCancelFrame(ctx context.Context, id session.SessionID, ct *controlTarget, frame *mecatlv1.Cancel) {
	if frame == nil {
		return
	}
	target := ct.active()
	if h.staleStreamControl(ctx, id, "cancel", frame.GetExpectedRunId(), target) != nil {
		return
	}
	if err := h.svc.cancelLiveRun(id, target, frame.GetExpectedRunId()); err != nil {
		h.svc.Diagnostics().Log(ctx, port.LevelWarn, "live cancel frame refused", "session", string(id), "err", err.Error())
	}
}

// staleStreamControl reports a Converse control frame that names a run which is
// no longer active. Callers decide whether their control type has a
// client-visible refusal lane; cancel remains fire-and-forget, while approval
// emits control.refused correlated by ask id.
func (h *HarnessServer) staleStreamControl(ctx context.Context, id session.SessionID, frame, expected string, run *agent.Run) error {
	if expected == "" || run == nil {
		return nil
	}
	if err := checkExpectedRun(expected, run.RunID()); err != nil {
		h.svc.Diagnostics().Log(ctx, port.LevelWarn, "stale control frame refused",
			"session", string(id), "frame", frame, "expected_run", valid(expected), "active_run", valid(run.RunID()))
		return err
	}
	return nil
}

// handleSteerFrame routes one steer frame through the Service (the single
// routing owner — the handler is a dumb frame→Service mapper, mirroring how
// the Approve/Cancel frames route). The Service decides live-enqueue vs
// terminal-race promote: an accepted/appended outcome acks immediately, and a
// too_late frame the Service PROMOTED to a fresh follow-up run is POSTED to
// the handoff mailbox — Converse's sequential relay loop drives it on the SAME
// stream after the active run drains (no orphaned relay goroutine), then
// reports its terminal outcome back as the steer ack (promoted=true: never a
// drop). Every ack echoes the frame's client-minted message_id.
func (h *HarnessServer) handleSteerFrame(ctx context.Context, id session.SessionID, frame *mecatlv1.Steer, rl *runRelay, ho *steerHandoff) {
	text, msgID := frame.GetText(), frame.GetMessageId()
	expectedRunID := frame.GetExpectedRunId()
	parts, perr := contentFromProto(frame.GetParts())
	msgIDErr := validateSteerMessageID(msgID)
	if perr != nil || msgIDErr != nil || (text == "" && len(parts) == 0) {
		reason := "empty"
		switch {
		case perr != nil:
			reason = "invalid_content"
		case msgIDErr != nil:
			reason = "invalid_message_id"
		}
		h.svc.Diagnostics().Log(ctx, port.LevelWarn, "invalid steer frame", "session", string(id), "reason", reason, "part_count", len(frame.GetParts()))
		enqueueSteerAck(ctx, rl.acks, &mecatlv1.SteerAck{Outcome: mecatlv1.SteerOutcome_STEER_OUTCOME_TOO_LATE, Text: valid(text), MessageId: valid(msgID)})
		return
	}
	outcome, promoted, promotedRun, err := h.svc.Steer(ctx, id, text, parts, msgID, expectedRunID)
	switch {
	case err != nil:
		h.svc.Diagnostics().Log(ctx, port.LevelWarn, "steer route failed", "session", string(id), "error", err)
		enqueueSteerAck(ctx, rl.acks, &mecatlv1.SteerAck{Outcome: mecatlv1.SteerOutcome_STEER_OUTCOME_TOO_LATE, Text: valid(text), MessageId: valid(msgID)})
		return
	case !promoted || promotedRun == nil:
		// The Service's live path answered (accepted / appended — the run
		// parked/merged it). Ack the engine's authoritative outcome and log
		// the correlation state (id + outcome only — never the text, which is
		// producer-influenced and carries no diagnostic value).
		h.svc.Diagnostics().Log(ctx, port.LevelInfo, "steer frame enqueued",
			"session", string(id), "message_id", firstMessageIDRunes(msgID),
			"text_len", len(text), "outcome", string(outcome))
		enqueueSteerAck(ctx, rl.acks, &mecatlv1.SteerAck{Outcome: steerOutcomeToProto(outcome), Text: valid(text), MessageId: valid(msgID)})
		return
	}
	// too_late + promoted: post the follow-up run to the handoff mailbox. The
	// sequential relay loop relays its full event stream on this stream after
	// the active run drains, FinishRun-deregisters it BEFORE the RPC returns,
	// and reports its terminal outcome as the steer ack (promoted=true: never a
	// drop, never an ack-after-close).
	h.svc.Diagnostics().Log(ctx, port.LevelInfo, "steer frame promoted (too_late follow-up)",
		"session", string(id), "message_id", firstMessageIDRunes(msgID), "text_len", len(text))
	ho.post(steerPromotion{run: promotedRun, text: text, messageID: msgID})
}

// handleSteerCancelFrame routes a steer_cancel frame through the Service and
// reports its authoritative outcome, echoing the frame's client-minted
// message_id. A session with no live run (the run went terminal behind the
// client's belief) reports none_pending — there is no inbox to retract from;
// the pending steer is already lost with its run.
func (h *HarnessServer) handleSteerCancelFrame(ctx context.Context, id session.SessionID, frame *mecatlv1.SteerCancel, rl *runRelay) {
	msgID := frame.GetMessageId()
	if err := validateSteerMessageID(msgID); err != nil {
		h.svc.Diagnostics().Log(ctx, port.LevelWarn, "steer_cancel frame refused",
			"session", string(id), "reason", "invalid_message_id", "message_id", firstMessageIDRunes(msgID))
		enqueueSteerAck(ctx, rl.acks, &mecatlv1.SteerAck{Outcome: mecatlv1.SteerOutcome_STEER_OUTCOME_NONE_PENDING, MessageId: valid(msgID)})
		return
	}
	outcome, err := h.svc.CancelSteer(ctx, id, frame.GetExpectedRunId())
	if err != nil {
		outcome = agent.SteerNonePending // never wedge the reader on a cancel fault
		h.svc.Diagnostics().Log(ctx, port.LevelWarn, "steer_cancel frame refused",
			"session", string(id), "reason", classifyError(err).Code, "message_id", firstMessageIDRunes(msgID))
	}
	// Log only on a RETRACTED outcome (a none_pending cancel is the
	// information-free common case — the ack carries it; the none_pending
	// line would be unbounded attacker-driven log volume, CWE-770). The
	// client-minted message_id is clamped to a bounded prefix.
	if outcome == agent.SteerRetracted {
		h.svc.Diagnostics().Log(ctx, port.LevelInfo, "steer_cancel frame retracted",
			"session", string(id), "message_id", firstMessageIDRunes(msgID), "outcome", string(outcome))
	}
	enqueueSteerAck(ctx, rl.acks, &mecatlv1.SteerAck{Outcome: steerOutcomeToProto(outcome), MessageId: valid(msgID)})
}

// enqueueSteerAck delivers an ack on the lane, bounded by ctx: a buffered lane
// accepts it immediately; a FULL lane (a burst outrunning a stalled client)
// drops it on ctx cancel rather than wedging the control reader (the run's own
// guard sends give up on the same signal).
func enqueueSteerAck(ctx context.Context, acks chan<- *mecatlv1.SteerAck, ack *mecatlv1.SteerAck) {
	select {
	case acks <- ack:
	case <-ctx.Done():
	}
}

// msgIDLogMax bounds the client-minted message_id before it reaches any
// diagnostics log (CWE-770 — the log echo is bounded; the wire ack continues
// to carry the verbatim id for correlation). Shared by the three frame-handler
// log sites.
const msgIDLogMax = 64

// firstMessageIDRunes returns the bounded message-id prefix without allocating
// a []rune (the range-over-string form).
func firstMessageIDRunes(s string) string {
	n := msgIDLogMax
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// steerOutcomeToProto maps the engine's closed-enum agent.SteerOutcome onto the
// wire enum. The zero/unknown value maps to UNSPECIFIED (never sent in
// practice — every engine outcome has an arm).
func steerOutcomeToProto(o agent.SteerOutcome) mecatlv1.SteerOutcome {
	switch o {
	case agent.SteerAccepted:
		return mecatlv1.SteerOutcome_STEER_OUTCOME_ACCEPTED
	case agent.SteerAppended:
		return mecatlv1.SteerOutcome_STEER_OUTCOME_APPENDED
	case agent.SteerRetracted:
		return mecatlv1.SteerOutcome_STEER_OUTCOME_RETRACTED
	case agent.SteerNonePending:
		return mecatlv1.SteerOutcome_STEER_OUTCOME_NONE_PENDING
	case agent.SteerTooLate:
		return mecatlv1.SteerOutcome_STEER_OUTCOME_TOO_LATE
	default:
		return mecatlv1.SteerOutcome_STEER_OUTCOME_UNSPECIFIED
	}
}

// --- MCP inspection RPCs -----------------------------------------------------

// ListMcpResources returns the resource snapshots for the requested server
// (empty server = all). Nil provider yields an empty list.
func (h *HarnessServer) ListMcpResources(ctx context.Context, req *mecatlv1.ListMcpResourcesRequest) (*mecatlv1.ListMcpResourcesResponse, error) {
	res, err := h.svc.ListMcpResources(ctx, req.GetServer())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ListMcpResourcesResponse{Resources: toProtoMcpResources(res)}, nil
}

// ReadMcpResource reads a single resource by URI from the named server.
func (h *HarnessServer) ReadMcpResource(ctx context.Context, req *mecatlv1.ReadMcpResourceRequest) (*mecatlv1.ReadMcpResourceResponse, error) {
	if req.GetServer() == "" || req.GetUri() == "" {
		return nil, status.Error(codes.InvalidArgument, "server and uri are required")
	}
	c, err := h.svc.ReadMcpResource(ctx, req.GetServer(), req.GetUri())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ReadMcpResourceResponse{
		Contents: []*mecatlv1.McpResourceContents{toProtoMcpResourceContents(c)},
	}, nil
}

// ListMcpPrompts returns the prompt snapshots for the requested server
// (empty server = all). Nil provider yields an empty list.
func (h *HarnessServer) ListMcpPrompts(ctx context.Context, req *mecatlv1.ListMcpPromptsRequest) (*mecatlv1.ListMcpPromptsResponse, error) {
	ps, err := h.svc.ListMcpPrompts(ctx, req.GetServer())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ListMcpPromptsResponse{Prompts: toProtoMcpPrompts(ps)}, nil
}

// GetMcpPrompt expands a named prompt with arguments on the named server.
func (h *HarnessServer) GetMcpPrompt(ctx context.Context, req *mecatlv1.GetMcpPromptRequest) (*mecatlv1.GetMcpPromptResponse, error) {
	if req.GetServer() == "" || req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "server and name are required")
	}
	res, err := h.svc.GetMcpPrompt(ctx, req.GetServer(), req.GetName(), req.GetArguments())
	if err != nil {
		return nil, toStatus(err)
	}
	msgs := make([]*mecatlv1.McpPromptMessage, 0, len(res.Messages))
	for _, m := range res.Messages {
		msgs = append(msgs, toProtoMcpPromptMessage(m))
	}
	return &mecatlv1.GetMcpPromptResponse{Description: res.Description, Messages: msgs}, nil
}

// GetCompatibilityInfo returns the deployment's compatibility descriptor.
//
// Distinct from GetServerInfo above, which answers "which BUILD is this?" under
// the server-info privacy boundary. This answers "what may I do with this server?"
// and carries exactly the capabilities/configuration that boundary keeps out of
// the identity response.
//
// It is authenticated like every other RPC, which keeps UNAUTHENTICATED and
// UNIMPLEMENTED distinguishable at the client: the SDK treats UNIMPLEMENTED as
// "below the compatibility floor" and fails loudly, so an auth failure must not
// be able to masquerade as one.
func (h *HarnessServer) GetCompatibilityInfo(ctx context.Context, _ *mecatlv1.GetCompatibilityInfoRequest) (*mecatlv1.GetCompatibilityInfoResponse, error) {
	return h.svc.CompatibilityInfo(ctx), nil
}

// ListMcpSources returns the resolved MCP source inventory snapshot.
func (h *HarnessServer) ListMcpSources(ctx context.Context, _ *mecatlv1.ListMcpSourcesRequest) (*mecatlv1.ListMcpSourcesResponse, error) {
	cached := h.svc.ListMcpSources(ctx)
	out := make([]*mecatlv1.McpSource, 0, len(cached.Sources))
	for _, s := range cached.Sources {
		out = append(out, toProtoMcpSource(s))
	}
	return &mecatlv1.ListMcpSourcesResponse{Sources: out, Revision: cached.Revision, Stale: cached.Stale, Reconciling: cached.Reconciling}, nil
}

// RefreshMcpSources reconciles direct MCP and grants additions to an eligible owned root.
func (h *HarnessServer) RefreshMcpSources(ctx context.Context, req *mecatlv1.RefreshMcpSourcesRequest) (*mecatlv1.RefreshMcpSourcesResponse, error) {
	if req == nil || req.GetSessionId() == "" {
		return nil, toStatus(fmt.Errorf("%w: session_id is required", ErrInvalidArgument))
	}
	result, err := h.svc.RefreshMcpSources(ctx, session.SessionID(req.GetSessionId()))
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.RefreshMcpSourcesResponse{Revision: result.Revision, Changed: result.Changed}, nil
}

// ListToolHiveGroups returns the distinct, non-empty ToolHive groups derived
// from the inventory snapshot.
func (h *HarnessServer) ListToolHiveGroups(ctx context.Context, _ *mecatlv1.ListToolHiveGroupsRequest) (*mecatlv1.ListToolHiveGroupsResponse, error) {
	return &mecatlv1.ListToolHiveGroupsResponse{Groups: h.svc.ListToolHiveGroups(ctx)}, nil
}

// ListAgents returns the resolved agent-definition inventory snapshot.
func (h *HarnessServer) ListAgents(ctx context.Context, _ *mecatlv1.ListAgentsRequest) (*mecatlv1.ListAgentsResponse, error) {
	return &mecatlv1.ListAgentsResponse{Agents: h.svc.ListAgents(ctx)}, nil
}

// ListSkills returns the resolved skills-inventory snapshot.
func (h *HarnessServer) ListSkills(ctx context.Context, _ *mecatlv1.ListSkillsRequest) (*mecatlv1.ListSkillsResponse, error) {
	return &mecatlv1.ListSkillsResponse{Skills: h.svc.ListSkills(ctx)}, nil
}

// ListSkillFiles lists the readable files of one skill in the caller's skill view.
func (h *HarnessServer) ListSkillFiles(ctx context.Context, req *mecatlv1.ListSkillFilesRequest) (*mecatlv1.ListSkillFilesResponse, error) {
	files, err := h.svc.ListSkillFiles(ctx, req.GetName())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ListSkillFilesResponse{Files: files}, nil
}

// ReadSkillFile returns the text of one file of a skill in the caller's skill view.
func (h *HarnessServer) ReadSkillFile(ctx context.Context, req *mecatlv1.ReadSkillFileRequest) (*mecatlv1.ReadSkillFileResponse, error) {
	content, err := h.svc.ReadSkillFile(ctx, req.GetName(), req.GetFile())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ReadSkillFileResponse{Content: content}, nil
}

// ListModels returns models and provider statuses from one completed publication.
func (h *HarnessServer) ListModels(ctx context.Context, _ *mecatlv1.ListModelsRequest) (*mecatlv1.ListModelsResponse, error) {
	view := h.svc.ListModelSnapshot(ctx)
	return &mecatlv1.ListModelsResponse{Models: view.Models, ProviderStatus: view.ProviderStatus}, nil
}

// GetSoul returns the resolved soul (persona) snapshot.
func (h *HarnessServer) GetSoul(ctx context.Context, _ *mecatlv1.GetSoulRequest) (*mecatlv1.GetSoulResponse, error) {
	return &mecatlv1.GetSoulResponse{Soul: h.svc.GetSoul(ctx)}, nil
}

// GetUserModel returns the current user-model index snapshot.
func (h *HarnessServer) GetUserModel(ctx context.Context, req *mecatlv1.GetUserModelRequest) (*mecatlv1.GetUserModelResponse, error) {
	resp, err := h.svc.GetUserModel(ctx)
	if err != nil {
		return nil, toStatus(err)
	}
	detail, err := h.svc.GetUserModelDetail(ctx, req.GetKey())
	if err != nil {
		return nil, toStatus(err)
	}
	resp.Detail = detail
	return resp, nil
}

// ReflectSession submits one caller-owned completed session to the bounded coordinator.
func (h *HarnessServer) ReflectSession(ctx context.Context, req *mecatlv1.ReflectSessionRequest) (*mecatlv1.ReflectSessionResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	receipt, err := h.svc.ReflectSession(ctx, session.SessionID(req.GetSessionId()))
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ReflectSessionResponse{Receipt: receipt}, nil
}

// GetLearningAttempt returns one content-free attempt projection from the caller partition.
func (h *HarnessServer) GetLearningAttempt(ctx context.Context, req *mecatlv1.GetLearningAttemptRequest) (*mecatlv1.GetLearningAttemptResponse, error) {
	attempt, err := h.svc.GetLearningAttempt(ctx, req.GetId())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.GetLearningAttemptResponse{Attempt: attempt}, nil
}

// ListLearningAttempts returns one bounded attempt page from the caller partition.
func (h *HarnessServer) ListLearningAttempts(ctx context.Context, req *mecatlv1.ListLearningAttemptsRequest) (*mecatlv1.ListLearningAttemptsResponse, error) {
	response, err := h.svc.ListLearningAttempts(ctx, req.GetState(), req.GetCursor(), int(req.GetLimit()))
	if err != nil {
		return nil, toStatus(err)
	}
	return response, nil
}

// RetryLearningAttempt retries one failed attempt under opaque-version CAS.
func (h *HarnessServer) RetryLearningAttempt(ctx context.Context, req *mecatlv1.MutateLearningAttemptRequest) (*mecatlv1.MutateLearningAttemptResponse, error) {
	attempt, err := h.svc.RetryLearningAttempt(ctx, req.GetId(), req.GetExpectedVersion())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.MutateLearningAttemptResponse{Attempt: attempt}, nil
}

// AbandonLearningAttempt abandons only the attempt; it performs no compensation.
func (h *HarnessServer) AbandonLearningAttempt(ctx context.Context, req *mecatlv1.MutateLearningAttemptRequest) (*mecatlv1.MutateLearningAttemptResponse, error) {
	attempt, err := h.svc.AbandonLearningAttempt(ctx, req.GetId(), req.GetExpectedVersion())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.MutateLearningAttemptResponse{Attempt: attempt}, nil
}

// GenerateDreamPlan creates a retained manual consolidation review.
func (h *HarnessServer) GenerateDreamPlan(ctx context.Context, req *mecatlv1.GenerateDreamPlanRequest) (*mecatlv1.GenerateDreamPlanResponse, error) {
	review, err := h.svc.GenerateDream(ctx, DreamTarget(req.GetTarget()))
	if err != nil {
		return nil, toStatus(normalizeDreamError(err))
	}
	return &mecatlv1.GenerateDreamPlanResponse{Plan: toProtoDreamReview(review)}, nil
}

// DecideDreamPlan applies or dismisses the exact retained review plan.
func (h *HarnessServer) DecideDreamPlan(ctx context.Context, req *mecatlv1.DecideDreamPlanRequest) (*mecatlv1.DecideDreamPlanResponse, error) {
	receipt, err := h.svc.DecideDream(ctx, req.GetPlanId(), DreamDecision(req.GetDecision()))
	if err != nil && (!errors.Is(err, ErrDreamApplyFailed) || receipt.ID == "") {
		return nil, toStatus(normalizeDreamError(err))
	}
	return &mecatlv1.DecideDreamPlanResponse{Receipt: toProtoDreamReceipt(receipt)}, nil
}

// ListLearningProposals returns one bounded proposal page for the caller partition.
func (h *HarnessServer) ListLearningProposals(ctx context.Context, req *mecatlv1.ListLearningProposalsRequest) (*mecatlv1.ListLearningProposalsResponse, error) {
	resp, err := h.svc.ListLearningProposals(ctx, req.GetStatus(), req.GetCursor(), int(req.GetLimit()), req.GetProject())
	if err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}

// GetLearningProposal returns bounded detail for one caller-owned proposal.
func (h *HarnessServer) GetLearningProposal(ctx context.Context, req *mecatlv1.GetLearningProposalRequest) (*mecatlv1.GetLearningProposalResponse, error) {
	proposal, err := h.svc.GetLearningProposal(ctx, req.GetId(), req.GetProject())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.GetLearningProposalResponse{Proposal: proposal}, nil
}

// DecideLearningProposal applies a version-checked approve or reject decision.
func (h *HarnessServer) DecideLearningProposal(ctx context.Context, req *mecatlv1.DecideLearningProposalRequest) (*mecatlv1.DecideLearningProposalResponse, error) {
	proposal, err := h.svc.DecideLearningProposal(ctx, req.GetId(), req.GetExpectedVersion(), req.GetDecision(), req.GetReason(), req.GetProject())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.DecideLearningProposalResponse{Proposal: proposal}, nil
}

// UndoLearningPromotion applies a version-checked compensating promotion undo.
func (h *HarnessServer) UndoLearningPromotion(ctx context.Context, req *mecatlv1.UndoLearningPromotionRequest) (*mecatlv1.UndoLearningPromotionResponse, error) {
	proposal, err := h.svc.UndoLearningPromotion(ctx, req.GetId(), req.GetExpectedVersion(), req.GetProject())
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.UndoLearningPromotionResponse{Proposal: proposal}, nil
}

func (h *HarnessServer) ListLearnedSkills(ctx context.Context, req *mecatlv1.ListLearnedSkillsRequest) (*mecatlv1.ListLearnedSkillsResponse, error) {
	resp, err := h.svc.ListLearnedSkills(ctx, req)
	if err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}
func (h *HarnessServer) GetLearnedSkill(ctx context.Context, req *mecatlv1.GetLearnedSkillRequest) (*mecatlv1.GetLearnedSkillResponse, error) {
	resp, err := h.svc.GetLearnedSkill(ctx, req)
	if err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}
func (h *HarnessServer) DiffLearnedSkillVersions(ctx context.Context, req *mecatlv1.DiffLearnedSkillVersionsRequest) (*mecatlv1.DiffLearnedSkillVersionsResponse, error) {
	resp, err := h.svc.DiffLearnedSkillVersions(ctx, req)
	if err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}
func (h *HarnessServer) ActivateLearnedSkill(ctx context.Context, req *mecatlv1.MutateLearnedSkillRequest) (*mecatlv1.MutateLearnedSkillResponse, error) {
	resp, err := h.svc.ActivateLearnedSkill(ctx, req)
	if err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}
func (h *HarnessServer) RejectLearnedSkill(ctx context.Context, req *mecatlv1.MutateLearnedSkillRequest) (*mecatlv1.MutateLearnedSkillResponse, error) {
	resp, err := h.svc.RejectLearnedSkill(ctx, req)
	if err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}
func (h *HarnessServer) ArchiveLearnedSkill(ctx context.Context, req *mecatlv1.MutateLearnedSkillRequest) (*mecatlv1.MutateLearnedSkillResponse, error) {
	resp, err := h.svc.ArchiveLearnedSkill(ctx, req)
	if err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}
func (h *HarnessServer) RollbackLearnedSkill(ctx context.Context, req *mecatlv1.RollbackLearnedSkillRequest) (*mecatlv1.MutateLearnedSkillResponse, error) {
	resp, err := h.svc.RollbackLearnedSkill(ctx, req)
	if err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}
func (h *HarnessServer) ListSkillChanges(ctx context.Context, req *mecatlv1.ListSkillChangesRequest) (*mecatlv1.ListSkillChangesResponse, error) {
	resp, err := h.svc.ListSkillChanges(ctx, req)
	if err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}

// ListCommands returns commands for an owned session placement.
func (h *HarnessServer) ListCommands(ctx context.Context, req *mecatlv1.ListCommandsRequest) (*mecatlv1.ListCommandsResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	cmds, err := h.svc.ListCommandsForSession(ctx, session.SessionID(req.GetSessionId()))
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ListCommandsResponse{Commands: toProtoCommands(cmds)}, nil
}

// ListWorktrees returns scoped placement choices for an owned session.
func (h *HarnessServer) ListWorktrees(ctx context.Context, req *mecatlv1.ListWorktreesRequest) (*mecatlv1.ListWorktreesResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	wts, err := h.svc.ListWorktreesForSession(ctx, session.SessionID(req.GetSessionId()))
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ListWorktreesResponse{Worktrees: toProtoScopedWorktrees(wts)}, nil
}

// StreamSessionEvents replays a session's durable event log as a server stream
// of Event envelopes (issue #245).
func (h *HarnessServer) StreamSessionEvents(req *mecatlv1.StreamSessionEventsRequest, stream grpc.ServerStreamingServer[mecatlv1.Event]) error {
	if err := validateGRPCSessionAffinity(stream.Context(), req.GetSessionId()); err != nil {
		return err
	}
	if req.GetSessionId() == "" {
		return status.Error(codes.InvalidArgument, ErrInvalidArgument.Error())
	}
	events, err := h.svc.StreamSessionEvents(stream.Context(), session.SessionID(req.GetSessionId()))
	if err != nil {
		return toStatus(err)
	}
	// CRITICAL (replay-vs-live): the LIVE Converse relay SKIPS the three log-only
	// event kinds (EvApproval/EvCompactionArchive/EvUserPrompt) on the client wire
	// because they are persistence-only. StreamSessionEvents is the READ-BACK of the
	// durable log itself — a client opening a PAST session WANTS the verdicts and
	// user prompts (they ARE the transcript). So relay ALL events through toProto,
	// including the three log-only kinds. They are already metadata-only/redacted by
	// construction (gauntlet #7). Do NOT copy the live-relay filter here.
	// RequestManifest and NetworkAttempt remain debugger-only even on durable
	// read-back; neither has a public proto projection.
	for ev, iterErr := range events {
		if iterErr != nil {
			return status.Error(codes.Internal, iterErr.Error())
		}
		if !isPublicEvent(ev) {
			continue
		}
		if err := stream.Send(toProto(ev)); err != nil {
			return err
		}
	}
	return nil
}

func (h *HarnessServer) ConnectWorkspaceServices(ctx context.Context, req *mecatlv1.WorkspaceEnrollmentConnectRequest) (*mecatlv1.WorkspaceEnrollment, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "session_id is required")
	}
	result, err := h.svc.ConnectWorkspaceServices(ctx, session.SessionID(req.GetSessionId()))
	if err != nil {
		return nil, toStatus(err)
	}
	return toProtoWorkspaceEnrollment(result), nil
}

func (h *HarnessServer) RetryWorkspaceEnrollment(ctx context.Context, req *mecatlv1.WorkspaceEnrollmentControlRequest) (*mecatlv1.WorkspaceEnrollment, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	id := session.WorkspaceEnrollmentID(req.GetEnrollmentId())
	if req.GetSessionId() == "" || !id.Valid() {
		return nil, status.Error(codes.InvalidArgument, "valid session_id and enrollment_id are required")
	}
	result, err := h.svc.RetryWorkspaceEnrollment(ctx, session.SessionID(req.GetSessionId()), id)
	if err != nil {
		return nil, toStatus(err)
	}
	return toProtoWorkspaceEnrollment(result), nil
}

func (h *HarnessServer) CancelWorkspaceEnrollment(ctx context.Context, req *mecatlv1.WorkspaceEnrollmentControlRequest) (*mecatlv1.WorkspaceEnrollment, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	id := session.WorkspaceEnrollmentID(req.GetEnrollmentId())
	if req.GetSessionId() == "" || !id.Valid() {
		return nil, status.Error(codes.InvalidArgument, "valid session_id and enrollment_id are required")
	}
	result, err := h.svc.CancelWorkspaceEnrollment(ctx, session.SessionID(req.GetSessionId()), id)
	if err != nil {
		return nil, toStatus(err)
	}
	return toProtoWorkspaceEnrollment(result), nil
}

func toProtoWorkspaceEnrollment(result WorkspaceEnrollmentProjection) *mecatlv1.WorkspaceEnrollment {
	return &mecatlv1.WorkspaceEnrollment{
		EnrollmentId: string(result.Ref.ID), Status: string(result.Status),
		RequiredServices: result.Ref.RequiredServices, PresentationUrl: valid(result.URL),
	}
}

// GetMcpAuthorizationPresentation returns the live browser URL for one owned,
// still-pending authorization. The request carries correlation only.
func (h *HarnessServer) GetMcpAuthorizationPresentation(ctx context.Context, req *mecatlv1.GetMcpAuthorizationPresentationRequest) (*mecatlv1.GetMcpAuthorizationPresentationResponse, error) {
	if err := validateGRPCSessionAffinity(ctx, req.GetSessionId()); err != nil {
		return nil, err
	}
	if req.GetSessionId() == "" || !session.ValidAuthorizationID(req.GetAuthorizationId()) {
		return nil, status.Error(codes.InvalidArgument, "invalid session_id or authorization_id")
	}
	id := session.SessionID(req.GetSessionId())
	url, err := h.svc.MCPAuthorizationPresentation(ctx, id, MCPAuthorizationControl{SessionID: id, AuthorizationID: req.GetAuthorizationId()})
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.GetMcpAuthorizationPresentationResponse{Url: valid(url)}, nil
}

func (h *HarnessServer) RecheckMcpAuthorization(stream grpc.BidiStreamingServer[mecatlv1.RecheckMcpAuthorizationRequest, mecatlv1.RecheckMcpAuthorizationResponse]) error {
	if err := validateGRPCSessionAffinity(stream.Context(), ""); err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return status.Error(codes.InvalidArgument, "authorization control requires an initial frame")
	}
	if first.GetControl() != nil || first.GetSessionId() == "" || !session.ValidAuthorizationID(first.GetAuthorizationId()) {
		return status.Error(codes.InvalidArgument, "first authorization control frame must contain only valid session_id and authorization_id")
	}
	id := session.SessionID(first.GetSessionId())
	if err := validateGRPCSessionAffinity(stream.Context(), string(id)); err != nil {
		return err
	}
	runCtx := context.WithoutCancel(stream.Context())
	// The relay appends the control's status after the control returns: hold the
	// lease until then, so a release the control asks for waits for the append.
	hold := h.svc.holdLease(id)
	defer hold.end()
	result, err := h.svc.RecheckMCPAuthorization(runCtx, id, MCPAuthorizationControl{SessionID: id, AuthorizationID: first.GetAuthorizationId()})
	if err != nil {
		return toStatus(err)
	}
	return h.relayMCPAuthorizationControl(stream.Context(), id, result, hold,
		func(ev *mecatlv1.Event) error {
			return stream.Send(&mecatlv1.RecheckMcpAuthorizationResponse{Event: ev})
		},
		func() (authorizationControlFrame, error) {
			frame, err := stream.Recv()
			if err != nil {
				return authorizationControlFrame{}, err
			}
			if frame.GetSessionId() != "" || frame.GetAuthorizationId() != "" {
				return authorizationControlFrame{}, status.Error(codes.InvalidArgument, "authorization control initial frame may not be repeated")
			}
			switch k := frame.GetControl().(type) {
			case *mecatlv1.RecheckMcpAuthorizationRequest_ResumeApproval:
				return authorizationControlFrame{approval: k.ResumeApproval}, nil
			case *mecatlv1.RecheckMcpAuthorizationRequest_Cancel:
				return authorizationControlFrame{cancel: k.Cancel}, nil
			default:
				return authorizationControlFrame{}, status.Error(codes.InvalidArgument, "invalid authorization control frame")
			}
		})
}

func (h *HarnessServer) CancelMcpAuthorization(stream grpc.BidiStreamingServer[mecatlv1.CancelMcpAuthorizationRequest, mecatlv1.CancelMcpAuthorizationResponse]) error {
	if err := validateGRPCSessionAffinity(stream.Context(), ""); err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return status.Error(codes.InvalidArgument, "authorization control requires an initial frame")
	}
	if first.GetControl() != nil || first.GetSessionId() == "" || !session.ValidAuthorizationID(first.GetAuthorizationId()) {
		return status.Error(codes.InvalidArgument, "first authorization control frame must contain only valid session_id and authorization_id")
	}
	id := session.SessionID(first.GetSessionId())
	if err := validateGRPCSessionAffinity(stream.Context(), string(id)); err != nil {
		return err
	}
	runCtx := context.WithoutCancel(stream.Context())
	// The relay appends the control's status after the control returns: hold the
	// lease until then, so a release the control asks for waits for the append.
	hold := h.svc.holdLease(id)
	defer hold.end()
	result, err := h.svc.CancelMCPAuthorization(runCtx, id, MCPAuthorizationControl{SessionID: id, AuthorizationID: first.GetAuthorizationId()})
	if err != nil {
		return toStatus(err)
	}
	return h.relayMCPAuthorizationControl(stream.Context(), id, result, hold,
		func(ev *mecatlv1.Event) error {
			return stream.Send(&mecatlv1.CancelMcpAuthorizationResponse{Event: ev})
		},
		func() (authorizationControlFrame, error) {
			frame, err := stream.Recv()
			if err != nil {
				return authorizationControlFrame{}, err
			}
			if frame.GetSessionId() != "" || frame.GetAuthorizationId() != "" {
				return authorizationControlFrame{}, status.Error(codes.InvalidArgument, "authorization control initial frame may not be repeated")
			}
			switch k := frame.GetControl().(type) {
			case *mecatlv1.CancelMcpAuthorizationRequest_ResumeApproval:
				return authorizationControlFrame{approval: k.ResumeApproval}, nil
			case *mecatlv1.CancelMcpAuthorizationRequest_Cancel:
				return authorizationControlFrame{cancel: k.Cancel}, nil
			default:
				return authorizationControlFrame{}, status.Error(codes.InvalidArgument, "invalid authorization control frame")
			}
		})
}

type authorizationControlFrame struct {
	approval *mecatlv1.ResumeApproval
	cancel   *mecatlv1.Cancel
}

// hold is the lease hold the caller took before the control; the relay ends it
// once the control's status is appended, and the caller ends it again (a no-op)
// on every other path.
//
//nolint:gocyclo // relays a live continuation while racing control frames and cancellation; inherent.
func (h *HarnessServer) relayMCPAuthorizationControl(ctx context.Context, id session.SessionID, result MCPAuthorizationResult, hold *leaseHold, send func(*mecatlv1.Event) error, recv func() (authorizationControlFrame, error)) error {
	logCtx := context.WithoutCancel(ctx)
	recorder := NewRunEventRecorder(logCtx, h.svc, id)
	defer recorder.Close()
	// The authorization status is the authoritative result of this control, not
	// an event from a continuation. Record it before its first client delivery so
	// status-only controls and failed-client continuations have the same durable
	// result, exactly once.
	if result.Run == nil {
		// No continuation follows, so this event is the control's whole durable
		// result, and the log may hold it already: record it only if it is missing.
		h.svc.recordAuthorizationStatusOnce(logCtx, id, result.Event)
		// With it appended, a release the control asked for can run before the
		// client reads it.
		hold.end()
		return send(toProto(result.Event))
	}
	recorder.Observe(result.Event)
	// Flush the recorder before the run settles: settling can release the session
	// lease (Config.LeaseReleaseWhenIdle), after which an append is refused.
	defer func() {
		recorder.Close()
		h.svc.FinishRun(id, result.Run)
	}()

	// The authoritative authorization status precedes its continuation. A control
	// stream is a one-shot RPC, not the continuation's owner: the run is started on
	// a context deliberately detached from this stream, so a transport failure here
	// is NOT a cancellation. It is specifically the window in which the continuation
	// parks a FOLLOW-UP authorization, and cancelling then destroys that park and
	// leaves the session unrecoverably `cancelled` (H-K5/H-K23). Keep the failure
	// caller-visible, keep draining into the log, and let the run finish.
	//
	// The one exception is a run this dead stream has stranded: while parked on a
	// non-plan permission ask, the run emits nothing and only an approval frame —
	// which no longer has a channel to arrive on — can move it. Plan asks retain
	// their separate durable approval workflow. Cancel only the ordinary ask.
	sendErr := send(toProto(result.Event))
	controlEOF := false
	parkedOnOrdinaryAsk := false
	strand := func() {
		if (sendErr != nil || controlEOF) && parkedOnOrdinaryAsk {
			h.svc.cancelRegisteredRun(id, result.Run)
		}
	}

	var controlDone chan error
	controlNotices := make(chan *mecatlv1.Event, 1)
	if sendErr == nil {
		controlDone = make(chan error, 1)
		go func() {
			for {
				frame, err := recv()
				if err != nil {
					controlDone <- err
					return
				}
				if frame.approval != nil {
					ra := frame.approval
					if err := h.staleStreamControl(ctx, id, "resume_approval", ra.GetExpectedRunId(), result.Run); err != nil {
						controlNotices <- controlRefusedEvent(err, ra.GetAskId(), result.Run.RunID())
						continue
					}
					resolution := approvalResolutionFromProto(ra)
					if err := h.svc.resolveLiveRun(id, result.Run, resolution, ra.GetExpectedRunId()); err != nil {
						controlNotices <- controlRefusedEvent(err, resolution.AskID, result.Run.RunID())
						h.svc.Diagnostics().Log(ctx, port.LevelWarn, "authorization approval frame refused", "session", string(id), "err", err.Error())
					}
				} else if frame.cancel != nil {
					if h.staleStreamControl(ctx, id, "cancel", frame.cancel.GetExpectedRunId(), result.Run) == nil {
						h.svc.cancelRegisteredRun(id, result.Run)
					}
				}
			}
		}()
	}

	events := result.Run.Events()
	for events != nil {
		select {
		case err := <-controlDone:
			controlDone = nil
			if errors.Is(err, io.EOF) {
				controlEOF = true
				strand()
			}
			if err != nil && !errors.Is(err, io.EOF) {
				if sendErr == nil {
					sendErr = err
				}
				strand()
			}
		case notice := <-controlNotices:
			if sendErr == nil {
				if err := send(notice); err != nil {
					sendErr = err
					strand()
				}
			}
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			// PrepareAfterAuthorization repeats this status at the head of the
			// continuation. The control result above is its durable record, so
			// forward the repeat without appending it again while draining.
			if sameMCPAuthorizationControlEvent(result.Event, ev) {
				parkedOnOrdinaryAsk = false
				if sendErr == nil {
					if err := send(toProto(ev)); err != nil {
						sendErr = err
						strand()
					}
				}
				continue
			}
			// A parked run emits nothing, so an ordinary ask being the most recent
			// event is what "stranded without its control stream" looks like here.
			// A plan-originated ask has a separate durable approval workflow.
			parkedOnOrdinaryAsk = ev.Type == session.EvPermissionAsk &&
				ev.Ask != nil && ev.Ask.Origin.Ordinary()
			strand()
			if sendErr != nil {
				recorder.Observe(ev)
				strand()
				continue
			}
			if !h.svc.relayEvent(ctx, id, ev, false, recorder) {
				continue
			}
			if err := send(toProto(ev)); err != nil {
				sendErr = err
				strand()
			}
		}
	}
	// select picks uniformly among ready cases, so a control failure already
	// reported when the continuation closed could lose to that close and the RPC
	// would end OK. Such a failure wins. A frame not yet received is not awaited:
	// the client may keep its send side open until the server ends the RPC.
	if controlDone != nil && sendErr == nil {
		select {
		case err := <-controlDone:
			if err != nil && !errors.Is(err, io.EOF) {
				sendErr = err
			}
		default:
		}
	}
	return sendErr
}

func sameMCPAuthorizationControlEvent(first, next session.Event) bool {
	if first.Type != session.EvAuthorizationRequired && first.Type != session.EvAuthorizationResolved {
		return false
	}
	if next.Type != first.Type || first.Authorization == nil || next.Authorization == nil {
		return false
	}
	return first.Authorization.AuthorizationID == next.Authorization.AuthorizationID &&
		first.Authorization.DisplayName == next.Authorization.DisplayName &&
		first.Authorization.Call == next.Authorization.Call &&
		first.Authorization.ExpiresAt.Equal(next.Authorization.ExpiresAt) &&
		first.Authorization.Status == next.Authorization.Status
}

// StreamSessionLive is the LIVE per-session event stream
// (fire-result delivery): a thin transport over the in-process
// per-session subscription registry (Service.Subscribe / PublishSessionEvent). It
// is the UNIFIED bridge serving BOTH the embedded mecatui (which dials its
// in-process server over a real gRPC UNIX socket) AND a remote mecated — ONE
// proto, ONE TUI consumption path.
//
// Relay discipline: the live wire applies the SAME log-only skip as the live
// Converse relay, with ONE narrow exception — a fire-result DELIVERY note (an
// EvUserPrompt whose text starts with the renderFireDelivery provenance header
// "[scheduled task ") is RELAYED so a connected client renders the delivery card
// as it happens (AC6.2). The other two log-only kinds (EvApproval,
// EvCompactionArchive) stay SKIPPED, and a non-delivery EvUserPrompt stays
// skipped too (the client already holds its own prompt). The delivery note is
// metadata-only/redacted by construction (gauntlet #7).
//
// Drain-to-discard: a Send error (dead/disconnected client) cancels the
// subscription and the handler returns — the in-process registry's
// PublishSessionEvent is already non-blocking (a full subscriber channel drops
// the event, AC6.3), so a dead client never wedges the delivery run. The
// durable log records the tail regardless (it is appended by the relay/loop,
// independent of this stream).
func (h *HarnessServer) StreamSessionLive(req *mecatlv1.StreamSessionLiveRequest, stream grpc.ServerStreamingServer[mecatlv1.Event]) error {
	if err := validateGRPCSessionAffinity(stream.Context(), req.GetSessionId()); err != nil {
		return err
	}
	if req.GetSessionId() == "" {
		return status.Error(codes.InvalidArgument, ErrInvalidArgument.Error())
	}
	id := session.SessionID(req.GetSessionId())
	ch, unsub, err := h.svc.Subscribe(stream.Context(), id)
	if err != nil {
		return toStatus(err)
	}
	defer unsub()
	ctx := stream.Context()
	for {
		select {
		case <-ctx.Done():
			// The client cancelled or disconnected — exit cleanly. The deferred
			// unsub closes the subscription channel; PublishSessionEvent drops
			// further events for this (now-gone) subscriber.
			return nil
		case ev, ok := <-ch:
			if !ok {
				// The subscription channel was closed (unsub by the registry, e.g.
				// at Service.Close). Exit cleanly.
				return nil
			}
			// Apply the live-wire relay discipline: relay the delivery EvUserPrompt
			// (the ONE narrow exception) and every non-log-only event; skip the two
			// other log-only kinds and a non-delivery EvUserPrompt.
			if !relayLiveEvent(ev) {
				continue
			}
			if err := stream.Send(toProto(ev)); err != nil {
				// The client is gone — exit cleanly. The delivery run is NOT wedged
				// (PublishSessionEvent is non-blocking; a dead subscriber's channel
				// is closed by unsub, so further publishes drop).
				return nil
			}
		}
	}
}

// WatchSessionEvents is the DURABLE replay-then-follow stream (issue #821):
// a thin transport over Service.WatchSessionEvents.
//
// The SSE route GET /v1/sessions/{id}/watch consumes the SAME service method, so
// the two transports deliver identical envelope sequences by construction rather
// than by parallel maintenance (AC7.3). Everything below is framing.
//
// Relay discipline mirrors StreamSessionEvents, NOT the live wire: this is the
// READ-BACK of the durable log, so ALL events are relayed including the three
// log-only kinds (EvApproval/EvCompactionArchive/EvUserPrompt) — a client
// replaying a session wants the verdicts and prompts, as they ARE the transcript.
// Do NOT copy relayLiveEvent's filter here.
//
// A Send error means the client is gone: break out of the iterator, which
// releases the watch and its backend read per port.CursorEventLog's contract.
// There is no drain-to-discard to do — unlike a live relay, this stream pulls
// from durable storage and has no run whose emits could wedge behind it.
func (h *HarnessServer) WatchSessionEvents(req *mecatlv1.WatchSessionEventsRequest, stream grpc.ServerStreamingServer[mecatlv1.WatchSessionEventsResponse]) error {
	if err := validateGRPCSessionAffinity(stream.Context(), req.GetSessionId()); err != nil {
		return err
	}
	if req.GetSessionId() == "" {
		return status.Error(codes.InvalidArgument, ErrInvalidArgument.Error())
	}
	envelopes, err := h.svc.WatchSessionEvents(stream.Context(),
		session.SessionID(req.GetSessionId()), port.Cursor(req.GetCursor()), req.GetRunId())
	if err != nil {
		return toStatus(err)
	}
	for env, iterErr := range envelopes {
		if iterErr != nil {
			// toStatus classifies through the shared registry, so a lagging
			// termination, a delivery gap, and a cursor fault each reach the client
			// as the same code the HTTP surface would report.
			return toStatus(iterErr)
		}
		if err := stream.Send(toProtoWatchEnvelope(env)); err != nil {
			return err
		}
	}
	return nil
}

// toProtoWatchEnvelope projects one delivery envelope onto the wire.
//
// A nil Event stays nil — the phase-only frames (the replay/live boundary and
// every gap) carry no event by design, and synthesising an empty one would make
// a client's "did anything happen?" check answer yes.
func toProtoWatchEnvelope(env WatchEnvelope) *mecatlv1.WatchSessionEventsResponse {
	out := &mecatlv1.WatchSessionEventsResponse{
		// Phase is a harness constant from a closed set, so it needs no repair.
		//
		// Cursor DOES get the producer-influenced-string repair, because it is not
		// as harness-authored as it looks: the four in-tree backends mint ASCII
		// (base64url, or a Redis XADD id), but the cursor is BACKEND-OWNED and a
		// third-party port.CursorEventLog may mint anything. Without the repair,
		// one invalid byte in a cursor kills the whole stream at proto marshal —
		// the issue-#402 failure mode the mapper's mechanical backstop exists to
		// prevent. Repairing it does corrupt that token, and that is the better
		// failure: a corrupt cursor is rejected LOUDLY as ErrCursorMalformed at the
		// next resume (never silently resolved to a wrong position), whereas a dead
		// stream takes the session's whole live view with it. It also keeps the two
		// transports byte-identical — SSE encodes this same struct through
		// encoding/json, which would substitute U+FFFD on its own and diverge.
		Cursor: valid(string(env.Cursor)),
		Phase:  env.Phase,
	}
	if env.Event != nil {
		out.Event = toProto(*env.Event)
	}
	return out
}

// relayLiveEvent reports whether a live-subscription event should be relayed on
// the client wire. It mirrors the live Converse relay's log-only skip with ONE
// narrow exception: a fire-result DELIVERY note (an EvUserPrompt whose text
// starts with the renderFireDelivery provenance header) is relayed so the
// connected client renders the delivery card as it happens. The other two
// log-only kinds (EvApproval, EvCompactionArchive) and a non-delivery
// EvUserPrompt stay skipped (they are persistence-only; the client holds its
// own verdict/compaction/prompt view).
func isPublicEvent(ev session.Event) bool {
	return ev.Type != session.EvNetworkAttempt && ev.Type != session.EvRequestManifest
}

func relayLiveEvent(ev session.Event) bool {
	if !isPublicEvent(ev) {
		return false
	}
	switch ev.Type {
	case session.EvApproval, session.EvCompactionArchive:
		return false
	case session.EvUserPrompt:
		// Relay the delivery note only — the renderFireDelivery provenance header
		// is the single detection pattern (mirrors the TUI client's
		// deliveryNotePrefix). A non-delivery EvUserPrompt stays skipped.
		//
		// renderFireDelivery wraps the note in governance.FenceUntrusted, so the
		// recorded text starts with the untrusted-fence opener
		// ("<<<UNTRUSTED\n") FOLLOWED by the "[scheduled task " provenance
		// header on the next line. The detection matches that FENCED form so a
		// delivery note (which is always fenced) is relayed while a non-delivery
		// user prompt (which is never fenced) stays skipped. A bare
		// HasPrefix("[scheduled task ") would NEVER match the real note (the
		// fence opener precedes the header) and would FALSE-match a user who
		// literally typed "[scheduled task …"; the fenced discriminator closes
		// both.
		return ev.UserPrompt != nil && isDeliveryNoteText(ev.UserPrompt.Text)
	default:
		return true
	}
}

// deliveryNoteHeaderPrefix is the literal provenance header renderFireDelivery
// emits INSIDE the fenced-untrusted block (the first line after the
// "<<<UNTRUSTED\n" opener). It is the single detection pattern the live-wire
// relay + the TUI client key off; it must match the SAME literal
// renderFireDelivery produces (internal/app/scheduler_delivery.go) and the TUI
// client's deliveryNotePrefix (cmd/mecatui/client/msgs.go). It is the shared
// contract between the server relay and the client projection.
const deliveryNoteHeaderPrefix = "[scheduled task "

// deliveryNoteFenceOpener is the leading fence marker renderFireDelivery wraps
// EVERY delivery note in (governance.FenceUntrusted writes "<<<UNTRUSTED\n" then the
// body). Detection keys off the fence opener FOLLOWED by the header prefix so a
// non-delivery user prompt (never fenced) cannot match.
const deliveryNoteFenceOpener = "<<<UNTRUSTED\n"

// isDeliveryNoteText reports whether text is a fenced fire-result delivery
// note: it starts with the untrusted-fence opener and its first content line
// begins with the delivery provenance header. This is the precise shape
// renderFireDelivery produces; a plain user prompt (un-fenced) never matches.
func isDeliveryNoteText(text string) bool {
	if !strings.HasPrefix(text, deliveryNoteFenceOpener) {
		return false
	}
	return strings.HasPrefix(text[len(deliveryNoteFenceOpener):], deliveryNoteHeaderPrefix)
}

// ListSessions returns the stored-session inventory — the picker metadata a
// client renders to let an operator open an EXISTING session by id (issue #245).
func (h *HarnessServer) ListSessions(ctx context.Context, req *mecatlv1.ListSessionsRequest) (*mecatlv1.ListSessionsResponse, error) {
	page, err := h.svc.ListSessionPage(ctx, ListSessionsPageRequest{
		PageSize: int(req.GetPageSize()), Cursor: req.GetCursor(),
	})
	if err != nil {
		return nil, toStatus(err)
	}
	return &mecatlv1.ListSessionsResponse{
		Sessions: toProtoSessionSummaries(page.Sessions), NextCursor: page.NextCursor,
		TotalCount: ClampInt32(page.TotalCount),
	}, nil
}

// GetStorageHealth returns authenticated aggregate storage status.
func (h *HarnessServer) GetStorageHealth(ctx context.Context, _ *mecatlv1.GetStorageHealthRequest) (*mecatlv1.GetStorageHealthResponse, error) {
	health, err := h.svc.StorageHealth(ctx)
	if err != nil {
		return nil, toStatus(err)
	}
	return toProtoStorageHealth(health), nil
}

func toProtoStorageHealth(h StorageHealth) *mecatlv1.GetStorageHealthResponse {
	ownerlessSessionIDs := make([]string, len(h.Ownerless.SessionIDs))
	for i, id := range h.Ownerless.SessionIDs {
		ownerlessSessionIDs[i] = valid(id)
	}
	ownerlessScheduleNames := make([]string, len(h.Ownerless.ScheduleNames))
	for i, name := range h.Ownerless.ScheduleNames {
		ownerlessScheduleNames[i] = valid(name)
	}
	resp := &mecatlv1.GetStorageHealthResponse{
		Available: h.Available, UnavailableReason: h.UnavailableReason,
		CurrentBytes: h.CurrentBytes, CurrentBytesAvailable: h.CurrentBytesAvailable,
		ReclaimableBytes: h.ReclaimableBytes, ReclaimableBytesAvailable: h.ReclaimableBytesAvailable,
		SessionCount: h.SessionCount, FileCount: h.FileCount, V1Count: h.V1Count, V2Count: h.V2Count,
		MainCount: h.MainCount, ChildCount: h.ChildCount, ScheduledCount: h.ScheduledCount,
		UnknownCount: h.UnknownCount, CorruptCount: h.CorruptCount,
		Policy: &mecatlv1.RetentionPolicy{
			MainMaxAgeSeconds: int64(h.Policy.MainMaxAge.Seconds()), MainMaxCount: ClampInt32(h.Policy.MainMaxCount),
			ChildMaxAgeSeconds: int64(h.Policy.ChildMaxAge.Seconds()), ChildMaxCount: ClampInt32(h.Policy.ChildMaxCount),
			ScheduledMaxAgeSeconds: int64(h.Policy.ScheduledMaxAge.Seconds()), ScheduledMaxCount: ClampInt32(h.Policy.ScheduledMaxCount),
			SweepCadenceSeconds: int64(h.Policy.SweepCadence.Seconds()),
		},
		LastSweepAvailable: h.LastSweepAvailable,
		NextSweepAvailable: h.NextSweepAvailable,
		ActiveJob:          h.ActiveJob, LastFailure: h.LastFailure,
		OwnerlessSessionsAvailable:          h.Ownerless.SessionsAvailable,
		OwnerlessSessionsUnavailableReason:  valid(h.Ownerless.SessionsUnavailableReason),
		OwnerlessSessionCount:               int64(h.Ownerless.SessionCount),
		OwnerlessSessionIds:                 ownerlessSessionIDs,
		OwnerlessSessionIdsTruncated:        h.Ownerless.SessionIDsTruncated,
		OwnerlessSchedulesAvailable:         h.Ownerless.SchedulesAvailable,
		OwnerlessSchedulesUnavailableReason: valid(h.Ownerless.SchedulesUnavailableReason),
		OwnerlessScheduleCount:              int64(h.Ownerless.ScheduleCount),
		OwnerlessScheduleNames:              ownerlessScheduleNames,
		OwnerlessScheduleNamesTruncated:     h.Ownerless.ScheduleNamesTruncated,
	}
	if h.LastSweepAvailable {
		resp.LastSweepUnix = h.LastSweep.Unix()
	}
	if h.NextSweepAvailable {
		resp.NextSweepUnix = h.NextSweep.Unix()
	}
	return resp
}

// PlanSessionCleanup returns a caller-bound read-only retention plan.
func (h *HarnessServer) PlanSessionCleanup(ctx context.Context, req *mecatlv1.PlanSessionCleanupRequest) (*mecatlv1.PlanSessionCleanupResponse, error) {
	scope := CleanupScope{}
	for _, kind := range req.GetKinds() {
		scope.Kinds = append(scope.Kinds, session.SessionKind(kind))
	}
	plan, err := h.svc.PlanSessionCleanup(ctx, scope)
	if err != nil {
		return nil, toStatus(err)
	}
	return toProtoCleanupPlan(plan), nil
}

func (h *HarnessServer) ApplySessionCleanup(ctx context.Context, req *mecatlv1.ApplySessionCleanupRequest) (*mecatlv1.CleanupJob, error) {
	job, err := h.svc.ApplySessionCleanup(ctx, req.GetConfirmationToken())
	if err != nil {
		return nil, toStatus(err)
	}
	return toProtoCleanupJob(job), nil
}

func (h *HarnessServer) CancelSessionCleanup(ctx context.Context, req *mecatlv1.CancelSessionCleanupRequest) (*mecatlv1.CleanupJob, error) {
	job, err := h.svc.CancelSessionCleanup(ctx, req.GetJobId())
	if err != nil {
		return nil, toStatus(err)
	}
	return toProtoCleanupJob(job), nil
}

func (h *HarnessServer) GetSessionCleanupJob(ctx context.Context, req *mecatlv1.GetSessionCleanupJobRequest) (*mecatlv1.CleanupJob, error) {
	job, err := h.svc.SessionCleanupJob(ctx, req.GetJobId())
	if err != nil {
		return nil, toStatus(err)
	}
	return toProtoCleanupJob(job), nil
}

func toProtoCleanupPlan(plan CleanupPlan) *mecatlv1.PlanSessionCleanupResponse {
	resp := &mecatlv1.PlanSessionCleanupResponse{
		ConfirmationToken: plan.Token, Available: plan.Available, UnavailableReason: plan.UnavailableReason,
		Generation: plan.Generation, PolicyVersion: plan.PolicyVersion, EstimatedBytes: plan.EstimatedBytes,
		PlannedJobId:   plan.JobID,
		EligibleCounts: &mecatlv1.CleanupCounts{Total: ClampInt32(plan.EligibleCounts.Total), ByKind: mapStringInt32(plan.EligibleCounts.ByKind), ByState: mapStringInt32(plan.EligibleCounts.ByState), ByReason: mapStringInt32(plan.EligibleCounts.ByReason)},
		Protected:      &mecatlv1.CleanupCounts{Total: ClampInt32(plan.Protected.Total), ByKind: mapStringInt32(plan.Protected.ByKind), ByState: mapStringInt32(plan.Protected.ByState), ByReason: mapStringInt32(plan.Protected.ByReason)},
	}
	for _, item := range plan.Eligible {
		resp.Eligible = append(resp.Eligible, &mecatlv1.CleanupCandidate{SessionId: string(item.ID), Kind: string(item.Kind), State: string(item.State), Reason: item.Reason, ModifiedAtUnix: item.ModifiedAt.Unix(), EstimatedBytes: item.EstimatedBytes})
	}
	return resp
}

func mapStringInt32(values map[string]int) map[string]int32 {
	out := make(map[string]int32, len(values))
	for key, value := range values {
		out[key] = ClampInt32(value)
	}
	return out
}

func toProtoCleanupJob(job CleanupJob) *mecatlv1.CleanupJob {
	out := &mecatlv1.CleanupJob{JobId: job.ID, State: job.State, Processed: ClampInt32(job.Processed), Deleted: ClampInt32(job.Deleted), Skipped: ClampInt32(job.Skipped), Stale: ClampInt32(job.Stale), Failed: ClampInt32(job.Failed)}
	for _, item := range job.Errors {
		out.Errors = append(out.Errors, &mecatlv1.CleanupItemError{ItemHandle: item.ItemHandle, ReasonCode: item.ReasonCode, Message: item.Message})
	}
	return out
}

// toStatus maps service sentinel errors to gRPC status codes.
func toStatus(err error) error {
	return statusForEntry(classifyError(err), err)
}

// statusForEntry builds the gRPC status for a classified error, attaching the
// stable mecatl code as a google.rpc.ErrorInfo detail.
//
// ErrorInfo is the standard carrier for exactly this (a machine-readable
// `Reason` plus a `Domain` that scopes it), so a client reads the same
// identifier the HTTP surface puts in the problem body's `code`. gRPC status
// codes are far coarser than the domain — a dozen distinct conditions collapse
// onto FailedPrecondition — so without the detail a gRPC caller simply cannot
// tell them apart, and the SDK's "same normalized errors on both transports"
// promise would be false on the gRPC side.
//
// The message stays err.Error(), unchanged from before this registry landed, and
// is repaired to valid UTF-8: it can carry a downstream's error text, and
// invalid UTF-8 in a status message is the marshal-time fault AGENTS.md
// documents. If attaching the detail fails (it can only fail on a marshal
// error), the bare status is returned — a missing detail degrades a client to
// the old coarse behaviour, whereas dropping the status entirely would lose the
// error.
func statusForEntry(entry errorCodeEntry, err error) error {
	st := status.New(entry.GRPC, session.ToValidUTF8(err.Error()))
	withDetail, derr := st.WithDetails(&errdetails.ErrorInfo{
		// Reason carries entry.Code VERBATIM, in lower_snake_case. AIP-193
		// conventionally spells Reason in UPPER_SNAKE_CASE; that convention is
		// deliberately NOT followed, and this is not an oversight to correct.
		// AC2.2 requires the IDENTICAL string on both transports, and the HTTP
		// problem body's `code`/`type` are lowercase to match RFC 9457 style.
		// Upper-casing here would give one error identity two spellings, and
		// every SDK a case conversion to know about. The contract accepts
		// the trade; TestSDKServerEnablers_Scenario2_ErrorCodeTransportParity
		// fails if the two ever diverge.
		Reason: entry.Code,
		Domain: errorDomain,
	})
	if derr != nil {
		return st.Err()
	}
	return withDetail.Err()
}

// errorDomain scopes the ErrorInfo Reason above, per the google.rpc.ErrorInfo
// contract that a Reason is unique only within its Domain.
const errorDomain = "mecatl.stacklok.com"
