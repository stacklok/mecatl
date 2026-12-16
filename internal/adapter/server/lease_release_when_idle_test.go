package server_test

import (
	"bufio"
	"context"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memlease"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/permstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// These tests cover Config.LeaseReleaseWhenIdle: two Services (replicas) share one
// store and one lease backend, as mecak8s replicas do, and a fake clock drives
// the lease TTL.

const idleTTL = time.Minute

func newIdleClock() *awaitingLeaseClock {
	return &awaitingLeaseClock{now: time.Unix(1_700_000_000, 0)}
}

// idleLease wraps the shared lease backend and records the calls the policy is
// about: successful acquires, renewals and releases.
type idleLease struct {
	port.SessionLease
	mu       sync.Mutex
	acquires int
	releases int
	renews   int
	// beforeRelease runs before every Release reaches the backend.
	beforeRelease func(releaseIndex int)
	// granted records every successful Acquire, in order.
	granted []port.Lease
}

func newIdleLease(inner port.SessionLease) *idleLease {
	return &idleLease{SessionLease: inner}
}

func (l *idleLease) Acquire(ctx context.Context, id session.SessionID, owner string) (port.Lease, error) {
	got, err := l.SessionLease.Acquire(ctx, id, owner)
	if err == nil {
		l.mu.Lock()
		l.acquires++
		l.granted = append(l.granted, got)
		l.mu.Unlock()
	}
	return got, err
}

// lastGranted returns the most recent successful Acquire.
func (l *idleLease) lastGranted(t *testing.T) port.Lease {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.granted) == 0 {
		t.Fatal("no lease was granted")
	}
	return l.granted[len(l.granted)-1]
}

func (l *idleLease) Renew(ctx context.Context, held port.Lease) (port.Lease, error) {
	got, err := l.SessionLease.Renew(ctx, held)
	if err == nil {
		l.mu.Lock()
		l.renews++
		l.mu.Unlock()
	}
	return got, err
}

func (l *idleLease) Release(ctx context.Context, held port.Lease) error {
	l.mu.Lock()
	l.releases++
	index := l.releases
	hook := l.beforeRelease
	l.mu.Unlock()
	if hook != nil {
		hook(index)
	}
	return l.SessionLease.Release(ctx, held)
}

func (l *idleLease) counts() (acquires, releases, renews int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.acquires, l.releases, l.renews
}

// free reports whether another owner could take the lease for id right now. It
// goes to the backend directly, so it is not counted, and it gives the lease
// back at once.
func (l *idleLease) free(t *testing.T, id session.SessionID) bool {
	t.Helper()
	got, err := l.SessionLease.Acquire(context.Background(), id, "probe")
	if errors.Is(err, port.ErrLeaseHeld) {
		return false
	}
	if err != nil {
		t.Fatalf("probe Acquire: %v", err)
	}
	if err := l.SessionLease.Release(context.Background(), got); err != nil {
		t.Fatalf("probe Release: %v", err)
	}
	return true
}

// idleStore counts the saves that reach the shared store.
type idleStore struct {
	*memstore.Store
	mu       sync.Mutex
	saves    int
	terminal int // saves of a completed, failed or cancelled snapshot that have returned
}

func (s *idleStore) Save(ctx context.Context, sess *session.Session) error {
	err := s.Store.Save(ctx, sess)
	s.mu.Lock()
	s.saves++
	if err == nil && (sess.State == session.StateCompleted || sess.State == session.StateFailed || sess.State == session.StateCancelled) {
		s.terminal++
	}
	s.mu.Unlock()
	return err
}

func (s *idleStore) counts() (saves, terminal int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saves, s.terminal
}

// idleGateProvider holds a turn open until release is closed or the run is
// cancelled, then answers with text.
type idleGateProvider struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	text    string
}

func newIdleGateProvider(text string) *idleGateProvider {
	return &idleGateProvider{entered: make(chan struct{}), release: make(chan struct{}), text: text}
}

func (p *idleGateProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	p.once.Do(func() { close(p.entered) })
	select {
	case <-p.release:
	case <-ctx.Done():
		return func(yield func(port.Chunk, error) bool) {
			yield(port.Chunk{Kind: port.ChunkDone, Stop: session.StopCancelled}, nil)
		}, nil
	}
	return mockllm.New(mockllm.TextTurn(p.text)).Stream(ctx, req)
}

func (*idleGateProvider) Capabilities() port.ProviderCapabilities { return port.ProviderCapabilities{} }

