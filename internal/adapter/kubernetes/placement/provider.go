// Package placement binds mecak8s sessions to environments of the Kubernetes
// execution provider.
//
//nolint:revive // Private protocol methods are intentionally explicit across adapter boundaries.
package placement

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	kubeclient "github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/creatediag"
)

func newOperationID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func bindOperationID(owner kubernetes.Owner, binding, profile string) string {
	sum := sha256.Sum256([]byte("bind/v1\x00" + owner.Issuer + "\x00" + owner.Subject + "\x00" + binding + "\x00" + profile))
	return "bind-v1-" + hex.EncodeToString(sum[:])
}

// runWaitDeadline covers executor termination grace, scheduling, volume
// reattachment, and a first image pull.
const (
	runWaitDeadline = 3 * time.Minute
	runPollMin      = 100 * time.Millisecond
	runPollMax      = 2 * time.Second
)

// Provider adapts the execution service to server placement binding.
type Provider struct {
	client   *kubeclient.Client
	profile  string
	revision string
	diag     port.Diagnostics
	runWait  time.Duration
}

// NewTemplateProvider pins the deployment default to an exact execution revision.
func NewTemplateProvider(client *kubeclient.Client, id, revision string) (*Provider, error) {
	if client == nil || id == "" || len(revision) != 67 || !strings.HasPrefix(revision, "v1-") || revision != strings.ToLower(revision) {
		return nil, errors.New("execution client: template ID and exact v1 revision are required")
	}
	if _, err := hex.DecodeString(revision[3:]); err != nil {
		return nil, errors.New("execution client: template ID and exact v1 revision are required")
	}
	return &Provider{
		client:   client,
		profile:  id,
		revision: revision,
		diag:     port.NopDiagnostics{},
		runWait:  runWaitDeadline,
	}, nil
}

// SetDiagnostics injects the sink for content-free run acquisition progress.
func (p *Provider) SetDiagnostics(diag port.Diagnostics) {
	if diag != nil {
		p.diag = diag
	}
}

type referenceDeleteHandle struct {
	client *kubeclient.Client
	req    kubernetes.ReferenceRequest
}

func (h *referenceDeleteHandle) Confirm(ctx context.Context) error {
	return h.client.ConfirmReferenceDelete(ctx, h.req)
}
func (h *referenceDeleteHandle) Cancel(ctx context.Context) error {
	return h.client.CancelReferenceDelete(ctx, h.req)
}
func (p *Provider) PrepareReferenceDelete(ctx context.Context, req server.PlacementSuccessorRequest) (server.ReferenceDeleteHandle, error) {
	if !p.Applies(req.Ref) || req.SourceBindingID == "" {
		return nil, server.ErrInvalidPlacementSelection
	}
	owner, err := ownerOf(req.Principal)
	if err != nil {
		return nil, err
	}
	op := ""
	exact := kubernetes.EnvironmentRef{ID: req.Ref.ID, Revision: req.Ref.Revision}
	intent, err := p.client.FindReferenceIntent(ctx, owner, exact, string(req.SourceBindingID))
	if err == nil {
		if intent.State != kubernetes.ReferencePendingDelete || intent.Environment != exact || intent.BindingID != string(req.SourceBindingID) {
			return nil, server.ErrPlacementChanged
		}
		op = intent.OperationID
	} else {
		var remote *kubernetes.Error
		if !errors.As(err, &remote) || remote.Code != kubernetes.CodeNotFound {
			return nil, mapPlacementError(err)
		}
	}
	if op == "" {
		op, err = newOperationID()
		if err != nil {
			return nil, server.ErrPlacementUnavailable
		}
	}
	mutation := kubernetes.ReferenceRequest{Environment: kubernetes.EnvironmentRef{ID: req.Ref.ID, Revision: req.Ref.Revision}, Owner: owner, BindingID: string(req.SourceBindingID), OperationID: op}
	if err := p.client.PrepareReferenceDelete(ctx, mutation); err != nil {
		return nil, mapPlacementError(err)
	}
	return &referenceDeleteHandle{client: p.client, req: mutation}, nil
}

