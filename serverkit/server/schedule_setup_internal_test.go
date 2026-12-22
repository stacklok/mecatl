package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/adapter/memschedulestore"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/identitybroker/conformance"
	"github.com/stacklok/mecatl/serverkit/agentcredential"
)

// setupBroker scripts the identity broker's schedule calls; RegisterAgent
// returns a registration the real broker issued, which the credential holder
// accepts. Other calls are not used by setup and panic.
type setupBroker struct {
	identitybroker.Service
	reg identitybroker.Registration

	mu sync.Mutex
	// beginErr and completeErr, when set, fail the next begin or completion.
	beginErr, completeErr error
	// revokeErr, when set, fails every revoke that is not of a deleted schedule.
	revokeErr error
	begins    []identitybroker.BeginScheduleSetupRequest
	listings  []identitybroker.OpenSessionRequest
	completes []identitybroker.CompleteScheduleSetupRequest
	cancels   []identitybroker.CancelScheduleSetupRequest
	revokes   []identitybroker.RevokeScheduleRequest
	// status is what FindSchedule returns.
	status identitybroker.ScheduleStatus
	// horizon is the horizon AS-1 grants.
	horizon time.Time
}

func (b *setupBroker) BeginScheduleSetup(_ context.Context, req identitybroker.BeginScheduleSetupRequest) (identitybroker.ScheduleSetup, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.begins = append(b.begins, req)
	if err := b.beginErr; err != nil {
		b.beginErr = nil
		return identitybroker.ScheduleSetup{}, err
	}
	return identitybroker.ScheduleSetup{ScheduleID: req.ScheduleID, SetupID: "su_" + string(rune('a'+len(b.begins))), Horizon: b.horizon, Renewal: b.status.Grant != nil}, nil
}

func (b *setupBroker) OpenSession(_ context.Context, req identitybroker.OpenSessionRequest) (identitybroker.Session, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listings = append(b.listings, req)
	return identitybroker.Session{ID: "bs-" + req.SetupID, HostSessionID: "host-" + req.SetupID, Incarnation: string(session.NewIncarnationID()), Owner: req.Owner, HoldsRefreshToken: true}, nil
}

func (b *setupBroker) RegisterAgent(context.Context, identitybroker.RegisterAgentRequest) (identitybroker.Registration, error) {
	return b.reg, nil
}

func (b *setupBroker) CompleteScheduleSetup(_ context.Context, req identitybroker.CompleteScheduleSetupRequest) (identitybroker.CompletedScheduleSetup, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.completes = append(b.completes, req)
	if err := b.completeErr; err != nil {
		b.completeErr = nil
		return identitybroker.CompletedScheduleSetup{}, err
	}
	var leftOut []string
	for _, s := range []string{"calendar", "github"} {
		if len(req.ListedTools[s]) == 0 {
			leftOut = append(leftOut, s)
		}
	}
	renewal := b.status.Grant != nil
	view := identitybroker.ScheduleGrantView{Horizon: b.horizon}
	b.status = identitybroker.ScheduleStatus{ScheduleID: req.ScheduleID, Owner: req.Owner, Grant: &view}
	return identitybroker.CompletedScheduleSetup{ScheduleID: req.ScheduleID, ScheduleGrantView: view, LeftOut: leftOut, Renewal: renewal}, nil
}

func (b *setupBroker) CancelScheduleSetup(_ context.Context, req identitybroker.CancelScheduleSetupRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cancels = append(b.cancels, req)
	return nil
}

func (b *setupBroker) RevokeSchedule(_ context.Context, req identitybroker.RevokeScheduleRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.revokes = append(b.revokes, req)
	if b.revokeErr != nil && !req.Deleted {
		return b.revokeErr
	}
	b.status = identitybroker.ScheduleStatus{ScheduleID: req.ScheduleID, Revoked: !req.Deleted}
	if req.Deleted {
		b.status.Ended = identitybroker.ReasonScheduleEnded
	}
	return nil
}

func (b *setupBroker) FindSchedule(_ context.Context, req identitybroker.FindScheduleRequest) (identitybroker.ScheduleStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.status.ScheduleID != req.ScheduleID {
		return identitybroker.ScheduleStatus{ScheduleID: req.ScheduleID}, nil
	}
	return b.status, nil
}

// setupLister scripts setup's listing.
type setupLister struct {
	mu     sync.Mutex
	err    error
	listed map[string][]string
	roots  []string
	runs   []agentcredential.Run
	asked  [][]string
}

func (l *setupLister) ListScheduleSetupTools(_ context.Context, root string, run agentcredential.Run, servers []string) (map[string][]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roots, l.runs, l.asked = append(l.roots, root), append(l.runs, run), append(l.asked, servers)
	if err := l.err; err != nil {
		l.err = nil
		return nil, err
	}
	return l.listed, nil
}

var setupAlice = &session.Principal{Issuer: "https://login.example.com", Subject: "alice-204", GrantType: session.GrantTypeUser}

