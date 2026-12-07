package server_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/team"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
)

var brokerAlice = &session.Principal{Issuer: "https://login.example.com", Subject: "alice-204", GrantType: session.GrantTypeUser}

// recordingBroker wraps the real broker, records every call, and can make
// every call fail as unavailable.
type recordingBroker struct {
	inner identitybroker.Service
	// verifier is the broker's in-process credential check, as AS-1 calls it.
	verifier identitybroker.CredentialVerifier

	mu        sync.Mutex
	opens     []identitybroker.OpenSessionRequest
	closes    []identitybroker.CloseSessionRequest
	registers []identitybroker.RegisterAgentRequest
	// delegations holds every ReportDelegation request.
	delegations []identitybroker.ReportDelegationRequest
	// opened holds the broker sessions OpenSession opened.
	opened []identitybroker.Session
	// runReports holds every ReportScheduleRun request.
	runReports []identitybroker.ReportScheduleRunRequest
	// beforeRunReport, when set, runs before each ReportScheduleRun reaches
	// the broker.
	beforeRunReport func(identitybroker.ReportScheduleRunRequest)
	// reportErr, when set, makes ReportDelegation fail with it.
	reportErr error
	// registered holds the registrations the broker accepted.
	registered  []identitybroker.RegisterAgentRequest
	unavailable bool
	// registerUnavailable makes only RegisterAgent fail as unavailable.
	registerUnavailable bool
	// beforeRegister, when set, runs before each RegisterAgent reaches the
	// broker.
	beforeRegister func(identitybroker.RegisterAgentRequest)
	// otherAgent makes RegisterAgent return another agent than registered.
	otherAgent bool
	// renamedAgent makes RegisterAgent return another well-formed agent, with
	// a credential naming it.
	renamedAgent bool
	// registerErr, when set, makes RegisterAgent fail with it.
	registerErr error
	// helperUnavailable makes only the registrations of helper agents, those
	// with a parent, fail as unavailable.
	helperUnavailable bool
	// editRegistration, when set, changes each registration RegisterAgent
	// returns.
	editRegistration func(*identitybroker.Registration)
	// openErr, when set, makes OpenSession fail with it.
	openErr error
	// afterOpen, when set, runs after each OpenSession the broker answered,
	// and beforeOpen before each reaches the broker.
	afterOpen, beforeOpen func(identitybroker.OpenSessionRequest)
	// beforeFind, when set, runs before each FindSession reaches the broker.
	beforeFind func(identitybroker.FindSessionRequest)
}

// newRecordingBroker wraps the real identity broker, so these tests exercise
// the implementation mecak8s runs, not the stand-in. opts configure it, such
// as identitybroker.WithAuthServer for session open to convert tokens.
func newRecordingBroker(opts ...identitybroker.Option) *recordingBroker {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	core, err := identitybroker.New(identitybroker.Config{
		TrustDomain:        "agents.example.com",
		Audience:           "https://broker.example.com",
		CredentialLifetime: 5 * time.Minute,
	}, conformance.Definitions(), key, opts...)
	if err != nil {
		panic(err)
	}
	return &recordingBroker{inner: identitybroker.NewInProcess(identitybroker.UnverifiedAuthenticator{Name: "mecak8s-test"}, core), verifier: core}
}

func (b *recordingBroker) down() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.unavailable {
		return identitybroker.NewError(identitybroker.CodeUnavailable, "", "test broker is down")
	}
	return nil
}

func (b *recordingBroker) setUnavailable(v bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.unavailable = v
}

func (b *recordingBroker) OpenSession(ctx context.Context, req identitybroker.OpenSessionRequest) (identitybroker.Session, error) {
	if err := b.down(); err != nil {
		return identitybroker.Session{}, err
	}
	b.mu.Lock()
	b.opens = append(b.opens, req)
	openErr, before, after := b.openErr, b.beforeOpen, b.afterOpen
	b.mu.Unlock()
	if before != nil {
		before(req)
	}
	if openErr != nil {
		return identitybroker.Session{}, openErr
	}
	opened, err := b.inner.OpenSession(ctx, req)
	if err == nil {
		b.mu.Lock()
		b.opened = append(b.opened, opened)
		b.mu.Unlock()
	}
	if after != nil {
		after(req)
	}
	return opened, err
}

// openedSessions returns the broker sessions opened so far, oldest first.
func (b *recordingBroker) openedSessions() []identitybroker.Session {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.opened)
}

