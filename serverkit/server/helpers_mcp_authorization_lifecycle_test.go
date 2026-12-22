package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	brokercontract "github.com/stacklok/mecatl/serverkit/mcpbroker"
)

type lifecycleTool struct {
	calls  atomic.Int32
	schema json.RawMessage
	// hold, when set, runs inside Execute with the run context, so a test can
	// hold a continuation in flight and observe whether it gets cancelled.
	hold func(context.Context)
}

func (t *lifecycleTool) Spec() tool.ToolSpec {
	schema := t.schema
	if schema == nil {
		schema = json.RawMessage(`{"type":"object"}`)
	}
	return tool.ToolSpec{Name: "protected", Schema: schema}
}

func (*lifecycleTool) ReadOnly() bool { return false }

func (t *lifecycleTool) Execute(ctx context.Context, call session.ToolCall, _ tool.Environment) (session.ToolResult, error) {
	t.calls.Add(1)
	if t.hold != nil {
		t.hold(ctx)
	}
	return session.NewToolResult(call.ID, "protected mutation complete"), nil
}

type lifecycleAllowPolicy struct{}

func (lifecycleAllowPolicy) Evaluate(context.Context, session.SessionID, session.PermissionMode, session.ToolCall, tool.WorkspaceReader) port.PermissionResult {
	return port.PermissionResult{Decision: governance.PermissionDecision{Effect: governance.Allow}}
}

func (lifecycleAllowPolicy) Learn(session.SessionID, session.ToolCall) {}

type lifecycleAttachment struct {
	binding            string
	tool               *lifecycleTool
	mu                 sync.Mutex
	status             session.AuthorizationStatus
	statusErr          error
	url                string
	statusHook         func()
	honorStatusContext bool
	cancelOutcome      brokercontract.CancelOutcome
	cancelErr          error
	refreshTools       []tool.Tool
	refreshCalls       int
	// refreshHook, when set, runs as a granted catalogue refresh starts,
	// without the attachment's lock held.
	refreshHook func()
	// argumentsErr is the scripted verdict PrepareGrantedAuthorization returns
	// for the parked call's arguments.
	argumentsErr error
}

func (*lifecycleAttachment) Commit(context.Context) error { return nil }

func (*lifecycleAttachment) Abort(context.Context) error { return nil }

func (a *lifecycleAttachment) Binding() session.ExternalBinding {
	return session.ExternalBinding(a.binding)
}

func (a *lifecycleAttachment) Tools() []tool.Tool { return []tool.Tool{a.tool} }

func (a *lifecycleAttachment) RefreshGrantedAuthorizationCatalogue(context.Context, session.ExternalAuthorization) ([]tool.Tool, error) {
	a.mu.Lock()
	hook := a.refreshHook
	a.mu.Unlock()
	if hook != nil {
		hook()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refreshCalls++
	if a.refreshTools != nil {
		return append([]tool.Tool(nil), a.refreshTools...), nil
	}
	return []tool.Tool{a.tool}, nil
}

func (a *lifecycleAttachment) PresentAuthorization(context.Context, session.ExternalAuthorization) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status != session.AuthorizationPending {
		return "", brokercontract.ErrAuthorizationNotFound
	}
	return a.url, nil
}

