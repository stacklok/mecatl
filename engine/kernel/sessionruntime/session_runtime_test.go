package sessionruntime_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
)

const (
	leaseDuration  = 10 * time.Second
	renewInterval  = 4 * time.Second
	attemptTimeout = time.Second
	commitTimeout  = 5 * time.Second
	// settlementTimeout exceeds every fake-clock advance the tests use (up to
	// ten minutes) so a canceled call is never abandoned by accident.
	settlementTimeout = time.Hour
	// testTimeout is a wall-clock safety net that fails a hung test; tests never
	// rely on it for ordering.
	testTimeout = 10 * time.Second
)

// fakeClock is a deterministic resourcegroup.Clock advanced explicitly by tests.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters map[*clockWaiter]struct{}
	changed chan struct{} // closed and replaced whenever waiters change
}

type clockWaiter struct {
	until time.Time
	ch    chan struct{}
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_000_000, 0), waiters: map[*clockWaiter]struct{}{}, changed: make(chan struct{})}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Wait(ctx context.Context, until time.Time) error {
	c.mu.Lock()
	if !c.now.Before(until) {
		c.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	w := &clockWaiter{until: until, ch: make(chan struct{})}
	c.waiters[w] = struct{}{}
	c.broadcastLocked()
	c.mu.Unlock()
	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.waiters, w)
		c.broadcastLocked()
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *fakeClock) broadcastLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// Advance moves time forward and wakes every waiter whose deadline is reached.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for w := range c.waiters {
		if !c.now.Before(w.until) {
			close(w.ch)
			delete(c.waiters, w)
		}
	}
	c.broadcastLocked()
}

// WaitForDeadline blocks until some goroutine waits for exactly at.
func (c *fakeClock) WaitForDeadline(t *testing.T, at time.Time) {
	t.Helper()
	c.WaitForDeadlines(t, at, 1)
}

// WaitForDeadlines blocks until at least n goroutines wait for exactly at.
func (c *fakeClock) WaitForDeadlines(t *testing.T, at time.Time, n int) {
	t.Helper()
	if err := c.waitForDeadlines(at, n); err != nil {
		t.Fatal(err)
	}
}

// waitForDeadline is WaitForDeadline for use off the test goroutine.
func (c *fakeClock) waitForDeadline(at time.Time) error { return c.waitForDeadlines(at, 1) }

func (c *fakeClock) waitForDeadlines(at time.Time, n int) error {
	timeout := time.After(testTimeout)
	for {
		c.mu.Lock()
		found := 0
		for w := range c.waiters {
			if w.until.Equal(at) {
				found++
			}
		}
		changed := c.changed
		c.mu.Unlock()
		if found >= n {
			return nil
		}
		select {
		case <-changed:
		case <-timeout:
			return fmt.Errorf("timed out waiting for %d clock deadlines %v", n, at)
		}
	}
}

// host wires Managers to one fake clock and one mem store, the shared storage
// authority that lets a second Manager take over a group. Commit attempts use
// a separate clock so lease-time advances never expire them.
type host struct {
	clock       *fakeClock
	commitClock *fakeClock
	store       *mem.Store
	// wrap, when set before use, decorates each resolved group backend.
	wrap func(groupstorage.Backend) groupstorage.Backend
	// tweak, when set before use, adjusts each config.
	tweak func(*sessionruntime.Config)
}

func newHost() *host {
	clock := newFakeClock()
	return &host{clock: clock, commitClock: newFakeClock(), store: mem.New(clock.Now)}
}

func (h *host) resolve(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
	b, err := h.store.OpenGroup(ctx, gid)
	if err == nil && h.wrap != nil {
		b = h.wrap(b)
	}
	return b, err
}

func (h *host) newManager() (*resourcegroup.Manager, error) {
	return resourcegroup.NewManager(resourcegroup.ManagerConfig{
		ResolveStorage:  h.resolve,
		Clock:           h.clock,
		LeaseDuration:   leaseDuration,
		RenewInterval:   renewInterval,
		AttemptTimeout:  attemptTimeout,
		RetryInterval:   500 * time.Millisecond,
		ShutdownTimeout: 3 * time.Second,
	})
}

// manager builds a Manager that is shut down when the test ends.
func (h *host) manager(t *testing.T) *resourcegroup.Manager {
	t.Helper()
	m, err := h.newManager()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_ = m.Shutdown(ctx)
	})
	return m
}

// group opens a fresh group on a new test-owned Manager.
func (h *host) group(t *testing.T) (*resourcegroup.Manager, *resourcegroup.Group) {
	t.Helper()
	m := h.manager(t)
	g, err := m.Load(context.Background(), groupid.NewGroupID())
	if err != nil {
		t.Fatalf("Manager.Load() = %v", err)
	}
	return m, g
}

