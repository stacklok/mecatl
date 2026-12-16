package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// errFakeBrokerEnrollmentUnsupported is what brokerRuntimeFake answers to
// BeginWorkspaceEnrollment: like a broker runtime compiled with no enrollment
// backends, it has nothing to enrol.
var errFakeBrokerEnrollmentUnsupported = errors.New("fake broker runtime: workspace enrollment is unsupported")

// Compile-time proof that the fake implements the MCP broker contract the
// server's Config.MCPBroker takes, including the optional completed-enrollment
// report the Service type-asserts.
var (
	_ brokercontract.Service                       = (*brokerRuntimeFake)(nil)
	_ brokercontract.Attachment                    = (*brokerRuntimeFakeAttachment)(nil)
	_ brokercontract.CompletedEnrollmentAttachment = (*brokerRuntimeFakeAttachment)(nil)
)

// brokerRuntimeFakeCaller answers a call to one of the fake's tools.
type brokerRuntimeFakeCaller func(ctx context.Context, id session.SessionID, backend string, call session.ToolCall) (session.ToolResult, error)

// brokerRuntimeFakeRoute is one tool of the fake's static catalogue.
type brokerRuntimeFakeRoute struct {
	backend  string
	spec     tool.ToolSpec
	readOnly bool
}

// brokerRuntimeFake is a module-side contract fake of the MCP broker runtime
// (internal/adapter/mcpbroker.Runtime) with a static catalogue and no
// connector, storage or enrollment backend. It follows the contract's
// lifecycle rules the Service relies on: logical sessions keyed by the
// session ID, one binding per incarnation, a private creation that a peer
// attachment publishes and that Abort rolls back, handles that Close
// independently, DeleteSession that invalidates every handle of the
// incarnation, and Close that ends the runtime and every logical session.
type brokerRuntimeFake struct {
	routes []brokerRuntimeFakeRoute
	caller brokerRuntimeFakeCaller
	// instance tells this runtime's bindings from another's: a restarted
	// broker never reissues a binding of the one it replaces.
	instance int64

	mu       sync.Mutex
	closed   bool
	next     int
	sessions map[session.SessionID]*brokerRuntimeFakeLogical
}

type brokerRuntimeFakeLogical struct {
	id          session.SessionID
	generation  int
	provisional bool
	deleted     bool
	// ops counts the tool calls in flight under this incarnation, guarded by
	// the runtime's mu; DeleteSession joins them.
	ops sync.WaitGroup
}

// newBrokerRuntimeFake returns a fake serving routes, whose calls caller
// answers.
func newBrokerRuntimeFake(routes []brokerRuntimeFakeRoute, caller brokerRuntimeFakeCaller) *brokerRuntimeFake {
	return &brokerRuntimeFake{routes: routes, caller: caller, instance: brokerRuntimeFakeInstances.Add(1), sessions: make(map[session.SessionID]*brokerRuntimeFakeLogical)}
}

// brokerRuntimeFakeInstances numbers the fakes of this test binary.
var brokerRuntimeFakeInstances atomic.Int64

// calendarBrokerRoutes is the one-tool catalogue the broker tests use: a
// read-only mcp__calendar__list on the calendar backend.
func calendarBrokerRoutes() []brokerRuntimeFakeRoute {
	return []brokerRuntimeFakeRoute{{
		backend:  "calendar",
		spec:     tool.ToolSpec{Name: "mcp__calendar__list", Schema: json.RawMessage(`{"type":"object"}`)},
		readOnly: true,
	}}
}