// realRegistration is a registration the real broker issued for an agent of
// a session alice owns.
func realRegistration(t *testing.T) identitybroker.Registration {
	t.Helper()
	broker := newRealBroker(t)
	owner := identitybroker.Owner{Issuer: setupAlice.Issuer, Subject: setupAlice.Subject}
	s, err := broker.OpenSession(t.Context(), identitybroker.OpenSessionRequest{HostSessionID: "host-reg", Incarnation: string(session.NewIncarnationID()), Owner: owner})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := broker.RegisterAgent(t.Context(), identitybroker.RegisterAgentRequest{
		SessionID: s.ID, HostSessionID: s.HostSessionID, Owner: owner, Incarnation: s.Incarnation, Definition: conformance.MainDefinition,
	})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// newRealBroker returns the real broker in process.
func newRealBroker(t *testing.T) identitybroker.Service {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	core, err := identitybroker.New(identitybroker.Config{
		TrustDomain: "agents.example.com", Audience: "https://broker.example.com", CredentialLifetime: 5 * time.Minute,
	}, conformance.Definitions(), key)
	if err != nil {
		t.Fatal(err)
	}
	return identitybroker.NewInProcess(identitybroker.UnverifiedAuthenticator{Name: "mecak8s-test"}, core)
}

type setupFixture struct {
	svc    *Service
	broker *setupBroker
	lister *setupLister
	store  port.ScheduleStore
	now    time.Time
}

// newSetupFixture serves schedules from an in-memory store with ownership
// enforced, the scripted broker, and a lister listing github's tools and
// none of calendar's.
func newSetupFixture(t *testing.T) *setupFixture {
	t.Helper()
	return newSetupFixtureWith(t, true)
}

// newSetupFixtureWith is newSetupFixture with schedule grants turned on or off
// (ScheduleSetupConfig.Enabled), the broker being present either way.
func newSetupFixtureWith(t *testing.T, grantsEnabled bool) *setupFixture {
	t.Helper()
	return newSetupFixtureOn(t, grantsEnabled, brokerPlacementProvider{})
}

// ownedSetupPlacement gives every session its own exact placement, which a
// schedule created on it owns, and records the placements it deletes. A test
// sets onDelete to look at the world at the moment of a delete.
type ownedSetupPlacement struct {
	brokerPlacementProvider
	binds    int
	deleted  []session.EnvironmentRef
	onDelete func()
}

func (p *ownedSetupPlacement) Bind(_ context.Context, _ PlacementBindRequest) (PlacementBinding, error) {
	p.binds++
	ref := session.EnvironmentRef{Kind: "microvm", ID: fmt.Sprintf("setup-%d.logical", p.binds), Revision: "1"}
	return PlacementBinding{Ref: ref, Environment: tool.MustEnvironment(ref, memfs.NewWorkspace("/workspace"), memledger.New(), nil)}, nil
}

func (p *ownedSetupPlacement) DeletePlacement(_ context.Context, req PlacementDeleteRequest) (PlacementDeleteResult, error) {
	if p.onDelete != nil {
		p.onDelete()
	}
	p.deleted = append(p.deleted, req.Ref)
	return PlacementDeleteResult{}, nil
}

// scheduleSessionStore is an in-memory session store with a schedule registry,
// reached through the ScheduleStore accessor the schedule manager looks for: the
// servertest.SessionStore these package-internal tests cannot import.
type scheduleSessionStore struct {
	*memstore.Store
	schedules *memschedulestore.Store
}

func newScheduleSessionStore() *scheduleSessionStore {
	return &scheduleSessionStore{Store: memstore.New(), schedules: memschedulestore.New()}
}

func (s *scheduleSessionStore) ScheduleStore() port.ScheduleStore { return s.schedules }

// newSetupFixtureOn is newSetupFixtureWith over placements.
func newSetupFixtureOn(t *testing.T, grantsEnabled bool, placements PlacementProvider) *setupFixture {
	t.Helper()
	store := newScheduleSessionStore()
	var err error
	f := &setupFixture{
		broker: &setupBroker{reg: realRegistration(t)},
		lister: &setupLister{listed: map[string][]string{"github": {"list_issues", "create_issue"}}},
		store:  store.ScheduleStore(),
		now:    time.Now(),
	}
	f.broker.horizon = f.now.Add(3 * time.Hour)
	f.svc, err = NewService(Config{
		Engine: brokerEngineResult().Engine, Store: store,
		PlacementProvider: placements, PlacementScope: "test",
		OwnershipEnforced: true,
		IdentityBroker:    f.broker, IdentityDefinitions: conformance.DefinitionRefs(),
		ScheduleSetup: ScheduleSetupConfig{Enabled: grantsEnabled, Lister: f.lister, Servers: []string{"calendar", "github"}, Horizon: 24 * time.Hour},
		Now:           func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.svc.Close)
	return f
}

// as returns a request context for caller carrying token.
func as(t *testing.T, caller *session.Principal, token string) context.Context {
	t.Helper()
	ctx, done := withRequestAccessToken(session.WithPrincipal(t.Context(), caller), identitybroker.NewToken(token))
	t.Cleanup(done)
	return ctx
}

func (f *setupFixture) create(t *testing.T, name string) port.Schedule {
	t.Helper()
	sched, err := f.svc.CreateSchedule(as(t, setupAlice, ""), port.ScheduleSpec{
		Name: name, Prompt: "summarize the open issues", Trigger: port.TriggerSpec{Cron: "0 3 * * *"}, Mode: session.ModePlan,
	})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	return sched
}

// status is the setup status of alice's schedule name, as a read shows it.
func (f *setupFixture) status(t *testing.T, name string) ScheduleSetupStatus {
	t.Helper()
	ctx := as(t, setupAlice, "")
	sched, err := f.svc.GetSchedule(ctx, name)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	got := f.svc.scheduleSetupStatus(ctx, sched)
	if got == nil {
		t.Fatal("no setup status with the identity broker on")
	}
	return *got
}

// digestFor is the digest of owner's schedule name, as the owner reads it.
func (f *setupFixture) digestFor(t *testing.T, owner *session.Principal, name string) string {
	t.Helper()
	ctx := as(t, owner, "")
	sched, err := f.svc.GetSchedule(ctx, name)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	got := f.svc.scheduleSetupStatus(ctx, sched)
	if got == nil || got.Digest == "" {
		t.Fatalf("no digest on the read of %q: %+v", name, got)
	}
	return got.Digest
}

// digest is the digest of alice's schedule name, as she reads it.
func (f *setupFixture) digest(t *testing.T, name string) string {
	t.Helper()
	return f.digestFor(t, setupAlice, name)
}

// stored is the setup record the store holds for alice's schedule name.
func (f *setupFixture) stored(t *testing.T, name string) port.ScheduleSetup {
	t.Helper()
	ctx := as(t, setupAlice, "")
	sched, err := f.store.Load(ctx, f.svc.schedMgr.physicalScheduleName(ctx, name))
	if err != nil {
		t.Fatal(err)
	}
	return sched.Spec.Setup
}

// TestScheduleSetupConvertsTheRequestsTokenAndRecordsTheGrant: setup begins
// with the owner, the request's token, the configured horizon, the built-in
// main, and the stored schedule's digest; lists the definition's servers in
// setup's own session as its owner; reports the tools listed; and records
// the granted horizon and the servers left out, which status then shows.
// The request's token is taken: a second setup in the same request has none.
func TestScheduleSetupConvertsTheRequestsTokenAndRecordsTheGrant(t *testing.T) {
	f := newSetupFixture(t)
	sched := f.create(t, "nightly")
	if got := f.status(t, "nightly"); got.State != ScheduleSetupNotSetUp {
		t.Fatalf("status before setup = %+v, want not_set_up", got)
	}
	if !slices.Contains(serverFeatures(f.svc.featureScope()), FeatureScheduleSetup) {
		t.Fatal("schedule_setup not advertised with the identity broker and a schedule store")
	}

	ctx := as(t, setupAlice, "fresh-token-1")
	res, err := f.svc.SetUpSchedule(ctx, "nightly", f.digest(t, "nightly"))
	if err != nil {
		t.Fatalf("SetUpSchedule: %v", err)
	}
	if res.Renewal || res.Status.State != ScheduleSetupSetUp || !res.Status.Horizon.Equal(f.broker.horizon) || !slices.Equal(res.Status.LeftOut, []string{"calendar"}) {
		t.Fatalf("setup = %+v, want set_up until AS-1's horizon with calendar left out", res)
	}
	begin := f.broker.begins[0]
	owner := identitybroker.Owner{Issuer: setupAlice.Issuer, Subject: setupAlice.Subject}
	digest, _ := scheduleDigest(sched.Spec, ScheduleDigestVersion)
	if begin.Owner != owner || begin.AccessToken.Value() != "fresh-token-1" || !begin.Horizon.Equal(f.now.Add(24*time.Hour)) ||
		begin.Definition != conformance.MainDefinition || begin.Digest != digest || begin.ScheduleID == "" {
		t.Fatalf("begin = %+v, want alice's token, the configured horizon, the built-in main, and the digest %+v", begin, digest)
	}
	if l := f.broker.listings[0]; l.ScheduleID != begin.ScheduleID || l.SetupID == "" || l.Owner != owner || !l.AccessToken.IsZero() || l.HostSessionID != "" {
		t.Fatalf("listing session open = %+v, want setup's own session", l)
	}
	if !slices.Equal(f.lister.asked[0], []string{"calendar", "github"}) || f.lister.roots[0] != "host-"+f.broker.listings[0].SetupID ||
		f.lister.runs[0].Owner != owner || f.lister.runs[0].ID == "" {
		t.Fatalf("listing asked %v as %q in run %+v, want the ceiling's servers in setup's session, in a run of alice's", f.lister.asked[0], f.lister.roots[0], f.lister.runs[0])
	}
	if c := f.broker.completes[0]; c.SetupID != f.broker.listings[0].SetupID || !slices.Equal(c.ListedTools["github"], []string{"list_issues", "create_issue"}) || len(f.broker.cancels) != 0 {
		t.Fatalf("complete = %+v (cancels %v), want the tools listed", c, f.broker.cancels)
	}
	if _, held := f.svc.cfg.IdentityAgents.Held(agentcredential.Key{RootSessionID: f.lister.roots[0], AgentSessionID: f.lister.roots[0]}); held {
		t.Fatal("the listing instance's credential is still held after setup")
	}
	rec := f.stored(t, "nightly")
	if !rec.Horizon.Equal(f.broker.horizon) || rec.DigestVersion != "1" || rec.Digest != digest.Value || !slices.Equal(rec.LeftOut, []string{"calendar"}) || rec.Revoked {
		t.Fatalf("stored setup = %+v", rec)
	}
	if got := f.status(t, "nightly"); got.State != ScheduleSetupSetUp || !slices.Equal(got.LeftOut, []string{"calendar"}) {
		t.Fatalf("status after setup = %+v", got)
	}

	if _, err := f.svc.SetUpSchedule(ctx, "nightly", f.digest(t, "nightly")); !errors.Is(err, ErrScheduleSetupUnavailable) || len(f.broker.begins) != 1 {
		t.Fatalf("a second setup in the same request = %v, want no token to convert", err)
	}
	// Renewal: a fresh token sets it up again.
	f.lister.listed = map[string][]string{"github": {"list_issues"}, "calendar": {"list_events"}}
	res, err = f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-2"), "nightly", f.digest(t, "nightly"))
	if err != nil || !res.Renewal || len(res.Status.LeftOut) != 0 {
		t.Fatalf("renewal = %+v, %v; want a renewal leaving nothing out", res, err)
	}
}

// TestScheduleSetupNeedsGrantsToBeIssuable: where the identity broker is
// present but schedule grants cannot be issued, setup is not advertised, a
// setup is refused before the token is taken or the broker called, and a
// schedule read carries no setup status. Where they can, the feature and the
// status are there.
func TestScheduleSetupNeedsGrantsToBeIssuable(t *testing.T) {
	f := newSetupFixture(t)
	sched := f.create(t, "nightly")
	if !slices.Contains(serverFeatures(f.svc.featureScope()), FeatureScheduleSetup) || f.svc.scheduleSetupStatus(as(t, setupAlice, ""), sched) == nil {
		t.Fatal("with grants issuable, schedule_setup or the status is missing")
	}
	digest := f.digest(t, "nightly")

	f.svc.cfg.ScheduleSetup.Enabled = false
	if slices.Contains(serverFeatures(f.svc.featureScope()), FeatureScheduleSetup) {
		t.Fatal("schedule_setup advertised though schedule grants cannot be issued")
	}
	if got := f.svc.scheduleSetupStatus(as(t, setupAlice, ""), sched); got != nil {
		t.Fatalf("setup status = %+v, want none", got)
	}
	ctx := as(t, setupAlice, "fresh-token")
	if _, err := f.svc.SetUpSchedule(ctx, "nightly", digest); !errors.Is(err, ErrScheduleSetupUnavailable) {
		t.Fatalf("SetUpSchedule = %v, want ErrScheduleSetupUnavailable", err)
	}
	if len(f.broker.begins) != 0 {
		t.Fatalf("the broker saw %d begins, want none", len(f.broker.begins))
	}
	if token := takeRequestAccessToken(ctx); token.Value() != "fresh-token" {
		t.Fatalf("the request's token = %q, want it untouched", token.Value())
	}
}

// TestScheduleSetupOfAnotherOwnersScheduleIsNotFound: setup authorizes the
// caller as the other schedule calls do, before the broker sees the token.
func TestScheduleSetupOfAnotherOwnersScheduleIsNotFound(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	bob := &session.Principal{Issuer: setupAlice.Issuer, Subject: "bob-7", GrantType: session.GrantTypeUser}
	if _, err := f.svc.SetUpSchedule(as(t, bob, "bobs-token"), "nightly", f.digest(t, "nightly")); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("bob's setup of alice's schedule = %v, want not found", err)
	}
	if err := f.svc.RevokeScheduleGrant(as(t, bob, ""), "nightly"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("bob's revocation of alice's schedule = %v, want not found", err)
	}
	if len(f.broker.begins) != 0 || len(f.broker.revokes) != 0 {
		t.Fatal("the broker saw another owner's setup or revocation")
	}
}

// TestScheduleSetupFailedListingStoresNothing: a listing that fails other
// than by leaving a server out cancels the pending setup and records
// nothing; setting the schedule up again succeeds.
func TestScheduleSetupFailedListingStoresNothing(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	f.lister.err = errors.New("the gateway did not answer")
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-1"), "nightly", f.digest(t, "nightly")); !errors.Is(err, ErrIdentityBrokerUnavailable) {
		t.Fatalf("setup with a failed listing = %v, want the broker unavailable", err)
	}
	if len(f.broker.completes) != 0 || len(f.broker.cancels) != 1 || f.broker.cancels[0].SetupID != f.broker.listings[0].SetupID {
		t.Fatalf("completes %v, cancels %v; want the pending setup cancelled", f.broker.completes, f.broker.cancels)
	}
	if rec := f.stored(t, "nightly"); rec.Digest != "" || rec.Revoked {
		t.Fatalf("stored setup after a failed listing = %+v, want none", rec)
	}
	if got := f.status(t, "nightly"); got.State != ScheduleSetupNotSetUp {
		t.Fatalf("status after a failed listing = %+v", got)
	}
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-2"), "nightly", f.digest(t, "nightly")); err != nil {
		t.Fatalf("setup again: %v", err)
	}
	if got := f.status(t, "nightly"); got.State != ScheduleSetupSetUp {
		t.Fatalf("status after setting up again = %+v", got)
	}
}