func (b *recordingBroker) FindSession(ctx context.Context, req identitybroker.FindSessionRequest) (identitybroker.Session, bool, error) {
	if err := b.down(); err != nil {
		return identitybroker.Session{}, false, err
	}
	b.mu.Lock()
	hook := b.beforeFind
	b.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	return b.inner.FindSession(ctx, req)
}

func (b *recordingBroker) closeRequests() []identitybroker.CloseSessionRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]identitybroker.CloseSessionRequest(nil), b.closes...)
}

func (b *recordingBroker) CloseSession(ctx context.Context, req identitybroker.CloseSessionRequest) error {
	if err := b.down(); err != nil {
		return err
	}
	b.mu.Lock()
	b.closes = append(b.closes, req)
	b.mu.Unlock()
	return b.inner.CloseSession(ctx, req)
}

func (b *recordingBroker) RegisterAgent(ctx context.Context, req identitybroker.RegisterAgentRequest) (identitybroker.Registration, error) {
	if err := b.down(); err != nil {
		return identitybroker.Registration{}, err
	}
	b.mu.Lock()
	b.registers = append(b.registers, req)
	registerDown, hook, other, renamed := b.registerUnavailable, b.beforeRegister, b.otherAgent, b.renamedAgent
	registerErr, edit := b.registerErr, b.editRegistration
	helperDown := b.helperUnavailable && !req.Parent.IsZero()
	b.mu.Unlock()
	if registerDown || helperDown {
		return identitybroker.Registration{}, identitybroker.NewError(identitybroker.CodeUnavailable, "", "test broker cannot register")
	}
	if registerErr != nil {
		return identitybroker.Registration{}, registerErr
	}
	if hook != nil {
		hook(req)
	}
	reg, err := b.inner.RegisterAgent(ctx, req)
	if err == nil {
		b.mu.Lock()
		b.registered = append(b.registered, req)
		b.mu.Unlock()
	}
	if err == nil && other {
		reg.Agent.Subject += "-other"
	}
	if err == nil && renamed {
		reg.Agent.Subject = reg.Agent.Subject[:strings.LastIndex(reg.Agent.Subject, "/")+1] + "ag_aaaaaaaaaaaaaaaaaaaaaaaaaa"
		reg.Credential = server.UnsignedCredentialForTest(reg.Agent.Subject)
	}
	if err == nil && edit != nil {
		edit(&reg)
	}
	return reg, err
}

func (b *recordingBroker) registerRequests() []identitybroker.RegisterAgentRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]identitybroker.RegisterAgentRequest(nil), b.registers...)
}

func (b *recordingBroker) acceptedRegistrations() []identitybroker.RegisterAgentRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]identitybroker.RegisterAgentRequest(nil), b.registered...)
}

func (b *recordingBroker) set(f func(*recordingBroker)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(b)
}

func (b *recordingBroker) AuthorizeCall(ctx context.Context, req identitybroker.AuthorizeCallRequest) (identitybroker.Authorization, error) {
	return b.inner.AuthorizeCall(ctx, req)
}

func (b *recordingBroker) ReportCall(ctx context.Context, req identitybroker.ReportCallRequest) error {
	return b.inner.ReportCall(ctx, req)
}

func (b *recordingBroker) BeginScheduleSetup(ctx context.Context, req identitybroker.BeginScheduleSetupRequest) (identitybroker.ScheduleSetup, error) {
	return b.inner.BeginScheduleSetup(ctx, req)
}

func (b *recordingBroker) CompleteScheduleSetup(ctx context.Context, req identitybroker.CompleteScheduleSetupRequest) (identitybroker.CompletedScheduleSetup, error) {
	return b.inner.CompleteScheduleSetup(ctx, req)
}

func (b *recordingBroker) CancelScheduleSetup(ctx context.Context, req identitybroker.CancelScheduleSetupRequest) error {
	return b.inner.CancelScheduleSetup(ctx, req)
}

func (b *recordingBroker) RevokeSchedule(ctx context.Context, req identitybroker.RevokeScheduleRequest) error {
	return b.inner.RevokeSchedule(ctx, req)
}

func (b *recordingBroker) FindSchedule(ctx context.Context, req identitybroker.FindScheduleRequest) (identitybroker.ScheduleStatus, error) {
	return b.inner.FindSchedule(ctx, req)
}