func (p *Provider) ReserveSuccessor(ctx context.Context, req server.PlacementSuccessorRequest) (server.PlacementBinding, error) {
	if !p.Applies(req.Ref) || req.SourceBindingID == "" || req.DestinationBindingID == "" {
		return server.PlacementBinding{}, server.ErrInvalidPlacementSelection
	}
	owner, err := ownerOf(req.Principal)
	if err != nil {
		return server.PlacementBinding{}, err
	}
	op, err := newOperationID()
	if err != nil {
		return server.PlacementBinding{}, server.ErrPlacementUnavailable
	}
	ref := kubernetes.EnvironmentRef{ID: req.Ref.ID, Revision: req.Ref.Revision}
	reservation := kubernetes.ReferenceRequest{Environment: ref, Owner: owner, SourceBindingID: string(req.SourceBindingID), BindingID: string(req.DestinationBindingID), OperationID: op}
	abort := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = p.client.AbortReference(cleanupCtx, reservation)
	}
	inherited, err := p.client.ReserveSuccessor(ctx, reservation)
	if err != nil {
		abort()
		return server.PlacementBinding{}, mapPlacementError(err)
	}
	for _, name := range req.Capabilities {
		if !slices.Contains(inherited, name) {
			abort()
			return server.PlacementBinding{}, &server.ExecutionCapabilityRefusal{
				Reason: fmt.Sprintf("the source environment was not admitted for %q", name),
			}
		}
	}
	attached, err := p.client.Attach(ctx, kubernetes.AttachEnvironmentRequest{Context: kubernetes.RequestContext{Environment: ref, Owner: owner, BindingID: string(req.SourceBindingID)}, Purpose: kubernetes.PurposeSession})
	if err != nil {
		abort()
		return server.PlacementBinding{}, mapPlacementError(err)
	}
	if !sameCapabilitySet(inherited, attached.AdmittedCapabilities) {
		abort()
		return server.PlacementBinding{}, server.ErrPlacementChanged
	}
	base, err := p.binding(owner, string(req.DestinationBindingID), attached)
	if err != nil {
		abort()
		return server.PlacementBinding{}, err
	}
	return p.withExclusiveReferenceTransaction(base, owner, string(req.DestinationBindingID), op), nil
}

func (p *Provider) Applies(ref session.EnvironmentRef) bool {
	return ref.Kind == session.EnvironmentKind("kubernetes")
}

type runHandle struct {
	provider    *Provider
	owner       kubernetes.Owner
	claim       kubernetes.RunClaimRequest
	credentials *runContext
	environment tool.Environment
	mu          sync.Mutex
}

func (h *runHandle) Environment() tool.Environment { return h.environment }
func (h *runHandle) RenewalDeadline() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.credentials.expiry()
}
func (h *runHandle) Renew(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	op, err := newOperationID()
	if err != nil {
		return err
	}
	h.claim.OperationID = op
	claim, err := h.provider.client.RenewRun(ctx, h.claim)
	if err != nil {
		return err
	}
	h.claim.Epoch, h.claim.ClaimID = claim.Epoch, claim.ClaimID
	h.credentials.replace(claim)
	return nil
}
func (h *runHandle) Release(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	op, err := newOperationID()
	if err != nil {
		return err
	}
	h.claim.OperationID = op
	return h.provider.client.ReleaseRun(ctx, h.claim)
}

