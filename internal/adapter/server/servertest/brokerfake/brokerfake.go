// Package brokerfake is a contract fake of the MCP broker runtime
// (internal/adapter/mcpbroker.Runtime) for the session server's tests: a static
// catalogue with no connector, storage, authorization or enrollment backend,
// behind the lifecycle rules of the internal/mcpbroker contract that the
// server relies on.
//
// It imports neither the server nor the broker adapter, so the server's
// white-box tests and the root integration package can both use it, and it
// moves with the server when the server leaves the root module. Like
// servertest, it is for tests only and not covered by the module's
// compatibility promise. internal/serverintegration runs one table of
// lifecycle steps against this fake and against the real broker runtime, so
// the two cannot drift apart unnoticed.
package brokerfake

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

// ErrEnrollmentUnsupported is what an Attachment answers to
// BeginWorkspaceEnrollment: like a broker runtime compiled with no enrollment
// backends, it has nothing to enrol.
var ErrEnrollmentUnsupported = errors.New("brokerfake: workspace enrollment is unsupported")

// Compile-time proof that the fake implements the MCP broker contract the
// server's Config.MCPBroker takes, including the optional completed-enrollment
// report the Service type-asserts.
var (
	_ brokercontract.Service                       = (*Runtime)(nil)
	_ brokercontract.Attachment                    = (*Attachment)(nil)
	_ brokercontract.CompletedEnrollmentAttachment = (*Attachment)(nil)
)

// Caller answers a call to one of the fake's tools.
type Caller func(ctx context.Context, id session.SessionID, backend string, call session.ToolCall) (session.ToolResult, error)

// Route is one tool of the fake's static catalogue.
type Route struct {
	// Backend names the MCP server the tool belongs to; Caller receives it.
	Backend string
	// Spec is the tool's model-facing specification.
	Spec tool.ToolSpec
	// ReadOnly is what the tool's ReadOnly reports.
	ReadOnly bool
}

// Runtime is the fake broker runtime. It follows the contract's lifecycle
// rules the server relies on: logical sessions keyed by the session ID, one
// binding per incarnation and per runtime, a private creation that a peer
// attachment publishes and that Abort rolls back, handles that Close
// independently and join their calls in flight, DeleteSession that
// invalidates every handle of the incarnation and cancels its calls, and
// Close that ends the runtime and every logical session.
type Runtime struct {
	routes []Route
	caller Caller
	// instance tells this runtime's bindings from another's: a restarted
	// broker never reissues a binding of the one it replaces.
	instance int64

	mu       sync.Mutex
	closed   bool
	next     int
	sessions map[session.SessionID]*logicalSession
}

type logicalSession struct {
	id          session.SessionID
	generation  int
	provisional bool
	deleted     bool
	// ctx is the parent of every call's context under this incarnation;
	// deletion cancels it, as the real runtime cancels its operations.
	ctx    context.Context
	cancel context.CancelFunc
	// ops counts the tool calls in flight under this incarnation, guarded by
	// the runtime's mu; DeleteSession joins them.
	ops sync.WaitGroup
}

// New returns a fake runtime serving routes, whose calls caller answers. The
// caller's context is cancelled when the call's incarnation is deleted.
func New(routes []Route, caller Caller) *Runtime {
	return &Runtime{routes: routes, caller: caller, instance: instances.Add(1), sessions: make(map[session.SessionID]*logicalSession)}
}

// instances numbers the fake runtimes of this process.
var instances atomic.Int64

// CalendarRoutes is the one-tool catalogue the server's broker tests use: a
// read-only mcp__calendar__list on the calendar backend.
func CalendarRoutes() []Route {
	return []Route{{
		Backend:  "calendar",
		Spec:     tool.ToolSpec{Name: "mcp__calendar__list", Schema: json.RawMessage(`{"type":"object"}`)},
		ReadOnly: true,
	}}
}

// AttachSession implements brokercontract.Service.
func (r *Runtime) AttachSession(ctx context.Context, id session.SessionID) (brokercontract.Attachment, brokercontract.AttachOutcome, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if id == "" || !brokercontract.ValidLogicalSessionID(id) {
		return nil, "", fmt.Errorf("brokerfake: invalid session ID %q", id)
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
		ctx, cancel := context.WithCancel(context.Background())
		logical = &logicalSession{id: id, generation: r.next, provisional: true, ctx: ctx, cancel: cancel}
		r.sessions[id] = logical
		outcome = brokercontract.AttachCreated
	} else {
		// A peer's observation publishes a provisional creation.
		logical.provisional = false
	}
	return &Attachment{runtime: r, logical: logical, creator: !exists}, outcome, nil
}