func (b *recordingBroker) ReportScheduleRun(ctx context.Context, req identitybroker.ReportScheduleRunRequest) error {
	if err := b.down(); err != nil {
		return err
	}
	b.mu.Lock()
	b.runReports = append(b.runReports, req)
	before := b.beforeRunReport
	b.mu.Unlock()
	if before != nil {
		before(req)
	}
	return b.inner.ReportScheduleRun(ctx, req)
}

// scheduleRunReports returns the scheduled-run reports sent so far.
func (b *recordingBroker) scheduleRunReports() []identitybroker.ReportScheduleRunRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.runReports)
}

func (b *recordingBroker) ReportDelegation(ctx context.Context, req identitybroker.ReportDelegationRequest) error {
	if err := b.down(); err != nil {
		return err
	}
	b.mu.Lock()
	b.delegations = append(b.delegations, req)
	reportErr := b.reportErr
	b.mu.Unlock()
	if reportErr != nil {
		return reportErr
	}
	return b.inner.ReportDelegation(ctx, req)
}

func (b *recordingBroker) delegationRequests() []identitybroker.ReportDelegationRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.delegations)
}

func (b *recordingBroker) openCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.opens)
}

func (b *recordingBroker) openRequests() []identitybroker.OpenSessionRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]identitybroker.OpenSessionRequest(nil), b.opens...)
}

func (b *recordingBroker) closeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.closes)
}

// find returns the open broker session for host.
func (b *recordingBroker) find(t *testing.T, host session.SessionID) (identitybroker.Session, bool) {
	t.Helper()
	s, ok, err := b.inner.FindSession(context.Background(), identitybroker.FindSessionRequest{RootHostSessionID: string(host)})
	if err != nil {
		t.Fatalf("FindSession(%s): %v", host, err)
	}
	return s, ok
}

func newIdentityBrokerService(t *testing.T, broker identitybroker.Service, llm *mockllm.Provider, configure ...func(*server.Config)) *server.Service {
	t.Helper()
	store := memstore.New()
	eng := agent.NewEngine(agent.Deps{
		LLM:     llm,
		Catalog: tool.NewCatalog(),
		Policy:  permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model:   "test-model",
		Store:   store,
	})
	cfg := server.Config{
		Engine:         eng,
		Store:          store,
		IdentityBroker: broker, IdentityDefinitions: conformance.DefinitionRefs(),
		Now: func() time.Time { return time.Unix(0, 0) },
	}
	for _, f := range configure {
		f(&cfg)
	}
	svc, err := newPlacementTestService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	return svc
}

func aliceContext(t *testing.T) context.Context {
	return session.WithPrincipal(t.Context(), brokerAlice)
}

func runToEnd(ctx context.Context, t *testing.T, svc *server.Service, id session.SessionID) error {
	t.Helper()
	run, err := svc.StartRun(ctx, id, "hello")
	if err != nil {
		return err
	}
	for range run.Events() {
	}
	return nil
}

// nightly is a schedule of brokerAlice's never set up, as a fire claims it.
var nightly = port.Schedule{Spec: port.ScheduleSpec{
	Name: "nightly", Prompt: "summarize the open issues", Trigger: port.TriggerSpec{Cron: "0 3 * * *"},
	Owner: brokerAlice, CreatedAt: time.Unix(1_700_000_000, 0).UTC(),
}}

// beginScheduledRun begins a fire's run of sched under session id, as the
// fire does before it creates the session, and ends it with the test.
func beginScheduledRun(t *testing.T, svc *server.Service, id session.SessionID, sched port.Schedule, manual bool) *server.ScheduledRun {
	t.Helper()
	run, err := svc.BeginScheduledRun(id, sched, manual)
	if err != nil {
		t.Fatalf("BeginScheduledRun: %v", err)
	}
	t.Cleanup(run.End)
	return run
}

// createScheduledSession creates the scheduled session of a fire of
// nightly, as the fire does.
func createScheduledSession(ctx context.Context, t *testing.T, svc *server.Service, id session.SessionID) *session.Session {
	t.Helper()
	sess, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault,
		server.WithSessionID(id), server.WithOwner(brokerAlice), server.WithScheduledRelationship("nightly", ""))
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// runScheduled starts the scheduled run of session id and drains it,
// returning the run's start error.
func runScheduled(ctx context.Context, svc *server.Service, id session.SessionID) error {
	run, err := svc.StartScheduledRunContent(ctx, id, "summarize the open issues", nil)
	drain(run)
	return err
}

