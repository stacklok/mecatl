// Package provider implements the authenticated provider gRPC boundary.
//
//nolint:revive // Generated gRPC method names define this private handler surface.
package provider

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	executionv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/execution/v1"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

// ClientPolicy defines capabilities assigned to an authenticated provider client.
type ClientPolicy struct {
	MayAttestOwner, Administrator bool
	AdministratorFor              []string
	ExecutionTemplates            []string
}

// HandlerConfig configures authenticated client policy.
type HandlerConfig struct {
	Clients     map[string]ClientPolicy
	Ready       func() bool
	Security    *SecurityManager
	Diagnostics port.Diagnostics
	// PolicyRecheckInterval is how often each forwarded call is reauthorized;
	// zero means DefaultPolicyRecheckInterval.
	PolicyRecheckInterval time.Duration
}

// Profile is the externally visible immutable execution profile.
type Profile struct {
	Name, Digest                  string
	MaxFileBytes, MaxCommandBytes int64
	MaxCommandDuration            time.Duration
	Capabilities                  []string
}

// Allocation is an exact environment allocation and authorization binding.
type Allocation struct {
	Environment                  kubernetes.EnvironmentRef
	Epoch, GrantGeneration       uint64
	OwnerHash, BindingID, Client string
	Ready                        bool
	AdmittedCapabilities         []string
}

// Backend implements provider-side authorization state.
type Backend interface {
	Attach(context.Context, kubernetes.EnvironmentRef, string, string, string) (Allocation, error)
	ReleaseReference(context.Context, kubernetes.EnvironmentRef, string, string, string) error
}

