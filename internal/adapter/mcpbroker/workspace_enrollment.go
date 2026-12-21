package mcpbroker

import (
	"context"
	"errors"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/agentcredential"
	contract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

// ErrWorkspaceEnrollmentUnsupported reports that this attachment's Runtime has
// no owning Process or no configured protected ToolHive backend.
var ErrWorkspaceEnrollmentUnsupported = errors.New("mcpbroker: workspace enrollment is not required")

var errWorkspaceEnrollmentAlreadyCompleted = errors.New("mcpbroker: workspace enrollment is already completed")

// bundleBackends returns copied enrollment inputs only while the owning
// infrastructure admits work.
func (a *Attachment) bundleBackends() ([]string, *oauthRoute) {
	config := a.runtime.enrollment
	if config == nil || a.runtime.discovery == nil || a.runtime.publication == nil || len(config.backends) == 0 || config.target == nil {
		return nil, nil
	}
	var backends []string
	var target *oauthRoute
	if err := a.runtime.publication.WhileOpen(func() error {
		backends = append([]string(nil), config.backends...)
		copyTarget := *config.target
		copyTarget.scopes = append([]string(nil), config.target.scopes...)
		target = &copyTarget
		return nil
	}); err != nil {
		return nil, nil
	}
	return backends, target
}

// existingWorkspaceEnrollmentLocked is the idempotent fast path
// BeginWorkspaceEnrollment takes both BEFORE and AFTER releasing logical.mu
// for secret resolution, so a concurrent caller's result during that window
// is never overwritten. resolved reports whether the caller should return
// immediately with (result, err); resolved == false means a new transaction
// must be created.
func existingWorkspaceEnrollmentLocked(a *Attachment, logical *logicalSession) (result contract.WorkspaceEnrollmentPresentation, resolved bool, err error) {
	if logical.deleted {
		return contract.WorkspaceEnrollmentPresentation{}, true, contract.ErrStateUnavailable
	}
	if logical.completedEnrollment != nil {
		return contract.WorkspaceEnrollmentPresentation{}, true, errWorkspaceEnrollmentAlreadyCompleted
	}
	for _, transaction := range logical.authorizations {
		if transaction.bundleBackends == nil {
			continue
		}
		a.expireLocked(transaction)
		if transaction.status == session.AuthorizationPending {
			url := a.runtime.presentWorkspaceTransaction(transaction)
			return contract.WorkspaceEnrollmentPresentation{Ref: workspaceEnrollmentRef(transaction), URL: url, ObserveNow: transaction.listing != nil}, true, nil
		}
		// A terminal observation remains retryable until the host has persisted
		// it. Reaching Begin again proves the aggregate no longer carries that
		// pending reference, so this is the acknowledgement boundary where its
		// broker tombstone can be removed.
		a.terminateWorkspaceTransactionLocked(logical, transaction, contract.WorkspaceEnrollmentFailed)
	}
	if len(logical.authorizations) >= maxAuthorizationRecords {
		return contract.WorkspaceEnrollmentPresentation{}, true, errors.New("mcpbroker: authorization record capacity reached")
	}
	return contract.WorkspaceEnrollmentPresentation{}, false, nil
}

// ResetWorkspaceEnrollment withdraws the completed authenticated catalogue while
// preserving the logical broker session and its grant custody. The next explicit
// BeginWorkspaceEnrollment creates a fresh whole-bundle operation.
func (a *Attachment) ResetWorkspaceEnrollment(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	opCtx, done, err := a.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer done()
	if err := opCtx.Err(); err != nil {
		return err
	}
	a.enrollmentMu.Lock()
	defer a.enrollmentMu.Unlock()

	// Lock order matches every other method that takes both mutexes (Commit,
	// Abort, beginOperation, freezeAuthenticatedCatalogue,
	// RefreshGrantedAuthorizationCatalogue): a.mu outer, logical.mu nested
	// inside, never the reverse. The prior reversed order here could deadlock
	// against a concurrent RefreshGrantedAuthorizationCatalogue call (a.mu then
	// logical.mu) triggered by an in-flight protected-tool execution.
	a.mu.Lock()
	defer a.mu.Unlock()
	a.logical.mu.Lock()
	if a.logical.deleted {
		a.logical.mu.Unlock()
		return contract.ErrStateUnavailable
	}
	a.logical.completedEnrollment = nil
	a.logical.mu.Unlock()

	// Withdraws the static declared protected-tool wrappers entirely
	// (unlike a fresh AttachSession, which keeps them as protectedSessionTool
	// placeholders): starting a refresh must leave no broker tool usable until
	// replacement succeeds.
	staticRoutes := make([]route, 0, len(a.runtime.catalogue.routes))
	tools := make([]tool.Tool, 0, len(a.runtime.catalogue.routes))
	for _, route := range a.runtime.catalogue.routes {
		if route.oauth != nil {
			continue
		}
		staticRoutes = append(staticRoutes, route)
		tools = append(tools, &sessionTool{attachment: a, route: route})
	}
	a.catalogue = newAttachmentCatalogue(staticRoutes, tools, nil)
	return nil
}

// BeginWorkspaceEnrollment starts, or idempotently re-presents, the one
// bundle-wide pre-prompt ToolHive authorization transaction for every protected
// backend.
//
// With a gateway, every protected backend is a gateway route, listed with the
// identity broker's tokens: the enrollment is observed at once, and its
// browser step is the connect link, for a user the gateway does not know yet.
// It lists in the run ctx carries, the main agent's, which the caller starts
// for the enrollment.
func (a *Attachment) BeginWorkspaceEnrollment(ctx context.Context) (contract.WorkspaceEnrollmentPresentation, error) {
	if err := ctx.Err(); err != nil {
		return contract.WorkspaceEnrollmentPresentation{}, err
	}
	// The operation's context does not carry ctx's values.
	run, _ := agentcredential.RunFromContext(ctx)
	opCtx, done, err := a.beginOperation(ctx)
	if err != nil {
		return contract.WorkspaceEnrollmentPresentation{}, err
	}
	defer done()
	backends, target := a.bundleBackends()
	if len(backends) == 0 {
		return contract.WorkspaceEnrollmentPresentation{}, ErrWorkspaceEnrollmentUnsupported
	}
	a.runtime.logWorkspaceEnrollment(ctx, port.LevelDebug, diagnosticEnrollmentOperationBegin, diagnosticEnrollmentReasonRequestStarted, "backend_count", len(backends))

	logical := a.logical
	a.enrollmentMu.Lock()
	defer a.enrollmentMu.Unlock()
	logical.mu.Lock()
	if result, resolved, err := existingWorkspaceEnrollmentLocked(a, logical); resolved {
		logical.mu.Unlock()
		reason := diagnosticEnrollmentReasonRejected
		if errors.Is(err, errWorkspaceEnrollmentAlreadyCompleted) {
			reason = diagnosticEnrollmentReasonAlreadyCompleted
		} else if err == nil {
			reason = diagnosticEnrollmentReasonRequestObserved
		}
		a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationBegin, reason, "backend_count", len(backends))
		return result, err
	}
	if a.runtime.gateway != nil {
		defer logical.mu.Unlock()
		return a.beginGatewayEnrollmentLocked(ctx, logical, backends, run)
	}
	logical.mu.Unlock()

	// Secret resolution is potentially slow and must NOT run while holding
	// logical.mu: see the identical rationale on RequestAuthorization. Delegates
	// to the shared resolveClientSecret (rather than re-deriving it here) so the
	// already-populated raw target.clientSecret (the confidential embedded
	// broker's own client secret, set once at construction) is never bypassed
	// in favor of a secret-file or environment read that a target like this one never has.
	secret, err := target.resolveClientSecret(opCtx, a.runtime.oauth)
	if err != nil {
		return contract.WorkspaceEnrollmentPresentation{}, err
	}
	id, err := opaque(a.runtime.oauth.random)
	if err != nil {
		return contract.WorkspaceEnrollmentPresentation{}, err
	}
	binding, err := opaque(a.runtime.oauth.random)
	if err != nil {
		return contract.WorkspaceEnrollmentPresentation{}, err
	}
	state, err := opaque(a.runtime.oauth.random)
	if err != nil {
		return contract.WorkspaceEnrollmentPresentation{}, err
	}
	verifier, err := opaque(a.runtime.oauth.random)
	if err != nil {
		return contract.WorkspaceEnrollmentPresentation{}, err
	}

	logical.mu.Lock()
	defer logical.mu.Unlock()
	// Re-verify: a concurrent call (or deletion) may have already resolved
	// enrollment while the secret was resolving above.
	if result, resolved, err := existingWorkspaceEnrollmentLocked(a, logical); resolved {
		return result, err
	}
	transaction := &authorizationTransaction{
		identity:       authorizationIdentity{id: id, binding: session.AuthorizationBinding(binding)},
		route:          target,
		bundleBackends: backends,
		state:          callbackToken{value: state},
		verifier:       verifier,
		clientSecret:   secret,
		expiresAt:      a.runtime.oauth.now().Add(a.runtime.oauth.ttl),
		status:         session.AuthorizationPending,
	}
	logical.authorizations[transaction.identity] = transaction
	if !a.runtime.registerCallbackState(state, logical, transaction) {
		delete(logical.authorizations, transaction.identity)
		return contract.WorkspaceEnrollmentPresentation{}, errors.New("mcpbroker: create unique callback state")
	}
	url := a.runtime.presentWorkspaceTransaction(transaction)
	a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationBegin, diagnosticEnrollmentReasonStarted, "backend_count", len(backends))
	return contract.WorkspaceEnrollmentPresentation{Ref: workspaceEnrollmentRef(transaction), URL: url}, nil
}