// DeleteSession implements brokercontract.Service.
func (r *Runtime) DeleteSession(ctx context.Context, id session.SessionID) (brokercontract.DeleteOutcome, error) {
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
	logical.markDeleted()
	delete(r.sessions, id)
	r.mu.Unlock()
	return brokercontract.DeleteDeleted, join(ctx, &logical.ops)
}

// join waits for group, or returns ctx's error first.
func join(ctx context.Context, group *sync.WaitGroup) error {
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
func (r *Runtime) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	for id, logical := range r.sessions {
		logical.markDeleted()
		delete(r.sessions, id)
	}
	return nil
}

// markDeleted ends the incarnation and cancels its calls; the runtime's mu is
// held.
func (l *logicalSession) markDeleted() {
	l.deleted = true
	l.provisional = false
	l.cancel()
}

// available reports whether logical is still this runtime's live incarnation.
func (r *Runtime) available(logical *logicalSession) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.closed && !logical.deleted && r.sessions[logical.id] == logical
}

// Attachment is the handle Runtime.AttachSession returns.
type Attachment struct {
	runtime *Runtime
	logical *logicalSession
	creator bool

	mu      sync.Mutex
	closed  bool
	settled bool
	// ops counts the tool calls in flight through this handle; Close and
	// Abort join them.
	ops sync.WaitGroup
}

// begin registers a tool call through this handle, refused once the handle
// is closed or its incarnation is gone. The returned context ends with
// parent or with the incarnation; the returned func ends the call.
func (a *Attachment) begin(parent context.Context) (context.Context, func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, nil, brokercontract.ErrAttachmentClosed
	}
	r := a.runtime
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || a.logical.deleted || r.sessions[a.logical.id] != a.logical {
		return nil, nil, brokercontract.ErrStateUnavailable
	}
	a.ops.Add(1)
	a.logical.ops.Add(1)
	logical := a.logical
	ctx, cancel := context.WithCancel(logical.ctx)
	stop := context.AfterFunc(parent, cancel)
	return ctx, func() {
		stop()
		cancel()
		logical.ops.Done()
		a.ops.Done()
	}, nil
}

// Commit publishes a private creation; on a reattached handle it only checks
// the incarnation is still live. It is idempotent.
func (a *Attachment) Commit(ctx context.Context) error {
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
func (a *Attachment) Abort(ctx context.Context) error {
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
			a.logical.markDeleted()
		}
		r.mu.Unlock()
	}
	a.mu.Unlock()
	return join(ctx, &a.ops)
}

// Binding is the opaque identity of this logical-session incarnation.
func (a *Attachment) Binding() session.ExternalBinding {
	return session.ExternalBinding(fmt.Sprintf("fake-broker-%d.%d", a.runtime.instance, a.logical.generation))
}

// Tools returns the static catalogue, bound to this handle.
func (a *Attachment) Tools() []tool.Tool {
	tools := make([]tool.Tool, 0, len(a.runtime.routes))
	for _, route := range a.runtime.routes {
		tools = append(tools, &sessionTool{attachment: a, route: route})
	}
	return tools
}

// CallMcpWithQueryTool returns nil: the fake has no query routes.
func (*Attachment) CallMcpWithQueryTool() tool.Tool { return nil }

// Close releases this handle only, joining the calls already in flight
// through it; a second call reports CloseAlreadyClosed.
func (a *Attachment) Close(ctx context.Context) (brokercontract.CloseOutcome, error) {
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
	return brokercontract.CloseClosed, join(ctx, &a.ops)
}