func (p *Provider) ListReferenceIntents(ctx context.Context, limit int) ([]server.ReferenceIntent, error) {
	if limit <= 0 || limit > 64 {
		limit = 64
	}
	intents, err := p.client.ListAllReferenceIntents(ctx)
	if err != nil {
		return nil, mapPlacementError(err)
	}
	if len(intents) > limit {
		intents = intents[:limit]
	}
	out := make([]server.ReferenceIntent, 0, len(intents))
	for _, intent := range intents {
		if intent.Owner.Issuer == "" || intent.Owner.Subject == "" || intent.BindingID == "" || intent.OperationID == "" {
			return nil, server.ErrPlacementUnavailable
		}
		out = append(out, server.ReferenceIntent{
			Ref:             toSessionRef(intent.Environment),
			Principal:       &session.Principal{Issuer: intent.Owner.Issuer, Subject: intent.Owner.Subject},
			BindingID:       session.SessionID(intent.BindingID),
			SourceBindingID: session.SessionID(intent.SourceBindingID),
			OperationID:     intent.OperationID,
			PendingDelete:   intent.State == kubernetes.ReferencePendingDelete,
		})
	}
	return out, nil
}

func (p *Provider) referenceIntentRequest(intent server.ReferenceIntent) (kubernetes.ReferenceRequest, error) {
	owner, err := ownerOf(intent.Principal)
	if err != nil || !p.Applies(intent.Ref) || intent.BindingID == "" || intent.OperationID == "" {
		return kubernetes.ReferenceRequest{}, server.ErrInvalidPlacementSelection
	}
	return kubernetes.ReferenceRequest{Environment: kubernetes.EnvironmentRef{ID: intent.Ref.ID, Revision: intent.Ref.Revision}, Owner: owner, BindingID: string(intent.BindingID), SourceBindingID: string(intent.SourceBindingID), OperationID: intent.OperationID}, nil
}

func (p *Provider) CommitReferenceIntent(ctx context.Context, intent server.ReferenceIntent) error {
	req, err := p.referenceIntentRequest(intent)
	if err != nil {
		return err
	}
	return mapPlacementError(p.client.CommitReference(ctx, req))
}
func (p *Provider) ConfirmReferenceIntentDelete(ctx context.Context, intent server.ReferenceIntent) error {
	req, err := p.referenceIntentRequest(intent)
	if err != nil {
		return err
	}
	return mapPlacementError(p.client.ConfirmReferenceDelete(ctx, req))
}
func (p *Provider) CancelReferenceIntentDelete(ctx context.Context, intent server.ReferenceIntent) error {
	req, err := p.referenceIntentRequest(intent)
	if err != nil {
		return err
	}
	return mapPlacementError(p.client.CancelReferenceDelete(ctx, req))
}

func (p *Provider) AcquireRun(ctx context.Context, req server.ExecutionRunRequest) (server.ExecutionRunHandle, error) {
	if !p.Applies(req.Ref) || req.BindingID == "" || req.RunID == "" {
		return nil, server.ErrInvalidPlacementSelection
	}
	owner, err := ownerOf(req.Principal)
	if err != nil {
		return nil, err
	}
	intents, err := p.client.ListReferenceIntents(ctx, owner)
	if err != nil {
		return nil, mapPlacementError(err)
	}
	for _, intent := range intents {
		if intent.Environment == (kubernetes.EnvironmentRef{ID: req.Ref.ID, Revision: req.Ref.Revision}) && intent.BindingID == string(req.BindingID) && intent.State == kubernetes.ReferencePendingCreate {
			if err := p.client.CommitReference(ctx, kubernetes.ReferenceRequest{Environment: intent.Environment, Owner: owner, BindingID: intent.BindingID, OperationID: intent.OperationID}); err != nil {
				return nil, mapPlacementError(err)
			}
		}
	}
	op, err := newOperationID()
	if err != nil {
		return nil, server.ErrPlacementUnavailable
	}
	claimReq := kubernetes.RunClaimRequest{Environment: kubernetes.EnvironmentRef{ID: req.Ref.ID, Revision: req.Ref.Revision}, Owner: owner, BindingID: string(req.BindingID), RunID: req.RunID, OperationID: op, TTL: kubernetes.DefaultRunTTL}
	claim, err := p.acquireClaim(ctx, claimReq)
	if err != nil {
		return nil, err
	}
	if toSessionRef(claim.Environment) != req.Ref || claim.BindingID != string(req.BindingID) || claim.RunID != req.RunID {
		return nil, server.ErrPlacementChanged
	}
	credentials := &runContext{
		context: kubernetes.RequestContext{
			Environment:     claim.Environment,
			Owner:           owner,
			BindingID:       claim.BindingID,
			RunID:           claim.RunID,
			ClaimID:         claim.ClaimID,
			Epoch:           claim.Epoch,
			GrantGeneration: claim.GrantGeneration,
		},
		expiresAt: claim.ExpiresAt,
	}
	ws := &runWorkspace{
		Workspace:   p.client.RunWorkspace(credentials.current),
		credentials: credentials,
	}
	commands := p.client.RunCommands(credentials.current)
	env, envErr := tool.NewEnvironment(req.Ref, ws, memledger.New(), commands)
	if envErr != nil {
		return nil, server.ErrPlacementUnavailable
	}
	claimReq.ClaimID, claimReq.Epoch, claimReq.GrantGeneration = claim.ClaimID, claim.Epoch, claim.GrantGeneration
	handle := &runHandle{provider: p, owner: owner, claim: claimReq, credentials: credentials, environment: env}
	credentials.renewClaim = handle.Renew
	return handle, nil
}