// testLimits bound records, commits, and request construction; the depth
// admits multi-turn requests.
func testLimits() codec.Limits {
	return codec.Limits{MaxBytes: 4096, MaxStringBytes: 128, MaxByteStringBytes: 1024, MaxArrayElements: 16, MaxMapPairs: 16, MaxDepth: 12, MaxNodes: 512, MaxCollectionElements: 128}
}

// config returns a valid Config whose Session clock is h's fake clock.
func (h *host) config() sessionruntime.Config {
	limits := testLimits()
	cfg := sessionruntime.Config{
		Session: session.Config{
			Policy:     session.Policy{CommitLimits: limits, PayloadLimits: limits, MaxRecordsPerCommit: 16, SoftMaxRetainedRecords: 128, SoftMaxPayloadBytes: 32768, SoftMaxDecodedWork: 1 << 24, MaxRetainedRecords: 128, MaxPayloadBytes: 32768, MaxDecodedWork: 1 << 24},
			InstanceID: 1,
			Now:        h.clock.Now,
		},
		History:           history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2},
		Clock:             h.commitClock,
		CommitTimeout:     commitTimeout,
		SettlementTimeout: settlementTimeout,
	}
	if h.tweak != nil {
		h.tweak(&cfg)
	}
	return cfg
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// mustCreate creates a session in g and fails the test on error.
func mustCreate(t *testing.T, h *host, g *resourcegroup.Group) (*sessionruntime.SessionRuntime, sessionid.SessionID) {
	t.Helper()
	rt, sid, err := sessionruntime.Create(context.Background(), g, sessionruntime.StaticConfig(h.config()))
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	return rt, sid
}

func TestConfigValidate(t *testing.T) {
	good := newHost().config()
	if err := good.Validate(); err != nil {
		t.Fatalf("valid config = %v", err)
	}
	var sampled atomic.Bool
	noClock := good
	noClock.Session.Now = func() time.Time { sampled.Store(true); return time.Time{} }
	if err := noClock.Validate(); err != nil || sampled.Load() {
		t.Fatalf("Validate() = %v, clock sampled %v", err, sampled.Load())
	}
	nilNow := good
	nilNow.Session.Now = nil
	if err := nilNow.Validate(); err != nil {
		t.Fatalf("nil Now = %v", err)
	}

	badSession := good
	badSession.Session.Policy = session.Policy{}
	if err := badSession.Validate(); !errors.Is(err, session.ErrInvalidPolicy) {
		t.Fatalf("zero session policy = %v", err)
	}
	noInstance := good
	noInstance.Session.InstanceID = 0
	if err := noInstance.Validate(); !errors.Is(err, session.ErrInvalidConfig) {
		t.Fatalf("zero InstanceID = %v", err)
	}
	badHistory := good
	badHistory.History = history.Policy{}
	if err := badHistory.Validate(); !errors.Is(err, history.ErrInvalid) {
		t.Fatalf("zero history policy = %v", err)
	}
	noClock = good
	noClock.Clock = nil
	if err := noClock.Validate(); !errors.Is(err, sessiongate.ErrInvalid) {
		t.Fatalf("nil Clock = %v", err)
	}
	noTimeout := good
	noTimeout.CommitTimeout = 0
	if err := noTimeout.Validate(); !errors.Is(err, sessiongate.ErrInvalid) {
		t.Fatalf("zero CommitTimeout = %v", err)
	}
	for _, d := range []time.Duration{0, -time.Second} {
		badSettlement := good
		badSettlement.SettlementTimeout = d
		if err := badSettlement.Validate(); !errors.Is(err, sessiongate.ErrInvalid) {
			t.Fatalf("SettlementTimeout %v = %v", d, err)
		}
	}
	if good.Invoker != nil {
		t.Fatal("test config unexpectedly has an Invoker")
	}
}