// wantBrokerSession checks host has an open broker session for its saved
// incarnation and owner.
func wantBrokerSession(t *testing.T, broker *recordingBroker, sess *session.Session) identitybroker.Session {
	t.Helper()
	got, ok := broker.find(t, sess.ID)
	if !ok {
		t.Fatalf("session %s has no open broker session", sess.ID)
	}
	want := identitybroker.Owner{Issuer: brokerAlice.Issuer, Subject: brokerAlice.Subject}
	if got.Incarnation != string(sess.Incarnation()) || got.Owner != want {
		t.Fatalf("broker session = %+v, want incarnation %s and owner %+v", got, sess.Incarnation(), want)
	}
	return got
}

func TestIdentityBrokerOpensOnCreate(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New())
	sess, err := svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	wantBrokerSession(t, broker, sess)
}

func TestIdentityBrokerOpensScheduledSessionsForTheScheduleOwner(t *testing.T) {
	broker := newRecordingBroker()
	svc := newScheduleGrantService(t, broker, mockllm.New())
	// The scheduler creates fires with the schedule's captured owner, not its
	// own system principal. A fire's broker session opens at its run's entry,
	// from its schedule.
	beginScheduledRun(t, svc, "fire-1", nightly, false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-1")
	if sess.Kind != session.SessionKindScheduled {
		t.Fatalf("kind = %s, want scheduled", sess.Kind)
	}
	if n := broker.openCount(); n != 0 {
		t.Fatalf("opens at the fire's create = %d, want none before its run", n)
	}
	if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
		t.Fatal(err)
	}
	wantBrokerSession(t, broker, sess)
	opens := broker.openRequests()
	if req := opens[0]; !strings.HasPrefix(req.ScheduleID, "sch_") || req.Digest.Version != "1" || req.Digest.Value == "" ||
		req.Trigger != identitybroker.ScheduleTriggerTimer || !req.AccessToken.IsZero() {
		t.Fatalf("open = %+v, want the run's schedule, digest, and timer trigger, with no token", req)
	}
}

func TestIdentityBrokerRetriedCreateOpensOnce(t *testing.T) {
	broker := newRecordingBroker()
	// A create is recognized as a retry only with ownership enforced.
	svc := newIdentityBrokerService(t, broker, mockllm.New(), func(cfg *server.Config) { cfg.OwnershipEnforced = true })
	ctx := aliceContext(t)
	first, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("retried"))
	if err != nil {
		t.Fatal(err)
	}
	opened := wantBrokerSession(t, broker, first)
	again, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("retried"))
	if err != nil {
		t.Fatal(err)
	}
	if again.Incarnation() != first.Incarnation() {
		t.Fatalf("retried create returned incarnation %s, want %s", again.Incarnation(), first.Incarnation())
	}
	if got := wantBrokerSession(t, broker, again); got != opened {
		t.Fatalf("retried create left broker session %+v, want %+v", got, opened)
	}
	if n := broker.openCount(); n != 1 {
		t.Fatalf("OpenSession calls = %d, want 1", n)
	}
}