// TestScheduleSetupFailedCompletionCancelsThePendingSetup: when the broker
// fails the completion, the server cancels that setup, so the broker drops its
// pending grant and closes its listing session, and stores nothing.
func TestScheduleSetupFailedCompletionCancelsThePendingSetup(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	f.broker.completeErr = identitybroker.NewError(identitybroker.CodeUnavailable, "", "down")
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-1"), "nightly", f.digest(t, "nightly")); !errors.Is(err, ErrIdentityBrokerUnavailable) {
		t.Fatalf("setup with a failed completion = %v, want the broker unavailable", err)
	}
	if len(f.broker.begins) != 1 || len(f.broker.completes) != 1 || len(f.broker.cancels) != 1 {
		t.Fatalf("begins %d, completes %d, cancels %d; want one of each", len(f.broker.begins), len(f.broker.completes), len(f.broker.cancels))
	}
	want := identitybroker.CancelScheduleSetupRequest{ScheduleID: f.broker.completes[0].ScheduleID, SetupID: f.broker.completes[0].SetupID}
	if got := f.broker.cancels[0]; got != want {
		t.Fatalf("cancel = %+v, want %+v: the setup whose completion failed", got, want)
	}
	if len(f.broker.listings) != 1 || f.broker.listings[0].SetupID != want.SetupID {
		t.Fatalf("listing sessions %+v, want one, of the setup that was cancelled", f.broker.listings)
	}
	if rec := f.stored(t, "nightly"); rec.Digest != "" {
		t.Fatalf("stored setup after a failed completion = %+v, want none", rec)
	}
}