func TestCreateRejectsInvalidInputBeforeAllocatingID(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	badSession := h.config()
	badSession.Session.Policy = session.Policy{}
	noInstance := h.config()
	noInstance.Session.InstanceID = 0
	badHistory := h.config()
	badHistory.History = history.Policy{}
	errConfig := errors.New("config unavailable")
	failing := func(context.Context, sessionid.SessionID) (sessionruntime.Config, error) {
		return sessionruntime.Config{}, errConfig
	}
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		g        *resourcegroup.Group
		fn       sessionruntime.ConfigFunc
		preAlloc bool
		want     error
	}{
		{"nil group", context.Background(), nil, sessionruntime.StaticConfig(h.config()), true, resourcegroup.ErrInvalid},
		{"zero group", context.Background(), &resourcegroup.Group{}, sessionruntime.StaticConfig(h.config()), true, resourcegroup.ErrInvalid},
		{"nil func", context.Background(), g, nil, true, resourcegroup.ErrInvalid},
		{"func error", context.Background(), g, failing, false, errConfig},
		{"session policy", context.Background(), g, sessionruntime.StaticConfig(badSession), false, session.ErrInvalidPolicy},
		{"instance ID", context.Background(), g, sessionruntime.StaticConfig(noInstance), false, session.ErrInvalidConfig},
		{"history policy", context.Background(), g, sessionruntime.StaticConfig(badHistory), false, history.ErrInvalid},
		{"canceled context", canceledContext(), g, sessionruntime.StaticConfig(h.config()), true, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen sessionid.SessionID
			fn := tc.fn
			if fn != nil {
				inner := fn
				fn = func(ctx context.Context, id sessionid.SessionID) (sessionruntime.Config, error) {
					seen = id
					return inner(ctx, id)
				}
			}
			rt, sid, err := sessionruntime.Create(tc.ctx, tc.g, fn)
			if rt != nil || sid != (sessionid.SessionID{}) || !errors.Is(err, tc.want) {
				t.Fatalf("Create() = %v, %v, %v; want zero, zero, %v", rt, sid, err, tc.want)
			}
			if tc.preAlloc && seen != (sessionid.SessionID{}) {
				t.Fatalf("pre-allocation failure invoked ConfigFunc with %v", seen)
			}
			if tc.want == errConfig && err != errConfig {
				t.Fatalf("Create() error = %v; want %v verbatim", err, errConfig)
			}
			if seen != (sessionid.SessionID{}) {
				if got, ok, err := sessionruntime.Get(g, seen); got != nil || ok || err != nil {
					t.Fatalf("failed Create left resident %v, %v, %v", got, ok, err)
				}
			}
		})
	}
	page, err := g.Members(context.Background(), "SES", groupstorage.MemberPageRequest{Limit: 10})
	if err != nil || len(page.Members) != 0 {
		t.Fatalf("rejected Create left members %v, %v", page.Members, err)
	}
}

func TestCreatePersistsRootCommitAndIndexesGroup(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	rt, sid := mustCreate(t, h, g)
	if sid == (sessionid.SessionID{}) || rt.SessionID() != sid || rt.ID() != sid || rt.GroupID() != g.GroupID() {
		t.Fatalf("identity = %v, %v, %v; want %v in %v", rt.SessionID(), rt.ID(), rt.GroupID(), sid, g.GroupID())
	}
	gid, err := h.store.LookupGroup(context.Background(), sid.ResourceID())
	if err != nil || gid != g.GroupID() {
		t.Fatalf("LookupGroup() = %v, %v; want %v", gid, err, g.GroupID())
	}
	page, err := g.Members(context.Background(), "SES", groupstorage.MemberPageRequest{Limit: 10})
	if err != nil || len(page.Members) != 1 || page.Members[0] != sid.ResourceID() {
		t.Fatalf("Members() = %v, %v", page.Members, err)
	}
	snap, err := rt.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.SessionID() != sid || !snap.Created() || snap.Head().Sequence != 1 || snap.RecordCount() != 1 {
		t.Fatalf("snapshot = %v created=%v head=%v records=%d", snap.SessionID(), snap.Created(), snap.Head(), snap.RecordCount())
	}
	// A resident Load returns the same runtime and does not apply a new Config.
	other := h.config()
	other.Session.InstanceID = 99
	got, err := sessionruntime.Load(context.Background(), g, sid, sessionruntime.StaticConfig(other))
	if err != nil || got != rt {
		t.Fatalf("resident Load() = %p, %v; want %p", got, err, rt)
	}
}

func TestCreateFailureAfterAllocationReturnsID(t *testing.T) {
	t.Run("group shutting down", func(t *testing.T) {
		h := newHost()
		_, g := h.group(t)
		if err := g.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		rt, sid, err := sessionruntime.Create(context.Background(), g, sessionruntime.StaticConfig(h.config()))
		if rt != nil || sid == (sessionid.SessionID{}) || !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("Create() = %v, %v, %v", rt, sid, err)
		}
	})
	t.Run("storage error", func(t *testing.T) {
		h := newHost()
		errStorage := errors.New("storage unavailable")
		h.wrap = func(b groupstorage.Backend) groupstorage.Backend { return failingAppend{b, errStorage} }
		_, g := h.group(t)
		rt, sid, err := sessionruntime.Create(context.Background(), g, sessionruntime.StaticConfig(h.config()))
		if rt != nil || sid == (sessionid.SessionID{}) || !errors.Is(err, errStorage) {
			t.Fatalf("Create() = %v, %v, %v", rt, sid, err)
		}
		if _, err := h.store.LookupGroup(context.Background(), sid.ResourceID()); !errors.Is(err, groupstorage.ErrNotFound) {
			t.Fatalf("failed root commit indexed the session: %v", err)
		}
		// The failed construction left no resident behind.
		if _, err := sessionruntime.Load(context.Background(), g, sid, sessionruntime.StaticConfig(h.config())); !errors.Is(err, history.ErrNotFound) {
			t.Fatalf("Load() = %v, want history.ErrNotFound", err)
		}
	})
}