// ObserveWorkspaceEnrollment reports the current bundle status. A granted
// transaction triggers authenticated discovery across the whole bundle and,
// only if every backend succeeds, publishes the frozen catalogue.
//
//nolint:gocyclo // one switch over every terminal transaction status plus the granted-path discovery/reverify/publish sequence; splitting would separate a status branch from the reverify it must share
func (a *Attachment) ObserveWorkspaceEnrollment(ctx context.Context, ref contract.WorkspaceEnrollmentRef) (contract.WorkspaceEnrollmentResult, error) {
	if err := ctx.Err(); err != nil {
		return contract.WorkspaceEnrollmentResult{}, err
	}
	opCtx, done, err := a.beginOperation(ctx)
	if err != nil {
		return contract.WorkspaceEnrollmentResult{}, err
	}
	defer done()
	if !ref.Valid() {
		return contract.WorkspaceEnrollmentResult{}, errors.New("mcpbroker: invalid workspace enrollment reference")
	}
	a.runtime.logWorkspaceEnrollment(ctx, port.LevelDebug, diagnosticEnrollmentOperationObserve, diagnosticEnrollmentReasonRequestObserved)

	logical := a.logical
	a.enrollmentMu.Lock()
	defer a.enrollmentMu.Unlock()
	logical.mu.Lock()
	if completed := logical.completedEnrollment; completed != nil {
		if completed.ref != ref {
			logical.mu.Unlock()
			return contract.WorkspaceEnrollmentResult{}, contract.ErrAuthorizationNotFound
		}
		logical.mu.Unlock()
		catalogue, err := a.installCompletedEnrollment(completed)
		if err != nil {
			return contract.WorkspaceEnrollmentResult{}, err
		}
		a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationObserve, diagnosticEnrollmentReasonCompleted, "status", contract.WorkspaceEnrollmentConnected)
		return contract.WorkspaceEnrollmentResult{Ref: ref, Status: contract.WorkspaceEnrollmentConnected, Catalogue: catalogue}, nil
	}
	transaction := lookupWorkspaceTransactionLocked(logical, ref.ID)
	if transaction == nil {
		logical.mu.Unlock()
		return contract.WorkspaceEnrollmentResult{}, contract.ErrStateUnavailable
	}
	if !sameWorkspaceTransactionRef(transaction, ref) {
		logical.mu.Unlock()
		return contract.WorkspaceEnrollmentResult{}, contract.ErrAuthorizationNotFound
	}
	a.expireLocked(transaction)
	status := transaction.status
	switch status {
	case session.AuthorizationPending:
		if now := a.runtime.oauth.now(); transaction.listing != nil && !now.Before(transaction.nextListing) {
			transaction.nextListing = now.Add(a.runtime.gatewayCalls.ListingInterval)
			logical.mu.Unlock()
			return a.observeGatewayEnrollment(ctx, opCtx, ref, logical, transaction)
		}
		logical.mu.Unlock()
		a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationObserve, diagnosticEnrollmentReasonRequestObserved, "status", contract.WorkspaceEnrollmentPending)
		return contract.WorkspaceEnrollmentResult{Ref: ref, Status: contract.WorkspaceEnrollmentPending}, nil
	case session.AuthorizationCancelled:
		result := a.observeTerminalWorkspaceTransactionLocked(logical, transaction, contract.WorkspaceEnrollmentCancelled)
		logical.mu.Unlock()
		a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationObserve, diagnosticEnrollmentReasonCompleted, "status", result.Status)
		return result, nil
	case session.AuthorizationExpired:
		result := a.observeTerminalWorkspaceTransactionLocked(logical, transaction, contract.WorkspaceEnrollmentExpired)
		logical.mu.Unlock()
		a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationObserve, diagnosticEnrollmentReasonCompleted, "status", result.Status)
		return result, nil
	case session.AuthorizationDenied:
		result := a.observeTerminalWorkspaceTransactionLocked(logical, transaction, contract.WorkspaceEnrollmentDenied)
		logical.mu.Unlock()
		a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationObserve, diagnosticEnrollmentReasonCompleted, "status", result.Status)
		return result, nil
	case session.AuthorizationFailed, session.AuthorizationClosed:
		result := a.observeTerminalWorkspaceTransactionLocked(logical, transaction, contract.WorkspaceEnrollmentFailed)
		logical.mu.Unlock()
		a.runtime.logWorkspaceEnrollment(ctx, port.LevelWarn, diagnosticEnrollmentOperationObserve, diagnosticEnrollmentReasonCompleted, "status", result.Status)
		return result, nil
	case session.AuthorizationGranted:
		// fall through to discovery below, unlocked.
	default:
		transaction.status = session.AuthorizationFailed
		result := a.observeTerminalWorkspaceTransactionLocked(logical, transaction, contract.WorkspaceEnrollmentFailed)
		logical.mu.Unlock()
		return result, nil
	}
	grant := logical.brokerCredential
	logical.mu.Unlock()
	if grant == nil {
		return contract.WorkspaceEnrollmentResult{}, contract.ErrStateUnavailable
	}

	if a.runtime.enrollment == nil || a.runtime.discovery == nil || a.runtime.publication == nil {
		return a.failWorkspaceTransaction(logical, transaction), nil
	}
	catalogue, candidate, err := a.freezeAuthenticatedCatalogue(opCtx, ref, catalogueCredential{oauth: &brokerTokenSource{runtime: a.runtime, logical: logical, ctx: opCtx}}, false)
	if err != nil {
		if callerErr := ctx.Err(); callerErr != nil {
			// Discovery was interrupted by this observer, not rejected by the
			// authenticated backend. Keep the granted transaction and credential
			// intact so a later observer can retry it.
			return contract.WorkspaceEnrollmentResult{}, callerErr
		}
		return a.failWorkspaceTransaction(logical, transaction), nil
	}
	return a.publishWorkspaceEnrollment(ctx, ref, logical, transaction, session.AuthorizationGranted, grant, catalogue, candidate)
}