// acquireClaim keeps the operation ID fixed so a claim whose response was
// lost is replayed, not refused.
func (p *Provider) acquireClaim(
	ctx context.Context,
	req kubernetes.RunClaimRequest,
) (kubernetes.RunClaim, error) {
	return waitForExecutor(
		ctx,
		p,
		claimWait,
		func(ctx context.Context) (kubernetes.RunClaim, error) {
			return p.client.AcquireRun(ctx, req)
		},
	)
}

type executorWait struct {
	waiting string
	ended   string
	success string
}

var (
	claimWait = executorWait{
		waiting: "execution run waiting for executor",
		ended:   "execution run wait ended",
		success: "claimed",
	}
	reattachWait = executorWait{
		waiting: "execution reattach waiting for executor",
		ended:   "execution reattach wait ended",
		success: "attached",
	}
)

// waitForExecutor repeats call while the provider replaces the executor.
func waitForExecutor[T any](
	ctx context.Context,
	p *Provider,
	w executorWait,
	call func(context.Context) (T, error),
) (T, error) {
	waitCtx, cancel := context.WithTimeout(ctx, p.runWait)
	defer cancel()
	start, delay := time.Now(), runPollMin
	for calls := 1; ; calls++ {
		out, err := call(waitCtx)
		var remote *kubernetes.Error
		waiting := errors.As(err, &remote) && remote.Code == kubernetes.CodeNotReady &&
			remote.Retryable
		if !waiting {
			if calls > 1 {
				p.noteExecutorWait(ctx, w, executorWaitOutcome(waitCtx, w, err), calls, start)
			}
			return out, mapPlacementError(err)
		}
		if calls == 1 {
			p.diag.Log(ctx, port.LevelInfo, w.waiting)
		}
		timer := time.NewTimer(delay)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			outcome := executorWaitOutcome(waitCtx, w, waitCtx.Err())
			p.noteExecutorWait(ctx, w, outcome, calls, start)
			var zero T
			return zero, server.ErrPlacementUnavailable
		case <-timer.C:
		}
		delay = min(2*delay, runPollMax)
	}
}

func (p *Provider) noteExecutorWait(
	ctx context.Context,
	w executorWait,
	outcome string,
	calls int,
	start time.Time,
) {
	level := port.LevelInfo
	if outcome != w.success {
		level = port.LevelWarn
	}
	p.diag.Log(
		ctx,
		level,
		w.ended,
		"outcome", outcome,
		"calls", calls,
		"elapsed_ms", time.Since(start).Milliseconds(),
	)
}

func executorWaitOutcome(waitCtx context.Context, w executorWait, err error) string {
	if err == nil {
		return w.success
	}
	return bindingPollState(waitCtx, false, err)
}