// failingAppend is a group backend whose bound histories reject every Append.
type failingAppend struct {
	groupstorage.Backend
	err error
}

func (b failingAppend) Bind(gen groupstorage.Generation, id engineid.ID) history.Backend {
	return failingAppendHistory{b.Backend.Bind(gen, id), b.err}
}

type failingAppendHistory struct {
	history.Backend
	err error
}

func (b failingAppendHistory) Append(context.Context, engineid.ID, history.CommitRef, history.ByteCommit) (history.Observation, error) {
	return history.Observation{}, b.err
}

func TestLoadValidatesBeforeLookup(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	sid := sessionid.NewSessionID()
	badConfig := h.config()
	badConfig.Session.InstanceID = 0
	var called atomic.Int32
	counting := func(context.Context, sessionid.SessionID) (sessionruntime.Config, error) {
		called.Add(1)
		return h.config(), nil
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		g    *resourcegroup.Group
		id   sessionid.SessionID
		fn   sessionruntime.ConfigFunc
		want error
	}{
		{"nil group", context.Background(), nil, sid, counting, resourcegroup.ErrInvalid},
		{"zero group", context.Background(), &resourcegroup.Group{}, sid, counting, resourcegroup.ErrInvalid},
		{"zero ID", context.Background(), g, sessionid.SessionID{}, counting, resourcegroup.ErrInvalid},
		{"nil func", context.Background(), g, sid, nil, resourcegroup.ErrInvalid},
		{"nil func canceled context", canceledContext(), g, sid, nil, resourcegroup.ErrInvalid},
		{"zero ID canceled context", canceledContext(), g, sessionid.SessionID{}, counting, resourcegroup.ErrInvalid},
		{"invalid config", context.Background(), g, sid, sessionruntime.StaticConfig(badConfig), session.ErrInvalidConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rt, err := sessionruntime.Load(tc.ctx, tc.g, tc.id, tc.fn); rt != nil || !errors.Is(err, tc.want) {
				t.Fatalf("Load() = %v, %v; want nil, %v", rt, err, tc.want)
			}
		})
	}
	if n := called.Load(); n != 0 {
		t.Fatalf("ConfigFunc called %d times for rejected arguments", n)
	}
}

func TestLoadInvalidConfigFailsBeforeReplayWithoutCaching(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	_, sid := mustCreate(t, h, g)
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	m2 := h.manager(t)
	g2, err := m2.Load(context.Background(), g.GroupID())
	if err != nil {
		t.Fatal(err)
	}
	badConfig := h.config()
	badConfig.Session.InstanceID = 0
	// Unknown IDs would fail replay with history.ErrNotFound; Config.Validate wins,
	// including for fields checked only by Config.Validate (not session.Load).
	badTimeout := h.config()
	badTimeout.CommitTimeout = 0
	badSettlement := h.config()
	badSettlement.SettlementTimeout = 0
	for _, tc := range []struct {
		name string
		cfg  sessionruntime.Config
		want error
	}{
		{"zero instance ID", badConfig, session.ErrInvalidConfig},
		{"zero commit timeout", badTimeout, sessiongate.ErrInvalid},
		{"zero settlement timeout", badSettlement, sessiongate.ErrInvalid},
	} {
		unknown := sessionid.NewSessionID()
		if _, err := sessionruntime.Load(context.Background(), g2, unknown, sessionruntime.StaticConfig(tc.cfg)); !errors.Is(err, tc.want) {
			t.Fatalf("Load(%s, unknown ID) = %v; want %v", tc.name, err, tc.want)
		}
		if _, ok, err := sessionruntime.Get(g2, unknown); ok || err != nil {
			t.Fatalf("failed Load(%s) left resident: %v, %v", tc.name, ok, err)
		}
	}
	if _, err := sessionruntime.Load(context.Background(), g2, sid, sessionruntime.StaticConfig(badTimeout)); !errors.Is(err, sessiongate.ErrInvalid) {
		t.Fatalf("cold Load(zero commit timeout) = %v; want sessiongate.ErrInvalid", err)
	}
	if _, ok, err := sessionruntime.Get(g2, sid); ok || err != nil {
		t.Fatalf("failed Load left resident: %v, %v", ok, err)
	}
	rt, err := sessionruntime.Load(context.Background(), g2, sid, sessionruntime.StaticConfig(h.config()))
	if err != nil || rt == nil || rt.SessionID() != sid {
		t.Fatalf("Load() after failure = %v, %v; want %v", rt, err, sid)
	}
}