// TestScheduleSetupListingBrokerErrorsMapByCode: a listing that fails with a
// broker error maps by its code alone, as the broker's other calls do. The
// token reasons are for the calls that convert the token, so a listing that
// fails with token_used is an internal error, not a refused token. Each
// failure cancels the pending setup and stores nothing.
func TestScheduleSetupListingBrokerErrorsMapByCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{"unavailable", identitybroker.NewError(identitybroker.CodeUnavailable, "", "down"), ErrIdentityBrokerUnavailable},
		{"token used", identitybroker.ReasonError(identitybroker.ReasonTokenUsed, ""), ErrInternal},
		{"internal", identitybroker.NewError(identitybroker.CodeInternal, "", "broken"), ErrInternal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetupFixture(t)
			f.create(t, "nightly")
			f.lister.err = tc.err
			if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token"), "nightly", f.digest(t, "nightly")); !errors.Is(err, tc.want) {
				t.Fatalf("setup with the listing failing with %v = %v, want %v", tc.err, err, tc.want)
			}
			if len(f.broker.completes) != 0 || len(f.broker.cancels) != 1 || f.broker.cancels[0].SetupID != f.broker.listings[0].SetupID {
				t.Fatalf("completes %v, cancels %v; want the pending setup cancelled", f.broker.completes, f.broker.cancels)
			}
			if rec := f.stored(t, "nightly"); rec.Digest != "" {
				t.Fatalf("stored setup after a failed listing = %+v, want none", rec)
			}
		})
	}
}

// TestScheduleSetupRecordIsTheHostsNotTheCallers: a create clears a setup
// record the caller supplies, and an update carries the stored record forward
// whole whatever the caller supplies, so only a setup records a grant.
func TestScheduleSetupRecordIsTheHostsNotTheCallers(t *testing.T) {
	f := newSetupFixture(t)
	forged := port.ScheduleSetup{DigestVersion: "1", Digest: "sha256-forged", Horizon: f.now.Add(time.Hour), LeftOut: []string{"calendar"}}
	spec := port.ScheduleSpec{
		Name: "nightly", Prompt: "summarize the open issues", Trigger: port.TriggerSpec{Cron: "0 3 * * *"}, Mode: session.ModePlan,
		Setup: forged,
	}
	if _, err := f.svc.CreateSchedule(as(t, setupAlice, ""), spec); err != nil {
		t.Fatal(err)
	}
	if rec := f.stored(t, "nightly"); rec.Digest != "" || !rec.Horizon.IsZero() || rec.LeftOut != nil {
		t.Fatalf("stored setup after a create that supplied one = %+v, want none", rec)
	}
	if got := f.status(t, "nightly"); got.State != ScheduleSetupNotSetUp {
		t.Fatalf("status after the create = %+v, want not_set_up", got)
	}

	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token"), "nightly", f.digest(t, "nightly")); err != nil {
		t.Fatal(err)
	}
	recorded := f.stored(t, "nightly")
	if recorded.Digest == "" {
		t.Fatal("setup recorded nothing")
	}
	spec.Prompt = "something else"
	if _, err := f.svc.UpdateSchedule(as(t, setupAlice, ""), spec); err != nil {
		t.Fatal(err)
	}
	if rec := f.stored(t, "nightly"); rec.Digest != recorded.Digest || !rec.Horizon.Equal(recorded.Horizon) || !slices.Equal(rec.LeftOut, recorded.LeftOut) {
		t.Fatalf("stored setup after an update that supplied %+v = %+v, want the one setup recorded, %+v", forged, rec, recorded)
	}
}

// TestScheduleSetupRefusalsMapAsSessionOpens: setup maps the broker's
// refusals as session open does, and a setup record the sink refuses counts
// toward the owner's one-minute window of repeated refusals, which a
// successful setup ends.
func TestScheduleSetupRefusalsMapAsSessionOpens(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	setUp := func(beginErr, completeErr error) error {
		f.broker.beginErr, f.broker.completeErr = beginErr, completeErr
		_, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token"), "nightly", f.digest(t, "nightly"))
		return err
	}
	tests := []struct {
		name               string
		beginErr, complErr error
		want               error
	}{
		{"token used", identitybroker.ReasonError(identitybroker.ReasonTokenUsed, ""), nil, ErrBearerRejected},
		{"subject invalid", identitybroker.ReasonError(identitybroker.ReasonSubjectInvalid, ""), nil, ErrBearerRejected},
		{"session owned", identitybroker.ReasonError(identitybroker.ReasonSessionOwned, ""), nil, ErrIdentityBrokerSessionRefused},
		{"owner mismatch", identitybroker.ReasonError(identitybroker.ReasonOwnerMismatch, ""), nil, ErrIdentityBrokerSessionRefused},
		{"signed out", identitybroker.ReasonError(identitybroker.ReasonSignedOut, ""), nil, ErrSignInRequired},
		{"no schedule grants", identitybroker.NewError(identitybroker.CodeFailedPrecondition, "", "off"), nil, ErrScheduleSetupUnavailable},
		{"deleted meanwhile", identitybroker.ReasonError(identitybroker.ReasonScheduleEnded, ""), nil, port.ErrScheduleNotFound},
		{"unavailable", identitybroker.NewError(identitybroker.CodeUnavailable, "", "down"), nil, ErrIdentityBrokerUnavailable},
		{"replaced", nil, identitybroker.NewError(identitybroker.CodeFailedPrecondition, "", "replaced"), ErrFailedPrecondition},
	}
	for _, tc := range tests {
		if err := setUp(tc.beginErr, tc.complErr); !errors.Is(err, tc.want) {
			t.Errorf("%s: setup = %v, want %v", tc.name, err, tc.want)
		}
	}
	notAccepted := identitybroker.NewError(identitybroker.CodeUnauthenticated, identitybroker.ReasonRecordNotAccepted, "sink")
	if err := setUp(nil, notAccepted); !errors.Is(err, ErrBearerRejected) {
		t.Fatalf("first refused record = %v, want the token refused", err)
	}
	if err := setUp(nil, notAccepted); !errors.Is(err, ErrIdentityBrokerUnavailable) {
		t.Fatalf("refused record again within a minute = %v, want the broker unavailable", err)
	}
	if err := setUp(nil, nil); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := setUp(nil, notAccepted); !errors.Is(err, ErrBearerRejected) {
		t.Fatalf("refused record after a setup = %v, want the token refused: the setup ended the window", err)
	}
	if rec := f.stored(t, "nightly"); rec.Digest == "" {
		t.Fatal("a refused renewal cleared the setup recorded before it")
	}
}