// AttachSession implements brokercontract.Service.
func (r *brokerRuntimeFake) AttachSession(ctx context.Context, id session.SessionID) (brokercontract.Attachment, brokercontract.AttachOutcome, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if id == "" || !brokercontract.ValidLogicalSessionID(id) {
		return nil, "", fmt.Errorf("fake broker runtime: invalid session ID %q", id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, "", brokercontract.ErrStateUnavailable
	}
	logical, exists := r.sessions[id]
	outcome := brokercontract.AttachReattached
	if !exists {
		r.next++
		logical = &brokerRuntimeFakeLogical{id: id, generation: r.next, provisional: true}
		r.sessions[id] = logical
		outcome = brokercontract.AttachCreated
	} else {
		// A peer's observation publishes a provisional creation.
		logical.provisional = false
	}
	return &brokerRuntimeFakeAttachment{runtime: r, logical: logical, creator: !exists}, outcome, nil
}

// DeleteSession implements brokercontract.Service.
func (r *brokerRuntimeFake) DeleteSession(ctx context.Context, id session.SessionID) (brokercontract.DeleteOutcome, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !brokercontract.ValidLogicalSessionID(id) {
		return brokercontract.DeleteNotFound, nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return "", brokercontract.ErrStateUnavailable
	}
	logical, exists := r.sessions[id]
	if !exists {
		r.mu.Unlock()
		return brokercontract.DeleteNotFound, nil
	}
	logical.deleted = true
	delete(r.sessions, id)
	r.mu.Unlock()
	return brokercontract.DeleteDeleted, joinBrokerFakeCalls(ctx, &logical.ops)
}

// joinBrokerFakeCalls waits for group, or returns ctx's error first.
func joinBrokerFakeCalls(ctx context.Context, group *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() {
		group.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close ends the runtime: every logical session is deleted and later
// attachments are refused. Like a bare broker runtime it does not wait for
// calls in flight.
func (r *brokerRuntimeFake) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	for id, logical := range r.sessions {
		logical.deleted = true
		delete(r.sessions, id)
	}
	return nil
}

// available reports whether logical is still this runtime's live incarnation.
func (r *brokerRuntimeFake) available(logical *brokerRuntimeFakeLogical) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed && !logical.deleted && r.sessions[logical.id] == logical
}

// brokerRuntimeFakeAttachment is the handle brokerRuntimeFake.AttachSession
// returns.
type brokerRuntimeFakeAttachment struct {
	runtime *brokerRuntimeFake
	logical *brokerRuntimeFakeLogical
	creator bool

	mu      sync.Mutex
	closed  bool
	settled bool
	// ops counts the tool calls in flight through this handle; Close and
	// Abort join them.
	ops sync.WaitGroup
}

// begin registers a tool call through this handle, refused once the handle
// is closed or its incarnation is gone. The returned func ends it.
func (a *brokerRuntimeFakeAttachment) begin() (func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, brokercontract.ErrAttachmentClosed
	}
	r := a.runtime
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || a.logical.deleted || r.sessions[a.logical.id] != a.logical {
		return nil, brokercontract.ErrStateUnavailable
	}
	a.ops.Add(1)
	a.logical.ops.Add(1)
	logical := a.logical
	return func() {
		logical.ops.Done()
		a.ops.Done()
	}, nil
}

// Commit publishes a private creation; on a reattached handle it only checks
// the incarnation is still live. It is idempotent.
func (a *brokerRuntimeFakeAttachment) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.settled {
		return nil
	}
	if a.closed {
		return brokercontract.ErrAttachmentClosed
	}
	r := a.runtime
	r.mu.Lock()
	live := !r.closed && !a.logical.deleted && r.sessions[a.logical.id] == a.logical
	if live && a.creator {
		a.logical.provisional = false
	}
	r.mu.Unlock()
	if !live {
		return brokercontract.ErrStateUnavailable
	}
	a.settled = true
	return nil
}

// Abort closes the handle and rolls back a creation no peer has observed.
func (a *brokerRuntimeFakeAttachment) Abort(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	rollback := a.creator && !a.settled
	a.closed = true
	a.settled = true
	if rollback {
		r := a.runtime
		r.mu.Lock()
		if r.sessions[a.logical.id] == a.logical && a.logical.provisional {
			delete(r.sessions, a.logical.id)
			a.logical.deleted = true
		}
		r.mu.Unlock()
	}
	a.mu.Unlock()
	return joinBrokerFakeCalls(ctx, &a.ops)
}

// Binding is the opaque identity of this logical-session incarnation.
func (a *brokerRuntimeFakeAttachment) Binding() session.ExternalBinding {
	return session.ExternalBinding(fmt.Sprintf("fake-broker-%d.%d", a.runtime.instance, a.logical.generation))
}

// Tools returns the static catalogue, bound to this handle.
func (a *brokerRuntimeFakeAttachment) Tools() []tool.Tool {
	tools := make([]tool.Tool, 0, len(a.runtime.routes))
	for _, route := range a.runtime.routes {
		tools = append(tools, &brokerRuntimeFakeTool{attachment: a, route: route})
	}
	return tools
}

// CallMcpWithQueryTool returns nil: the fake has no query routes.
func (*brokerRuntimeFakeAttachment) CallMcpWithQueryTool() tool.Tool { return nil }

// Close releases this handle only, joining the calls already in flight
// through it; a second call reports CloseAlreadyClosed.
func (a *brokerRuntimeFakeAttachment) Close(ctx context.Context) (brokercontract.CloseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return brokercontract.CloseAlreadyClosed, nil
	}
	a.closed = true
	a.mu.Unlock()
	return brokercontract.CloseClosed, joinBrokerFakeCalls(ctx, &a.ops)
}

// operational reports the error an operation through this handle meets, if any.
func (a *brokerRuntimeFakeAttachment) operational() error {
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed {
		return brokercontract.ErrAttachmentClosed
	}
	if !a.runtime.available(a.logical) {
		return brokercontract.ErrStateUnavailable
	}
	return nil
}