func (p *Provider) ListExecutionTemplates(ctx context.Context, principal *session.Principal) ([]server.ExecutionTemplateInfo, string, error) {
	if _, err := ownerOf(principal); err != nil {
		return nil, "", server.ErrPlacementNotFound
	}
	response, err := p.client.ListExecutionTemplates(ctx)
	if err != nil {
		return nil, "", err
	}
	if len(response.GetItems()) > 64 {
		return nil, "", server.ErrInvalidPlacementBinding
	}
	items := make([]server.ExecutionTemplateInfo, 0, len(response.GetItems()))
	for _, item := range response.GetItems() {
		items = append(items, server.ExecutionTemplateInfo{
			ID:           item.GetTemplate().GetId(),
			Revision:     item.GetTemplate().GetRevision(),
			Name:         item.GetName(),
			Description:  item.GetDescription(),
			DisplayToken: item.GetDisplayToken(),
			Extensions:   item.GetExtensions(),
			Capabilities: slices.Clone(item.GetCapabilities()),
		})
	}
	return items, response.GetInventoryRevision(), nil
}

// ValidatePlacement performs side-effect-free profile and service preflight.
func (p *Provider) ValidatePlacement(ctx context.Context) error {
	if _, err := p.client.ValidateTemplate(ctx, p.profile, p.revision); err != nil {
		return mapPlacementError(err)
	}
	err := p.client.CheckExecutorServices(ctx)
	if errors.Is(err, kubeclient.ErrExecutorServicesMissing) {
		return fmt.Errorf("%w: %w", server.ErrPlacementUnavailable, err)
	}
	return mapPlacementError(err)
}

func ownerOf(principal *session.Principal) (kubernetes.Owner, error) {
	if principal == nil || principal.Issuer == "" || principal.Subject == "" {
		return kubernetes.Owner{}, server.ErrPlacementNotFound
	}
	return kubernetes.Owner{Issuer: principal.Issuer, Subject: principal.Subject}, nil
}

// Bind allocates the environment for the final session binding.
func (p *Provider) Bind(ctx context.Context, req server.PlacementBindRequest) (server.PlacementBinding, error) {
	if !req.Selector.Valid() || (!req.Selector.IsDefault() && !req.Selector.IsTemplate()) || req.BindingID == "" {
		return server.PlacementBinding{}, server.ErrInvalidPlacementSelection
	}
	id, revision := p.profile, p.revision
	if req.Selector.IsTemplate() {
		id, revision = req.Selector.ID, req.Selector.Revision
	}
	if revision == "" {
		return server.PlacementBinding{}, server.ErrInvalidPlacementSelection
	}
	owner, err := ownerOf(req.Principal)
	if err != nil {
		return server.PlacementBinding{}, err
	}
	operationID := bindOperationID(owner, string(req.BindingID), id+"\x00"+revision)
	ensureDone := creatediag.Begin(ctx, "bind_ensure")
	ensured, err := p.client.EnsureTemplateCapabilities(
		ctx,
		string(req.BindingID),
		id,
		revision,
		owner,
		operationID,
		req.Capabilities,
	)
	ensureDone(err)
	if reason, refused := kubeclient.AdmissionRefusal(err); refused {
		return server.PlacementBinding{}, &server.ExecutionCapabilityRefusal{Reason: reason}
	}
	if err != nil {
		return server.PlacementBinding{}, mapPlacementError(err)
	}
	if ensured.Environment.ID == "" || ensured.Environment.Revision == "" {
		return server.PlacementBinding{}, server.ErrPlacementUnavailable
	}
	return p.waitForBinding(ctx, owner, string(req.BindingID), ensured.Environment, operationID)
}