// TestScheduleSetupStatusFollowsTheSchedule: a trigger edit keeps the setup,
// an edit to what a run does is changed_since_setup but keeps the record, a lost grant is grant_lost, a
// passed horizon is expired, and revoking and deleting end the grant at the
// broker under the schedule's ID.
func TestScheduleSetupStatusFollowsTheSchedule(t *testing.T) {
	f := newSetupFixture(t)
	sched := f.create(t, "nightly")
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-1"), "nightly", f.digest(t, "nightly")); err != nil {
		t.Fatal(err)
	}
	id := f.broker.begins[0].ScheduleID
	edit := func(change func(*port.ScheduleSpec)) {
		t.Helper()
		spec := sched.Spec
		change(&spec)
		if _, err := f.svc.UpdateSchedule(as(t, setupAlice, ""), spec); err != nil {
			t.Fatalf("UpdateSchedule: %v", err)
		}
	}
	edit(func(s *port.ScheduleSpec) { s.Trigger = port.TriggerSpec{Cron: "0 4 * * *"} })
	if got := f.status(t, "nightly"); got.State != ScheduleSetupSetUp {
		t.Fatalf("status after a trigger edit = %+v, want set_up", got)
	}

	f.broker.mu.Lock()
	grant := f.broker.status.Grant
	f.broker.status.Grant = nil
	f.broker.mu.Unlock()
	if got := f.status(t, "nightly"); got.State != ScheduleSetupGrantLost {
		t.Fatalf("status when the broker lost the grant = %+v, want grant_lost", got)
	}
	f.broker.mu.Lock()
	f.broker.status.Grant = grant
	f.broker.mu.Unlock()

	// The broker holds the schedule revoked while the record does not, as after
	// a delete that failed once the plain revoke had gone through; and ended.
	f.broker.mu.Lock()
	held := f.broker.status
	f.broker.status.Revoked = true
	f.broker.mu.Unlock()
	if got, rec := f.status(t, "nightly"), f.stored(t, "nightly"); got.State != ScheduleSetupRevoked || rec.Revoked {
		t.Fatalf("status of a broker-revoked schedule = %+v with record %+v, want revoked and the record not revoked", got, rec)
	}
	f.broker.mu.Lock()
	f.broker.status = held
	f.broker.status.Ended = identitybroker.ReasonScheduleEnded
	f.broker.mu.Unlock()
	if got := f.status(t, "nightly"); got.State != ScheduleSetupEnded {
		t.Fatalf("status of an ended schedule = %+v, want ended", got)
	}
	f.broker.mu.Lock()
	f.broker.status = held
	f.broker.mu.Unlock()

	f.now = f.broker.horizon
	if got := f.status(t, "nightly"); got.State != ScheduleSetupExpired || !got.Horizon.Equal(f.broker.horizon) {
		t.Fatalf("status at the horizon = %+v, want expired", got)
	}
	f.now = time.Now()

	before := f.stored(t, "nightly")
	edit(func(s *port.ScheduleSpec) { s.Prompt = "close the stale issues" })
	if got, rec := f.status(t, "nightly"), f.stored(t, "nightly"); got.State != ScheduleSetupChangedSinceSetup || rec.Digest != before.Digest || rec.DigestVersion != before.DigestVersion {
		t.Fatalf("after a prompt edit, status %+v and record %+v; want changed_since_setup and the record kept as %+v", got, rec, before)
	}

	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-2"), "nightly", f.digest(t, "nightly")); err != nil {
		t.Fatal(err)
	}
	if got, rec := f.status(t, "nightly"), f.stored(t, "nightly"); got.State != ScheduleSetupSetUp || rec.Digest == "" || rec.Digest == before.Digest {
		t.Fatalf("after setting up again, status %+v and record %+v; want set_up and a new digest (old %q)", got, rec, before.Digest)
	}
	if err := f.svc.RevokeScheduleGrant(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("RevokeScheduleGrant: %v", err)
	}
	if got, rec := f.status(t, "nightly"), f.stored(t, "nightly"); got.State != ScheduleSetupRevoked || !rec.Revoked {
		t.Fatalf("after revoking, status %+v and record %+v", got, rec)
	}
	edit(func(s *port.ScheduleSpec) { s.Prompt = "close the stale issues, then report" })
	if rec := f.stored(t, "nightly"); !rec.Revoked {
		t.Fatalf("record after an edit of a revoked schedule = %+v, want the revocation kept", rec)
	}
	if err := f.svc.DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	// The owner's revocation, then the delete's own two.
	want := []identitybroker.RevokeScheduleRequest{{ScheduleID: id}, {ScheduleID: id}, {ScheduleID: id, Deleted: true}}
	if !slices.Equal(f.broker.revokes, want) {
		t.Fatalf("revocations = %+v, want %+v", f.broker.revokes, want)
	}
	// A schedule created again under the name is another schedule.
	f.create(t, "nightly")
	if got := f.status(t, "nightly"); got.State != ScheduleSetupNotSetUp {
		t.Fatalf("status of a schedule created again = %+v, want not_set_up", got)
	}
}

// storedRecord loads alice's schedule name from the store, whatever its state.
func (f *setupFixture) storedRecord(t *testing.T, name string) (port.Schedule, error) {
	t.Helper()
	ctx := as(t, setupAlice, "")
	return f.store.Load(ctx, f.svc.schedMgr.physicalScheduleName(ctx, name))
}

// wantDeleteRevokes checks the broker saw a plain revoke, then the revoke of a
// deleted schedule, both for id.
func (f *setupFixture) wantDeleteRevokes(t *testing.T, id string) {
	t.Helper()
	want := []identitybroker.RevokeScheduleRequest{{ScheduleID: id}, {ScheduleID: id, Deleted: true}}
	if !slices.Equal(f.broker.revokes, want) {
		t.Fatalf("revocations = %+v, want %+v", f.broker.revokes, want)
	}
}

// TestDeleteThroughTheManagerEndsTheGrant: the Schedule tool deletes through
// the manager, not the Service, so the manager must reach the broker itself:
// a plain revoke before the record goes and the deleted-schedule revoke after.
func TestDeleteThroughTheManagerEndsTheGrant(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-1"), "nightly", f.digest(t, "nightly")); err != nil {
		t.Fatal(err)
	}
	id := f.broker.begins[0].ScheduleID
	if err := f.svc.ScheduleManager().DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	f.wantDeleteRevokes(t, id)
	if _, err := f.storedRecord(t, "nightly"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("record after delete: err %v, want not found", err)
	}
}

// TestDeleteThroughTheServiceEndsTheGrant is the same through the Service.
func TestDeleteThroughTheServiceEndsTheGrant(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-1"), "nightly", f.digest(t, "nightly")); err != nil {
		t.Fatal(err)
	}
	id := f.broker.begins[0].ScheduleID
	if err := f.svc.DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	f.wantDeleteRevokes(t, id)
	if _, err := f.storedRecord(t, "nightly"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("record after delete: err %v, want not found", err)
	}
}