// publishWorkspaceEnrollment publishes candidate, the catalogue transaction's
// discovery froze, completing the enrollment, if transaction is still in
// status and logical still holds grant, the credential it was discovered with.
func (a *Attachment) publishWorkspaceEnrollment(ctx context.Context, ref contract.WorkspaceEnrollmentRef, logical *logicalSession, transaction *authorizationTransaction,
	status session.AuthorizationStatus, grant *oauthGrant, catalogue contract.WorkspaceCatalogue, candidate *attachmentCatalogue) (contract.WorkspaceEnrollmentResult, error) {
	if callerErr := ctx.Err(); callerErr != nil {
		return contract.WorkspaceEnrollmentResult{}, callerErr
	}

	routes := make([]route, 0, len(candidate.routes))
	for _, route := range candidate.routes {
		routes = append(routes, route)
	}
	sortRoutes(routes)
	routes = cloneRoutes(routes)
	a.mu.Lock()
	var state string
	err := a.runtime.publication.WhileOpen(func() error {
		a.runtime.mu.RLock()
		defer a.runtime.mu.RUnlock()
		logical.mu.Lock()
		defer logical.mu.Unlock()
		if a.closed {
			return contract.ErrAttachmentClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if a.runtime.closed || a.runtime.sessions[logical.ref.id] != logical || logical.deleted ||
			logical.authorizations[transaction.identity] != transaction || transaction.status != status || logical.brokerCredential != grant {
			return contract.ErrStateUnavailable
		}
		logical.completedEnrollment = &completedWorkspaceEnrollment{ref: ref, routes: routes}
		a.catalogue = candidate
		delete(logical.authorizations, transaction.identity)
		state = transaction.state.value
		transaction.clientSecret, transaction.verifier, transaction.state = "", "", callbackToken{}
		return nil
	})
	a.mu.Unlock()
	if err != nil {
		return contract.WorkspaceEnrollmentResult{}, err
	}
	a.runtime.removeCallbackState(state, transaction)

	a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationObserve, diagnosticEnrollmentReasonCompleted, "status", contract.WorkspaceEnrollmentConnected)
	return contract.WorkspaceEnrollmentResult{Ref: ref, Status: contract.WorkspaceEnrollmentConnected, Catalogue: catalogue}, nil
}