// idleCountingProvider answers every turn with text and records how many turns
// were in flight at once across every replica sharing it.
type idleCountingProvider struct {
	inflight atomic.Int64
	maxSeen  atomic.Int64
}

func (p *idleCountingProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	inner, err := mockllm.New(mockllm.TextTurn("ok")).Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	return func(yield func(port.Chunk, error) bool) {
		now := p.inflight.Add(1)
		defer p.inflight.Add(-1)
		for {
			seen := p.maxSeen.Load()
			if now <= seen || p.maxSeen.CompareAndSwap(seen, now) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		for chunk, cerr := range inner {
			if !yield(chunk, cerr) {
				return
			}
		}
	}, nil
}

func (*idleCountingProvider) Capabilities() port.ProviderCapabilities {
	return port.ProviderCapabilities{}
}

type idleReplica struct {
	svc        *server.Service
	owner      string
	capability *server.SessionMutationCapability
	guarded    port.SessionStore
}

type idleOptions struct {
	release     bool
	llm         port.LLMProvider
	noEngineSav bool // engine without a Store: the service saves the terminal snapshot in the relay
	renew       time.Duration
	tools       []tool.Tool
	mutate      func(*server.Config)
}

func newIdleReplica(t *testing.T, owner string, store port.SessionStore, lease port.SessionLease, clock *awaitingLeaseClock, o idleOptions) *idleReplica {
	t.Helper()
	if o.llm == nil {
		o.llm = mockllm.New(mockllm.TextTurn("ok"), mockllm.TextTurn("ok"), mockllm.TextTurn("ok"), mockllm.TextTurn("ok"))
	}
	if o.renew == 0 {
		o.renew = time.Hour // the renewer never ticks unless a test asks for it
	}
	capability := server.NewSessionMutationCapability(true)
	catalog := tool.NewCatalog()
	for _, one := range o.tools {
		catalog.MustRegister(one)
	}
	deps := agent.Deps{LLM: o.llm, Catalog: catalog, Policy: permpolicy.NewPolicy(nil, permstore.New()), Model: "test-model"}
	if !o.noEngineSav {
		deps.Store = capability.GuardStore(store)
	}
	cfg := server.Config{
		Engine:               agent.NewEngine(deps),
		Store:                store,
		SessionLease:         lease,
		LeaseOwner:           owner,
		LeaseTTL:             idleTTL,
		LeaseRenewInterval:   o.renew,
		MutationCapability:   capability,
		Now:                  clock.Now,
		LeaseReleaseWhenIdle: o.release,
	}
	if o.mutate != nil {
		o.mutate(&cfg)
	}
	svc, err := newPlacementTestService(cfg)
	if err != nil {
		t.Fatalf("new service %s: %v", owner, err)
	}
	t.Cleanup(svc.Close)
	return &idleReplica{svc: svc, owner: owner, capability: capability, guarded: capability.GuardStore(store)}
}

// idleCluster is two replicas over one store and one lease backend.
type idleCluster struct {
	clock *awaitingLeaseClock
	store *idleStore
	lease *idleLease
	a, b  *idleReplica
}

// newIdleCluster builds replica A and replica B from their own options.
func newIdleCluster(t *testing.T, a, b idleOptions) *idleCluster {
	t.Helper()
	clock := newIdleClock()
	c := &idleCluster{
		clock: clock,
		store: &idleStore{Store: memstore.New()},
		lease: newIdleLease(memlease.New(clock, idleTTL)),
	}
	c.a = newIdleReplica(t, "replica-a", c.store, c.lease, clock, a)
	c.b = newIdleReplica(t, "replica-b", c.store, c.lease, clock, b)
	return c
}

var (
	idleOn  = idleOptions{release: true}
	idleOff = idleOptions{}
)

// waitIdleReleases waits until the lease has been released want times. A wire
// relay releases after the client has seen the terminal event, so a test that
// drives a relay cannot read the count the moment the stream ends.
func waitIdleReleases(t *testing.T, l *idleLease, want int) {
	t.Helper()
	if !eventually(5*time.Second, func() bool { _, releases, _ := l.counts(); return releases == want }) {
		_, releases, _ := l.counts()
		t.Fatalf("lease releases = %d, want %d", releases, want)
	}
}

func idleCreate(t *testing.T, r *idleReplica) session.SessionID {
	t.Helper()
	sess, err := r.svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return sess.ID
}

// idleTurn runs one prompt to its end on r, the way a wire relay does.
func idleTurn(t *testing.T, r *idleReplica, id session.SessionID, text string) string {
	t.Helper()
	return idleTurnAs(context.Background(), t, r, id, text)
}

// idleTurnAs is idleTurn with the caller's context, which can carry a principal.
func idleTurnAs(ctx context.Context, t *testing.T, r *idleReplica, id session.SessionID, text string) string {
	t.Helper()
	run, err := r.svc.StartRun(ctx, id, text)
	if err != nil {
		t.Fatalf("StartRun on %s: %v", r.owner, err)
	}
	got := drainServerRun(run)
	r.svc.FinishRun(id, run)
	return got
}

func idleMessages(t *testing.T, store port.SessionStore, id session.SessionID) []string {
	t.Helper()
	sess, err := store.Load(context.Background(), id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var out []string
	for _, m := range sess.Conversation.Messages {
		out = append(out, string(m.Role)+":"+m.Text)
	}
	return out
}

// TestLeaseReleaseWhenIdleOffHoldsLeaseAfterRun: the default keeps today's behaviour.
// The lease stays with the replica that ran the turn, so the other replica is
// refused until it goes away.
func TestLeaseReleaseWhenIdleOffHoldsLeaseAfterRun(t *testing.T) {
	c := newIdleCluster(t, idleOff, idleOff)
	id := idleCreate(t, c.a)
	idleTurn(t, c.a, id, "first")

	if _, releases, _ := c.lease.counts(); releases != 0 {
		t.Fatalf("lease releases after a settled run with the option off = %d, want 0", releases)
	}
	if got := c.a.svc.ActiveRuns(); got != 1 {
		t.Fatalf("ActiveRuns with the lease held = %d, want 1", got)
	}
	if c.lease.free(t, id) {
		t.Fatal("lease is free after a settled run with the option off, want it held")
	}
	if _, err := c.b.svc.StartRun(context.Background(), id, "second"); !errors.Is(err, server.ErrSessionLeasedElsewhere) {
		t.Fatalf("StartRun on B = %v, want ErrSessionLeasedElsewhere", err)
	}
}

// TestLeaseReleaseWhenIdleHandsSessionOverBetweenTurns: with the option on, B takes
// the session as soon as A's run has settled, with no clock advance, and the
// session's identity survives A -> B -> A.
func TestLeaseReleaseWhenIdleHandsSessionOverBetweenTurns(t *testing.T) {
	c := newIdleCluster(t,
		idleOptions{release: true, llm: mockllm.New(mockllm.TextTurn("reply one"), mockllm.TextTurn("reply three"))},
		idleOptions{release: true, llm: mockllm.New(mockllm.TextTurn("reply two"))})
	ctx := context.Background()
	owner := &session.Principal{Issuer: "https://issuer.example.com", Subject: "alice"}
	as := session.WithPrincipal(ctx, owner)
	createdSess, err := c.a.svc.CreateSession(as, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	id := createdSess.ID
	created, err := c.store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if created.Owner == nil || created.Owner.Subject != owner.Subject || created.Owner.Issuer != owner.Issuer {
		t.Fatalf("created owner = %+v, want %+v", created.Owner, owner)
	}
	if created.Incarnation() == "" {
		t.Fatal("created session has no incarnation")
	}

	idleTurnAs(as, t, c.a, id, "first")
	waitIdleReleases(t, c.lease, 1)
	if !c.lease.free(t, id) {
		t.Fatal("lease is still held after A's run settled")
	}
	if got := c.a.svc.ActiveRuns(); got != 0 {
		t.Fatalf("A ActiveRuns after settle = %d, want 0", got)
	}

	afterFirst, err := c.store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := idleTurnAs(as, t, c.b, id, "second"); got != "reply two" {
		t.Fatalf("B reply = %q", got)
	}
	afterB, err := c.store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := idleTurnAs(as, t, c.a, id, "third"); got != "reply three" {
		t.Fatalf("A reply = %q", got)
	}
	afterA, err := c.store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"user:first", "assistant:reply one", "user:second", "assistant:reply two", "user:third", "assistant:reply three"}
	got := idleMessages(t, c.store, id)
	if !slices.Equal(got, want) {
		t.Fatalf("transcript = %q, want %q", got, want)
	}
	for name, sess := range map[string]*session.Session{"after B adopted it": afterB, "after A adopted it back": afterA} {
		if sess.Incarnation() != created.Incarnation() {
			t.Errorf("incarnation %s = %q, want %q", name, sess.Incarnation(), created.Incarnation())
		}
		if sess.ID != created.ID || sess.Mode != created.Mode || sess.EnvironmentRef != created.EnvironmentRef {
			t.Errorf("session identity changed %s: %+v vs %+v", name, sess, created)
		}
		if sess.Owner == nil || *sess.Owner != *created.Owner {
			t.Errorf("owner changed %s: %+v, want %+v", name, sess.Owner, created.Owner)
		}
	}
	// Counters are per run (a new prompt resets them): each replica saves the
	// totals of its own one-model-call turn, with nothing left over from the
	// previous holder's run.
	for name, sess := range map[string]*session.Session{"A's first turn": afterFirst, "B's turn": afterB, "A's turn after B": afterA} {
		if want := (session.Counters{Turns: 1}); sess.Counters != want {
			t.Errorf("counters after %s = %+v, want %+v", name, sess.Counters, want)
		}
	}
	waitIdleReleases(t, c.lease, 3)
}

// TestLeaseReleaseWhenIdleHoldsAndRenewsWhileRunLive: while a run is live the lease is
// held and renewed, however far the clock moves, so the other replica is refused.
// TestLeaseReleaseWhenIdleCrashedHolderIsTakenOverAfterTTL (#3193 AC 7): when
// the holder dies mid-run it never releases or renews. Another replica is
// refused until the lease TTL has passed, then takes the session over with a
// strictly higher fencing token, and the session keeps its incarnation. The dead
// holder is emulated by a lease acquired under A's owner that nothing renews.
func TestLeaseReleaseWhenIdleCrashedHolderIsTakenOverAfterTTL(t *testing.T) {
	c := newIdleCluster(t, idleOn, idleOptions{release: true, llm: mockllm.New(mockllm.TextTurn("taken over"))})
	ctx := context.Background()
	id := idleCreate(t, c.a)
	created, err := c.store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	dead, err := c.lease.Acquire(ctx, id, "replica-a")
	if err != nil {
		t.Fatalf("acquire for the dead holder: %v", err)
	}

	if _, err := c.b.svc.StartRun(ctx, id, "too early"); !errors.Is(err, server.ErrSessionLeasedElsewhere) {
		t.Fatalf("StartRun on B before the TTL = %v, want ErrSessionLeasedElsewhere", err)
	}

	c.clock.advance(idleTTL + time.Second)
	if got := idleTurn(t, c.b, id, "after the TTL"); got != "taken over" {
		t.Fatalf("B reply after the TTL = %q", got)
	}
	taken := c.lease.lastGranted(t)
	if taken.Owner != "replica-b" || taken.Token <= dead.Token {
		t.Fatalf("takeover lease = owner %q token %d, want replica-b with a token above the dead holder's %d", taken.Owner, taken.Token, dead.Token)
	}
	after, err := c.store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Incarnation() != created.Incarnation() {
		t.Fatalf("incarnation after takeover = %q, want %q", after.Incarnation(), created.Incarnation())
	}
}

func TestLeaseReleaseWhenIdleHoldsAndRenewsWhileRunLive(t *testing.T) {
	gate := newIdleGateProvider("slow reply")
	c := newIdleCluster(t, idleOptions{release: true, llm: gate, renew: 2 * time.Millisecond}, idleOn)
	id := idleCreate(t, c.a)

	run, err := c.a.svc.StartRun(context.Background(), id, "go")
	if err != nil {
		t.Fatal(err)
	}
	waitForSignal(t, gate.entered, "A's run to reach the model")
	if _, err := c.b.svc.StartRun(context.Background(), id, "intrude"); !errors.Is(err, server.ErrSessionLeasedElsewhere) {
		t.Fatalf("StartRun on B during A's run = %v, want ErrSessionLeasedElsewhere", err)
	}

	// Walk the clock past the TTL in steps shorter than it, letting the renewer
	// run between steps: only a renewed lease outlives the TTL.
	for range 3 {
		_, _, before := c.lease.counts()
		c.clock.advance(idleTTL * 2 / 3)
		if !eventually(3*time.Second, func() bool { _, _, now := c.lease.counts(); return now >= before+2 }) {
			t.Fatal("the renewer did not renew after the clock moved")
		}
	}
	if _, err := c.b.svc.StartRun(context.Background(), id, "intrude"); !errors.Is(err, server.ErrSessionLeasedElsewhere) {
		t.Fatalf("StartRun on B after the TTL passed on a renewed lease = %v, want ErrSessionLeasedElsewhere", err)
	}
	if _, releases, _ := c.lease.counts(); releases != 0 {
		t.Fatalf("lease released %d times while the run was live", releases)
	}

	close(gate.release)
	drainServerRun(run)
	c.a.svc.FinishRun(id, run)
	waitIdleReleases(t, c.lease, 1)
	if got := idleTurn(t, c.b, id, "now me"); got != "ok" {
		t.Fatalf("B reply after the handoff = %q", got)
	}
}

// TestLeaseReleaseWhenIdleReleasesAfterTerminalSave: a replica never releases a lease
// for a snapshot it has not written. The engine has no store of its own here, so
// the terminal snapshot is saved by the service's relay, over HTTP.
func TestLeaseReleaseWhenIdleReleasesAfterTerminalSave(t *testing.T) {
	clock := newIdleClock()
	store := &idleStore{Store: memstore.New()}
	lease := newIdleLease(memlease.New(clock, idleTTL))
	lease.beforeRelease = func(index int) {
		if _, terminal := store.counts(); terminal < index {
			t.Errorf("release %d reached the lease backend after %d terminal saves: released before the terminal snapshot was saved", index, terminal)
		}
	}
	a := newIdleReplica(t, "replica-a", store, lease, clock, idleOptions{release: true, noEngineSav: true,
		llm: mockllm.New(mockllm.TextTurn("one"))})
	srv := httptest.NewServer(server.NewHTTPHandler(a.svc))
	defer srv.Close()
	id := createHTTPSession(t, srv)

	resp, err := http.Post(srv.URL+"/v1/sessions/"+id+"/prompt", "application/json", strings.NewReader(`{"text":"look"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	parseSSE(t, bufio.NewReader(resp.Body))

	waitIdleReleases(t, lease, 1)
	if _, terminal := store.counts(); terminal != 1 {
		t.Fatalf("terminal saves = %d, want 1", terminal)
	}
	if !lease.free(t, session.SessionID(id)) {
		t.Fatal("lease still held after the release")
	}
}

// TestLeaseReleaseWhenIdleReleasesEveryTerminal: failed and cancelled runs give the
// lease back like completed ones, and only after their terminal snapshot is saved.
func TestLeaseReleaseWhenIdleReleasesEveryTerminal(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		c := newIdleCluster(t, idleOptions{release: true, llm: mockllm.New(mockllm.ErrorTurn(errors.New("provider down")))}, idleOn)
		requireReleaseAfterTerminalSave(t, c)
		id := idleCreate(t, c.a)
		run, err := c.a.svc.StartRun(context.Background(), id, "go")
		if err != nil {
			t.Fatal(err)
		}
		var stop session.StopReason
		for ev := range run.Events() {
			if ev.Type == session.EvResult && ev.Result != nil {
				stop = ev.Result.Stop
			}
		}
		c.a.svc.FinishRun(id, run)
		if stop != session.StopError {
			t.Fatalf("stop = %q, want %q", stop, session.StopError)
		}
		assertIdleReleased(t, c, id)
	})
	t.Run("cancelled", func(t *testing.T) {
		gate := newIdleGateProvider("never")
		c := newIdleCluster(t, idleOptions{release: true, llm: gate}, idleOn)
		requireReleaseAfterTerminalSave(t, c)
		id := idleCreate(t, c.a)
		run, err := c.a.svc.StartRun(context.Background(), id, "go")
		if err != nil {
			t.Fatal(err)
		}
		waitForSignal(t, gate.entered, "the run to reach the model")
		run.Cancel()
		var stop session.StopReason
		for ev := range run.Events() {
			if ev.Type == session.EvResult && ev.Result != nil {
				stop = ev.Result.Stop
			}
		}
		c.a.svc.FinishRun(id, run)
		if stop != session.StopCancelled {
			t.Fatalf("stop = %q, want %q", stop, session.StopCancelled)
		}
		assertIdleReleased(t, c, id)
	})
}

// requireReleaseAfterTerminalSave fails the test if a release reaches the lease
// backend before the run's terminal snapshot has been saved.
func requireReleaseAfterTerminalSave(t *testing.T, c *idleCluster) {
	t.Helper()
	c.lease.mu.Lock()
	defer c.lease.mu.Unlock()
	c.lease.beforeRelease = func(index int) {
		if _, terminal := c.store.counts(); terminal < index {
			t.Errorf("release %d reached the lease backend after %d terminal saves: released before the terminal snapshot was saved", index, terminal)
		}
	}
}

func assertIdleReleased(t *testing.T, c *idleCluster, id session.SessionID) {
	t.Helper()
	waitIdleReleases(t, c.lease, 1)
	if !c.lease.free(t, id) {
		t.Fatal("lease is still held after the run settled")
	}
}

// TestLeaseReleaseWhenIdleRefusesLateSaveFromReleasingReplica: after the release, a
// save through the replica's guarded store is refused and never reaches the
// store, so a replica cannot write over its successor.
func TestLeaseReleaseWhenIdleRefusesLateSaveFromReleasingReplica(t *testing.T) {
	c := newIdleCluster(t, idleOn, idleOn)
	ctx := context.Background()
	id := idleCreate(t, c.a)
	idleTurn(t, c.a, id, "first")
	idleTurn(t, c.b, id, "second") // B moves the session on.

	stale, err := c.store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	savesBefore, _ := c.store.counts()
	if err := c.a.guarded.Save(ctx, stale); !errors.Is(err, server.ErrSessionLeasedElsewhere) {
		t.Fatalf("late Save through A's guarded store = %v, want ErrSessionLeasedElsewhere", err)
	}
	if savesAfter, _ := c.store.counts(); savesAfter != savesBefore {
		t.Fatalf("a refused Save reached the store: saves %d -> %d", savesBefore, savesAfter)
	}
}

// TestLeaseReleaseWhenIdleReclaimsEngineAndRebuildsFromStore: the release is lease
// only. The idle bound then reclaims the engine A kept, and a later turn on A
// rebuilds it and sees what B wrote in between.
func TestLeaseReleaseWhenIdleReclaimsEngineAndRebuildsFromStore(t *testing.T) {
	var built atomic.Int32
	var (
		mu         sync.Mutex
		buildModes []session.PermissionMode
	)
	requests := &idleRecordingProvider{}
	// The per-session engines save through the cluster's shared store, set once
	// the cluster exists; the factory runs only after that.
	var shared port.SessionStore
	withFactory := func(cfg *server.Config) {
		cfg.SessionEngine = func(_ context.Context, _ server.ProviderSelector, _ []server.MCPServerSpec, _ server.SessionProfile, _ string, mode session.PermissionMode) (server.SessionEngineResult, error) {
			built.Add(1)
			mu.Lock()
			buildModes = append(buildModes, mode)
			mu.Unlock()
			eng := agent.NewEngine(agent.Deps{
				LLM:     requests,
				Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, nil), Model: "per-session",
				Store: shared,
			})
			return server.SessionEngineResult{Engine: eng, Close: func() error { return nil }}, nil
		}
		cfg.MaxSessionEngines = 8
		cfg.SessionEngineIdleTimeout = time.Minute
	}
	withEngines := idleOptions{release: true, mutate: withFactory}
	c := newIdleCluster(t, withEngines, withEngines)
	shared = c.store
	selector := server.ProviderSelector{ProviderID: "openrouter", ModelID: "m"}
	ctx := context.Background()

	sess, err := c.a.svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, selector)
	if err != nil {
		t.Fatal(err)
	}
	id := sess.ID
	idleTurn(t, c.a, id, "first")
	if !c.a.svc.HasSessionEngineForTest(id) {
		t.Fatal("precondition: A should hold the per-session engine right after its turn")
	}

	// B writes through the same store: a management mutation takes a scoped lease
	// for the call, which the released session allows.
	if _, err := c.b.svc.SetMode(ctx, id, session.ModeAccept); err != nil {
		t.Fatalf("SetMode on B: %v", err)
	}
	idleTurn(t, c.b, id, "from B")

	// Past the idle bound, the next engine registration on A reclaims the engine
	// of a session A no longer owns.
	c.clock.advance(2 * time.Minute)
	if _, err := c.a.svc.CreateSessionWithProvider(ctx, session.ModeDefault, session.Limits{}, selector); err != nil {
		t.Fatal(err)
	}
	if c.a.svc.HasSessionEngineForTest(id) {
		t.Fatal("A kept the engine of a released session past the idle bound")
	}

	builtBefore := built.Load()
	idleTurn(t, c.a, id, "again")
	if built.Load() == builtBefore {
		t.Fatal("A did not rebuild the engine for the next turn")
	}
	// The rebuilt engine itself observed B's writes: the factory got B's mode,
	// and A's model request carries B's turn in its history.
	mu.Lock()
	lastMode := buildModes[len(buildModes)-1]
	mu.Unlock()
	if lastMode != session.ModeAccept {
		t.Fatalf("mode passed to A's rebuilt engine = %q, want what B wrote (%q)", lastMode, session.ModeAccept)
	}
	if last := requests.last(); !slices.Contains(last, "user:from B") || !slices.Contains(last, "user:again") {
		t.Fatalf("A's model request after the rebuild = %q, want B's turn and A's new prompt", last)
	}
}

// idleRecordingProvider answers every turn with "ok" and records the history of
// each request as role:text lines.
type idleRecordingProvider struct {
	mu       sync.Mutex
	requests [][]string
}

func (p *idleRecordingProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	var lines []string
	for _, m := range req.Messages {
		lines = append(lines, string(m.Role)+":"+m.Text)
	}
	p.mu.Lock()
	p.requests = append(p.requests, lines)
	p.mu.Unlock()
	return mockllm.New(mockllm.TextTurn("ok")).Stream(ctx, req)
}

func (*idleRecordingProvider) Capabilities() port.ProviderCapabilities {
	return port.ProviderCapabilities{}
}

func (p *idleRecordingProvider) last() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		return nil
	}
	return p.requests[len(p.requests)-1]
}

// TestLeaseReleaseWhenIdleNoDoubleRelease: after the run has settled nothing is held,
// and closing the session, draining and closing the service release nothing a
// second time.
func TestLeaseReleaseWhenIdleNoDoubleRelease(t *testing.T) {
	c := newIdleCluster(t, idleOn, idleOn)
	id := idleCreate(t, c.a)
	idleTurn(t, c.a, id, "first")
	waitIdleReleases(t, c.lease, 1)
	if got := c.a.svc.ActiveRuns(); got != 0 {
		t.Fatalf("ActiveRuns = %d, want 0", got)
	}

	// CloseSession re-acquires to settle authorization and then releases that
	// hold; the pair balances and never releases a hold that is already gone.
	c.a.svc.CloseSession(id)
	c.a.svc.Drain()
	c.a.svc.Close()
	acquires, releases, _ := c.lease.counts()
	if acquires != releases {
		t.Fatalf("after close: acquires=%d releases=%d, want every hold released exactly once", acquires, releases)
	}
	if !c.lease.free(t, id) {
		t.Fatal("lease held after the service closed")
	}
}

// TestLeaseReleaseWhenIdleScheduleEventAndCloseAfterRelease: a fire closes its
// session and the scheduler reports the outcome afterwards. With the lease
// released at settle, EmitScheduleEvent takes a scoped lease for its append and
// gives it back, and CloseSession returns cleanly without releasing twice.
func TestLeaseReleaseWhenIdleScheduleEventAndCloseAfterRelease(t *testing.T) {
	events := memstore.NewEventLog()
	withLog := idleOptions{release: true, mutate: func(cfg *server.Config) { cfg.EventLog = events }}
	c := newIdleCluster(t, withLog, withLog)
	id := idleCreate(t, c.a)
	idleTurn(t, c.a, id, "scheduled work")
	waitIdleReleases(t, c.lease, 1)

	c.a.svc.EmitScheduleEvent(context.Background(), session.SchedulePayload{Kind: "fired", SessionID: id, ScheduleName: "nightly"})
	recorded := 0
	for ev, err := range events.Read(context.Background(), id) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Schedule != nil && ev.Schedule.ScheduleName == "nightly" {
			recorded++
		}
	}
	if recorded != 1 {
		t.Fatalf("schedule lifecycle events recorded after the release = %d, want 1", recorded)
	}
	if !c.lease.free(t, id) {
		t.Fatal("EmitScheduleEvent left its scoped lease held")
	}

	c.a.svc.CloseSession(id)
	acquires, releases, _ := c.lease.counts()
	if acquires != releases {
		t.Fatalf("after EmitScheduleEvent and CloseSession: acquires=%d releases=%d, want every hold released exactly once", acquires, releases)
	}
	if !c.lease.free(t, id) {
		t.Fatal("lease held after CloseSession")
	}
}

// TestLeaseReleaseWhenIdleSecondReplicaResumesSettledAwaitingRun: a run parked on an
// ordinary approval ask settles into StateAwaiting (the only way it does so is a
// shutdown), the lease is not left behind, and a second replica resumes the
// approval by taking the lease itself.
func TestLeaseReleaseWhenIdleSecondReplicaResumesSettledAwaitingRun(t *testing.T) {
	var ranOnA, ranOnB atomic.Int64
	askTurns := func() port.LLMProvider {
		return mockllm.New(mockllm.ToolCallTurn(call("w1", "Write", `{"path":"a.go"}`)), mockllm.TextTurn("never from the stale owner"))
	}
	c := newIdleCluster(t,
		// A must not let its cancel-driven terminal save overwrite the awaiting
		// snapshot the relay persisted.
		idleOptions{release: true, noEngineSav: true, llm: askTurns(), tools: []tool.Tool{&writeAskTool{ran: &ranOnA}}},
		idleOptions{release: true, llm: mockllm.New(mockllm.TextTurn("continued on B")), tools: []tool.Tool{&writeAskTool{ran: &ranOnB}}})
	ctx := context.Background()
	id := idleCreate(t, c.a)
	run, err := c.a.svc.StartRun(ctx, id, "go")
	if err != nil {
		t.Fatal(err)
	}
	var ask *session.PendingAsk
	for ev := range run.Events() {
		if ev.Type == session.EvPermissionAsk && ev.Ask != nil {
			ask = &session.PendingAsk{AskID: ev.Ask.AskID}
			break
		}
	}
	if ask == nil {
		t.Fatal("the run never asked for permission")
	}
	c.a.svc.Persist(ctx, id)

	// Shutdown settles the parked run: the relay drains it and finishes it while
	// Close joins the relay.
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for range run.Events() {
		}
		c.a.svc.FinishRun(id, run)
	}()
	c.a.svc.Close()
	waitForSignal(t, finished, "A's relay to finish the settled run")

	parked, err := c.store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := parked.PendingAsk(); !ok || parked.State != session.StateAwaiting {
		t.Fatalf("stored session = state %q pending=%t, want awaiting with the ask", parked.State, ok)
	}
	if !c.lease.free(t, id) {
		t.Fatal("the lease was left held by the replica that settled the run in StateAwaiting")
	}
	if got := c.a.svc.ActiveRuns(); got != 0 {
		t.Fatalf("A ActiveRuns after the settle = %d, want 0", got)
	}

	resumed, err := c.b.svc.ApproveRun(ctx, id, ask.AskID, session.VerdictAllowOnce, "")
	if err != nil {
		t.Fatalf("B resuming the approval: %v", err)
	}
	if resumed == nil {
		t.Fatal("B did not start a resumed run")
	}
	drainServerRun(resumed)
	c.b.svc.FinishRun(id, resumed)
	if ranOnB.Load() != 1 || ranOnA.Load() != 0 {
		t.Fatalf("pending tool ran on B %d times and on A %d times, want 1 and 0", ranOnB.Load(), ranOnA.Load())
	}
	final, err := c.store.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != session.StateCompleted {
		t.Fatalf("session after B resumed = %q, want completed", final.State)
	}
	if !eventually(5*time.Second, func() bool { return c.lease.free(t, id) }) {
		t.Fatal("B kept the lease after the resumed turn settled")
	}
}

// TestLeaseReleaseWhenIdleConcurrentPromptsOnBothReplicas: concurrent prompts for one
// session on both replicas run one at a time and lose no update.
func TestLeaseReleaseWhenIdleConcurrentPromptsOnBothReplicas(t *testing.T) {
	counting := &idleCountingProvider{}
	c := newIdleCluster(t, idleOptions{release: true, llm: counting}, idleOptions{release: true, llm: counting})
	id := idleCreate(t, c.a)
	replicas := []*idleReplica{c.a, c.b}

	var ok atomic.Int64
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Go(func() {
			for i := range 15 {
				r := replicas[(g+i)%2]
				run, err := r.svc.StartRun(context.Background(), id, "go")
				if err != nil {
					if errors.Is(err, server.ErrSessionLeasedElsewhere) || errors.Is(err, server.ErrFailedPrecondition) {
						continue // another run owns the session right now
					}
					t.Errorf("StartRun on %s: %v", r.owner, err)
					return
				}
				drainServerRun(run)
				r.svc.FinishRun(id, run)
				ok.Add(1)
			}
		})
	}
	wg.Wait()

	if got := counting.maxSeen.Load(); got != 1 {
		t.Fatalf("turns in flight at once = %d, want exactly 1", got)
	}
	if ok.Load() == 0 {
		t.Fatal("no prompt ran")
	}
	users := 0
	for _, m := range idleMessages(t, c.store, id) {
		if strings.HasPrefix(m, "user:") {
			users++
		}
	}
	if int64(users) != ok.Load() {
		t.Fatalf("stored user messages = %d, successful runs = %d: an update was lost", users, ok.Load())
	}
}
