// Package brokerfake is a contract fake of the MCP broker runtime
// (internal/adapter/mcpbroker.Runtime) for the session server's tests: a static
// catalogue with no connector, storage, authorization or enrollment backend,
// behind the lifecycle rules of the serverkit/mcpbroker contract that the
// server relies on.
//
// It imports neither the server nor the broker adapter, so the server's
// white-box tests and the root integration package can both use it, and it
// moves with the server when the server leaves the root module. Like
// servertest, it is for tests only and not covered by the module's
// compatibility promise; only test files may import it (depguard).
// internal/serverintegration runs one table of lifecycle steps against this
// fake and against the real broker runtime, so the two cannot drift apart
// unnoticed.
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
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

// errEnrollmentUnsupported is what an attachment answers to
// BeginWorkspaceEnrollment: like a broker runtime compiled with no enrollment
// backends, it has nothing to enrol.
var errEnrollmentUnsupported = errors.New("brokerfake: workspace enrollment is unsupported")

// Compile-time proof that the fake implements the MCP broker contract the
// server's Config.MCPBroker takes, including the optional completed-enrollment
// report the Service type-asserts.
var (
	_ brokercontract.Service                       = (*Runtime)(nil)
	_ brokercontract.Attachment                    = (*attachment)(nil)
	_ brokercontract.CompletedEnrollmentAttachment = (*attachment)(nil)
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
// invalidates every handle of the incarnation, cancels its calls and joins
// them, and Close that ends the runtime and every logical session without
// waiting.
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

// logicalSession is one incarnation of a logical session. Its fields after
// generation are guarded by the runtime's mu.
type logicalSession struct {
	id         session.SessionID
	generation int
	// ctx is the parent of every call's context under this incarnation;
	// deletion cancels it, as the real runtime cancels its operations.
	ctx    context.Context
	cancel context.CancelFunc

	provisional bool
	deleted     bool
	// calls counts the tool calls in flight under this incarnation; drained
	// is closed when it falls back to zero. DeleteSession joins them.
	calls   int
	drained chan struct{}
}

// New returns a fake runtime serving copies of routes, whose calls caller
// answers. The caller's context is cancelled when the call's incarnation is
// deleted.
func New(routes []Route, caller Caller) *Runtime {
	owned := slices.Clone(routes)
	for i := range owned {
		owned[i].Spec.Schema = slices.Clone(owned[i].Spec.Schema)
	}
	return &Runtime{routes: owned, caller: caller, instance: instances.Add(1), sessions: make(map[session.SessionID]*logicalSession)}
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
	return &attachment{runtime: r, logical: logical, creator: !exists}, outcome, nil
}

// DeleteSession implements brokercontract.Service: it ends the incarnation,
// cancels its calls in flight and waits for them, or for ctx.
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
	drained := logical.drained
	r.mu.Unlock()
	return brokercontract.DeleteDeleted, waitDrained(ctx, drained)
}

// waitDrained waits until drained is closed, or returns ctx's error first. A
// nil channel means nothing was in flight. It starts no goroutine.
func waitDrained(ctx context.Context, drained <-chan struct{}) error {
	if drained == nil {
		return nil
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close ends the runtime: every logical session is deleted, its calls are
// cancelled, and later attachments are refused. Like a bare broker runtime it
// does not wait for calls in flight.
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

// liveLocked reports whether logical is still this runtime's live
// incarnation; the runtime's mu is held.
func (r *Runtime) liveLocked(logical *logicalSession) bool {
	return !r.closed && !logical.deleted && r.sessions[logical.id] == logical
}

// attachment is the handle Runtime.AttachSession returns.
type attachment struct {
	runtime *Runtime
	logical *logicalSession
	creator bool

	mu      sync.Mutex
	closed  bool
	settled bool
	// calls counts the tool calls in flight through this handle; drained is
	// closed when it falls back to zero. Close and Abort join them.
	calls   int
	drained chan struct{}
}

// begin registers a tool call through this handle. It is refused when parent
// is already done, the handle is closed or its incarnation is gone. The
// returned context ends with parent or with the incarnation; the returned
// func ends the call.
func (a *attachment) begin(parent context.Context) (context.Context, func(), error) {
	if err := parent.Err(); err != nil {
		return nil, nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, nil, brokercontract.ErrAttachmentClosed
	}
	r := a.runtime
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.liveLocked(a.logical) {
		return nil, nil, brokercontract.ErrStateUnavailable
	}
	if a.calls == 0 {
		a.drained = make(chan struct{})
	}
	a.calls++
	logical := a.logical
	if logical.calls == 0 {
		logical.drained = make(chan struct{})
	}
	logical.calls++
	ctx, cancel := context.WithCancel(logical.ctx)
	stop := context.AfterFunc(parent, cancel)
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			stop()
			cancel()
			r.mu.Lock()
			logical.calls--
			if logical.calls == 0 {
				close(logical.drained)
				logical.drained = nil
			}
			r.mu.Unlock()
			a.mu.Lock()
			a.calls--
			if a.calls == 0 {
				close(a.drained)
				a.drained = nil
			}
			a.mu.Unlock()
		})
	}, nil
}

