package mcpbroker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	mcpadapter "github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/agentcredential"
	"github.com/stacklok/mecatl/internal/identitybroker"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// defaultGatewayListingInterval is the least time between two listings of a
// pending enrollment's gateway servers: each listing asks AS-1 and AS-2 for a
// token per server and records the broker's decisions, and nothing tells the
// broker when the user has connected, so a client checking often does not
// list as often.
const defaultGatewayListingInterval = 15 * time.Second

// errGatewayListingNotAuthorized reports a gateway listing the identity
// broker did not authorize. It wraps the broker's error, so a caller can tell
// a user AS-2 does not know (subject_unknown) from any other refusal.
var errGatewayListingNotAuthorized = fmt.Errorf("%w: the identity broker did not authorize a gateway listing", ErrAuthenticatedDiscovery)

// gatewayListing authorizes the gateway listings of one workspace enrollment
// with the identity broker. They are made by the root session's main agent,
// in a run started for the enrollment, which no prompt continues.
type gatewayListing struct {
	r    *Runtime
	root string
	run  agentcredential.Run
}

// beginGatewayEnrollmentLocked starts an enrollment of the gateway routes
// backends, listed in run. The caller holds logical.mu and has found no
// enrollment to present again.
func (a *Attachment) beginGatewayEnrollmentLocked(ctx context.Context, logical *logicalSession, backends []string, run agentcredential.Run) (contract.WorkspaceEnrollmentPresentation, error) {
	if run.IsZero() {
		return contract.WorkspaceEnrollmentPresentation{}, errors.New("mcpbroker: a gateway enrollment needs the main agent's run")
	}
	link := a.runtime.connectLink()
	if link == "" {
		return contract.WorkspaceEnrollmentPresentation{}, errors.New("mcpbroker: a gateway enrollment needs the connect link")
	}
	id, err := opaque(a.runtime.oauth.random)
	if err != nil {
		return contract.WorkspaceEnrollmentPresentation{}, err
	}
	binding, err := opaque(a.runtime.oauth.random)
	if err != nil {
		return contract.WorkspaceEnrollmentPresentation{}, err
	}
	transaction := &authorizationTransaction{
		identity:       authorizationIdentity{id: id, binding: session.AuthorizationBinding(binding)},
		bundleBackends: backends,
		expiresAt:      a.runtime.oauth.now().Add(a.runtime.oauth.ttl),
		status:         session.AuthorizationPending,
		listing:        &gatewayListing{r: a.runtime, root: string(logical.ref.SessionID()), run: run},
	}
	logical.authorizations[transaction.identity] = transaction
	a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationBegin, diagnosticEnrollmentReasonStarted, "backend_count", len(backends))
	return contract.WorkspaceEnrollmentPresentation{Ref: workspaceEnrollmentRef(transaction), URL: link, ObserveNow: true}, nil
}

// observeGatewayEnrollment lists transaction's gateway routes and publishes
// the catalogue. A user the gateway does not know yet (subject_unknown)
// leaves the enrollment pending, to list again once they have signed in
// through the connect link; any other failure fails it.
func (a *Attachment) observeGatewayEnrollment(ctx, opCtx context.Context, ref contract.WorkspaceEnrollmentRef, logical *logicalSession, transaction *authorizationTransaction) (contract.WorkspaceEnrollmentResult, error) {
	catalogue, candidate, err := a.freezeAuthenticatedCatalogue(opCtx, ref, catalogueCredential{listing: transaction.listing}, false)
	if err != nil {
		if callerErr := ctx.Err(); callerErr != nil {
			return contract.WorkspaceEnrollmentResult{}, callerErr
		}
		if errors.Is(err, identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, "")) {
			a.runtime.logWorkspaceEnrollment(ctx, port.LevelInfo, diagnosticEnrollmentOperationObserve, diagnosticEnrollmentReasonRequestObserved, "status", contract.WorkspaceEnrollmentPending)
			return contract.WorkspaceEnrollmentResult{Ref: ref, Status: contract.WorkspaceEnrollmentPending}, nil
		}
		return a.failWorkspaceTransaction(logical, transaction), nil
	}
	// An enrollment of gateway routes holds no OAuth credential.
	return a.publishWorkspaceEnrollment(ctx, ref, logical, transaction, session.AuthorizationPending, nil, catalogue, candidate)
}