func TestIdentityBrokerSkipsSessionsWithoutAnOwner(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New(mockllm.TextTurn("done")))
	sess, err := svc.CreateSession(t.Context(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runToEnd(t.Context(), t, svc, sess.ID); err != nil {
		t.Fatalf("an ownerless session's run: %v", err)
	}
	if n := broker.openCount(); n != 0 {
		t.Fatalf("OpenSession calls for an ownerless session = %d, want 0", n)
	}
}

func TestIdentityBrokerOpensForForkAndClearSuccessors(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New())
	ctx := aliceContext(t)
	source, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	sourceBroker := wantBrokerSession(t, broker, source)

	forked, err := svc.ForkSessionSuccessor(ctx, server.ForkSuccessorRequest{Source: source.ID})
	if err != nil {
		t.Fatal(err)
	}
	cleared, err := svc.ClearSessionSuccessor(ctx, source.ID, server.SuccessorPlacement{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []session.SessionID{forked, cleared} {
		successor, err := svc.GetSession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got := wantBrokerSession(t, broker, successor); got.ID == sourceBroker.ID {
			t.Fatalf("successor %s shares the source's broker session", id)
		}
	}
	// Clear keeps its source session, so the source keeps its broker session.
	if got, ok := broker.find(t, source.ID); !ok || got != sourceBroker {
		t.Fatalf("source broker session after clear = %+v, %v; want %+v", got, ok, sourceBroker)
	}
}

func TestIdentityBrokerReopensAtRunEntry(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New(mockllm.TextTurn("done")))
	ctx := aliceContext(t)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	first := wantBrokerSession(t, broker, sess)
	// Losing the broker session, as a broker restart does, is repaired before
	// the next run.
	if err := broker.inner.CloseSession(t.Context(), identitybroker.CloseSessionRequest{SessionID: first.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
		t.Fatal(err)
	}
	if err := runToEnd(ctx, t, svc, sess.ID); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := wantBrokerSession(t, broker, sess); got.ID == first.ID {
		t.Fatalf("run entry kept closed broker session %s", got.ID)
	}
}

func TestIdentityBrokerReplacesABrokerSessionLeftForAnEarlierIncarnation(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New(mockllm.TextTurn("done")))
	ctx := aliceContext(t)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	stale := wantBrokerSession(t, broker, sess)
	if err := broker.inner.CloseSession(t.Context(), identitybroker.CloseSessionRequest{SessionID: stale.ID, Reason: identitybroker.ReasonSessionClosed}); err != nil {
		t.Fatal(err)
	}
	// A broker session for an earlier incarnation of the same host session ID,
	// as a delete whose close failed would leave.
	if _, err := broker.inner.OpenSession(t.Context(), identitybroker.OpenSessionRequest{
		HostSessionID: string(sess.ID), Incarnation: string(session.NewIncarnationID()), Owner: stale.Owner,
	}); err != nil {
		t.Fatal(err)
	}
	if err := runToEnd(ctx, t, svc, sess.ID); err != nil {
		t.Fatalf("run: %v", err)
	}
	wantBrokerSession(t, broker, sess)
}

func TestIdentityBrokerUnavailableStopsTheRunNotTheCreate(t *testing.T) {
	broker := newRecordingBroker()
	llm := mockllm.New(mockllm.TextTurn("must not run"))
	svc := newIdentityBrokerService(t, broker, llm)
	ctx := aliceContext(t)
	broker.setUnavailable(true)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("create with the identity broker down: %v", err)
	}
	if err := runToEnd(ctx, t, svc, sess.ID); !errors.Is(err, server.ErrIdentityBrokerUnavailable) {
		t.Fatalf("run with the identity broker down: %v, want ErrIdentityBrokerUnavailable", err)
	}
	if n := llm.Calls(); n != 0 {
		t.Fatalf("the agent ran without a broker session: %d model requests", n)
	}
	// Once the broker is back, the next run opens the broker session.
	broker.setUnavailable(false)
	if err := runToEnd(ctx, t, svc, sess.ID); err != nil {
		t.Fatalf("run after the identity broker recovered: %v", err)
	}
	wantBrokerSession(t, broker, sess)
}

func TestIdentityBrokerClosesOnDeleteOnly(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New())
	ctx := aliceContext(t)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	wantBrokerSession(t, broker, sess)

	// Releasing the session locally keeps its broker session.
	svc.CloseSession(sess.ID)
	if err := svc.EndSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	wantBrokerSession(t, broker, sess)
	if n := broker.closeCount(); n != 0 {
		t.Fatalf("CloseSession calls after local release = %d, want 0", n)
	}

	if err := svc.DeleteSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := broker.find(t, sess.ID); ok {
		t.Fatal("deleting the session left its broker session open")
	}
	if n := broker.closeCount(); n != 1 {
		t.Fatalf("CloseSession calls after delete = %d, want 1", n)
	}
}

// TestIdentityBrokerRecreatedSessionOpensAfterADelete proves that a session
// deleted and created again under the same explicit ID within the broker's
// host-closed window opens a broker session: the delete marks only the
// deleted incarnation.
func TestIdentityBrokerRecreatedSessionOpensAfterADelete(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New())
	ctx := aliceContext(t)
	create := func() *session.Session {
		t.Helper()
		sess, err := svc.CreateSessionWithProfile(ctx, session.ModeDefault, session.Limits{}, server.ProviderSelector{}, server.ProfileDefault, server.WithSessionID("reused"))
		if err != nil {
			t.Fatal(err)
		}
		return sess
	}
	deleted := create()
	wantBrokerSession(t, broker, deleted)
	if err := svc.DeleteSession(ctx, deleted.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := broker.find(t, deleted.ID); ok {
		t.Fatal("deleting the session left its broker session open")
	}
	recreated := create()
	if recreated.Incarnation() == deleted.Incarnation() {
		t.Fatal("the recreated session kept the deleted incarnation")
	}
	wantBrokerSession(t, broker, recreated)
	if err := runToEnd(ctx, t, svc, recreated.ID); err != nil {
		t.Fatalf("a run of the recreated session: %v", err)
	}
}