// CancelWorkspaceEnrollment cancels the exact pending bundle and clears its
// aggregate broker credential. No terminal outcome leaves partial authority.
func (a *Attachment) CancelWorkspaceEnrollment(ctx context.Context, ref contract.WorkspaceEnrollmentRef) (contract.WorkspaceEnrollmentResult, error) {
	if err := ctx.Err(); err != nil {
		return contract.WorkspaceEnrollmentResult{}, err
	}
	_, done, err := a.beginOperation(ctx)
	if err != nil {
		return contract.WorkspaceEnrollmentResult{}, err
	}
	defer done()
	if !ref.Valid() {
		return contract.WorkspaceEnrollmentResult{}, errors.New("mcpbroker: invalid workspace enrollment reference")
	}
	a.runtime.logWorkspaceEnrollment(ctx, port.LevelDebug, diagnosticEnrollmentOperationCancel, diagnosticEnrollmentReasonRequestCancelled)
	logical := a.logical
	a.enrollmentMu.Lock()
	defer a.enrollmentMu.Unlock()
	logical.mu.Lock()
	defer logical.mu.Unlock()
	transaction := lookupWorkspaceTransactionLocked(logical, ref.ID)
	if transaction == nil || !sameWorkspaceTransactionRef(transaction, ref) {
		return contract.WorkspaceEnrollmentResult{}, contract.ErrAuthorizationNotFound
	}
	result := a.terminateWorkspaceTransactionLocked(logical, transaction, contract.WorkspaceEnrollmentCancelled)
	a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationCancel, diagnosticEnrollmentReasonCompleted, "status", result.Status)
	return result, nil
}

