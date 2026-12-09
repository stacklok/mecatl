package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// reuseFixture is an enrollment service whose engine factory records the
// tools of each build.
type reuseFixture struct {
	svc    *Service
	broker *enrollmentBroker
	id     session.SessionID
	mu     sync.Mutex
	builds [][]string
	// collide makes a build that has broker tools report a non-broker
	// registration of the same name.
	collide atomic.Bool
}

func (f *reuseFixture) lastBuild(t *testing.T) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.builds) == 0 {
		t.Fatal("no engine was built")
	}
	return f.builds[len(f.builds)-1]
}

func newReuseFixture(t *testing.T) *reuseFixture {
	t.Helper()
	return newReuseFixtureWithStore(t, memstore.New())
}

func newReuseFixtureWithStore(t *testing.T, store port.SessionStore) *reuseFixture {
	t.Helper()
	f := &reuseFixture{}
	svc, broker, created := newWorkspaceEnrollmentServiceWithStore(t, false, store, func(cfg *Config) {
		cfg.SessionEngine = func(context.Context, ProviderSelector, []mcp.ServerConfig, SessionProfile, string, session.PermissionMode) (SessionEngineResult, error) {
			return brokerEngineResult(), nil
		}
		cfg.SessionEngineWithTools = func(_ context.Context, _ ProviderSelector, _ []mcp.ServerConfig, _ SessionProfile, _ string, _ session.PermissionMode, tools []tool.Tool, _ []string) (SessionEngineResult, error) {
			f.mu.Lock()
			f.builds = append(f.builds, toolNames(tools))
			f.mu.Unlock()
			result := brokerEngineResultWithTools(tools)
			if f.collide.Load() && len(tools) > 0 {
				result.NonBrokerRegistrationKeys = []string{"mcp__calendar__list"}
			}
			return result, nil
		}
	})
	f.svc, f.broker, f.id = svc, broker, created.ID
	return f
}

// complete enrolls the fixture's session: the catalogue of one gateway tool.
func (f *reuseFixture) complete(t *testing.T) brokercontract.WorkspaceEnrollmentRef {
	t.Helper()
	started, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	catalogue, err := brokercontract.NewWorkspaceCatalogue(started.Ref, []tool.Tool{enrollmentTool{name: "mcp__calendar__list"}})
	if err != nil {
		t.Fatal(err)
	}
	f.broker.attachment.mu.Lock()
	f.broker.attachment.result = brokercontract.WorkspaceEnrollmentResult{Ref: started.Ref, Status: brokercontract.WorkspaceEnrollmentConnected, Catalogue: catalogue}
	f.broker.attachment.completed = catalogue
	f.broker.attachment.mu.Unlock()
	got, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil || got.Status != brokercontract.WorkspaceEnrollmentConnected {
		t.Fatalf("complete = %+v, %v", got, err)
	}
	return started.Ref
}