func (a *lifecycleAttachment) AuthorizationStatus(ctx context.Context, _ session.ExternalAuthorization) (session.AuthorizationStatus, error) {
	if a.honorStatusContext {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.statusHook != nil {
		a.statusHook()
	}
	return a.status, a.statusErr
}

func (a *lifecycleAttachment) CancelAuthorization(context.Context, session.ExternalAuthorization) (brokercontract.CancelOutcome, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancelErr != nil {
		return "", a.cancelErr
	}
	if a.cancelOutcome != "" {
		return a.cancelOutcome, nil
	}
	if a.status == session.AuthorizationPending {
		a.status = session.AuthorizationCancelled
		return brokercontract.CancelCancelled, nil
	}
	if a.status == session.AuthorizationCancelled {
		return brokercontract.CancelAlreadyCancelled, nil
	}
	return brokercontract.CancelAlreadyResolved, nil
}

func (*lifecycleAttachment) Close(context.Context) (brokercontract.CloseOutcome, error) {
	return brokercontract.CloseClosed, nil
}

func (*lifecycleAttachment) CallMcpWithQueryTool() tool.Tool { return nil }

func (a *lifecycleAttachment) PrepareGrantedAuthorization(ctx context.Context, claimed session.PendingAuthorization) (brokercontract.GrantedAuthorization, error) {
	tools, err := a.RefreshGrantedAuthorizationCatalogue(ctx, claimed.Authorization)
	if err != nil {
		return brokercontract.GrantedAuthorization{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return brokercontract.GrantedAuthorization{Tools: tools, ArgumentsErr: a.argumentsErr}, nil
}

var errLifecycleEnrollmentUnsupported = errors.New("lifecycle fixture: workspace enrollment unsupported")

func (*lifecycleAttachment) ResetWorkspaceEnrollment(context.Context) error {
	return errLifecycleEnrollmentUnsupported
}

func (*lifecycleAttachment) BeginWorkspaceEnrollment(context.Context) (brokercontract.WorkspaceEnrollmentPresentation, error) {
	return brokercontract.WorkspaceEnrollmentPresentation{}, errLifecycleEnrollmentUnsupported
}

func (*lifecycleAttachment) ObserveWorkspaceEnrollment(context.Context, brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return brokercontract.WorkspaceEnrollmentResult{}, errLifecycleEnrollmentUnsupported
}

func (*lifecycleAttachment) CancelWorkspaceEnrollment(context.Context, brokercontract.WorkspaceEnrollmentRef) (brokercontract.WorkspaceEnrollmentResult, error) {
	return brokercontract.WorkspaceEnrollmentResult{}, errLifecycleEnrollmentUnsupported
}

type lifecycleBroker struct {
	attachment *lifecycleAttachment
	attachErr  error
}

func (b *lifecycleBroker) AttachSession(context.Context, session.SessionID) (brokercontract.Attachment, brokercontract.AttachOutcome, error) {
	if b.attachErr != nil {
		return nil, "", b.attachErr
	}
	return b.attachment, brokercontract.AttachReattached, nil
}

func (*lifecycleBroker) DeleteSession(context.Context, session.SessionID) (brokercontract.DeleteOutcome, error) {
	return brokercontract.DeleteDeleted, nil
}

type lifecycleProviderContextCapture struct {
	mu    sync.Mutex
	pairs [][2]session.SessionID
}

func (c *lifecycleProviderContextCapture) wrap(provider port.LLMProvider) port.LLMProvider {
	return lifecycleContextCapturingProvider{provider: provider, capture: c}
}

func (c *lifecycleProviderContextCapture) assertLast(t *testing.T, want session.SessionID) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pairs) == 0 || c.pairs[len(c.pairs)-1] != [2]session.SessionID{want, want} {
		t.Fatalf("provider correlation = %v, want final authoritative pair [%s %s]", c.pairs, want, want)
	}
}

type lifecycleContextCapturingProvider struct {
	provider port.LLMProvider
	capture  *lifecycleProviderContextCapture
}

func (p lifecycleContextCapturingProvider) Capabilities() port.ProviderCapabilities {
	return p.provider.Capabilities()
}

func (p lifecycleContextCapturingProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	active, _ := port.SessionIDFromContext(ctx)
	root, _ := port.RootSessionIDFromContext(ctx)
	p.capture.mu.Lock()
	p.capture.pairs = append(p.capture.pairs, [2]session.SessionID{active, root})
	p.capture.mu.Unlock()
	return p.provider.Stream(ctx, req)
}

type lifecycleFixture struct {
	svc             *Service
	store           *memstore.Store
	broker          *lifecycleBroker
	attach          *lifecycleAttachment
	pending         session.PendingAuthorization
	builtTools      *[][]string
	builtSpecs      *[][]MCPServerSpec
	providerContext *lifecycleProviderContextCapture
}

// lifecyclePlacementProvider reattaches only the local ref the fixture binds
// sessions to; any other ref (e.g. a test-corrupted "lost-remote" kind used to
// simulate an unreachable placement) fails, exercising the no-continuation
// terminal fallback path.
type lifecyclePlacementProvider struct{}

func (lifecyclePlacementProvider) Bind(context.Context, PlacementBindRequest) (PlacementBinding, error) {
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/repo", Revision: "in-tree-v1"}
	return PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, memfs.NewWorkspace("/repo"), memledger.New(), nil)}, nil
}