// TestDeleteOfAnOwnedPlacementEndsTheGrant: a schedule that owns its placement
// is deleted in two steps, a deleting marker and then the removal, and the
// broker hears of it around them: a plain revoke right after the marker, and
// the revoke of a deleted schedule once the record is gone. The placement is
// removed between the two: when it is, the broker has heard only the plain
// revoke and the record is still stored, carrying its deleting marker.
func TestDeleteOfAnOwnedPlacementEndsTheGrant(t *testing.T) {
	placements := &ownedSetupPlacement{}
	f := newSetupFixtureOn(t, true, placements)
	sched, err := f.svc.CreateSchedule(as(t, setupAlice, ""), port.ScheduleSpec{
		Name: "nightly", Prompt: "summarize the open issues", Trigger: port.TriggerSpec{Cron: "0 3 * * *"}, Mutating: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sched.Spec.PlacementOwned {
		t.Fatalf("the schedule does not own its placement: %+v", sched.Spec)
	}
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-1"), "nightly", f.digest(t, "nightly")); err != nil {
		t.Fatal(err)
	}
	id := f.broker.begins[0].ScheduleID
	var revokesAtDelete []identitybroker.RevokeScheduleRequest
	var recordAtDelete port.Schedule
	var recordErrAtDelete error
	placements.onDelete = func() {
		revokesAtDelete = slices.Clone(f.broker.revokes)
		recordAtDelete, recordErrAtDelete = f.storedRecord(t, "nightly")
	}
	if err := f.svc.DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	if want := []identitybroker.RevokeScheduleRequest{{ScheduleID: id}}; !slices.Equal(revokesAtDelete, want) {
		t.Fatalf("revocations when the placement was deleted = %+v, want %+v", revokesAtDelete, want)
	}
	if recordErrAtDelete != nil || recordAtDelete.State.DeletionID == "" {
		t.Fatalf("record when the placement was deleted: err %v, DeletionID %q; want it stored and marked", recordErrAtDelete, recordAtDelete.State.DeletionID)
	}
	f.wantDeleteRevokes(t, id)
	if want := []session.EnvironmentRef{sched.Spec.EnvironmentRef}; !slices.Equal(placements.deleted, want) {
		t.Fatalf("placements deleted = %v, want %v", placements.deleted, want)
	}
	if _, err := f.storedRecord(t, "nightly"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("record after delete: err %v, want not found", err)
	}
}

// TestDeleteOfAnOwnedPlacementKeepsItWhenTheBrokerRefusesTheRevoke: the revoke
// comes before the placement is removed, so a refusal leaves the placement and
// the marked record, and a retry once the broker answers finishes the delete.
func TestDeleteOfAnOwnedPlacementKeepsItWhenTheBrokerRefusesTheRevoke(t *testing.T) {
	placements := &ownedSetupPlacement{}
	f := newSetupFixtureOn(t, true, placements)
	sched, err := f.svc.CreateSchedule(as(t, setupAlice, ""), port.ScheduleSpec{
		Name: "nightly", Prompt: "summarize the open issues", Trigger: port.TriggerSpec{Cron: "0 3 * * *"}, Mutating: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sched.Spec.PlacementOwned {
		t.Fatalf("the schedule does not own its placement: %+v", sched.Spec)
	}
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-1"), "nightly", f.digest(t, "nightly")); err != nil {
		t.Fatal(err)
	}
	id := f.broker.begins[0].ScheduleID
	f.broker.revokeErr = errors.New("broker down")
	if err := f.svc.DeleteSchedule(as(t, setupAlice, ""), "nightly"); err == nil {
		t.Fatal("delete succeeded while the broker refused the revoke")
	}
	if len(placements.deleted) != 0 {
		t.Fatalf("placements deleted = %v after a refused revoke, want none", placements.deleted)
	}
	if _, err := f.storedRecord(t, "nightly"); err != nil {
		t.Fatalf("record after a failed delete: %v, want it kept", err)
	}
	f.broker.revokeErr = nil
	f.broker.revokes = nil
	if err := f.svc.DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	f.wantDeleteRevokes(t, id)
	if want := []session.EnvironmentRef{sched.Spec.EnvironmentRef}; !slices.Equal(placements.deleted, want) {
		t.Fatalf("placements deleted after the retry = %v, want %v", placements.deleted, want)
	}
	if _, err := f.storedRecord(t, "nightly"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("record after the retry: err %v, want not found", err)
	}
}

// TestDeleteKeepsTheRecordWhenTheBrokerRefusesTheRevoke: a delete the broker
// cannot be told about fails and leaves the record, so a retry still knows the
// schedule; once the broker answers, the retry finishes the delete.
func TestDeleteKeepsTheRecordWhenTheBrokerRefusesTheRevoke(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-1"), "nightly", f.digest(t, "nightly")); err != nil {
		t.Fatal(err)
	}
	id := f.broker.begins[0].ScheduleID
	f.broker.revokeErr = errors.New("broker down")
	if err := f.svc.ScheduleManager().DeleteSchedule(as(t, setupAlice, ""), "nightly"); err == nil {
		t.Fatal("delete succeeded while the broker refused the revoke")
	}
	if _, err := f.storedRecord(t, "nightly"); err != nil {
		t.Fatalf("record after a failed delete: %v, want it kept", err)
	}
	if want := []identitybroker.RevokeScheduleRequest{{ScheduleID: id}}; !slices.Equal(f.broker.revokes, want) {
		t.Fatalf("revocations after the failure = %+v, want %+v", f.broker.revokes, want)
	}
	f.broker.revokeErr = nil
	f.broker.revokes = nil
	if err := f.svc.ScheduleManager().DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	f.wantDeleteRevokes(t, id)
	if _, err := f.storedRecord(t, "nightly"); !errors.Is(err, port.ErrScheduleNotFound) {
		t.Fatalf("record after the retry: err %v, want not found", err)
	}
}

// TestDeleteOfAScheduleNeverSetUpStillTellsTheBroker: the broker may hold a
// setup in progress for a schedule that was never set up, so both revokes go.
// A delete of a schedule already gone tells the broker nothing.
func TestDeleteOfAScheduleNeverSetUpStillTellsTheBroker(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	stored, err := f.storedRecord(t, "nightly")
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := ScheduleGrantRef(stored, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.ScheduleManager().DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	f.wantDeleteRevokes(t, id)
	f.broker.revokes = nil
	if err := f.svc.ScheduleManager().DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil || len(f.broker.revokes) != 0 {
		t.Fatalf("second delete: err %v, revokes %+v; want none", err, f.broker.revokes)
	}
}

// TestDeleteLeavesTheBrokerAloneWhereGrantsAreOff: with a broker but schedule
// grants turned off, deleting a schedule is what it was without a broker. It
// succeeds even though the broker would refuse a revoke, and tells it nothing.
// Revoking a grant is refused as unavailable, also without a broker call.
func TestDeleteLeavesTheBrokerAloneWhereGrantsAreOff(t *testing.T) {
	f := newSetupFixtureWith(t, false)
	f.broker.revokeErr = errors.New("broker down")
	f.create(t, "nightly")
	if err := f.svc.RevokeScheduleGrant(as(t, setupAlice, ""), "nightly"); !errors.Is(err, ErrScheduleSetupUnavailable) {
		t.Fatalf("RevokeScheduleGrant = %v, want ErrScheduleSetupUnavailable", err)
	}
	if err := f.svc.DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	f.create(t, "weekly")
	if err := f.svc.ScheduleManager().DeleteSchedule(as(t, setupAlice, ""), "weekly"); err != nil {
		t.Fatalf("manager DeleteSchedule: %v", err)
	}
	if len(f.broker.revokes) != 0 || len(f.broker.begins) != 0 {
		t.Fatalf("broker calls = revokes %+v, begins %+v; want none", f.broker.revokes, f.broker.begins)
	}
}

// nanPriorityStore loads every record with a part whose priority is NaN, which
// JSON cannot encode, so the record has no digest. The wire accepts such a
// priority and a store that does not encode records keeps it.
type nanPriorityStore struct{ port.ScheduleStore }

func (s nanPriorityStore) Load(ctx context.Context, name string) (port.Schedule, error) {
	sched, err := s.ScheduleStore.Load(ctx, name)
	sched.Spec.Parts = []session.Content{{BlockKind: session.BlockResourceLink, Priority: math.NaN()}}
	return sched, err
}

// TestDeleteStillEndsTheGrantOfAScheduleWithNoDigest: the grant's ID needs no
// digest, so a stored schedule whose digest cannot be computed is still
// revoked at the broker when it is deleted, and by RevokeScheduleGrant.
func TestDeleteStillEndsTheGrantOfAScheduleWithNoDigest(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	stored, err := f.storedRecord(t, "nightly")
	if err != nil {
		t.Fatal(err)
	}
	id := storedScheduleGrantID(stored)
	if _, _, err := ScheduleGrantRef(stored, ""); err != nil {
		t.Fatalf("control: the plain record has a digest: %v", err)
	}
	if _, err := scheduleDigest(port.ScheduleSpec{Parts: []session.Content{{Priority: math.NaN()}}}, "1"); err == nil {
		t.Fatal("control: a NaN priority has a digest")
	}
	f.svc.schedMgr.schedStore = nanPriorityStore{f.svc.schedMgr.schedStore}
	// Recording the revocation saves the NaN record, which this store refuses;
	// what matters is that the broker was told.
	_ = f.svc.RevokeScheduleGrant(as(t, setupAlice, ""), "nightly")
	if want := []identitybroker.RevokeScheduleRequest{{ScheduleID: id}}; !slices.Equal(f.broker.revokes, want) {
		t.Fatalf("revocations after revoke = %+v, want %+v", f.broker.revokes, want)
	}
	f.broker.revokes = nil
	if err := f.svc.DeleteSchedule(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatalf("DeleteSchedule: %v", err)
	}
	f.wantDeleteRevokes(t, id)
}

// TestScheduleSetupWithoutTheIdentityBroker: setup is unavailable and reads
// carry no setup status.
func TestScheduleSetupWithoutTheIdentityBroker(t *testing.T) {
	store := newScheduleSessionStore()
	svc, err := NewService(Config{Engine: brokerEngineResult().Engine, Store: store, PlacementProvider: brokerPlacementProvider{}, PlacementScope: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	sched, err := svc.CreateSchedule(t.Context(), port.ScheduleSpec{Name: "nightly", Prompt: "p", Trigger: port.TriggerSpec{Cron: "0 3 * * *"}, Mode: session.ModePlan})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetUpSchedule(t.Context(), "nightly", "1:x"); !errors.Is(err, ErrScheduleSetupUnavailable) {
		t.Fatalf("setup without the identity broker = %v", err)
	}
	if got := svc.scheduleProto(t.Context(), sched); got.GetSetup() != nil {
		t.Fatalf("schedule read without the identity broker carries setup %v", got.GetSetup())
	}
	if slices.Contains(serverFeatures(svc.featureScope()), FeatureScheduleSetup) {
		t.Fatal("schedule_setup advertised without the identity broker")
	}
}

// TestScheduleGrantRefMatchesWhatSetupSentTheBroker: for each of two owners
// with a schedule of the same name, ScheduleGrantRef of the record the store
// holds gives the ID and digest setup sent the broker, so a scheduled run
// computing them from the stored schedule agrees with setup. The two owners'
// IDs differ.
func TestScheduleGrantRefMatchesWhatSetupSentTheBroker(t *testing.T) {
	f := newSetupFixture(t)
	bob := &session.Principal{Issuer: setupAlice.Issuer, Subject: "bob-7", GrantType: session.GrantTypeUser}
	ids := map[string]bool{}
	for i, owner := range []*session.Principal{setupAlice, bob} {
		ctx := as(t, owner, "")
		if _, err := f.svc.CreateSchedule(ctx, port.ScheduleSpec{
			Name: "nightly", Prompt: "summarize the open issues", Trigger: port.TriggerSpec{Cron: "0 3 * * *"}, Mode: session.ModePlan,
		}); err != nil {
			t.Fatalf("CreateSchedule for %s: %v", owner.Subject, err)
		}
		if _, err := f.svc.SetUpSchedule(as(t, owner, "token-"+owner.Subject), "nightly", f.digestFor(t, owner, "nightly")); err != nil {
			t.Fatalf("SetUpSchedule for %s: %v", owner.Subject, err)
		}
		stored, err := f.store.Load(ctx, f.svc.schedMgr.physicalScheduleName(ctx, "nightly"))
		if err != nil {
			t.Fatal(err)
		}
		id, digest, err := ScheduleGrantRef(stored, "")
		if err != nil {
			t.Fatal(err)
		}
		begin := f.broker.begins[i]
		if id != begin.ScheduleID || digest != begin.Digest {
			t.Fatalf("%s: ScheduleGrantRef = %q, %+v; setup sent %q, %+v", owner.Subject, id, digest, begin.ScheduleID, begin.Digest)
		}
		if explicit, explicitDigest, err := ScheduleGrantRef(stored, ScheduleDigestVersion); err != nil || explicit != id || explicitDigest != digest {
			t.Fatalf("%s: an explicit current version gave %q, %+v, %v; want %q, %+v", owner.Subject, explicit, explicitDigest, err, id, digest)
		}
		if digest.Version != ScheduleDigestVersion {
			t.Fatalf("%s: digest version %q, want %q", owner.Subject, digest.Version, ScheduleDigestVersion)
		}
		if _, _, err := ScheduleGrantRef(stored, "no-such-version"); err == nil {
			t.Fatalf("%s: an unknown digest version was accepted", owner.Subject)
		}
		ids[id] = true
	}
	if len(ids) != 2 {
		t.Fatalf("the two owners' schedules share a grant ID: %v", ids)
	}
}

// TestScheduleSetupRefusesAScheduleChangedSinceItWasRead: setup names the
// digest its owner reviewed. A different or empty one is refused before the
// access token is taken, so the token is still there and the broker was not
// called; a matching one succeeds and reports the digest read.
func TestScheduleSetupRefusesAScheduleChangedSinceItWasRead(t *testing.T) {
	f := newSetupFixture(t)
	sched := f.create(t, "nightly")
	read := f.digest(t, "nightly")

	// A prompt edit after the read changes the digest: refused, token kept.
	spec := sched.Spec
	spec.Prompt = "close every issue"
	if _, err := f.svc.UpdateSchedule(as(t, setupAlice, ""), spec); err != nil {
		t.Fatal(err)
	}
	ctx := as(t, setupAlice, "fresh-token-1")
	if _, err := f.svc.SetUpSchedule(ctx, "nightly", read); !errors.Is(err, ErrFailedPrecondition) {
		t.Fatalf("setup of a schedule whose prompt changed since the read = %v, want ErrFailedPrecondition", err)
	}
	if len(f.broker.begins) != 0 {
		t.Fatalf("the broker saw %d begins for a refused setup", len(f.broker.begins))
	}
	if _, err := f.svc.SetUpSchedule(ctx, "nightly", ""); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("setup with an empty digest = %v, want ErrInvalidArgument", err)
	}
	if token := takeRequestAccessToken(ctx); token.IsZero() {
		t.Fatal("a refused setup spent the request's access token")
	}

	// The digest read again matches, and the status returned carries it.
	read = f.digest(t, "nightly")
	res, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token-2"), "nightly", read)
	if err != nil || res.Status.Digest != read {
		t.Fatalf("setup with the digest read = %+v, %v; want success with digest %q", res, err, read)
	}
}

// TestScheduleSetupDigestIgnoresTheTrigger: a trigger-only edit between the
// read and the setup leaves the digest alone, so setup succeeds.
func TestScheduleSetupDigestIgnoresTheTrigger(t *testing.T) {
	f := newSetupFixture(t)
	sched := f.create(t, "nightly")
	read := f.digest(t, "nightly")
	spec := sched.Spec
	spec.Trigger = port.TriggerSpec{Cron: "0 4 * * *"}
	if _, err := f.svc.UpdateSchedule(as(t, setupAlice, ""), spec); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token"), "nightly", read); err != nil {
		t.Fatalf("setup after a trigger-only edit = %v, want success", err)
	}
}

// TestScheduleSetupStatusCarriesTheDigest: the status read shows the
// schedule's current digest in every state.
func TestScheduleSetupStatusCarriesTheDigest(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	want, err := scheduleDigest(f.storedSpec(t, "nightly"), ScheduleDigestVersion)
	if err != nil {
		t.Fatal(err)
	}
	wantString := scheduleDigestString(want)
	if got := f.status(t, "nightly"); got.State != ScheduleSetupNotSetUp || got.Digest != wantString {
		t.Fatalf("not_set_up status = %+v, want digest %q", got, wantString)
	}
	if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "fresh-token"), "nightly", wantString); err != nil {
		t.Fatal(err)
	}
	if got := f.status(t, "nightly"); got.State != ScheduleSetupSetUp || got.Digest != wantString {
		t.Fatalf("set_up status = %+v, want digest %q", got, wantString)
	}
	f.now = f.broker.horizon
	if got := f.status(t, "nightly"); got.State != ScheduleSetupExpired || got.Digest != wantString {
		t.Fatalf("expired status = %+v, want digest %q", got, wantString)
	}
	f.now = time.Now()
	if err := f.svc.RevokeScheduleGrant(as(t, setupAlice, ""), "nightly"); err != nil {
		t.Fatal(err)
	}
	if got := f.status(t, "nightly"); got.State != ScheduleSetupRevoked || got.Digest != wantString {
		t.Fatalf("revoked status = %+v, want digest %q", got, wantString)
	}
}