// reload closes the session's local state and rebuilds it as a same-process
// reload does.
func (f *reuseFixture) reload(t *testing.T) {
	t.Helper()
	f.svc.closeSessionLocal(f.id)
	sess, err := f.svc.cfg.Store.Load(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.rehydrateSession(t.Context(), sess); err != nil {
		t.Fatalf("rehydrate: %v", err)
	}
}

func (f *reuseFixture) attached() bool {
	f.svc.mu.Lock()
	defer f.svc.mu.Unlock()
	return f.svc.brokerAttachments[f.id] != nil
}

func TestRehydrateKeepsTheCompletedCatalogue(t *testing.T) {
	f := newReuseFixture(t)
	f.complete(t)
	begins, observes, _ := enrollmentCallCounts(f.broker.attachment)

	f.reload(t)

	if got := f.lastBuild(t); !slices.Equal(got, []string{"mcp__calendar__list"}) {
		t.Fatalf("rebuilt tools = %v, want the completed catalogue", got)
	}
	if !f.attached() {
		t.Fatal("the rebuilt session's attachment was not committed")
	}
	if b, o, _ := enrollmentCallCounts(f.broker.attachment); b != begins || o != observes {
		t.Fatalf("rehydration listed again: begin %d->%d, observe %d->%d", begins, b, observes, o)
	}
}

func TestRehydrateRestoresNothingAfterAnEnrollmentReset(t *testing.T) {
	f := newReuseFixture(t)
	f.complete(t)
	if err := f.broker.attachment.ResetWorkspaceEnrollment(t.Context()); err != nil {
		t.Fatal(err)
	}

	f.reload(t)

	if got := f.lastBuild(t); len(got) != 0 {
		t.Fatalf("rebuilt tools = %v, want none after a reset", got)
	}
	if f.attached() {
		t.Fatal("an attachment was kept though nothing was restored")
	}
}

func TestRehydrateRestoresNothingWhenTheRecordedKeysDiffer(t *testing.T) {
	f := newReuseFixture(t)
	f.complete(t)
	sess, err := f.svc.cfg.Store.Load(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	other, err := brokercontract.NewWorkspaceCatalogue(brokercontract.WorkspaceEnrollmentRef{ID: "other", RequiredServices: 1, ExpiresAt: sess.CreatedAt.AddDate(1, 0, 0)}, []tool.Tool{enrollmentTool{name: "mcp__other__tool"}})
	if err != nil {
		t.Fatal(err)
	}
	f.broker.attachment.mu.Lock()
	f.broker.attachment.completed = other
	f.broker.attachment.mu.Unlock()

	f.reload(t)

	if got := f.lastBuild(t); len(got) != 0 {
		t.Fatalf("rebuilt tools = %v, want none for a catalogue the session did not record", got)
	}
	if f.attached() {
		t.Fatal("an attachment was kept though nothing was restored")
	}
}

// A pending record means the completed catalogue is not the session's current
// enrollment, even when its names equal the recorded keys.
func TestRehydrateRestoresNothingWhileAnEnrollmentIsPending(t *testing.T) {
	store := memstore.New()
	f := newReuseFixtureWithStore(t, store)
	ref := f.complete(t)
	sess, err := store.Load(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.BeginWorkspaceEnrollment(pendingEnrollment(ref)); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(t.Context(), sess); err != nil {
		t.Fatal(err)
	}

	f.reload(t)

	if got := f.lastBuild(t); len(got) != 0 {
		t.Fatalf("rebuilt tools = %v, want none while an enrollment is pending", got)
	}
	if f.attached() {
		t.Fatal("an attachment was kept though nothing was restored")
	}
}

// After a restore that hit a collision, connect rebuilds over the completed
// catalogue once the collision is gone, and records that the engine has it.
func TestConnectRebuildsOverTheCompletedCatalogueOnceTheCollisionIsGone(t *testing.T) {
	f := newReuseFixture(t)
	ref := f.complete(t)
	f.collide.Store(true)
	f.reload(t)
	f.collide.Store(false)

	got, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil || got.Status != brokercontract.WorkspaceEnrollmentConnected || got.Ref != ref {
		t.Fatalf("connect = %+v, %v", got, err)
	}
	if built := f.lastBuild(t); !slices.Equal(built, []string{"mcp__calendar__list"}) {
		t.Fatalf("rebuilt tools = %v, want the completed catalogue", built)
	}
	f.mu.Lock()
	builds := len(f.builds)
	f.mu.Unlock()
	if _, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.builds) != builds {
		t.Fatal("a second connect rebuilt: the completed ref was not recorded")
	}
}

// sessionSaveFailStore fails every Save once fail is set.
type sessionSaveFailStore struct {
	port.SessionStore
	fail atomic.Bool
}

func (s *sessionSaveFailStore) Save(ctx context.Context, sess *session.Session) error {
	if s.fail.Load() {
		return errors.New("disk full")
	}
	return s.SessionStore.Save(ctx, sess)
}

func (f *reuseFixture) brokerHoldsCompleted() bool {
	_, held := f.broker.attachment.CompletedWorkspaceCatalogue()
	return held
}

// A completion whose save fails leaves the pending record stored, so the broker
// keeps its catalogue: the next connect observes the same enrollment again and
// finishes without a new consent.
func TestFailedCompletionSaveKeepsTheBrokerCatalogueForTheNextConnect(t *testing.T) {
	store := &sessionSaveFailStore{SessionStore: memstore.New()}
	f := newReuseFixtureWithStore(t, store)
	started, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	catalogue, err := brokercontract.NewWorkspaceCatalogue(started.Ref, []tool.Tool{enrollmentTool{name: "mcp__calendar__list"}})
	if err != nil {
		t.Fatal(err)
	}
	f.broker.attachment.mu.Lock()
	f.broker.attachment.result = brokercontract.WorkspaceEnrollmentResult{Ref: started.Ref, Status: brokercontract.WorkspaceEnrollmentConnected, Catalogue: catalogue}
	f.broker.attachment.completed = catalogue
	f.broker.attachment.mu.Unlock()
	store.fail.Store(true)

	if _, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id); !errors.Is(err, ErrInternal) {
		t.Fatalf("connect = %v, want the persistence failure", err)
	}
	if !f.brokerHoldsCompleted() {
		t.Fatal("the broker dropped the catalogue the retried connect needs")
	}
	store.fail.Store(false)
	got, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil || got.Status != brokercontract.WorkspaceEnrollmentConnected {
		t.Fatalf("retried connect = %+v, %v", got, err)
	}
}

func TestCollisionOnCompletionResetsTheBrokerCatalogue(t *testing.T) {
	f := newReuseFixture(t)
	f.collide.Store(true)
	started, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	catalogue, err := brokercontract.NewWorkspaceCatalogue(started.Ref, []tool.Tool{enrollmentTool{name: "mcp__calendar__list"}})
	if err != nil {
		t.Fatal(err)
	}
	f.broker.attachment.mu.Lock()
	f.broker.attachment.result = brokercontract.WorkspaceEnrollmentResult{Ref: started.Ref, Status: brokercontract.WorkspaceEnrollmentConnected, Catalogue: catalogue}
	f.broker.attachment.completed = catalogue
	f.broker.attachment.mu.Unlock()

	_, err = f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	var collision *WorkspaceEnrollmentCollisionError
	if !errors.As(err, &collision) {
		t.Fatalf("connect = %v, want the registration collision", err)
	}
	if f.brokerHoldsCompleted() {
		t.Fatal("the broker kept the completed catalogue of an enrollment that failed")
	}
}

func TestConnectOnACompletedSessionWithoutMessagesAnswersConnected(t *testing.T) {
	f := newReuseFixture(t)
	ref := f.complete(t)
	begins, _, _ := enrollmentCallCounts(f.broker.attachment)
	f.mu.Lock()
	builds := len(f.builds)
	f.mu.Unlock()

	got, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != brokercontract.WorkspaceEnrollmentConnected || got.Ref != ref {
		t.Fatalf("connect = %+v, want connected with ref %+v", got, ref)
	}
	if b, _, _ := enrollmentCallCounts(f.broker.attachment); b != begins {
		t.Fatalf("connect began again: %d -> %d", begins, b)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.builds) != builds {
		t.Fatalf("connect rebuilt an engine that already had the catalogue")
	}
}

// After a reload whose restore hit a collision, the engine has no broker
// tools; connect must surface the collision, not answer "connected".
func TestConnectAfterAReloadThatHitACollisionSurfacesIt(t *testing.T) {
	f := newReuseFixture(t)
	f.complete(t)
	f.collide.Store(true)
	f.reload(t)
	if got := f.lastBuild(t); len(got) != 0 {
		t.Fatalf("fallback build tools = %v, want none", got)
	}
	_, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	var collision *WorkspaceEnrollmentCollisionError
	if !errors.As(err, &collision) {
		t.Fatalf("connect = %v, want the registration collision", err)
	}
}

// After a reload that restored the catalogue, connect answers connected.
func TestConnectAfterAReuseAnswersConnectedWithoutRebuilding(t *testing.T) {
	f := newReuseFixture(t)
	ref := f.complete(t)
	f.reload(t)
	f.mu.Lock()
	builds := len(f.builds)
	f.mu.Unlock()
	got, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil || got.Status != brokercontract.WorkspaceEnrollmentConnected || got.Ref != ref {
		t.Fatalf("connect = %+v, %v", got, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.builds) != builds {
		t.Fatal("connect rebuilt an engine already built over the catalogue")
	}
}

// Resume, /mcp-refresh, then polls of the pending enrollment: the identity
// broker session opens once, not on every poll.
func TestPendingPollsAfterASameProcessReloadOpenNothing(t *testing.T) {
	owner := &session.Principal{Issuer: "https://idp.example", Subject: "owner", GrantType: session.GrantTypeUser}
	identity := &findCountingBroker{Service: convertingBroker(t, &switchableAS1{})}
	svc, _, created := newWorkspaceEnrollmentServiceWithStore(t, true, memstore.New(), func(cfg *Config) {
		cfg.IdentityBroker, cfg.IdentityDefinitions, cfg.IdentityBrokerListings = identity, conformance.DefinitionRefs(), true
		cfg.SessionEngine = func(context.Context, ProviderSelector, []mcp.ServerConfig, SessionProfile, string, session.PermissionMode) (SessionEngineResult, error) {
			return brokerEngineResult(), nil
		}
	})
	if _, err := svc.ConnectWorkspaceServices(requestWithAccessToken(t, owner, "jti-1"), created.ID); err != nil {
		t.Fatal(err)
	}
	svc.closeSessionLocal(created.ID)
	sess, err := svc.cfg.Store.Load(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.rehydrateSession(requestWithAccessToken(t, owner, "jti-2"), sess); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ConnectWorkspaceServices(requestWithAccessToken(t, owner, "jti-3"), created.ID); err != nil {
		t.Fatal(err)
	}
	opens := identity.finds.Load()
	for i := range 3 {
		if _, err := svc.ConnectWorkspaceServices(requestWithAccessToken(t, owner, fmt.Sprintf("jti-poll-%d", i)), created.ID); err != nil {
			t.Fatal(err)
		}
	}
	if identity.finds.Load() != opens {
		t.Fatalf("polls opened the identity broker session %d times", identity.finds.Load()-opens)
	}
}

// restartedEnrollmentService is a second service process over store: a new MCP
// broker runtime, so the persisted binding can never match again.
func restartedEnrollmentService(t *testing.T, store *memstore.Store, configure func(*Config)) (*Service, *enrollmentBroker) {
	t.Helper()
	runtime := testBrokerRuntime(t)
	t.Cleanup(func() { _ = runtime.Close() })
	broker := &enrollmentBroker{Service: runtime}
	cfg := Config{
		Engine: brokerEngineResult().Engine, Store: store,
		PlacementProvider: brokerPlacementProvider{}, PlacementScope: "test",
		NewID: func() session.SessionID { return "workspace-enrollment-http" }, MCPBroker: broker,
		OwnershipEnforced: true,
		RootAuthority: func(session.SessionKind) session.Authority {
			return session.Authority{CapabilitySet: governance.CapabilitySet{Tools: []string{"mcp__calendar__list"}}, Provenance: "test"}
		},
		SessionEngineWithTools: func(_ context.Context, _ ProviderSelector, _ []mcp.ServerConfig, _ SessionProfile, _ string, _ session.PermissionMode, tools []tool.Tool, _ []string) (SessionEngineResult, error) {
			return brokerEngineResultWithTools(tools), nil
		},
	}
	configure(&cfg)
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	return svc, broker
}

// With a saved pending enrollment lost to a broker restart, the first connect
// opens the identity broker session before the rebind saves, and a poll of the
// live pending enrollment afterwards does not open one.
func TestConnectAfterRestartWithAPendingEnrollmentOpensTheIdentityBrokerSession(t *testing.T) {
	store := memstore.New()
	owner := &session.Principal{Issuer: "https://idp.example", Subject: "owner", GrantType: session.GrantTypeUser}
	configure := func(identity identitybroker.Service) func(*Config) {
		return func(cfg *Config) {
			cfg.IdentityBroker, cfg.IdentityDefinitions, cfg.IdentityBrokerListings = identity, conformance.DefinitionRefs(), true
		}
	}
	// Before the restart: an enrollment begun and left pending.
	identityA := convertingBroker(t, &switchableAS1{})
	svcA, _, created := newWorkspaceEnrollmentServiceWithStore(t, true, store, configure(identityA))
	if _, err := svcA.ConnectWorkspaceServices(requestWithAccessToken(t, owner, "jti-before"), created.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := store.Load(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, pending := stored.PendingWorkspaceEnrollment(); !pending {
		t.Fatal("precondition: no pending enrollment saved")
	}
	svcA.Close()

	// After it: a new broker process and a new identity broker session store.
	identityB := &findCountingBroker{Service: convertingBroker(t, &switchableAS1{})}
	presented := identityB.Service.(*presentingBroker)
	svcB, _ := restartedEnrollmentService(t, store, configure(identityB))
	got, err := svcB.ConnectWorkspaceServices(requestWithAccessToken(t, owner, "jti-after"), created.ID)
	if err != nil {
		t.Fatalf("first connect after the restart: %v", err)
	}
	if got.Status != brokercontract.WorkspaceEnrollmentPending || got.URL == "" {
		t.Fatalf("connect = %+v, want a new pending enrollment with its URL", got)
	}
	if presented.presented.Load() != 1 {
		t.Fatalf("the identity broker session opened presenting the request's token %d times, want once", presented.presented.Load())
	}

	opens := identityB.finds.Load()
	if _, err := svcB.ConnectWorkspaceServices(requestWithAccessToken(t, owner, "jti-poll"), created.ID); err != nil {
		t.Fatal(err)
	}
	if identityB.finds.Load() != opens {
		t.Fatal("polling the live pending enrollment opened an identity broker session")
	}
}

// The TUI holds a prompt on this refusal text, which it cannot import from the
// engine: cmd/mecatui/ui matches workspaceEnrollmentPendingMarker. This pins the
// text a real run answers with while an enrollment is pending.
func TestPromptWhileEnrollmentIsPendingIsRefusedWithTheTextTheTUIMatches(t *testing.T) {
	const marker = "while workspace enrollment is pending"
	f := newReuseFixture(t)
	if _, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id); err != nil {
		t.Fatal(err)
	}
	run, err := f.svc.StartRunContent(t.Context(), f.id, "hello", nil)
	if err != nil {
		t.Fatalf("the refusal must arrive as a run result, not a start error: %v", err)
	}
	var refusal string
	for ev := range run.Events() {
		if ev.Type == session.EvResult && ev.Result != nil {
			refusal = ev.Result.Error
		}
	}
	f.svc.FinishRun(f.id, run)
	if !strings.Contains(refusal, marker) {
		t.Fatalf("run result error = %q, want it to contain %q", refusal, marker)
	}
}

// The TUI answers a launch connect that the server refuses because the session
// has a run with the /mcp-refresh hint: cmd/mecatui/ui matches
// activeRunRefusalText. This pins the text a real run is answered with.
func TestConnectDuringARunIsRefusedWithTheTextTheTUIMatches(t *testing.T) {
	const marker = "session has an active run"
	f := newReuseFixture(t)
	run, err := f.svc.StartRunContent(t.Context(), f.id, "hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, connectErr := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	for range run.Events() {
	}
	f.svc.FinishRun(f.id, run)
	if !errors.Is(connectErr, ErrFailedPrecondition) || !strings.Contains(connectErr.Error(), marker) {
		t.Fatalf("connect during a run = %v, want FailedPrecondition containing %q", connectErr, marker)
	}
}

// publish makes the broker report the connected result and hold the completed
// catalogue of names for ref, as a real broker does once it publishes it.
func (f *reuseFixture) publish(t *testing.T, ref brokercontract.WorkspaceEnrollmentRef, names ...string) {
	t.Helper()
	tools := make([]tool.Tool, len(names))
	for i, name := range names {
		tools[i] = enrollmentTool{name: name}
	}
	catalogue, err := brokercontract.NewWorkspaceCatalogue(ref, tools)
	if err != nil {
		t.Fatal(err)
	}
	f.broker.attachment.mu.Lock()
	f.broker.attachment.brokerRules = true
	f.broker.attachment.result = brokercontract.WorkspaceEnrollmentResult{Ref: ref, Status: brokercontract.WorkspaceEnrollmentConnected, Catalogue: catalogue}
	f.broker.attachment.completed = catalogue
	f.broker.attachment.mu.Unlock()
}

// failSavedCompletion leaves the session with a pending record stored, the
// broker holding the completed catalogue, and a failed completion save.
func failSavedCompletion(t *testing.T) (*reuseFixture, *sessionSaveFailStore, brokercontract.WorkspaceEnrollmentRef) {
	t.Helper()
	store := &sessionSaveFailStore{SessionStore: memstore.New()}
	f := newReuseFixtureWithStore(t, store)
	started, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	f.publish(t, started.Ref, "mcp__calendar__list")
	store.fail.Store(true)
	if _, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id); !errors.Is(err, ErrInternal) {
		t.Fatalf("connect = %v, want the persistence failure", err)
	}
	store.fail.Store(false)
	return f, store, started.Ref
}

// The TUI turns a failed connect into a retry, which cancels first. The broker
// has no transaction left to cancel, so the cancel must still drop the
// catalogue of an enrollment the session records as cancelled.
func TestCancelAfterAFailedCompletionSaveResetsTheBrokerCatalogue(t *testing.T) {
	f, _, ref := failSavedCompletion(t)

	got, err := f.svc.CancelWorkspaceEnrollment(t.Context(), f.id, ref.ID)
	if err != nil || got.Status != brokercontract.WorkspaceEnrollmentCancelled {
		t.Fatalf("cancel = %+v, %v", got, err)
	}
	if f.brokerHoldsCompleted() {
		t.Fatal("the broker kept the catalogue of a cancelled enrollment")
	}
	f.reload(t)
	if built := f.lastBuild(t); len(built) != 0 {
		t.Fatalf("rebuilt tools = %v, want none for a cancelled enrollment", built)
	}
	if f.attached() {
		t.Fatal("an attachment was kept though nothing was restored")
	}
}

// With no messages the broker's begin does not reset, so a retry that left the
// catalogue in place would fail on every later attempt.
func TestRetryAfterAFailedCompletionSaveBeginsANewEnrollment(t *testing.T) {
	f, _, ref := failSavedCompletion(t)
	begins, _, _ := enrollmentCallCounts(f.broker.attachment)

	got, err := f.svc.RetryWorkspaceEnrollment(t.Context(), f.id, ref.ID)
	if err != nil {
		t.Fatalf("retry = %v, want a new enrollment", err)
	}
	if got.Status != brokercontract.WorkspaceEnrollmentPending {
		t.Fatalf("retry = %+v, want pending", got)
	}
	if b, _, _ := enrollmentCallCounts(f.broker.attachment); b != begins+1 {
		t.Fatalf("begin calls %d -> %d, want one more", begins, b)
	}
}

// A catalogue with a tool outside the session's ceiling is built but cannot be
// recorded; the enrollment settles as failed and the broker is reset so a
// retry can begin.
func TestFailedCompletionRecordResetsTheBrokerCatalogue(t *testing.T) {
	store := memstore.New()
	f := newReuseFixtureWithStore(t, store)
	started, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.Load(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	stored.Authority.Ceiling = &governance.CapabilitySet{Tools: []string{"mcp__calendar__list"}}
	if err := store.Save(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	f.publish(t, started.Ref, "mcp__outside__ceiling")

	if _, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id); !errors.Is(err, ErrFailedPrecondition) {
		t.Fatalf("connect = %v, want the completion failure", err)
	}
	if f.brokerHoldsCompleted() {
		t.Fatal("the broker kept the catalogue of an enrollment that failed")
	}
	got, err := f.svc.ConnectWorkspaceServices(t.Context(), f.id)
	if err != nil || got.Status != brokercontract.WorkspaceEnrollmentPending {
		t.Fatalf("connect after the failure = %+v, %v; want a new pending enrollment", got, err)
	}
}