func (lifecyclePlacementProvider) Reattach(_ context.Context, req PlacementReattachRequest) (PlacementBinding, error) {
	if req.Ref.Kind != session.EnvKindLocal {
		return PlacementBinding{}, fmt.Errorf("lifecycle fixture: unsupported environment kind %q", req.Ref.Kind)
	}
	return PlacementBinding{Ref: req.Ref, Environment: tool.MustEnvironment(req.Ref, memfs.NewWorkspace(req.Ref.ID), memledger.New(), nil)}, nil
}

// newLifecycleFixture builds the fixture; each configure adjusts its Config
// before the Service is built.
func newLifecycleFixture(t *testing.T, status session.AuthorizationStatus, attachErr error, now func() time.Time, timer AuthorizationTimerFactory, configure ...func(*Config)) lifecycleFixture {
	t.Helper()
	return newLifecycleFixtureConfigured(t, status, attachErr, now, timer, session.ModeDefault, false, lifecycleAllowPolicy{}, configure, mockllm.TextTurn("continued"))
}

func newLifecycleFixtureWithTurns(t *testing.T, status session.AuthorizationStatus, attachErr error, now func() time.Time, timer AuthorizationTimerFactory, turns ...mockllm.Turn) lifecycleFixture {
	t.Helper()
	return newLifecycleFixtureWithMode(t, status, attachErr, now, timer, session.ModeDefault, turns...)
}

func newLifecycleFixtureWithMode(t *testing.T, status session.AuthorizationStatus, attachErr error, now func() time.Time, timer AuthorizationTimerFactory, mode session.PermissionMode, turns ...mockllm.Turn) lifecycleFixture {
	return newLifecycleFixtureConfigured(t, status, attachErr, now, timer, mode, false, lifecycleAllowPolicy{}, nil, turns...)
}

func newInteractiveLifecycleFixtureWithMode(t *testing.T, status session.AuthorizationStatus, attachErr error, now func() time.Time, timer AuthorizationTimerFactory, mode session.PermissionMode, turns ...mockllm.Turn) lifecycleFixture {
	return newLifecycleFixtureConfigured(t, status, attachErr, now, timer, mode, true, lifecycleAllowPolicy{}, nil, turns...)
}

func newLifecycleFixtureWithPolicyTurns(t *testing.T, status session.AuthorizationStatus, attachErr error, now func() time.Time, timer AuthorizationTimerFactory, policy port.PermissionPolicy, turns ...mockllm.Turn) lifecycleFixture {
	t.Helper()
	return newLifecycleFixtureConfigured(t, status, attachErr, now, timer, session.ModeDefault, false, policy, nil, turns...)
}