// storedSpec is the stored spec of alice's schedule name.
func (f *setupFixture) storedSpec(t *testing.T, name string) port.ScheduleSpec {
	t.Helper()
	ctx := as(t, setupAlice, "")
	sched, err := f.store.Load(ctx, f.svc.schedMgr.physicalScheduleName(ctx, name))
	if err != nil {
		t.Fatal(err)
	}
	return sched.Spec
}

// TestScheduleSetupOverHTTPRequiresTheDigest: POST /setup with no body or no
// expected_digest is a 400, a stale digest is a 412, and neither spends the
// request's access token.
func TestScheduleSetupOverHTTPRequiresTheDigest(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	handler := NewHTTPHandler(f.svc)
	post := func(body string) (int, context.Context) {
		ctx := as(t, setupAlice, "fresh-token")
		req := httptest.NewRequest(http.MethodPost, "/v1/schedules/nightly/setup", strings.NewReader(body)).WithContext(ctx)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code, ctx
	}
	for name, body := range map[string]string{"no body": "", "empty digest": `{"expected_digest": ""}`, "no digest": `{}`} {
		if code, ctx := post(body); code != http.StatusBadRequest || takeRequestAccessToken(ctx).IsZero() {
			t.Fatalf("%s: status %d, want 400 with the token kept", name, code)
		}
	}
	if code, ctx := post(`{"expected_digest": "1:stale"}`); code != http.StatusPreconditionFailed || takeRequestAccessToken(ctx).IsZero() {
		t.Fatalf("stale digest: status %d, want 412 with the token kept", code)
	}
	if code, _ := post(`{"expected_digest": "` + f.digest(t, "nightly") + `"}`); code != http.StatusOK {
		t.Fatalf("current digest: status %d, want 200", code)
	}
}