func TestCreateConfigFuncContractsAndWaiterCancellation(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	var (
		gotCtx  context.Context
		gotID   sessionid.SessionID
		entered = make(chan struct{})
		release = make(chan struct{})
	)
	fn := func(ctx context.Context, id sessionid.SessionID) (sessionruntime.Config, error) {
		gotCtx, gotID = ctx, id
		close(entered)
		<-release
		return h.config(), nil
	}
	waiter, cancelWaiter := context.WithCancel(context.Background())
	defer cancelWaiter()
	type result struct {
		rt  *sessionruntime.SessionRuntime
		sid sessionid.SessionID
		err error
	}
	done := make(chan result, 1)
	go func() {
		rt, sid, err := sessionruntime.Create(waiter, g, fn)
		done <- result{rt, sid, err}
	}()
	select {
	case <-entered:
	case <-time.After(testTimeout):
		t.Fatal("ConfigFunc not called")
	}
	// Constructing sessions are not visible to Get.
	if rt, ok, err := sessionruntime.Get(g, gotID); rt != nil || ok || err != nil {
		t.Fatalf("Get() while constructing = %v, %v, %v; want nil, false, nil", rt, ok, err)
	}
	cancelWaiter()
	var res result
	select {
	case res = <-done:
	case <-time.After(testTimeout):
		t.Fatal("Create did not return after waiter cancellation")
	}
	if res.rt != nil || !errors.Is(res.err, context.Canceled) || res.sid != gotID {
		t.Fatalf("Create() = %v, %v, %v; want nil, %v, context.Canceled", res.rt, res.sid, res.err, gotID)
	}
	if err := gotCtx.Err(); err != nil {
		t.Fatalf("ownership context canceled with the waiter: %v", err)
	}
	close(release)
	rt, err := sessionruntime.Load(context.Background(), g, gotID, func(context.Context, sessionid.SessionID) (sessionruntime.Config, error) {
		return sessionruntime.Config{}, errors.New("joined construction must not call a second ConfigFunc")
	})
	if err != nil || rt == nil || rt.SessionID() != gotID {
		t.Fatalf("Load() joining construction = %v, %v", rt, err)
	}
	got, ok, err := sessionruntime.Get(g, gotID)
	if err != nil || !ok || got != rt {
		t.Fatalf("Get() = %v, %v, %v; want %p", got, ok, err, rt)
	}
	if err := gotCtx.Err(); err != nil {
		t.Fatalf("ownership context ended before shutdown: %v", err)
	}
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(gotCtx.Err(), context.Canceled) {
		t.Fatalf("ownership context after Group shutdown = %v; want canceled", gotCtx.Err())
	}
}

func TestLoadConfigFuncCallCounts(t *testing.T) {
	t.Run("resident hit never calls", func(t *testing.T) {
		h := newHost()
		_, g := h.group(t)
		rt, sid := mustCreate(t, h, g)
		var calls atomic.Int32
		got, err := sessionruntime.Load(context.Background(), g, sid, func(context.Context, sessionid.SessionID) (sessionruntime.Config, error) {
			calls.Add(1)
			return h.config(), nil
		})
		if err != nil || got != rt || calls.Load() != 0 {
			t.Fatalf("resident Load() = %p, %v with %d calls; want %p, nil, 0", got, err, calls.Load(), rt)
		}
	})
	t.Run("concurrent cold loads call once", func(t *testing.T) {
		h := newHost()
		ctx := context.Background()
		mA := h.manager(t)
		gid := groupid.NewGroupID()
		gA, err := mA.Load(ctx, gid)
		if err != nil {
			t.Fatal(err)
		}
		_, sid := mustCreate(t, h, gA)
		if err := mA.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		gB, err := h.manager(t).Load(ctx, gid)
		if err != nil {
			t.Fatal(err)
		}
		const loaders = 16
		var (
			calls   atomic.Int32
			wg      sync.WaitGroup
			start   = make(chan struct{})
			entered = make(chan struct{})
			release = make(chan struct{})
			once    sync.Once
			results [loaders]*sessionruntime.SessionRuntime
			errs    [loaders]error
		)
		fn := func(_ context.Context, id sessionid.SessionID) (sessionruntime.Config, error) {
			calls.Add(1)
			once.Do(func() { close(entered) })
			<-release
			if id != sid {
				return sessionruntime.Config{}, fmt.Errorf("ConfigFunc id = %v; want %v", id, sid)
			}
			return h.config(), nil
		}
		for i := range loaders {
			wg.Go(func() {
				<-start
				results[i], errs[i] = sessionruntime.Load(ctx, gB, sid, fn)
			})
		}
		close(start)
		select {
		case <-entered:
		case <-time.After(testTimeout):
			t.Fatal("ConfigFunc not called")
		}
		close(release)
		wg.Wait()
		for i := range loaders {
			if errs[i] != nil || results[i] == nil || results[i] != results[0] {
				t.Fatalf("Load #%d = %p, %v; want shared %p", i, results[i], errs[i], results[0])
			}
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("ConfigFunc called %d times, want 1", n)
		}
	})
	t.Run("error propagates and leaves no slot", func(t *testing.T) {
		h := newHost()
		ctx := context.Background()
		_, g := h.group(t)
		_, sid := mustCreate(t, h, g)
		if err := g.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		g2, err := h.manager(t).Load(ctx, g.GroupID())
		if err != nil {
			t.Fatal(err)
		}
		errConfig := errors.New("config unavailable")
		rt, err := sessionruntime.Load(ctx, g2, sid, func(context.Context, sessionid.SessionID) (sessionruntime.Config, error) {
			return sessionruntime.Config{}, errConfig
		})
		if rt != nil || err != errConfig {
			t.Fatalf("Load() = %v, %v; want nil, %v verbatim", rt, err, errConfig)
		}
		if got, ok, err := sessionruntime.Get(g2, sid); got != nil || ok || err != nil {
			t.Fatalf("failed Load left resident: %v, %v, %v", got, ok, err)
		}
		rt, err = sessionruntime.Load(ctx, g2, sid, sessionruntime.StaticConfig(h.config()))
		if err != nil || rt == nil || rt.SessionID() != sid {
			t.Fatalf("Load() after failure = %v, %v", rt, err)
		}
	})
}