// PrepareGrantedAuthorization finds no pending authorization: the fake's
// routes need none.
func (a *brokerRuntimeFakeAttachment) PrepareGrantedAuthorization(context.Context, session.PendingAuthorization) (brokercontract.GrantedAuthorization, error) {
	if err := a.operational(); err != nil {
		return brokercontract.GrantedAuthorization{}, err
	}
	return brokercontract.GrantedAuthorization{}, brokercontract.ErrAuthorizationNotFound
}

// PresentAuthorization reports the authorization as unknown to this session.
func (a *brokerRuntimeFakeAttachment) PresentAuthorization(context.Context, session.ExternalAuthorization) (string, error) {
	if err := a.operational(); err != nil {
		return "", err
	}
	return "", brokercontract.ErrAuthorizationNotFound
}

// AuthorizationStatus reports the authorization as unknown to this session.
func (a *brokerRuntimeFakeAttachment) AuthorizationStatus(context.Context, session.ExternalAuthorization) (session.AuthorizationStatus, error) {
	if err := a.operational(); err != nil {
		return "", err
	}
	return "", brokercontract.ErrAuthorizationNotFound
}

// CancelAuthorization reports the authorization as unknown to this session.
func (a *brokerRuntimeFakeAttachment) CancelAuthorization(context.Context, session.ExternalAuthorization) (brokercontract.CancelOutcome, error) {
	if err := a.operational(); err != nil {
		return "", err
	}
	return "", brokercontract.ErrAuthorizationNotFound
}

// ResetWorkspaceEnrollment has no completed enrollment to withdraw.
func (a *brokerRuntimeFakeAttachment) ResetWorkspaceEnrollment(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.operational()
}

// BeginWorkspaceEnrollment is unsupported: the fake has no enrollment backend.
func (a *brokerRuntimeFakeAttachment) BeginWorkspaceEnrollment(ctx context.Context) (brokercontract.WorkspaceEnrollmentPresentation, error) {
	if err := ctx.Err(); err != nil {
		return brokercontract.WorkspaceEnrollmentPresentation{}, err
	}
	if err := a.operational(); err != nil {
		return brokercontract.WorkspaceEnrollmentPresentation{}, err
	}
	return brokercontract.WorkspaceEnrollmentPresentation{}, errFakeBrokerEnrollmentUnsupported
}

// ObserveWorkspaceEnrollment finds no enrollment under ref.
func (a *brokerRuntimeFakeAttachment) ObserveWorkspaceEnrollment(ctx context.Context, ref brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return a.unknownEnrollment(ctx, ref)
}

// CancelWorkspaceEnrollment finds no enrollment under ref.
func (a *brokerRuntimeFakeAttachment) CancelWorkspaceEnrollment(ctx context.Context, ref brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return a.unknownEnrollment(ctx, ref)
}

func (a *brokerRuntimeFakeAttachment) unknownEnrollment(ctx context.Context, ref brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	if err := ctx.Err(); err != nil {
		return brokercontract.WorkspaceEnrollmentResult{}, err
	}
	if err := a.operational(); err != nil {
		return brokercontract.WorkspaceEnrollmentResult{}, err
	}
	if !ref.Valid() {
		return brokercontract.WorkspaceEnrollmentResult{}, errors.New("fake broker runtime: invalid workspace enrollment reference")
	}
	return brokercontract.WorkspaceEnrollmentResult{}, brokercontract.ErrAuthorizationNotFound
}

// CompletedWorkspaceCatalogue implements
// brokercontract.CompletedEnrollmentAttachment: the fake never completes an
// enrollment.
func (*brokerRuntimeFakeAttachment) CompletedWorkspaceCatalogue() (brokercontract.WorkspaceCatalogue, bool) {
	return nil, false
}

// brokerRuntimeFakeTool is one catalogue route bound to an attachment.
type brokerRuntimeFakeTool struct {
	attachment *brokerRuntimeFakeAttachment
	route      brokerRuntimeFakeRoute
}

func (t *brokerRuntimeFakeTool) Spec() tool.ToolSpec {
	spec := t.route.spec
	spec.Schema = slices.Clone(spec.Schema)
	return spec
}

func (t *brokerRuntimeFakeTool) ReadOnly() bool { return t.route.readOnly }

// Execute answers through the runtime's caller while the handle and its
// incarnation are live.
func (t *brokerRuntimeFakeTool) Execute(ctx context.Context, call session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	done, err := t.attachment.begin()
	if err != nil {
		return session.ToolResult{}, err
	}
	defer done()
	if call.Name != t.route.spec.Name {
		return session.NewToolError(call.ID, "broker tool call does not match wrapper"), nil
	}
	result, err := t.attachment.runtime.caller(ctx, t.attachment.logical.id, t.route.backend, call)
	result.CallID = call.ID
	return result, err
}