// Reattach exactly resolves a persisted remote environment for its binding,
// waiting while the provider replaces its executor.
func (p *Provider) Reattach(ctx context.Context, req server.PlacementReattachRequest) (server.PlacementBinding, error) {
	if req.BindingID == "" {
		return server.PlacementBinding{}, server.ErrInvalidPlacementSelection
	}
	owner, err := ownerOf(req.Principal)
	if err != nil {
		return server.PlacementBinding{}, err
	}
	attachReq := kubernetes.AttachEnvironmentRequest{
		Context: kubernetes.RequestContext{
			Environment: kubernetes.EnvironmentRef{ID: req.Ref.ID, Revision: req.Ref.Revision},
			Owner:       owner,
			BindingID:   string(req.BindingID),
		},
		Purpose: kubernetes.PurposeSession,
	}
	attached, err := waitForExecutor(
		ctx,
		p,
		reattachWait,
		func(ctx context.Context) (kubernetes.AttachEnvironmentResponse, error) {
			return p.client.Attach(ctx, attachReq)
		},
	)
	if err != nil {
		return server.PlacementBinding{}, err
	}
	if toSessionRef(attached.Environment) != req.Ref {
		return server.PlacementBinding{}, server.ErrPlacementChanged
	}
	return p.binding(owner, string(req.BindingID), attached)
}

func (p *Provider) waitForBinding(ctx context.Context, owner kubernetes.Owner, binding string, ref kubernetes.EnvironmentRef, operationID string) (server.PlacementBinding, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	calls, last := 0, "begin"
	creatediag.Note(ctx, "attach_poll", last, calls)
	defer func() { creatediag.Note(ctx, "attach_poll_end", last, calls) }()
	for {
		calls++
		attached, err := p.client.Attach(ctx, kubernetes.AttachEnvironmentRequest{Context: kubernetes.RequestContext{Environment: ref, Owner: owner, BindingID: binding}, Purpose: kubernetes.PurposeSession})
		state := bindingPollState(ctx, attached.Ready, err)
		if state != last {
			last = state
			creatediag.Note(ctx, "attach_poll", state, calls)
		}
		if err == nil && attached.Ready {
			if attached.Environment != ref {
				return server.PlacementBinding{}, server.ErrPlacementChanged
			}
			base, bindErr := p.binding(owner, binding, attached)
			if bindErr != nil {
				return server.PlacementBinding{}, bindErr
			}
			return p.withSharedInitialReferenceTransaction(base, owner, binding, operationID), nil
		}
		if err != nil {
			var remote *kubernetes.Error
			if !errors.As(err, &remote) || (remote.Code != kubernetes.CodeNotReady && !remote.Retryable) {
				return server.PlacementBinding{}, mapPlacementError(err)
			}
		}
		select {
		case <-ctx.Done():
			last = bindingPollState(ctx, false, ctx.Err())
			return server.PlacementBinding{}, server.ErrPlacementUnavailable
		case <-ticker.C:
		}
	}
}

func bindingPollState(ctx context.Context, ready bool, err error) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "deadline"
	}
	if ctx.Err() != nil {
		return "cancelled"
	}
	var remote *kubernetes.Error
	if errors.As(err, &remote) {
		if remote.Code == kubernetes.CodeNotReady {
			if remote.Retryable {
				return "not_ready_retryable"
			}
			return "not_ready_nonretryable"
		}
		if remote.Retryable {
			return "remote_retryable"
		}
		return "remote_terminal"
	}
	if err != nil {
		return "transport_error"
	}
	if ready {
		return "ready"
	}
	return "pending"
}

func (p *Provider) binding(owner kubernetes.Owner, binding string, attached kubernetes.AttachEnvironmentResponse) (server.PlacementBinding, error) {
	if !attached.Ready || attached.Environment.ID == "" || attached.Environment.Revision == "" || attached.Epoch == 0 {
		return server.PlacementBinding{}, server.ErrPlacementUnavailable
	}
	// The engine requires a workspace, so a set without filesystem is unusable.
	if !slices.Contains(attached.AdmittedCapabilities, kubernetes.CapabilityFilesystem) {
		return server.PlacementBinding{}, server.ErrPlacementUnavailable
	}
	credentials := &runContext{
		context: kubernetes.RequestContext{
			Environment:     attached.Environment,
			Owner:           owner,
			BindingID:       binding,
			Epoch:           attached.Epoch,
			GrantGeneration: attached.GrantGeneration,
		},
		expiresAt: time.Time{},
	}
	ws := &runWorkspace{
		Workspace:   p.client.RunWorkspace(credentials.current),
		credentials: credentials,
	}
	var commands tool.CommandRunner
	if slices.Contains(attached.AdmittedCapabilities, kubernetes.CapabilityForegroundCommand) {
		commands = p.client.RunCommands(credentials.current)
	}
	sref := toSessionRef(attached.Environment)
	env, err := tool.NewEnvironment(sref, ws, memledger.New(), commands)
	if err != nil {
		return server.PlacementBinding{}, server.ErrPlacementUnavailable
	}
	return server.PlacementBinding{
		Environment: env,
		Ref:         sref,
		Metadata: server.PlacementMetadata{
			Kind:     "kubernetes",
			Label:    "Remote Kubernetes workspace",
			Revision: attached.Environment.Revision,
		},
		AdmittedCapabilities: slices.Clone(attached.AdmittedCapabilities),
	}, nil
}