func TestGet(t *testing.T) {
	ctx := context.Background()
	t.Run("invalid arguments", func(t *testing.T) {
		h := newHost()
		_, g := h.group(t)
		for _, tc := range []struct {
			name string
			g    *resourcegroup.Group
			id   sessionid.SessionID
		}{
			{"nil group", nil, sessionid.NewSessionID()},
			{"zero group", &resourcegroup.Group{}, sessionid.NewSessionID()},
			{"zero ID", g, sessionid.SessionID{}},
		} {
			if rt, ok, err := sessionruntime.Get(tc.g, tc.id); rt != nil || ok || !errors.Is(err, resourcegroup.ErrInvalid) {
				t.Fatalf("Get(%s) = %v, %v, %v; want nil, false, ErrInvalid", tc.name, rt, ok, err)
			}
		}
	})
	t.Run("absent", func(t *testing.T) {
		h := newHost()
		_, g := h.group(t)
		if rt, ok, err := sessionruntime.Get(g, sessionid.NewSessionID()); rt != nil || ok || err != nil {
			t.Fatalf("Get() = %v, %v, %v; want nil, false, nil", rt, ok, err)
		}
	})
	t.Run("resident", func(t *testing.T) {
		h := newHost()
		_, g := h.group(t)
		rt, sid := mustCreate(t, h, g)
		if got, ok, err := sessionruntime.Get(g, sid); got != rt || !ok || err != nil {
			t.Fatalf("Get() = %p, %v, %v; want %p, true, nil", got, ok, err, rt)
		}
	})
	t.Run("wrong resource type", func(t *testing.T) {
		h := newHost()
		_, g := h.group(t)
		sid := sessionid.NewSessionID()
		if _, err := resourcegroup.Create(ctx, g, sid.ResourceID(), func(*resourcegroup.Handle) (*environment, error) {
			return &environment{}, nil
		}); err != nil {
			t.Fatal(err)
		}
		if rt, ok, err := sessionruntime.Get(g, sid); rt != nil || ok || !errors.Is(err, resourcegroup.ErrResourceTypeMismatch) {
			t.Fatalf("Get() = %v, %v, %v; want nil, false, ErrResourceTypeMismatch", rt, ok, err)
		}
	})
	t.Run("after shutdown", func(t *testing.T) {
		h := newHost()
		_, g := h.group(t)
		_, sid := mustCreate(t, h, g)
		if err := g.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		if rt, ok, err := sessionruntime.Get(g, sid); rt != nil || ok || !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("Get() = %v, %v, %v; want nil, false, ErrGroupShuttingDown", rt, ok, err)
		}
	})
}

func TestLoadAbsentSessionIsNotFound(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	rt, err := sessionruntime.Load(context.Background(), g, sessionid.NewSessionID(), sessionruntime.StaticConfig(h.config()))
	if rt != nil || !errors.Is(err, history.ErrNotFound) {
		t.Fatalf("Load() = %v, %v; want nil, history.ErrNotFound", rt, err)
	}
}

func TestConcurrentLoadCoalescesToOneRuntime(t *testing.T) {
	h := newHost()
	ctx := context.Background()
	mA := h.manager(t)
	gid := groupid.NewGroupID()
	gA, err := mA.Load(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	_, sid := mustCreate(t, h, gA)
	if err := mA.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	gB, err := h.manager(t).Load(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}

	const loaders = 16
	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		results [loaders]*sessionruntime.SessionRuntime
		errs    [loaders]error
	)
	for i := range loaders {
		wg.Go(func() {
			<-start
			results[i], errs[i] = sessionruntime.Load(ctx, gB, sid, sessionruntime.StaticConfig(h.config()))
		})
	}
	close(start)
	wg.Wait()
	for i := range loaders {
		if errs[i] != nil || results[i] == nil || results[i] != results[0] {
			t.Fatalf("Load #%d = %p, %v; want shared %p", i, results[i], errs[i], results[0])
		}
	}
}

