package servertest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

// ErrMCPBrokerUnsupported is what the fake's authorization and enrollment
// operations return: it models a broker with no gateway state, which is all the
// Service's own attach, commit, close and delete wiring needs.
var ErrMCPBrokerUnsupported = errors.New("servertest: MCP broker fake does not support this operation")

// Compile-time proof that the fakes implement the MCP broker contract the
// server's Config.MCPBroker takes.
var (
	_ brokercontract.Service    = (*MCPBroker)(nil)
	_ brokercontract.Attachment = (*MCPAttachment)(nil)
)

// MCPBroker is a contract-level fake of brokercontract.Service, for tests of what
// the Service itself owns when Config.MCPBroker is set: attaching a session
// handle on create, committing or aborting it, closing it, and deleting the
// logical state. It keeps no connector runtime, storage or transport.
//
// A logical session is created by the first AttachSession and lives until
// DeleteSession; every incarnation has its own binding. The fields are set before
// the broker is handed to the Service and not changed afterwards.
type MCPBroker struct {
	// Tools is the catalogue each attachment serves from Tools.
	Tools []tool.Tool
	// AttachErr, CommitErr and DeleteErr, when set, are returned by AttachSession,
	// Attachment.Commit and DeleteSession. The call is still recorded.
	AttachErr, CommitErr, DeleteErr error

	mu          sync.Mutex
	events      []string
	generations map[session.SessionID]int  // incarnation counter per session
	live        map[session.SessionID]bool // logical state exists
}

// Events returns the recorded calls in order, each "<op> <session id>": attach,
// commit, abort, close and delete.
func (b *MCPBroker) Events() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.events)
}

func (b *MCPBroker) record(op string, id session.SessionID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, op+" "+string(id))
}

// AttachSession implements brokercontract.Service.
func (b *MCPBroker) AttachSession(_ context.Context, id session.SessionID) (brokercontract.Attachment, brokercontract.AttachOutcome, error) {
	b.record("attach", id)
	if b.AttachErr != nil {
		return nil, "", b.AttachErr
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.live == nil {
		b.live = make(map[session.SessionID]bool)
		b.generations = make(map[session.SessionID]int)
	}
	outcome := brokercontract.AttachReattached
	created := !b.live[id]
	if created {
		b.live[id] = true
		b.generations[id]++
		outcome = brokercontract.AttachCreated
	}
	return &MCPAttachment{
		broker:  b,
		id:      id,
		binding: session.ExternalBinding(fmt.Sprintf("fake-binding/%s/%d", id, b.generations[id])),
		created: created,
	}, outcome, nil
}

// DeleteSession implements brokercontract.Service.
func (b *MCPBroker) DeleteSession(_ context.Context, id session.SessionID) (brokercontract.DeleteOutcome, error) {
	b.record("delete", id)
	if b.DeleteErr != nil {
		return "", b.DeleteErr
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.live[id] {
		return brokercontract.DeleteNotFound, nil
	}
	delete(b.live, id)
	return brokercontract.DeleteDeleted, nil
}

// MCPAttachment is the session handle MCPBroker.AttachSession returns.
type MCPAttachment struct {
	broker  *MCPBroker
	id      session.SessionID
	binding session.ExternalBinding

	mu        sync.Mutex
	created   bool // creation is still private: not committed, not aborted
	closed    bool
	committed bool
}

// Commit publishes a newly created logical session; on a reattached handle it
// is a no-op, and it is idempotent.
func (a *MCPAttachment) Commit(context.Context) error {
	a.broker.record("commit", a.id)
	if a.broker.CommitErr != nil {
		return a.broker.CommitErr
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.created = false
	a.committed = true
	return nil
}

// Abort abandons an uncommitted creation, deleting its logical state, and closes
// the handle. A handle that was committed or reattached only closes.
func (a *MCPAttachment) Abort(context.Context) error {
	a.broker.record("abort", a.id)
	a.mu.Lock()
	private := a.created && !a.committed
	a.created = false
	a.closed = true
	a.mu.Unlock()
	if private {
		a.broker.mu.Lock()
		delete(a.broker.live, a.id)
		a.broker.mu.Unlock()
	}
	return nil
}

// Binding is the opaque identity of this logical-session incarnation.
func (a *MCPAttachment) Binding() session.ExternalBinding { return a.binding }

// Tools returns a copy of the broker's catalogue.
func (a *MCPAttachment) Tools() []tool.Tool { return slices.Clone(a.broker.Tools) }

// CallMcpWithQueryTool returns nil: the fake has no routes for the query tool.
func (*MCPAttachment) CallMcpWithQueryTool() tool.Tool { return nil }

// PrepareGrantedAuthorization is unsupported.
func (*MCPAttachment) PrepareGrantedAuthorization(context.Context, session.PendingAuthorization) (brokercontract.GrantedAuthorization, error) {
	return brokercontract.GrantedAuthorization{}, ErrMCPBrokerUnsupported
}

// PresentAuthorization reports the authorization as unknown to this session.
func (*MCPAttachment) PresentAuthorization(context.Context, session.ExternalAuthorization) (string, error) {
	return "", brokercontract.ErrAuthorizationNotFound
}

// AuthorizationStatus reports the authorization as unknown to this session.
func (*MCPAttachment) AuthorizationStatus(context.Context, session.ExternalAuthorization) (session.AuthorizationStatus, error) {
	return "", brokercontract.ErrAuthorizationNotFound
}

// CancelAuthorization reports the authorization as unknown to this session.
func (*MCPAttachment) CancelAuthorization(context.Context, session.ExternalAuthorization) (brokercontract.CancelOutcome, error) {
	return "", brokercontract.ErrAuthorizationNotFound
}

// Close releases this handle only; it never deletes logical state, and a second
// call reports CloseAlreadyClosed.
func (a *MCPAttachment) Close(context.Context) (brokercontract.CloseOutcome, error) {
	a.broker.record("close", a.id)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return brokercontract.CloseAlreadyClosed, nil
	}
	a.closed = true
	return brokercontract.CloseClosed, nil
}

// ResetWorkspaceEnrollment is unsupported.
func (*MCPAttachment) ResetWorkspaceEnrollment(context.Context) error {
	return ErrMCPBrokerUnsupported
}

// BeginWorkspaceEnrollment is unsupported.
func (*MCPAttachment) BeginWorkspaceEnrollment(context.Context) (brokercontract.WorkspaceEnrollmentPresentation, error) {
	return brokercontract.WorkspaceEnrollmentPresentation{}, ErrMCPBrokerUnsupported
}

// ObserveWorkspaceEnrollment is unsupported.
func (*MCPAttachment) ObserveWorkspaceEnrollment(context.Context, brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return brokercontract.WorkspaceEnrollmentResult{}, ErrMCPBrokerUnsupported
}

// CancelWorkspaceEnrollment is unsupported.
func (*MCPAttachment) CancelWorkspaceEnrollment(context.Context, brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return brokercontract.WorkspaceEnrollmentResult{}, ErrMCPBrokerUnsupported
}