func (a *Attachment) failWorkspaceTransaction(logical *logicalSession, transaction *authorizationTransaction) contract.WorkspaceEnrollmentResult {
	logical.mu.Lock()
	defer logical.mu.Unlock()
	if lookupWorkspaceTransactionLocked(logical, session.WorkspaceEnrollmentID(transaction.identity.id)) == nil {
		// Already cleared by a concurrent Cancel; report the same terminal.
		clearWorkspaceCredentialLocked(logical)
		return contract.WorkspaceEnrollmentResult{Ref: workspaceEnrollmentRef(transaction), Status: contract.WorkspaceEnrollmentFailed}
	}
	transaction.status = session.AuthorizationFailed
	return a.observeTerminalWorkspaceTransactionLocked(logical, transaction, contract.WorkspaceEnrollmentFailed)
}

// observeTerminalWorkspaceTransactionLocked clears all authority while retaining
// a metadata-only tombstone. Observe can therefore repeat the same terminal
// result after a host save failure; the next Begin removes the tombstone once
// the aggregate has acknowledged it by clearing its pending record.
func (a *Attachment) observeTerminalWorkspaceTransactionLocked(logical *logicalSession, transaction *authorizationTransaction, status contract.WorkspaceEnrollmentStatus) contract.WorkspaceEnrollmentResult {
	a.runtime.removeCallbackState(transaction.state.value, transaction)
	if transaction.cancel != nil {
		transaction.cancel()
		transaction.cancel = nil
	}
	transaction.clientSecret, transaction.verifier, transaction.state = "", "", callbackToken{}
	clearWorkspaceCredentialLocked(logical)
	return contract.WorkspaceEnrollmentResult{Ref: workspaceEnrollmentRef(transaction), Status: status}
}