func TestHandoffRecoversSessionOnSecondManager(t *testing.T) {
	h := newHost()
	ctx := context.Background()
	mA := h.manager(t)
	gid := groupid.NewGroupID()
	gA, err := mA.Load(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	rtA, sid := mustCreate(t, h, gA)
	snapA, err := rtA.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := mA.Shutdown(ctx); err != nil {
		t.Fatalf("Manager A Shutdown() = %v", err)
	}
	if _, err := rtA.Snapshot(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("retired runtime Snapshot() = %v", err)
	}
	// Already captured snapshots stay readable after the runtime is retired.
	if snapA.SessionID() != sid || !snapA.Created() || snapA.RecordCount() != 1 {
		t.Fatalf("captured snapshot changed: %v %v %d", snapA.SessionID(), snapA.Created(), snapA.RecordCount())
	}

	recovered, err := h.store.LookupGroup(ctx, sid.ResourceID())
	if err != nil || recovered != gid {
		t.Fatalf("LookupGroup() = %v, %v; want %v", recovered, err, gid)
	}
	gB, err := h.manager(t).Load(ctx, recovered)
	if err != nil {
		t.Fatalf("Manager B Load() = %v", err)
	}
	rtB, err := sessionruntime.Load(ctx, gB, sid, sessionruntime.StaticConfig(h.config()))
	if err != nil {
		t.Fatalf("sessionruntime.Load() = %v", err)
	}
	if rtB == rtA || rtB.SessionID() != sid || rtB.GroupID() != gid {
		t.Fatalf("reloaded runtime identity %v in %v", rtB.SessionID(), rtB.GroupID())
	}
	snapB, err := rtB.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapB.SessionID() != sid || !snapB.Created() || snapB.Head() != snapA.Head() || snapB.RecordCount() != snapA.RecordCount() {
		t.Fatalf("recovered head %v records %d; want %v, %d", snapB.Head(), snapB.RecordCount(), snapA.Head(), snapA.RecordCount())
	}
}

func TestSnapshotFailsAfterShutdown(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	rt, sid := mustCreate(t, h, g)
	before, err := rt.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // Shutdown is idempotent.
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
	}
	snap, err := rt.Snapshot()
	if !errors.Is(err, resourcegroup.ErrGroupShuttingDown) || snap.SessionID() != (sessionid.SessionID{}) {
		t.Fatalf("Snapshot() = %v, %v", snap.SessionID(), err)
	}
	if before.SessionID() != sid || !before.Created() {
		t.Fatal("captured snapshot became unreadable")
	}
}

func TestSnapshotRacesShutdown(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	rt, _ := mustCreate(t, h, g)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				snap, err := rt.Snapshot()
				if err != nil && !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
					t.Errorf("Snapshot() = %v", err)
				}
				if err == nil && !snap.Created() {
					t.Error("snapshot lost creation")
				}
			}
		})
	}
	wg.Go(func() { _ = rt.Shutdown(context.Background()) })
	wg.Wait()
}

func TestGroupShutdownRetiresRuntime(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	rt, _ := mustCreate(t, h, g)
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatalf("Group Shutdown() = %v", err)
	}
	if _, err := rt.Snapshot(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Snapshot() = %v", err)
	}
}

// supersedeRenewals makes lease renewal report supersession once armed.
type supersedeRenewals struct {
	groupstorage.Backend
	armed *atomic.Bool
}

func (b supersedeRenewals) Renew(ctx context.Context, gen groupstorage.Generation, ttl time.Duration) error {
	if b.armed.Load() {
		return groupstorage.ErrSuperseded
	}
	return b.Backend.Renew(ctx, gen, ttl)
}

func TestSnapshotFailsAfterLeaseLoss(t *testing.T) {
	h := newHost()
	var armed atomic.Bool
	h.wrap = func(b groupstorage.Backend) groupstorage.Backend { return supersedeRenewals{b, &armed} }
	start := h.clock.Now()
	_, g := h.group(t)
	rt, _ := mustCreate(t, h, g)
	armed.Store(true)
	h.clock.WaitForDeadline(t, start.Add(renewInterval))
	h.clock.Advance(renewInterval)
	select {
	case <-g.Done():
	case <-time.After(testTimeout):
		t.Fatal("group did not tear down after lease loss")
	}
	if !errors.Is(g.Err(), resourcegroup.ErrLeaseLost) {
		t.Fatalf("Group.Err() = %v", g.Err())
	}
	if _, err := rt.Snapshot(); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Snapshot() = %v", err)
	}
}