func newLifecycleFixtureConfigured(t *testing.T, status session.AuthorizationStatus, attachErr error, now func() time.Time, timer AuthorizationTimerFactory, mode session.PermissionMode, interactive bool, policy port.PermissionPolicy, configure []func(*Config), turns ...mockllm.Turn) lifecycleFixture {
	t.Helper()
	store := memstore.New()
	mutation := &lifecycleTool{}
	attachment := &lifecycleAttachment{binding: "broker-binding", tool: mutation, status: status, url: "https://auth.example/authorize?state=live"}
	broker := &lifecycleBroker{attachment: attachment, attachErr: attachErr}
	providerContext := &lifecycleProviderContextCapture{}
	buildEngine := func(tools []tool.Tool) *agent.Engine {
		catalog := tool.NewCatalog()
		for _, one := range tools {
			catalog.MustRegister(one)
		}
		return agent.NewEngine(agent.Deps{LLM: providerContext.wrap(mockllm.New(turns...)), Catalog: catalog, Policy: policy, Store: store, Model: "mock", Interactive: interactive})
	}
	shared := buildEngine(nil)
	var builtTools [][]string
	var builtSpecs [][]MCPServerSpec
	cfg := Config{
		Engine: shared, Store: store, PlacementProvider: lifecyclePlacementProvider{}, PlacementScope: "test",
		MCPBroker: broker, Now: now, AuthorizationTimer: timer, Interactive: interactive,
	}
	// Avoid spelling the MCP config type in the fixture closure by assigning the
	// correctly typed factory separately.
	cfg.SessionEngine = func(_ context.Context, _ ProviderSelector, _ []MCPServerSpec, _ SessionProfile, _ string, mode session.PermissionMode) (SessionEngineResult, error) {
		return SessionEngineResult{Engine: buildEngine(nil), BuiltForMode: mode, Close: func() error { return nil }}, nil
	}
	cfg.SessionEngineWithTools = func(_ context.Context, _ ProviderSelector, specs []MCPServerSpec, _ SessionProfile, _ string, mode session.PermissionMode, tools []tool.Tool, _ []string) (SessionEngineResult, error) {
		names := make([]string, 0, len(tools))
		for _, candidate := range tools {
			names = append(names, candidate.Spec().Name)
		}
		builtTools = append(builtTools, names)
		builtSpecs = append(builtSpecs, specs)
		return SessionEngineResult{Engine: buildEngine(tools), BuiltForMode: mode, Close: func() error { return nil }}, nil
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	call := session.NewToolCall("protected-call", "protected", json.RawMessage(`{"value":1}`))
	deferred := session.NewToolCall("deferred-call", "later", json.RawMessage(`{}`))
	pending := session.PendingAuthorization{Authorization: session.ExternalAuthorization{ID: "authorization:1", DisplayName: "Calendar", Binding: "opaque-binding", ExpiresAt: now().Add(time.Hour)}, Call: call, Deferred: []session.ToolCall{deferred}}
	sess := session.New("authorization-session", mode, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/repo", Revision: "in-tree-v1"}, session.Limits{}, now())
	sess.ExternalBinding = session.ExternalBinding(attachment.binding)
	if err := sess.BeginTurn(); err != nil {
		t.Fatal(err)
	}
	if err := sess.RecordAssistant(session.NewAssistantMessage("", "", []session.ToolCall{call, deferred})); err != nil {
		t.Fatal(err)
	}
	if err := sess.PauseForAuthorization(pending); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	return lifecycleFixture{
		svc: svc, store: store, broker: broker, attach: attachment, pending: pending,
		builtTools: &builtTools, builtSpecs: &builtSpecs, providerContext: providerContext,
	}
}

func drainLifecycleRun(t *testing.T, svc *Service, result MCPAuthorizationResult) []session.Event {
	t.Helper()
	if result.Run == nil {
		return nil
	}
	var events []session.Event
	for ev := range result.Run.Events() {
		events = append(events, ev)
	}
	svc.FinishRun("authorization-session", result.Run)
	return events
}

type lifecycleParkingTool struct {
	*lifecycleTool
	authorization session.ExternalAuthorization
}

func (t *lifecycleParkingTool) RequestAuthorization(context.Context, session.ToolCall) (session.ExternalAuthorization, bool, error) {
	return t.authorization, true, nil
}

func (*lifecycleParkingTool) AbortAuthorization(context.Context, session.ExternalAuthorization) error {
	return nil
}