// terminateWorkspaceTransactionLocked clears the aggregate broker credential and
// transaction record, and must be called with logical.mu held.
func (a *Attachment) terminateWorkspaceTransactionLocked(logical *logicalSession, transaction *authorizationTransaction, status contract.WorkspaceEnrollmentStatus) contract.WorkspaceEnrollmentResult {
	a.runtime.removeCallbackState(transaction.state.value, transaction)
	if transaction.cancel != nil {
		transaction.cancel()
	}
	transaction.clientSecret, transaction.verifier, transaction.state = "", "", callbackToken{}
	clearWorkspaceCredentialLocked(logical)
	delete(logical.authorizations, transaction.identity)
	return contract.WorkspaceEnrollmentResult{Ref: workspaceEnrollmentRef(transaction), Status: status}
}

func clearWorkspaceCredentialLocked(logical *logicalSession) {
	clearGrantToken(logical.brokerCredential)
	logical.brokerCredential = nil
}

func lookupWorkspaceTransactionLocked(logical *logicalSession, id session.WorkspaceEnrollmentID) *authorizationTransaction {
	for _, transaction := range logical.authorizations {
		if transaction.bundleBackends != nil && transaction.identity.id == string(id) {
			return transaction
		}
	}
	return nil
}

func sameWorkspaceTransactionRef(transaction *authorizationTransaction, ref contract.WorkspaceEnrollmentRef) bool {
	expected := workspaceEnrollmentRef(transaction)
	return expected.ID == ref.ID && expected.RequiredServices == ref.RequiredServices && expected.ExpiresAt.Equal(ref.ExpiresAt)
}

func workspaceEnrollmentRef(transaction *authorizationTransaction) contract.WorkspaceEnrollmentRef {
	return contract.WorkspaceEnrollmentRef{
		ID:               session.WorkspaceEnrollmentID(transaction.identity.id),
		RequiredServices: uint32(len(transaction.bundleBackends)), // #nosec G115 -- bundle backend count is operator-configured, never near uint32 max
		ExpiresAt:        transaction.expiresAt,
	}
}

// presentWorkspaceTransaction is the address the browser opens for
// transaction: AS-2's authorization endpoint, or, for an enrollment of
// gateway routes, the connect link, where a user AS-2 does not know signs in.
func (r *Runtime) presentWorkspaceTransaction(transaction *authorizationTransaction) string {
	if transaction.listing != nil {
		return r.connectLink()
	}
	cfg := transaction.oauthConfig(transaction.clientSecret)
	return cfg.AuthCodeURL(transaction.state.value, transaction.authCodeOptions()...)
}