func TestNilAndZeroRuntimesAreSafe(t *testing.T) {
	ctx := context.Background()
	for _, r := range []*sessionruntime.SessionRuntime{nil, {}} {
		if r.GroupID() != (groupid.GroupID{}) || r.SessionID() != (sessionid.SessionID{}) || r.ID() != (sessionid.SessionID{}) {
			t.Fatal("unconstructed runtime has identity")
		}
		if err := r.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown() = %v", err)
		}
		snap, err := r.Snapshot()
		if !errors.Is(err, resourcegroup.ErrInvalid) || snap.SessionID() != (sessionid.SessionID{}) {
			t.Fatalf("Snapshot() = %v, %v", snap.SessionID(), err)
		}
		if active, ok := r.ActiveRun(); ok || active != nil {
			t.Fatalf("ActiveRun() = %v, %v", active, ok)
		}
		for name, err := range map[string]error{
			"StartRun":    second(r.StartRun(sessionruntime.RunInput{})),
			"Subscribe":   third(r.Subscribe(sessionruntime.SubscribeOptions{})),
			"Reload":      r.Reload(ctx),
			"Commit":      second(r.Commit(ctx, func(*sessionruntime.Authoring) error { return nil })),
			"WaitCommit":  second(r.WaitCommit(ctx)),
			"RetryCommit": second(r.RetryCommit(ctx)),
		} {
			if !errors.Is(err, resourcegroup.ErrInvalid) {
				t.Errorf("%s() = %v, want resourcegroup.ErrInvalid", name, err)
			}
		}
	}
}

// second returns a two-value call's error.
func second[T any](_ T, err error) error { return err }

// third returns a three-value call's error.
func third[T, U any](_ T, _ U, err error) error { return err }

func TestNilAndZeroRunsAreSafe(t *testing.T) {
	for _, run := range []*sessionruntime.Run{nil, {}} {
		if st := run.Status(); st.Err != nil || st.Result.Stage != sessionruntime.RunStageInitial {
			t.Fatal("unconstructed run has non-zero status")
		}
		for name, err := range map[string]error{
			"Wait":        second(run.Wait(context.Background())),
			"RetryCommit": run.RetryCommit(),
			"Cancel":      run.Cancel(),
		} {
			if !errors.Is(err, resourcegroup.ErrInvalid) {
				t.Errorf("%s() = %v, want resourcegroup.ErrInvalid", name, err)
			}
		}
	}
}

func TestRunStateString(t *testing.T) {
	for s, want := range map[sessionruntime.RunState]string{
		sessionruntime.RunStateRunning: "running",
		sessionruntime.RunStatePaused:  "paused",
		sessionruntime.RunStateDone:    "done",
		sessionruntime.RunState(9):     "RunState(9)",
	} {
		if got := s.String(); got != want {
			t.Errorf("RunState(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}

func TestNilContextsAreInvalid(t *testing.T) {
	h := newHost()
	_, g := h.group(t)
	rt, _ := mustCreate(t, h, g)
	var nilCtx context.Context
	for name, err := range map[string]error{
		"Reload":      rt.Reload(nilCtx),
		"Commit":      second(rt.Commit(nilCtx, func(*sessionruntime.Authoring) error { return nil })),
		"nil fn":      second(rt.Commit(context.Background(), nil)),
		"WaitCommit":  second(rt.WaitCommit(nilCtx)),
		"RetryCommit": second(rt.RetryCommit(nilCtx)),
		"Shutdown":    rt.Shutdown(nilCtx),
	} {
		if !errors.Is(err, resourcegroup.ErrInvalid) {
			t.Errorf("%s() = %v, want resourcegroup.ErrInvalid", name, err)
		}
	}
	// Nothing is owned, so the observers report idleness.
	if active, ok := rt.ActiveRun(); ok {
		t.Fatalf("ActiveRun() = %v", active)
	}
	if _, err := rt.WaitCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("WaitCommit() = %v", err)
	}
	if _, err := rt.RetryCommit(context.Background()); !errors.Is(err, sessiongate.ErrNoPendingCommit) {
		t.Fatalf("RetryCommit() = %v", err)
	}
	if err := rt.Reload(context.Background()); !errors.Is(err, sessiongate.ErrNotReloadRequired) {
		t.Fatalf("Reload() = %v", err)
	}
	if _, err := rt.StartRun(sessionruntime.RunInput{}); !errors.Is(err, sessionruntime.ErrNoInvoker) {
		t.Fatalf("StartRun() without Invoker = %v", err)
	}
	// After Shutdown every operation refuses new work.
	if err := rt.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.Subscribe(sessionruntime.SubscribeOptions{}); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Subscribe() after Shutdown = %v", err)
	}
	if _, err := rt.Commit(context.Background(), func(*sessionruntime.Authoring) error { return nil }); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Commit() after Shutdown = %v", err)
	}
	if err := rt.Reload(context.Background()); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
		t.Fatalf("Reload() after Shutdown = %v", err)
	}
}