type lifecycleBackend interface {
	AcquireRun(context.Context, kubernetes.EnvironmentRef, string, string, string, string, string, time.Duration) (kubernetes.RunClaim, error)
	RenewRun(context.Context, kubernetes.EnvironmentRef, string, string, kubernetes.RunClaimRequest) (kubernetes.RunClaim, error)
	ReleaseRun(context.Context, kubernetes.EnvironmentRef, string, string, kubernetes.RunClaimRequest) error
	CommitReference(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error
	AbortReference(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error
	ReserveSuccessor(
		context.Context,
		kubernetes.EnvironmentRef,
		string,
		string,
		string,
		string,
		string,
	) ([]string, error)
	PrepareReferenceDelete(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error
	ConfirmReferenceDelete(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error
	CancelReferenceDelete(context.Context, kubernetes.EnvironmentRef, string, string, string, string) error
	ListReferenceIntents(context.Context, string, string, int) ([]kubernetes.ReferenceIntent, error)
	FindReferenceIntent(context.Context, kubernetes.EnvironmentRef, string, string, string) (kubernetes.ReferenceIntent, error)
}

type ownerIntentBackend interface {
	ListReferenceIntentsForClient(context.Context, string, int) ([]kubernetes.ReferenceIntent, error)
}

type adminLifecycleBackend interface {
	ReplaceExecutor(context.Context, adminLifecycleRequest) error
	RetireExact(context.Context, adminLifecycleRequest) error
	RecoverEnvironment(context.Context, adminLifecycleRequest) error
	DeleteRetiredEnvironment(context.Context, adminLifecycleRequest) error
	RevokeEnvironment(context.Context, adminLifecycleRequest, uint64) (uint64, error)
}

// Handler is the authenticated private execution-provider gRPC service.
type Handler struct {
	executionv1.UnimplementedExecutionProviderServiceServer
	cfg                   HandlerConfig
	backend               Backend
	lifecycleBackend      lifecycleBackend
	adminLifecycleBackend adminLifecycleBackend
	flights               *inflightCalls
	recheckTicks          func() (<-chan time.Time, func())
	swept                 func()
}

// NewHandler constructs the authenticated private gRPC service.
func NewHandler(cfg HandlerConfig, b Backend) *Handler {
	lifecycle, _ := b.(lifecycleBackend)
	adminLifecycle, _ := b.(adminLifecycleBackend)
	if cfg.PolicyRecheckInterval <= 0 {
		cfg.PolicyRecheckInterval = DefaultPolicyRecheckInterval
	}
	return &Handler{
		cfg:                   cfg,
		backend:               b,
		lifecycleBackend:      lifecycle,
		adminLifecycleBackend: adminLifecycle,
		flights:               newInflightCalls(),
		recheckTicks:          intervalTicks(cfg.PolicyRecheckInterval),
	}
}

type authenticatedClient struct {
	id     string
	policy ClientPolicy
}

func (h *Handler) client(ctx context.Context) (authenticatedClient, error) {
	if h.backend == nil || (h.cfg.Ready != nil && !h.cfg.Ready()) {
		return authenticatedClient{}, wireError(kubernetes.CodeNotReady, true)
	}
	chain, handshakeVerified, err := clientCertificates(ctx)
	if err != nil || h.cfg.Security == nil && !handshakeVerified {
		return authenticatedClient{}, wireError(kubernetes.CodeUnauthenticated, false)
	}
	leaf := chain[0]
	if h.cfg.Security != nil {
		if !h.cfg.Security.Ready() {
			return authenticatedClient{}, wireError(kubernetes.CodeNotReady, true)
		}
		id, policy, err := h.cfg.Security.authorize(ctx, chain)
		if err != nil {
			return authenticatedClient{}, securityAuthorizationError(err)
		}
		return authenticatedClient{id: id, policy: policy}, nil
	}
	id, err := kubernetes.ClientIdentity(leaf)
	if err != nil {
		return authenticatedClient{}, wireError(kubernetes.CodeUnauthenticated, false)
	}
	policy, ok := h.cfg.Clients[id]
	if !ok {
		return authenticatedClient{}, wireError(kubernetes.CodeUnauthenticated, false)
	}
	return authenticatedClient{id: id, policy: policy}, nil
}

func (h *Handler) lifecycle() (lifecycleBackend, error) {
	if h.lifecycleBackend == nil {
		return nil, wireError(kubernetes.CodeNotReady, false)
	}
	return h.lifecycleBackend, nil
}

// AttachEnvironment exactly reattaches to a durable reference.
func (h *Handler) AttachEnvironment(ctx context.Context, q *executionv1.AttachEnvironmentRequest) (*executionv1.AttachEnvironmentResponse, error) {
	c, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	rc, ok := attachContext(q.GetContext())
	if q == nil || q.Purpose != kubernetes.PurposeSession || !c.policy.MayAttestOwner || !ok {
		return nil, wireError(kubernetes.CodePermissionDenied, false)
	}
	oh := ownerHash(rc.Owner)
	a, err := h.backend.Attach(ctx, rc.Environment, c.id, oh, rc.BindingID)
	if err != nil {
		return nil, backendError(ctx, err)
	}
	return attachResponse(a), nil
}

// AcquireRun takes environment-wide execution ownership.
func (h *Handler) AcquireRun(ctx context.Context, q *executionv1.AcquireRunRequest) (*executionv1.RunClaimResponse, error) {
	c, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	owner, ok := ownerFromProto(q.GetOwner())
	ref := refFromProto(q.GetEnvironment())
	if q == nil || !c.policy.MayAttestOwner || !ok || !validRef(ref) || !validBinding(q.BindingId) || !validIdentity(q.RunId) || !validOperationID(q.OperationId) || q.TtlMillis < kubernetes.MinRunTTL.Milliseconds() || q.TtlMillis > kubernetes.MaxRunTTL.Milliseconds() {
		return nil, wireError(kubernetes.CodeInvalidArgument, false)
	}
	lifecycle, lifecycleErr := h.lifecycle()
	if lifecycleErr != nil {
		return nil, lifecycleErr
	}
	claim, err := lifecycle.AcquireRun(ctx, ref, c.id, ownerHash(owner), q.BindingId, q.RunId, q.OperationId, time.Duration(q.TtlMillis)*time.Millisecond)
	if err != nil {
		return nil, backendError(ctx, err)
	}
	return runClaimResponse(claim), nil
}

func (h *Handler) RenewRun(ctx context.Context, q *executionv1.RenewRunRequest) (*executionv1.RunClaimResponse, error) {
	c, owner, req, err := h.runClaimRequest(ctx, q.GetEnvironment(), q.GetOwner(), q.GetBindingId(), q.GetRunId(), q.GetClaimId(), q.GetEpoch(), q.GetGrantGeneration(), q.GetOperationId(), q.GetTtlMillis())
	if err != nil {
		return nil, err
	}
	lifecycle, lifecycleErr := h.lifecycle()
	if lifecycleErr != nil {
		return nil, lifecycleErr
	}
	claim, backendErr := lifecycle.RenewRun(ctx, req.Environment, c.id, owner, req)
	if backendErr != nil {
		return nil, backendError(ctx, backendErr)
	}
	return runClaimResponse(claim), nil
}

func (h *Handler) ReleaseRun(ctx context.Context, q *executionv1.ReleaseRunRequest) (*emptypb.Empty, error) {
	c, owner, req, err := h.runClaimRequest(ctx, q.GetEnvironment(), q.GetOwner(), q.GetBindingId(), q.GetRunId(), q.GetClaimId(), q.GetEpoch(), q.GetGrantGeneration(), q.GetOperationId(), kubernetes.DefaultRunTTL.Milliseconds())
	if err != nil {
		return nil, err
	}
	lifecycle, lifecycleErr := h.lifecycle()
	if lifecycleErr != nil {
		return nil, lifecycleErr
	}
	if backendErr := lifecycle.ReleaseRun(ctx, req.Environment, c.id, owner, req); backendErr != nil {
		return nil, backendError(ctx, backendErr)
	}
	return &emptypb.Empty{}, nil
}

func (h *Handler) runClaimRequest(ctx context.Context, pRef *executionv1.EnvironmentRef, pOwner *executionv1.Owner, binding, runID, claimID string, epoch, generation uint64, operationID string, ttlMillis int64) (authenticatedClient, string, kubernetes.RunClaimRequest, error) {
	c, err := h.client(ctx)
	if err != nil {
		return c, "", kubernetes.RunClaimRequest{}, err
	}
	owner, ok := ownerFromProto(pOwner)
	ref := refFromProto(pRef)
	if !c.policy.MayAttestOwner || !ok || !validRef(ref) || !validBinding(binding) || !validIdentity(runID) || !validIdentity(claimID) || epoch == 0 || epoch > math.MaxInt64 || generation == 0 || generation > math.MaxInt64 || !validOperationID(operationID) || ttlMillis < kubernetes.MinRunTTL.Milliseconds() || ttlMillis > kubernetes.MaxRunTTL.Milliseconds() {
		return c, "", kubernetes.RunClaimRequest{}, wireError(kubernetes.CodeInvalidArgument, false)
	}
	return c, ownerHash(owner), kubernetes.RunClaimRequest{Environment: ref, Owner: owner, BindingID: binding, RunID: runID, ClaimID: claimID, Epoch: epoch, GrantGeneration: generation, OperationID: operationID, TTL: time.Duration(ttlMillis) * time.Millisecond}, nil
}

func runClaimResponse(claim kubernetes.RunClaim) *executionv1.RunClaimResponse {
	return &executionv1.RunClaimResponse{Environment: refToProto(claim.Environment), BindingId: valid(claim.BindingID), RunId: valid(claim.RunID), ClaimId: valid(claim.ClaimID), Epoch: claim.Epoch, GrantGeneration: claim.GrantGeneration, ExpiresAt: timestamppb.New(claim.ExpiresAt)}
}

func (h *Handler) referenceRequest(ctx context.Context, q *executionv1.ReferenceMutationRequest) (authenticatedClient, string, kubernetes.EnvironmentRef, string, string, error) {
	c, err := h.client(ctx)
	if err != nil {
		return c, "", kubernetes.EnvironmentRef{}, "", "", err
	}
	owner, ok := ownerFromProto(q.GetOwner())
	ref := refFromProto(q.GetEnvironment())
	if q == nil || !c.policy.MayAttestOwner || !ok || !validRef(ref) || !validBinding(q.BindingId) || !validOperationID(q.OperationId) {
		return c, "", ref, "", "", wireError(kubernetes.CodeInvalidArgument, false)
	}
	return c, ownerHash(owner), ref, q.BindingId, q.OperationId, nil
}
func (h *Handler) referenceMutation(ctx context.Context, q *executionv1.ReferenceMutationRequest, operation kubernetes.Operation) (*emptypb.Empty, error) {
	c, owner, ref, binding, operationID, err := h.referenceRequest(ctx, q)
	if err != nil {
		return nil, err
	}
	lifecycle, lifecycleErr := h.lifecycle()
	if lifecycleErr != nil {
		return nil, lifecycleErr
	}
	switch operation {
	case kubernetes.OpReferenceCommit:
		err = lifecycle.CommitReference(ctx, ref, c.id, owner, binding, operationID)
	case kubernetes.OpReferenceAbort:
		err = lifecycle.AbortReference(ctx, ref, c.id, owner, binding, operationID)
	case kubernetes.OpReferenceDeletePrepare:
		err = lifecycle.PrepareReferenceDelete(ctx, ref, c.id, owner, binding, operationID)
	case kubernetes.OpReferenceDeleteConfirm:
		err = lifecycle.ConfirmReferenceDelete(ctx, ref, c.id, owner, binding, operationID)
	case kubernetes.OpReferenceDeleteCancel:
		err = lifecycle.CancelReferenceDelete(ctx, ref, c.id, owner, binding, operationID)
	default:
		err = &kubernetes.Error{Code: kubernetes.CodeInvalidArgument, Message: "invalid reference operation"}
	}
	if err != nil {
		return nil, backendError(ctx, err)
	}
	return &emptypb.Empty{}, nil
}
func (h *Handler) CommitReference(ctx context.Context, q *executionv1.ReferenceMutationRequest) (*emptypb.Empty, error) {
	return h.referenceMutation(ctx, q, kubernetes.OpReferenceCommit)
}
func (h *Handler) AbortReference(ctx context.Context, q *executionv1.ReferenceMutationRequest) (*emptypb.Empty, error) {
	return h.referenceMutation(ctx, q, kubernetes.OpReferenceAbort)
}
func (h *Handler) PrepareReferenceDelete(ctx context.Context, q *executionv1.ReferenceMutationRequest) (*emptypb.Empty, error) {
	return h.referenceMutation(ctx, q, kubernetes.OpReferenceDeletePrepare)
}
func (h *Handler) ConfirmReferenceDelete(ctx context.Context, q *executionv1.ReferenceMutationRequest) (*emptypb.Empty, error) {
	return h.referenceMutation(ctx, q, kubernetes.OpReferenceDeleteConfirm)
}
func (h *Handler) CancelReferenceDelete(ctx context.Context, q *executionv1.ReferenceMutationRequest) (*emptypb.Empty, error) {
	return h.referenceMutation(ctx, q, kubernetes.OpReferenceDeleteCancel)
}

func (h *Handler) ReserveSuccessor(ctx context.Context, q *executionv1.ReserveSuccessorRequest) (*executionv1.ReferenceReservationResponse, error) {
	c, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	owner, ok := ownerFromProto(q.GetOwner())
	ref := refFromProto(q.GetEnvironment())
	if q == nil || !c.policy.MayAttestOwner || !ok || !validRef(ref) || !validBinding(q.SourceBindingId) || !validBinding(q.DestinationBindingId) || q.SourceBindingId == q.DestinationBindingId || !validOperationID(q.OperationId) {
		return nil, wireError(kubernetes.CodeInvalidArgument, false)
	}
	lifecycle, lifecycleErr := h.lifecycle()
	if lifecycleErr != nil {
		return nil, lifecycleErr
	}
	admitted, err := lifecycle.ReserveSuccessor(
		ctx,
		ref,
		c.id,
		ownerHash(owner),
		q.SourceBindingId,
		q.DestinationBindingId,
		q.OperationId,
	)
	if err != nil {
		return nil, backendError(ctx, err)
	}
	return &executionv1.ReferenceReservationResponse{
		Environment:          refToProto(ref),
		AdmittedCapabilities: admitted,
	}, nil
}

func (h *Handler) ListReferenceIntents(ctx context.Context, q *executionv1.ListReferenceIntentsRequest) (*executionv1.ListReferenceIntentsResponse, error) {
	c, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	if q == nil || !c.policy.MayAttestOwner || q.Limit < 0 || q.Limit > maxReferences {
		return nil, wireError(kubernetes.CodeInvalidArgument, false)
	}
	lifecycle, lifecycleErr := h.lifecycle()
	if lifecycleErr != nil {
		return nil, lifecycleErr
	}
	var intents []kubernetes.ReferenceIntent
	exactRef := refFromProto(q.GetEnvironment())
	exactLookup := q.GetEnvironment() != nil || q.GetBindingId() != ""
	if exactLookup {
		owner, ok := ownerFromProto(q.GetOwner())
		if !ok || !validRef(exactRef) || !validBinding(q.GetBindingId()) {
			return nil, wireError(kubernetes.CodeInvalidArgument, false)
		}
		intent, findErr := lifecycle.FindReferenceIntent(ctx, exactRef, c.id, ownerHash(owner), q.GetBindingId())
		if findErr != nil {
			return nil, backendError(ctx, findErr)
		}
		intent.Owner = owner
		intents = []kubernetes.ReferenceIntent{intent}
	} else if q.Owner != nil {
		owner, ok := ownerFromProto(q.Owner)
		if !ok {
			return nil, wireError(kubernetes.CodeInvalidArgument, false)
		}
		intents, err = lifecycle.ListReferenceIntents(ctx, c.id, ownerHash(owner), int(q.Limit))
		for i := range intents {
			intents[i].Owner = owner
		}
	} else if owned, ok := h.backend.(ownerIntentBackend); ok {
		intents, err = owned.ListReferenceIntentsForClient(ctx, c.id, int(q.Limit))
	} else {
		return nil, wireError(kubernetes.CodeNotReady, true)
	}
	if err != nil {
		return nil, backendError(ctx, err)
	}
	out := &executionv1.ListReferenceIntentsResponse{}
	for _, intent := range intents {
		out.Intents = append(out.Intents, &executionv1.ReferenceIntent{Environment: refToProto(intent.Environment), BindingId: valid(intent.BindingID), State: valid(string(intent.State)), OperationId: valid(intent.OperationID), SourceBindingId: valid(intent.SourceBindingID), CreatedAt: timestamppb.New(intent.CreatedAt), Owner: &executionv1.Owner{Issuer: valid(intent.Owner.Issuer), Subject: valid(intent.Owner.Subject)}})
	}
	return out, nil
}

// ReleaseReference releases one authorized durable binding reference.
func (h *Handler) ReleaseReference(ctx context.Context, q *executionv1.ReleaseReferenceRequest) (*emptypb.Empty, error) {
	c, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	p := q.GetContext()
	owner, ok := ownerFromProto(p.GetOwner())
	ref := refFromProto(p.GetEnvironment())
	if q == nil || !c.policy.MayAttestOwner || !ok || !validRef(ref) || !validBinding(p.GetBindingId()) {
		return nil, wireError(kubernetes.CodeInvalidArgument, false)
	}
	if err := h.backend.ReleaseReference(ctx, ref, c.id, ownerHash(owner), p.GetBindingId()); err != nil {
		return nil, backendError(ctx, err)
	}
	return &emptypb.Empty{}, nil
}

// RetireEnvironment starts exact, proof-producing executor retirement while retaining the PVC.
func (h *Handler) RetireEnvironment(ctx context.Context, q *executionv1.RetireEnvironmentRequest) (*emptypb.Empty, error) {
	req, err := h.adminRequest(ctx, q.GetEnvironment(), q.GetOwner(), q.GetExpectedExecutionEpoch(), q.GetExpectedPodUid(), q.GetExpectedPvcUid(), q.GetOperationId())
	if err != nil {
		return nil, err
	}
	if err := h.adminLifecycleBackend.RetireExact(ctx, req); err != nil {
		return nil, backendError(ctx, err)
	}
	return &emptypb.Empty{}, nil
}

func (h *Handler) ReplaceExecutor(ctx context.Context, q *executionv1.ReplaceExecutorRequest) (*emptypb.Empty, error) {
	req, err := h.adminRequest(ctx, q.GetEnvironment(), q.GetOwner(), q.GetExpectedExecutionEpoch(), q.GetExpectedPodUid(), q.GetExpectedPvcUid(), q.GetOperationId())
	if err != nil {
		return nil, err
	}
	if err := h.adminLifecycleBackend.ReplaceExecutor(ctx, req); err != nil {
		return nil, backendError(ctx, err)
	}
	return &emptypb.Empty{}, nil
}

func (h *Handler) RecoverEnvironment(ctx context.Context, q *executionv1.RecoverEnvironmentRequest) (*emptypb.Empty, error) {
	req, err := h.adminRequest(ctx, q.GetEnvironment(), q.GetOwner(), q.GetExpectedExecutionEpoch(), q.GetExpectedPodUid(), q.GetExpectedPvcUid(), q.GetOperationId())
	if err != nil {
		return nil, err
	}
	if err := h.adminLifecycleBackend.RecoverEnvironment(ctx, req); err != nil {
		var controlled *kubernetes.Error
		if errors.As(err, &controlled) && controlled.Code == kubernetes.CodeFenceUnknown {
			return nil, wireError(kubernetes.CodeFenceUnknown, false)
		}
		return nil, backendError(ctx, err)
	}
	return &emptypb.Empty{}, nil
}

func (h *Handler) DeleteRetiredEnvironment(ctx context.Context, q *executionv1.DeleteRetiredEnvironmentRequest) (*emptypb.Empty, error) {
	c, err := h.client(ctx)
	owner, ownerOK := ownerFromProto(q.GetOwner())
	ref := refFromProto(q.GetEnvironment())
	if err != nil {
		return nil, err
	}
	if h.adminLifecycleBackend == nil || !c.policy.Administrator || !ownerOK || !validRef(ref) || !validIdentity(q.GetExpectedPvcUid()) || !validOperationID(q.GetOperationId()) {
		return nil, wireError(kubernetes.CodePermissionDenied, false)
	}
	req := adminLifecycleRequest{Environment: ref, OwnerHash: ownerHash(owner), Client: c.id, AdministratorFor: c.policy.AdministratorFor, ExpectedPVCUID: q.GetExpectedPvcUid(), OperationID: q.GetOperationId()}
	if err := h.adminLifecycleBackend.DeleteRetiredEnvironment(ctx, req); err != nil {
		if h.cfg.Diagnostics != nil {
			h.cfg.Diagnostics.Log(ctx, port.LevelWarn, "execution backend failure", "operation", "delete_retired", "reason", backendReasonClass(err))
		}
		return nil, backendError(ctx, err)
	}
	return &emptypb.Empty{}, nil
}

func (h *Handler) RevokeEnvironment(ctx context.Context, q *executionv1.RevokeEnvironmentRequest) (*executionv1.RevokeEnvironmentResponse, error) {
	c, err := h.client(ctx)
	owner, ownerOK := ownerFromProto(q.GetOwner())
	ref := refFromProto(q.GetEnvironment())
	if err != nil {
		return nil, err
	}
	if h.adminLifecycleBackend == nil || !c.policy.Administrator || !ownerOK || !validRef(ref) {
		return nil, wireError(kubernetes.CodePermissionDenied, false)
	}
	if q.GetExpectedGrantGeneration() == 0 || q.GetExpectedGrantGeneration() > math.MaxInt64 || !validOperationID(q.GetOperationId()) {
		return nil, wireError(kubernetes.CodeInvalidArgument, false)
	}
	req := adminLifecycleRequest{Environment: ref, OwnerHash: ownerHash(owner), Client: c.id, AdministratorFor: c.policy.AdministratorFor, OperationID: q.GetOperationId()}
	generation, err := h.adminLifecycleBackend.RevokeEnvironment(ctx, req, q.GetExpectedGrantGeneration())
	if err != nil {
		return nil, backendError(ctx, err)
	}
	h.withdrawBelow(ctx, ref.ID, generation)
	return &executionv1.RevokeEnvironmentResponse{GrantGeneration: generation}, nil
}

func (h *Handler) adminRequest(ctx context.Context, pRef *executionv1.EnvironmentRef, pOwner *executionv1.Owner, epoch uint64, podUID, pvcUID, operationID string) (adminLifecycleRequest, error) {
	c, err := h.client(ctx)
	if err != nil {
		return adminLifecycleRequest{}, err
	}
	owner, ownerOK := ownerFromProto(pOwner)
	ref := refFromProto(pRef)
	if h.adminLifecycleBackend == nil || !c.policy.Administrator || !ownerOK || !validRef(ref) || epoch == 0 || epoch > math.MaxInt64 || !validIdentity(podUID) || !validIdentity(pvcUID) || !validOperationID(operationID) {
		return adminLifecycleRequest{}, wireError(kubernetes.CodePermissionDenied, false)
	}
	return adminLifecycleRequest{Environment: ref, OwnerHash: ownerHash(owner), Client: c.id, AdministratorFor: c.policy.AdministratorFor, ExpectedEpoch: epoch, ExpectedPodUID: podUID, ExpectedPVCUID: pvcUID, OperationID: operationID}, nil
}

func requestContextFromProto(p *executionv1.RequestContext) (kubernetes.RequestContext, bool) {
	owner, ownerOK := ownerFromProto(p.GetOwner())
	ref := refFromProto(p.GetEnvironment())
	rc := kubernetes.RequestContext{Environment: ref, Owner: owner, BindingID: p.GetBindingId(), RunID: p.GetRunId(), ClaimID: p.GetClaimId(), Epoch: p.GetEpoch(), GrantGeneration: p.GetGrantGeneration()}
	ok := p != nil && ownerOK && ref.ID != "" && ref.Revision != "" && len(ref.ID) <= kubernetes.MaxIdentityBytes && len(ref.Revision) <= kubernetes.MaxIdentityBytes && rc.BindingID != "" && len(rc.BindingID) <= kubernetes.MaxBindingBytes && validIdentity(rc.RunID) && validIdentity(rc.ClaimID) && rc.Epoch != 0 && rc.GrantGeneration != 0
	return rc, ok
}
func attachContext(p *executionv1.RequestContext) (kubernetes.RequestContext, bool) {
	owner, ownerOK := ownerFromProto(p.GetOwner())
	ref := refFromProto(p.GetEnvironment())
	rc := kubernetes.RequestContext{Environment: ref, Owner: owner, BindingID: p.GetBindingId()}
	return rc, p != nil && ownerOK && ref.ID != "" && ref.Revision != "" && len(ref.ID) <= kubernetes.MaxIdentityBytes && len(ref.Revision) <= kubernetes.MaxIdentityBytes && rc.BindingID != "" && len(rc.BindingID) <= kubernetes.MaxBindingBytes
}
func ownerFromProto(p *executionv1.Owner) (kubernetes.Owner, bool) {
	o := kubernetes.Owner{Issuer: p.GetIssuer(), Subject: p.GetSubject()}
	return o, p != nil && o.Issuer != "" && o.Subject != "" && len(o.Issuer) <= kubernetes.MaxIdentityBytes && len(o.Subject) <= kubernetes.MaxIdentityBytes
}
func refFromProto(p *executionv1.EnvironmentRef) kubernetes.EnvironmentRef {
	return kubernetes.EnvironmentRef{ID: p.GetId(), Revision: p.GetRevision()}
}
func refToProto(r kubernetes.EnvironmentRef) *executionv1.EnvironmentRef {
	return &executionv1.EnvironmentRef{Id: valid(r.ID), Revision: valid(r.Revision)}
}

func ensureResponse(a Allocation) *executionv1.EnsureEnvironmentResponse {
	return &executionv1.EnsureEnvironmentResponse{
		Environment:          refToProto(a.Environment),
		Epoch:                a.Epoch,
		Ready:                a.Ready,
		GrantGeneration:      a.GrantGeneration,
		AdmittedCapabilities: a.AdmittedCapabilities,
	}
}
func attachResponse(a Allocation) *executionv1.AttachEnvironmentResponse {
	return &executionv1.AttachEnvironmentResponse{
		Environment:          refToProto(a.Environment),
		Epoch:                a.Epoch,
		Ready:                a.Ready,
		GrantGeneration:      a.GrantGeneration,
		AdmittedCapabilities: a.AdmittedCapabilities,
	}
}
func validIdentity(v string) bool    { return v != "" && len(v) <= kubernetes.MaxIdentityBytes }
func validBinding(v string) bool     { return v != "" && len(v) <= kubernetes.MaxBindingBytes }
func validOperationID(v string) bool { return validIdentity(v) }
func validRef(v kubernetes.EnvironmentRef) bool {
	return validIdentity(v.ID) && validIdentity(v.Revision)
}

func ownerHash(o kubernetes.Owner) string {
	s := sha256.Sum256([]byte(o.Issuer + "\x00" + o.Subject))
	return hex.EncodeToString(s[:])
}
func fingerprint(fields ...string) string {
	h := sha256.New()
	for _, f := range fields {
		_, _ = h.Write([]byte{0})
		_, _ = io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func securityAuthorizationError(err error) error {
	if errors.Is(err, errAuthorityUnavailable) {
		return wireError(kubernetes.CodeNotReady, true)
	}
	return wireError(kubernetes.CodeUnauthenticated, false)
}

func backendReasonClass(err error) string {
	var controlled *kubernetes.Error
	if errors.As(err, &controlled) && controlled.Code.Valid() {
		return string(controlled.Code)
	}
	switch {
	case apierrors.IsInvalid(err):
		return "invalid"
	case apierrors.IsConflict(err):
		return "conflict"
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case apierrors.IsTooManyRequests(err):
		return "rate_limited"
	case apierrors.IsForbidden(err):
		return "forbidden"
	case apierrors.IsUnauthorized(err):
		return "unauthorized"
	case apierrors.IsNotFound(err):
		return "not_found"
	case apierrors.IsAlreadyExists(err):
		return "already_exists"
	case apierrors.IsServiceUnavailable(err):
		return "unavailable"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	default:
		return "other"
	}
}

func backendError(ctx context.Context, err error) error {
	var refusal *admissionRefusal
	if errors.As(err, &refusal) {
		return wireErrorMessage(refusal.cause.Code, false, refusal.cause.Message)
	}
	var e *kubernetes.Error
	if errors.As(err, &e) && e.Code.Valid() {
		return wireError(e.Code, e.Retryable)
	}
	if ctx != nil {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			return status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
		case context.Canceled:
			return status.Error(codes.Canceled, context.Canceled.Error())
		}
	}
	return wireError(kubernetes.CodeInternal, false)
}
func wireError(code kubernetes.ErrorCode, retry bool) error {
	return wireErrorMessage(code, retry, "")
}
func wireErrorMessage(code kubernetes.ErrorCode, retry bool, message string) error {
	if !code.Valid() || (retry && !code.MayRetry()) {
		code, retry = kubernetes.CodeInternal, false
	}
	grpcCode := codes.Internal
	switch code {
	case kubernetes.CodeInvalidArgument:
		grpcCode = codes.InvalidArgument
	case kubernetes.CodeUnauthenticated:
		grpcCode = codes.Unauthenticated
	case kubernetes.CodePermissionDenied:
		grpcCode = codes.PermissionDenied
	case kubernetes.CodeNotFound:
		grpcCode = codes.NotFound
	case kubernetes.CodeAlreadyExists:
		grpcCode = codes.AlreadyExists
	case kubernetes.CodeConflict, kubernetes.CodeVersionMismatch, kubernetes.CodeDirectoryNotEmpty:
		grpcCode = codes.Aborted
	case kubernetes.CodeNotReady, kubernetes.CodeExecutorReplacing:
		grpcCode = codes.Unavailable
	case kubernetes.CodeFenceUnknown:
		grpcCode = codes.FailedPrecondition
	case kubernetes.CodeResourceExhausted:
		grpcCode = codes.ResourceExhausted
	}
	if message == "" {
		message = "execution provider request failed"
	}
	if code == kubernetes.CodeFenceUnknown {
		message = "execution provider request failed; verify termination independently or use external fencing"
	}
	st := status.New(grpcCode, message)
	with, err := st.WithDetails(&executionv1.ErrorDetail{Code: string(code), Retryable: retry})
	if err == nil {
		st = with
	}
	return st.Err()
}
func valid(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "�")
}

// TLSConfig returns the provider's TLS 1.3 mutual-authentication policy.
func TLSConfig(server tls.Certificate, clientCAs *x509.CertPool) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{server}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientCAs}
}