// hangingFindBroker blocks FindSession, and CloseSession while hangClose is
// set, until its context ends, as an unresponsive remote broker would.
type hangingFindBroker struct {
	*recordingBroker
	hang      bool
	hangClose bool
	// waiting, when set, receives a value each time a hanging FindSession
	// starts waiting, so a test can act while the call is in flight.
	waiting chan struct{}
}

func (b *hangingFindBroker) FindSession(ctx context.Context, req identitybroker.FindSessionRequest) (identitybroker.Session, bool, error) {
	if b.hang {
		if b.waiting != nil {
			b.waiting <- struct{}{}
		}
		<-ctx.Done()
		// A transport, not the broker, reports a deadline as a plain error.
		return identitybroker.Session{}, false, ctx.Err()
	}
	return b.recordingBroker.FindSession(ctx, req)
}

func (b *hangingFindBroker) CloseSession(ctx context.Context, req identitybroker.CloseSessionRequest) error {
	if b.hangClose {
		<-ctx.Done()
		return ctx.Err()
	}
	return b.recordingBroker.CloseSession(ctx, req)
}

func TestIdentityBrokerCloseOnDeleteIsBounded(t *testing.T) {
	restore := server.SetEngineCloseTimeoutForTest(50 * time.Millisecond)
	defer restore()
	broker := &hangingFindBroker{recordingBroker: newRecordingBroker()}
	svc := newIdentityBrokerService(t, broker, mockllm.New())
	ctx := aliceContext(t)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	broker.hang, broker.hangClose = true, true
	done := make(chan error, 1)
	go func() { done <- svc.DeleteSession(ctx, sess.ID) }()
	select {
	case err := <-done:
		// The record is gone; the failed close is logged, not returned.
		if err != nil {
			t.Fatalf("DeleteSession with a hung identity broker: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DeleteSession waited on a hung identity broker")
	}
}

func TestIdentityBrokerOffChangesNothing(t *testing.T) {
	svc := newIdentityBrokerService(t, nil, mockllm.New(mockllm.TextTurn("done")))
	ctx := aliceContext(t)
	run, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runToEnd(ctx, t, svc, run.ID); err != nil {
		t.Fatalf("run: %v", err)
	}
	deleted, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteSession(ctx, deleted.ID); err != nil {
		t.Fatal(err)
	}
}

func TestIdentityBrokerDeadlineAtRunEntryIsUnavailable(t *testing.T) {
	broker := &hangingFindBroker{recordingBroker: newRecordingBroker()}
	llm := mockllm.New(mockllm.TextTurn("must not run"))
	svc := newIdentityBrokerService(t, broker, llm)
	sess, err := svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	broker.hang = true
	ctx, cancel := context.WithTimeout(aliceContext(t), 50*time.Millisecond)
	defer cancel()
	if _, err := svc.StartRun(ctx, sess.ID, "hello"); !errors.Is(err, server.ErrIdentityBrokerUnavailable) {
		t.Fatalf("run with an unresponsive identity broker: %v, want ErrIdentityBrokerUnavailable", err)
	}
	if n := llm.Calls(); n != 0 {
		t.Fatalf("the agent ran without a broker session: %d model requests", n)
	}
}

func TestIdentityBrokerRetentionDeleteCloses(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New())
	sess, err := svc.CreateSession(aliceContext(t), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	wantBrokerSession(t, broker, sess)
	if err := svc.DeleteSessionForRetention(t.Context(), sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := broker.find(t, sess.ID); ok {
		t.Fatal("a retention delete left the session's broker session open")
	}
}

func TestIdentityBrokerEndScheduledRunCloses(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New())
	beginScheduledRun(t, svc, "fire-2", nightly, false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-2")
	if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
		t.Fatal(err)
	}
	wantBrokerSession(t, broker, sess)
	svc.EndScheduledRun(t.Context(), sess)
	if _, ok := broker.find(t, sess.ID); ok {
		t.Fatal("the scheduled run ended but its broker session is open")
	}
	if _, err := svc.GetSession(t.Context(), sess.ID); err != nil {
		t.Fatalf("the scheduled session was not kept for result delivery: %v", err)
	}
}

func TestIdentityBrokerTeamRunOpensTheRootSession(t *testing.T) {
	for _, tc := range []struct {
		name             string
		down, memberDown bool
		// anonymous runs the team with no verified caller.
		anonymous bool
		// otherCaller runs the team as a caller other than the root's owner.
		otherCaller bool
	}{
		{name: "available"},
		{name: "unavailable", down: true},
		{name: "unavailable for the member", memberDown: true},
		{name: "no verified caller", anonymous: true},
		{name: "a caller other than the root's owner", otherCaller: true},
	} {
		down := tc.down
		t.Run(tc.name, func(t *testing.T) {
			// Alice, the root's owner, runs the team: the team run's owner is
			// its caller.
			ctx := session.WithPrincipal(context.Background(), brokerAlice)
			if tc.anonymous {
				ctx = context.Background()
			}
			store := memstore.New()
			ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
			env := tool.MustEnvironment(ref, memfs.NewWorkspace("/ws"), memledger.New(), nil)
			provider := &teamRootCaptureProvider{}
			memberEngine := func(*team.Team, agent.MemberSpec, string) agent.MemberBuild {
				return agent.MemberBuild{Engine: agent.NewEngine(agent.Deps{LLM: provider, Catalog: tool.NewCatalog(), Model: "test"})}
			}
			broker := newRecordingBroker()
			svc, err := server.NewService(server.Config{
				Engine: agent.NewEngine(agent.Deps{Catalog: tool.NewCatalog()}), Store: store,
				PlacementProvider: delegationPlacementProvider{binding: server.PlacementBinding{Environment: env, Ref: ref}},
				PlacementScope:    "test-scope", MemberEngine: memberEngine, IdentityBroker: broker, IdentityDefinitions: conformance.DefinitionRefs(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(svc.Close)
			// The root session as a restart leaves it: saved, with no broker session.
			source := session.New("team-root", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
			if err := source.RestoreLabels(brokerAlice, session.Authority{}); err != nil {
				t.Fatal(err)
			}
			if err := store.Create(ctx, source); err != nil {
				t.Fatal(err)
			}
			teamID, _, err := svc.CreateTeamForSession(ctx, source.ID, "reviewers", "goal", 0, []agent.MemberSpec{{Name: "lead", Lead: true}})
			if err != nil {
				t.Fatal(err)
			}
			broker.setUnavailable(down)
			broker.set(func(b *recordingBroker) { b.helperUnavailable = tc.memberDown })
			runCtx := ctx
			if tc.otherCaller {
				// Ownership is not enforced here, so another caller may run
				// Alice's team.
				runCtx = session.WithPrincipal(context.Background(), &session.Principal{Issuer: brokerAlice.Issuer, Subject: "bob-117", GrantType: session.GrantTypeUser})
			}
			_, err = svc.RunTeam(runCtx, teamID, nil)
			if tc.otherCaller {
				// The team run is the caller's, not the root owner's: the
				// member's delegation reports Bob, and the broker, whose
				// grant is Alice's, refuses it.
				delegations := broker.delegationRequests()
				if len(delegations) != 1 || delegations[0].Owner.Subject != "bob-117" {
					t.Fatalf("delegation reports = %+v, want one owned by the caller", delegations)
				}
				if err == nil {
					t.Fatal("RunTeam by another caller succeeded; want the broker's refusal")
				}
				return
			}
			if tc.memberDown {
				// The root registered; the member's refusal keeps its class.
				if !errors.Is(err, server.ErrIdentityBrokerUnavailable) {
					t.Fatalf("RunTeam with the broker down for the member: %v, want ErrIdentityBrokerUnavailable", err)
				}
				return
			}
			if down {
				if !errors.Is(err, server.ErrIdentityBrokerUnavailable) {
					t.Fatalf("RunTeam with the identity broker down: %v, want ErrIdentityBrokerUnavailable", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// The root's main agent registers first, then the member, as a
			// helper whose parent is the root's main agent.
			brokerSession := wantBrokerSession(t, broker, source)
			regs := broker.registerRequests()
			if len(regs) != 2 {
				t.Fatalf("registrations = %+v, want the main agent and the member", regs)
			}
			main := regs[0]
			if main.HostSessionID != string(source.ID) || !main.Parent.IsZero() || main.SessionID != brokerSession.ID {
				t.Fatalf("first registration = %+v, want the root's main agent", main)
			}
			member := regs[1]
			if member.Definition != conformance.MemberDefinition || member.ParentHostSessionID != string(source.ID) ||
				member.Parent.IsZero() || member.SessionID != brokerSession.ID || member.HostSessionID == string(source.ID) {
				t.Fatalf("member registration = %+v, want a system/member helper of the root's main agent", member)
			}
			// The RunTeam call is a run of the root's main agent, which
			// delegates the member's run.
			mainAgent, _ := svc.HeldIdentityAgentForTest(source.ID, source.ID)
			memberAgent, _ := svc.HeldIdentityAgentForTest(source.ID, session.SessionID(member.HostSessionID))
			delegations := broker.delegationRequests()
			if tc.anonymous {
				// A team run with no caller has no owner, so it is no run:
				// it never takes the root's owner, and its members' gateway
				// calls fail closed.
				if len(delegations) != 0 {
					t.Fatalf("delegation reports = %+v, want none", delegations)
				}
				return
			}
			if len(delegations) != 1 {
				t.Fatalf("delegation reports = %+v, want the member's", delegations)
			}
			d := delegations[0]
			if !strings.HasPrefix(d.DelegatingRun, "run_") || d.DelegatingAgent != mainAgent || d.ReceivingAgent != memberAgent ||
				d.Owner != main.Owner || d.SessionID != brokerSession.ID {
				t.Fatalf("member delegation = %+v, want a run_ run of the main agent %+v delegating to the member %+v", d, mainAgent, memberAgent)
			}
		})
	}
}

// TestRunTeamRefusesARecreatedRootIncarnation pins that a team created over
// the API from a session cannot run once that session was deleted and
// created again under the same ID: the new session's main agent would
// otherwise register the team's members as their stand-in parent, though it
// never stood in for the request that created the team. A team created from
// the new session runs, with its member's parent marked as a stand-in.
func TestRunTeamRefusesARecreatedRootIncarnation(t *testing.T) {
	ctx := session.WithPrincipal(context.Background(), brokerAlice)
	store := memstore.New()
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
	env := tool.MustEnvironment(ref, memfs.NewWorkspace("/ws"), memledger.New(), nil)
	provider := &teamRootCaptureProvider{}
	memberEngine := func(*team.Team, agent.MemberSpec, string) agent.MemberBuild {
		return agent.MemberBuild{Engine: agent.NewEngine(agent.Deps{LLM: provider, Catalog: tool.NewCatalog(), Model: "test"})}
	}
	broker := newRecordingBroker()
	svc, err := server.NewService(server.Config{
		Engine: agent.NewEngine(agent.Deps{Catalog: tool.NewCatalog()}), Store: store,
		PlacementProvider: delegationPlacementProvider{binding: server.PlacementBinding{Environment: env, Ref: ref}},
		PlacementScope:    "test-scope", MemberEngine: memberEngine, IdentityBroker: broker, IdentityDefinitions: conformance.DefinitionRefs(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	newRoot := func() *session.Session {
		t.Helper()
		root := session.New("team-root", session.ModeDefault, ref, session.Limits{}, time.Unix(1, 0))
		if err := root.RestoreLabels(brokerAlice, session.Authority{}); err != nil {
			t.Fatal(err)
		}
		if err := store.Create(ctx, root); err != nil {
			t.Fatal(err)
		}
		return root
	}
	first := newRoot()
	members := []agent.MemberSpec{{Name: "lead", Lead: true}}
	oldTeam, _, err := svc.CreateTeamForSession(ctx, first.ID, "reviewers", "goal", 0, members)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	second := newRoot()
	if second.Incarnation() == first.Incarnation() {
		t.Fatal("the recreated root kept its incarnation")
	}

	if _, err := svc.RunTeam(ctx, oldTeam, nil); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("RunTeam of a team whose root was recreated = %v, want ErrNotFound", err)
	}
	if regs := broker.registerRequests(); len(regs) != 0 {
		t.Fatalf("registrations = %+v, want none for the recreated root", regs)
	}

	// Positive control: a team created from the new root runs.
	newTeam, _, err := svc.CreateTeamForSession(ctx, second.ID, "reviewers-2", "goal", 0, members)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunTeam(ctx, newTeam, nil); err != nil {
		t.Fatalf("RunTeam of a team created from the new root: %v", err)
	}
	regs := broker.registerRequests()
	if len(regs) != 2 || regs[0].Incarnation != string(second.Incarnation()) || !regs[1].StandInParent {
		t.Fatalf("registrations = %+v, want the new root's main agent and its member as a stand-in child", regs)
	}
}