// operational reports the error an operation through this handle meets, if any.
func (a *Attachment) operational() error {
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
func (a *Attachment) PrepareGrantedAuthorization(context.Context, session.PendingAuthorization) (brokercontract.GrantedAuthorization, error) {
	if err := a.operational(); err != nil {
		return brokercontract.GrantedAuthorization{}, err
	}
	return brokercontract.GrantedAuthorization{}, brokercontract.ErrAuthorizationNotFound
}

// PresentAuthorization reports the authorization as unknown to this session.
func (a *Attachment) PresentAuthorization(context.Context, session.ExternalAuthorization) (string, error) {
	if err := a.operational(); err != nil {
		return "", err
	}
	return "", brokercontract.ErrAuthorizationNotFound
}

// AuthorizationStatus reports the authorization as unknown to this session.
func (a *Attachment) AuthorizationStatus(context.Context, session.ExternalAuthorization) (session.AuthorizationStatus, error) {
	if err := a.operational(); err != nil {
		return "", err
	}
	return "", brokercontract.ErrAuthorizationNotFound
}

// CancelAuthorization reports the authorization as unknown to this session.
func (a *Attachment) CancelAuthorization(context.Context, session.ExternalAuthorization) (brokercontract.CancelOutcome, error) {
	if err := a.operational(); err != nil {
		return "", err
	}
	return "", brokercontract.ErrAuthorizationNotFound
}

// ResetWorkspaceEnrollment has no completed enrollment to withdraw.
func (a *Attachment) ResetWorkspaceEnrollment(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.operational()
}

// BeginWorkspaceEnrollment is unsupported: the fake has no enrollment backend.
func (a *Attachment) BeginWorkspaceEnrollment(ctx context.Context) (brokercontract.WorkspaceEnrollmentPresentation, error) {
	if err := ctx.Err(); err != nil {
		return brokercontract.WorkspaceEnrollmentPresentation{}, err
	}
	if err := a.operational(); err != nil {
		return brokercontract.WorkspaceEnrollmentPresentation{}, err
	}
	return brokercontract.WorkspaceEnrollmentPresentation{}, ErrEnrollmentUnsupported
}

// ObserveWorkspaceEnrollment finds no transaction under ref: like the real
// runtime, it reports the enrollment's state as lost.
func (a *Attachment) ObserveWorkspaceEnrollment(ctx context.Context, ref brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return a.unknownEnrollment(ctx, ref, brokercontract.ErrStateUnavailable)
}

// CancelWorkspaceEnrollment finds no transaction under ref to cancel.
func (a *Attachment) CancelWorkspaceEnrollment(ctx context.Context, ref brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return a.unknownEnrollment(ctx, ref, brokercontract.ErrAuthorizationNotFound)
}

func (a *Attachment) unknownEnrollment(ctx context.Context, ref brokercontract.WorkspaceEnrollmentRef, unknown error) (brokercontract.WorkspaceEnrollmentResult, error) {
	if err := ctx.Err(); err != nil {
		return brokercontract.WorkspaceEnrollmentResult{}, err
	}
	if err := a.operational(); err != nil {
		return brokercontract.WorkspaceEnrollmentResult{}, err
	}
	if !ref.Valid() {
		return brokercontract.WorkspaceEnrollmentResult{}, errors.New("brokerfake: invalid workspace enrollment reference")
	}
	return brokercontract.WorkspaceEnrollmentResult{}, unknown
}

// CompletedWorkspaceCatalogue implements
// brokercontract.CompletedEnrollmentAttachment: the fake never completes an
// enrollment.
func (*Attachment) CompletedWorkspaceCatalogue() (brokercontract.WorkspaceCatalogue, bool) {
	return nil, false
}

// sessionTool is one catalogue route bound to an attachment.
type sessionTool struct {
	attachment *Attachment
	route      Route
}

func (t *sessionTool) Spec() tool.ToolSpec {
	spec := t.route.Spec
	spec.Schema = slices.Clone(spec.Schema)
	return spec
}

func (t *sessionTool) ReadOnly() bool { return t.route.ReadOnly }

// Execute answers through the runtime's caller while the handle and its
// incarnation are live.
func (t *sessionTool) Execute(parent context.Context, call session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	ctx, done, err := t.attachment.begin(parent)
	if err != nil {
		return session.ToolResult{}, err
	}
	defer done()
	if call.Name != t.route.Spec.Name {
		return session.NewToolError(call.ID, "broker tool call does not match wrapper"), nil
	}
	result, err := t.attachment.runtime.caller(ctx, t.attachment.logical.id, t.route.Backend, call)
	result.CallID = call.ID
	return result, err
}