// failingSaveStore fails every Save while failSave is set. Creates and loads
// pass through, so a schedule can be created and read while saves fail.
type failingSaveStore struct {
	port.ScheduleStore
	mu       sync.Mutex
	failSave bool
}

func (s *failingSaveStore) setFailSave(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failSave = v
}

func (s *failingSaveStore) Save(ctx context.Context, sched port.Schedule) error {
	s.mu.Lock()
	fail := s.failSave
	s.mu.Unlock()
	if fail {
		return errors.New("schedule store unavailable")
	}
	return s.ScheduleStore.Save(ctx, sched)
}

func (s *failingSaveStore) Create(ctx context.Context, sched port.Schedule) error {
	return s.ScheduleStore.(port.ScheduleCreator).Create(ctx, sched)
}

// TestScheduleSetupStoreWriteFailureLeavesTheGrantLive pins an accepted gap:
// setup completes at the broker, which holds the grant, and only then writes
// the setup record to the schedule store. When that write fails, setup
// returns an error and the grant stays live. Status reads the store first, so
// it lags the grant: a first setup reads not_set_up, a renewal keeps the old
// record's horizon. Setting the schedule up again writes the record and heals
// it. The grant is not revoked on a failed save because that would stop a
// working renewal. This stays until broker state is durable (#2563), when
// status can come from the grant itself; a change to this behaviour must
// update this test on purpose.
func TestScheduleSetupStoreWriteFailureLeavesTheGrantLive(t *testing.T) {
	newFixture := func(t *testing.T) (*setupFixture, *failingSaveStore) {
		f := newSetupFixture(t)
		store := &failingSaveStore{ScheduleStore: f.svc.schedMgr.schedStore}
		f.svc.schedMgr.schedStore = store
		return f, store
	}
	// grantHeld is the grant the broker holds for the schedule its last
	// completed setup was for.
	grantHeld := func(t *testing.T, f *setupFixture) *identitybroker.ScheduleGrantView {
		t.Helper()
		if len(f.broker.completes) == 0 {
			t.Fatal("the broker completed no setup")
		}
		id := f.broker.completes[len(f.broker.completes)-1].ScheduleID
		st, err := f.broker.FindSchedule(t.Context(), identitybroker.FindScheduleRequest{ScheduleID: id})
		if err != nil {
			t.Fatal(err)
		}
		return st.Grant
	}

	t.Run("first setup", func(t *testing.T) {
		f, store := newFixture(t)
		f.create(t, "nightly")
		digest := f.digest(t, "nightly")

		store.setFailSave(true)
		if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "token-1"), "nightly", digest); err == nil {
			t.Fatal("SetUpSchedule succeeded although the setup record could not be written")
		}
		if len(f.broker.completes) != 1 || grantHeld(t, f) == nil {
			t.Fatalf("broker completes = %d; want one, with the grant held", len(f.broker.completes))
		}
		if got := f.status(t, "nightly"); got.State != ScheduleSetupNotSetUp {
			t.Fatalf("status after the failed save = %+v, want not_set_up", got)
		}

		store.setFailSave(false)
		if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "token-2"), "nightly", digest); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if got := f.status(t, "nightly"); got.State != ScheduleSetupSetUp {
			t.Fatalf("status after the retry = %+v, want set_up", got)
		}
	})

	t.Run("renewal", func(t *testing.T) {
		f, store := newFixture(t)
		f.create(t, "nightly")
		digest := f.digest(t, "nightly")
		if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "token-1"), "nightly", digest); err != nil {
			t.Fatalf("first setup: %v", err)
		}
		oldHorizon := f.broker.horizon

		newHorizon := oldHorizon.Add(time.Hour)
		f.broker.horizon = newHorizon
		store.setFailSave(true)
		if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "token-2"), "nightly", digest); err == nil {
			t.Fatal("renewal succeeded although the setup record could not be written")
		}
		if g := grantHeld(t, f); g == nil || !g.Horizon.Equal(newHorizon) {
			t.Fatalf("broker grant = %+v, want the new horizon", g)
		}
		if got := f.status(t, "nightly"); got.State != ScheduleSetupSetUp || !got.Horizon.Equal(oldHorizon) {
			t.Fatalf("status after the failed save = %+v, want set_up with the old horizon", got)
		}

		store.setFailSave(false)
		if _, err := f.svc.SetUpSchedule(as(t, setupAlice, "token-3"), "nightly", digest); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if got := f.status(t, "nightly"); got.State != ScheduleSetupSetUp || !got.Horizon.Equal(newHorizon) {
			t.Fatalf("status after the retry = %+v, want set_up with the new horizon", got)
		}
	})
}