// list lists server's tools through the gateway with a token the identity
// broker issues for this listing, and returns them with that token. A token
// the gateway rejects as invalid, not as already used, is reported to the
// broker, which issues a fresh one for a single retry. The error is
// errGatewayListingNotAuthorized, wrapping the broker's refusal, or
// errGatewayListingFailed.
func (l *gatewayListing) list(ctx context.Context, server string) ([]GatewayTool, identitybroker.Token, error) {
	op, err := opaque(l.r.oauth.random)
	if err != nil {
		return nil, identitybroker.Token{}, errGatewayListingFailed
	}
	op = "op_" + op
	auth, err := l.authorize(ctx, server, op, "")
	if err != nil {
		return nil, identitybroker.Token{}, l.notAuthorized(ctx, op, err)
	}
	listed, err := l.r.gateway.ListTools(ctx, server, auth.GatewayToken)
	if errors.Is(err, mcpadapter.ErrGatewayListTokenRejected) && ctx.Err() == nil {
		if auth, err = l.authorize(ctx, server, op, auth.AttemptID); err != nil {
			return nil, identitybroker.Token{}, l.notAuthorized(ctx, op, err)
		}
		listed, err = l.r.gateway.ListTools(ctx, server, auth.GatewayToken)
	}
	if err != nil {
		return nil, identitybroker.Token{}, errGatewayListingFailed
	}
	return listed, auth.GatewayToken, nil
}

// notAuthorized logs the identity broker's refusal of operation op's
// listing, its code and reason or, for another failure, its cause, and
// returns the listing's error.
func (l *gatewayListing) notAuthorized(ctx context.Context, op string, err error) error {
	if ctx.Err() == nil {
		args := []any{diagnosticKeyEvent, diagnosticEventGatewayListing, "operation", op, "session", l.root}
		var brokerErr *identitybroker.Error
		if errors.As(err, &brokerErr) {
			args = append(args, "broker_code", string(brokerErr.Code), "broker_reason", string(brokerErr.Reason), "broker_detail", brokerErr.Detail)
		} else {
			args = append(args, "cause", failureCause(err))
		}
		l.r.diag.Log(ctx, port.LevelWarn, "mcp broker gateway listing not authorized", args...)
	}
	return fmt.Errorf("%w: %w", errGatewayListingNotAuthorized, err)
}

// authorize returns a gateway token for listing server's tools in operation
// op; rejectedAttemptID, when set, reports the attempt whose token the
// gateway rejected. On svid_expired it renews the main agent's credential
// and asks once more.
func (l *gatewayListing) authorize(ctx context.Context, server, op, rejectedAttemptID string) (identitybroker.Authorization, error) {
	key := agentcredential.Key{RootSessionID: l.root, AgentSessionID: l.root}
	request := func(cred agentcredential.Credential) identitybroker.AuthorizeCallRequest {
		return identitybroker.AuthorizeCallRequest{
			SessionID: cred.BrokerSessionID, Credential: cred.Token, OperationID: op,
			RunID: l.run.ID, RunOwner: l.run.Owner, Method: identitybroker.MethodToolsList, Server: server,
			RejectedAttemptID: rejectedAttemptID,
		}
	}
	cred, err := l.r.gatewayCalls.Credentials.Credential(ctx, key, false)
	if err != nil {
		return identitybroker.Authorization{}, err
	}
	auth, err := l.r.gatewayCalls.Authorizer.AuthorizeCall(ctx, request(cred))
	if errors.Is(err, identitybroker.ReasonError(identitybroker.ReasonSVIDExpired, "")) {
		if cred, err = l.r.gatewayCalls.Credentials.Credential(ctx, key, true); err != nil {
			return identitybroker.Authorization{}, err
		}
		auth, err = l.r.gatewayCalls.Authorizer.AuthorizeCall(ctx, request(cred))
	}
	if err != nil {
		return identitybroker.Authorization{}, err
	}
	if auth.GatewayToken.IsZero() || auth.AttemptID == "" {
		return identitybroker.Authorization{}, errors.New("mcpbroker: authorization carries no gateway token or attempt")
	}
	return auth, nil
}