// Commit publishes a private creation; on a reattached handle it only checks
// the incarnation is still live. It is idempotent.
func (a *attachment) Commit(ctx context.Context) error {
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
	live := r.liveLocked(a.logical)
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

// Abort closes the handle, rolls back a creation no peer has observed
// (cancelling its calls), and joins the calls in flight through it.
func (a *attachment) Abort(ctx context.Context) error {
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
	drained := a.drained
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
	return waitDrained(ctx, drained)
}

// Binding is the opaque identity of this logical-session incarnation.
func (a *attachment) Binding() session.ExternalBinding {
	return session.ExternalBinding(fmt.Sprintf("fake-broker-%d.%d", a.runtime.instance, a.logical.generation))
}

// Tools returns the static catalogue, bound to this handle.
func (a *attachment) Tools() []tool.Tool {
	tools := make([]tool.Tool, 0, len(a.runtime.routes))
	for _, route := range a.runtime.routes {
		tools = append(tools, &sessionTool{attachment: a, route: route})
	}
	return tools
}

// CallMcpWithQueryTool returns nil: the fake has no query routes.
func (*attachment) CallMcpWithQueryTool() tool.Tool { return nil }

// Close releases this handle only, joining the calls already in flight
// through it; a second call reports CloseAlreadyClosed.
func (a *attachment) Close(ctx context.Context) (brokercontract.CloseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return brokercontract.CloseAlreadyClosed, nil
	}
	a.closed = true
	drained := a.drained
	a.mu.Unlock()
	return brokercontract.CloseClosed, waitDrained(ctx, drained)
}

// operational reports the error an operation through this handle meets, if any.
func (a *attachment) operational() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return brokercontract.ErrAttachmentClosed
	}
	r := a.runtime
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.liveLocked(a.logical) {
		return brokercontract.ErrStateUnavailable
	}
	return nil
}

// unknownAuthorization is the answer of every authorization method: the
// fake's routes need no authorization, so no transaction exists.
func (a *attachment) unknownAuthorization(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.operational(); err != nil {
		return err
	}
	return brokercontract.ErrAuthorizationNotFound
}

// PrepareGrantedAuthorization finds no granted authorization.
func (a *attachment) PrepareGrantedAuthorization(ctx context.Context, _ session.PendingAuthorization) (brokercontract.GrantedAuthorization, error) {
	return brokercontract.GrantedAuthorization{}, a.unknownAuthorization(ctx)
}

// PresentAuthorization reports the authorization as unknown to this session.
func (a *attachment) PresentAuthorization(ctx context.Context, _ session.ExternalAuthorization) (string, error) {
	return "", a.unknownAuthorization(ctx)
}

// AuthorizationStatus reports the authorization as unknown to this session.
func (a *attachment) AuthorizationStatus(ctx context.Context, _ session.ExternalAuthorization) (session.AuthorizationStatus, error) {
	return "", a.unknownAuthorization(ctx)
}

// CancelAuthorization reports the authorization as unknown to this session.
func (a *attachment) CancelAuthorization(ctx context.Context, _ session.ExternalAuthorization) (brokercontract.CancelOutcome, error) {
	return "", a.unknownAuthorization(ctx)
}

// ResetWorkspaceEnrollment has no completed enrollment to withdraw.
func (a *attachment) ResetWorkspaceEnrollment(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.operational()
}

// BeginWorkspaceEnrollment is unsupported: the fake has no enrollment backend.
func (a *attachment) BeginWorkspaceEnrollment(ctx context.Context) (brokercontract.WorkspaceEnrollmentPresentation, error) {
	if err := ctx.Err(); err != nil {
		return brokercontract.WorkspaceEnrollmentPresentation{}, err
	}
	if err := a.operational(); err != nil {
		return brokercontract.WorkspaceEnrollmentPresentation{}, err
	}
	return brokercontract.WorkspaceEnrollmentPresentation{}, errEnrollmentUnsupported
}

// ObserveWorkspaceEnrollment finds no transaction under ref: like the real
// runtime, it reports the enrollment's state as lost.
func (a *attachment) ObserveWorkspaceEnrollment(ctx context.Context, ref brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return brokercontract.WorkspaceEnrollmentResult{}, a.unknownEnrollment(ctx, ref, brokercontract.ErrStateUnavailable)
}

// CancelWorkspaceEnrollment finds no transaction under ref to cancel.
func (a *attachment) CancelWorkspaceEnrollment(ctx context.Context, ref brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return brokercontract.WorkspaceEnrollmentResult{}, a.unknownEnrollment(ctx, ref, brokercontract.ErrAuthorizationNotFound)
}

func (a *attachment) unknownEnrollment(ctx context.Context, ref brokercontract.WorkspaceEnrollmentRef, unknown error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.operational(); err != nil {
		return err
	}
	if !ref.Valid() {
		return errors.New("brokerfake: invalid workspace enrollment reference")
	}
	return unknown
}

// CompletedWorkspaceCatalogue implements
// brokercontract.CompletedEnrollmentAttachment: the fake never completes an
// enrollment.
func (*attachment) CompletedWorkspaceCatalogue() (brokercontract.WorkspaceCatalogue, bool) {
	return nil, false
}

// sessionTool is one catalogue route bound to an attachment.
type sessionTool struct {
	attachment *attachment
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