// EnforcesExecutionCapabilities reports that every environment Bind allocates
// is admitted by the trusted service.
func (*Provider) EnforcesExecutionCapabilities(selector server.PlacementSelector) bool {
	return selector.IsDefault() || selector.IsTemplate()
}
func sameCapabilitySet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, name := range a {
		if !slices.Contains(b, name) {
			return false
		}
	}
	return true
}

func (p *Provider) withSharedInitialReferenceTransaction(binding server.PlacementBinding, owner kubernetes.Owner, bindingID, operationID string) server.PlacementBinding {
	// Initial Bind reservations are deterministic and may be shared by another
	// replica, so local pre-publication cleanup must retain them.
	return p.withReferenceTransaction(binding, owner, bindingID, operationID, nil)
}

func (p *Provider) withExclusiveReferenceTransaction(binding server.PlacementBinding, owner kubernetes.Owner, bindingID, operationID string) server.PlacementBinding {
	return p.withReferenceTransaction(binding, owner, bindingID, operationID, func(ctx context.Context, req kubernetes.ReferenceRequest) error {
		return p.client.AbortReference(ctx, req)
	})
}

func (p *Provider) withReferenceTransaction(binding server.PlacementBinding, owner kubernetes.Owner, bindingID, operationID string, abort func(context.Context, kubernetes.ReferenceRequest) error) server.PlacementBinding {
	ref := kubernetes.EnvironmentRef{ID: binding.Ref.ID, Revision: binding.Ref.Revision}
	req := kubernetes.ReferenceRequest{Environment: ref, Owner: owner, BindingID: bindingID, OperationID: operationID}
	var mu sync.Mutex
	finalized := false
	binding.Commit = func(ctx context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		if finalized {
			return nil
		}
		// Once dispatched, a missing response is ambiguous: the provider may have
		// committed. Close must never turn that uncertainty into an abort.
		finalized = true
		commitDone := creatediag.Begin(ctx, "reference_commit")
		err := p.client.CommitReference(ctx, req)
		commitDone(err)
		return err
	}
	binding.Close = func() error {
		mu.Lock()
		defer mu.Unlock()
		if finalized {
			return nil
		}
		finalized = true
		if abort == nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return abort(ctx, req)
	}
	return binding
}

func toSessionRef(ref kubernetes.EnvironmentRef) session.EnvironmentRef {
	return session.EnvironmentRef{Kind: session.EnvironmentKind("kubernetes"), ID: ref.ID, Revision: ref.Revision}
}
func mapPlacementError(err error) error {
	if err == nil {
		return nil
	}
	var remote *kubernetes.Error
	if errors.As(err, &remote) {
		switch remote.Code {
		case kubernetes.CodeNotFound, kubernetes.CodePermissionDenied, kubernetes.CodeUnauthenticated:
			return server.ErrPlacementNotFound
		case kubernetes.CodeConflict, kubernetes.CodeVersionMismatch, kubernetes.CodeDirectoryNotEmpty:
			return server.ErrPlacementChanged
		case kubernetes.CodeInvalidArgument:
			return server.ErrInvalidPlacementSelection
		}
	}
	return server.ErrPlacementUnavailable
}
