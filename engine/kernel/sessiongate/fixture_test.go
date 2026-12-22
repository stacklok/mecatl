package sessiongate_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

const (
	leaseDuration = 10 * time.Second
	renewInterval = 4 * time.Second
	commitTimeout = 5 * time.Second
	// testTimeout is a wall-clock safety net that fails a hung test; tests never
	// rely on it for ordering.
	testTimeout = 10 * time.Second
)

var errStorage = errors.New("injected storage failure")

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
	timeout := time.After(testTimeout)
	for {
		c.mu.Lock()
		found := false
		for w := range c.waiters {
			found = found || w.until.Equal(at)
		}
		changed := c.changed
		c.mu.Unlock()
		if found {
			return
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("timed out waiting for clock deadline %v", at)
		}
	}
}

// appendHook intercepts one History append; next performs the real append.
type appendHook func(ctx context.Context, next func() (history.Observation, error)) (history.Observation, error)

// barrierBackend counts appends, records their proposals, and lets tests block
// or fail them.
type barrierBackend struct {
	history.Backend
	appends atomic.Int32
	hook    atomic.Pointer[appendHook]
	mu      sync.Mutex
	refs    []history.CommitRef
}

func (b *barrierBackend) Append(ctx context.Context, rid id.ID, expected history.CommitRef, c history.ByteCommit) (history.Observation, error) {
	b.appends.Add(1)
	b.mu.Lock()
	b.refs = append(b.refs, c.Ref)
	b.mu.Unlock()
	next := func() (history.Observation, error) { return b.Backend.Append(ctx, rid, expected, c) }
	if h := b.hook.Load(); h != nil {
		return (*h)(ctx, next)
	}
	return next()
}

// proposals returns the CommitRef of every append in call order.
func (b *barrierBackend) proposals() []history.CommitRef {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.refs)
}

func (b *barrierBackend) setHook(h appendHook) {
	if h == nil {
		b.hook.Store(nil)
		return
	}
	b.hook.Store(&h)
}

// blockAppend signals entered, then appends only after release closes or
// fails with ctx's error first.
func blockAppend(entered chan<- struct{}, release <-chan struct{}) appendHook {
	return func(ctx context.Context, next func() (history.Observation, error)) (history.Observation, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return next()
		case <-ctx.Done():
			return history.Observation{}, ctx.Err()
		}
	}
}

// failAppend fails without appending.
func failAppend(context.Context, func() (history.Observation, error)) (history.Observation, error) {
	return history.Observation{}, errStorage
}

// lostAckAppend appends, then reports failure so acceptance is unknown.
func lostAckAppend(_ context.Context, next func() (history.Observation, error)) (history.Observation, error) {
	if _, err := next(); err != nil {
		return history.Observation{}, err
	}
	return history.Observation{}, errStorage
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

// hosted registers a Gate as the group resource; hold, if non-nil, delays the
// gate's Shutdown so tests can observe lease loss before teardown closes it.
type hosted struct {
	*sessiongate.Gate
	hold chan struct{}
}

func (h *hosted) Shutdown(ctx context.Context) error {
	if h.hold != nil {
		<-h.hold
	}
	return h.Gate.Shutdown(ctx)
}

// fixture hosts one created Session behind a Gate in a real resource group.
type fixture struct {
	groupClock *fakeClock
	gateClock  *fakeClock
	start      time.Time
	armed      atomic.Bool
	ticks      atomic.Int64
	group      *resourcegroup.Group
	handle     *resourcegroup.Handle
	backend    *barrierBackend
	gate       *sessiongate.Gate
	sid        sessionid.SessionID
	authored   atomic.Int32
	// reload, when set, replaces the default fresh Load in Config.Reload.
	reload func(context.Context) (*session.Session, error)
	// onCommit, when set, receives Config.OnCommit notifications. Set it
	// before starting goroutines that commit.
	onCommit func(prev, next session.Snapshot, res session.CommitResult)
}

type fixtureOption func(*fixtureOptions)

type fixtureOptions struct{ hold bool }

// withShutdownHold delays the gate's group-driven Shutdown until test cleanup.
func withShutdownHold(o *fixtureOptions) { o.hold = true }

func newFixture(t *testing.T, opts ...fixtureOption) *fixture {
	t.Helper()
	var o fixtureOptions
	for _, opt := range opts {
		opt(&o)
	}
	f := &fixture{groupClock: newFakeClock(), gateClock: newFakeClock()}
	f.start = f.groupClock.Now()
	store := mem.New(f.groupClock.Now)
	m, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{
		ResolveStorage: func(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
			b, err := store.OpenGroup(ctx, gid)
			if err != nil {
				return nil, err
			}
			return supersedeRenewals{b, &f.armed}, nil
		},
		Clock:           f.groupClock,
		LeaseDuration:   leaseDuration,
		RenewInterval:   renewInterval,
		AttemptTimeout:  time.Second,
		RetryInterval:   500 * time.Millisecond,
		ShutdownTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_ = m.Shutdown(ctx)
	})
	var hold chan struct{}
	if o.hold {
		hold = make(chan struct{})
		t.Cleanup(func() { close(hold) }) // runs before the Manager cleanup
	}
	f.group, err = m.Load(context.Background(), groupid.NewGroupID())
	if err != nil {
		t.Fatal(err)
	}
	f.sid = sessionid.NewSessionID()
	h, err := resourcegroup.Create(context.Background(), f.group, f.sid.ResourceID(), func(h *resourcegroup.Handle) (*hosted, error) {
		f.handle = h
		f.backend = &barrierBackend{Backend: h.Backend()}
		sess, err := session.New(f.history(t, f.backend), f.sid, f.sessionConfig())
		if err != nil {
			return nil, err
		}
		gate, err := sessiongate.New(h, sess, f.config())
		if err != nil {
			return nil, err
		}
		return &hosted{Gate: gate, hold: hold}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.gate = h.Gate
	if _, err := f.gate.Commit(func(b *session.SessionCommit) error { return b.Create() }); err != nil {
		t.Fatalf("create Commit() = %v", err)
	}
	f.backend.appends.Store(0)
	f.backend.mu.Lock()
	f.backend.refs = nil
	f.backend.mu.Unlock()
	return f
}

func testLimits() codec.Limits {
	return codec.Limits{MaxBytes: 4096, MaxStringBytes: 128, MaxByteStringBytes: 1024, MaxArrayElements: 16, MaxMapPairs: 16, MaxDepth: 8, MaxNodes: 512, MaxCollectionElements: 128}
}

func (*fixture) history(t *testing.T, b history.Backend) *history.History {
	t.Helper()
	limits := testLimits()
	h, err := history.New(b, history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// sessionConfig samples a strictly increasing clock, so a resubmitted proposal
// with an unchanged reference proves its timestamp was not resampled.
func (f *fixture) sessionConfig() session.Config {
	limits := testLimits()
	return session.Config{
		Policy:     session.Policy{CommitLimits: limits, PayloadLimits: limits, MaxRecordsPerCommit: 16, SoftMaxRetainedRecords: 128, SoftMaxPayloadBytes: 32768, SoftMaxDecodedWork: 1 << 24, MaxRetainedRecords: 128, MaxPayloadBytes: 32768, MaxDecodedWork: 1 << 24},
		InstanceID: 1,
		Now:        func() time.Time { return time.Unix(f.ticks.Add(1), 0) },
	}
}

func (f *fixture) config() sessiongate.Config {
	return sessiongate.Config{
		Clock:         f.gateClock,
		CommitTimeout: commitTimeout,
		Reload: func(ctx context.Context) (*session.Session, error) {
			if f.reload != nil {
				return f.reload(ctx)
			}
			return f.load(ctx)
		},
		OnCommit: func(prev, next session.Snapshot, res session.CommitResult) {
			if f.onCommit != nil {
				f.onCommit(prev, next, res)
			}
		},
	}
}

// commitNote is one recorded Config.OnCommit call.
type commitNote struct {
	prev, next session.Snapshot
	res        session.CommitResult
}

// recordCommits records every subsequent OnCommit call.
func (f *fixture) recordCommits() *[]commitNote {
	notes := new([]commitNote)
	f.onCommit = func(prev, next session.Snapshot, res session.CommitResult) {
		*notes = append(*notes, commitNote{prev, next, res})
	}
	return notes
}

// load replays the Session from the gate's backend.
func (f *fixture) load(ctx context.Context) (*session.Session, error) {
	limits := testLimits()
	h, err := history.New(f.backend, history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2})
	if err != nil {
		return nil, err
	}
	return session.Load(ctx, h, f.sid, f.sessionConfig())
}

// instructions returns a counted author that replaces root instructions.
func (f *fixture) instructions(text string) func(*session.SessionCommit) error {
	return func(b *session.SessionCommit) error {
		f.authored.Add(1)
		return b.ReplaceRootInstructions(f.sid, session.RootInstructions{Blocks: []session.InstructionBlock{{
			Key:    "test/root",
			Parts:  []session.ContentPart{{Text: new(text)}},
			Source: session.ContentSource{Description: "test", WorkspaceFile: &session.WorkspaceFileSource{Path: "AGENTS.md"}},
		}}})
	}
}

// commitBehind appends one commit through an independent Session so the
// gate's next append conflicts.
func (f *fixture) commitBehind(t *testing.T) {
	t.Helper()
	other, err := f.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, err := other.BeginCommit()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.instructions("behind")(b); err != nil {
		t.Fatal(err)
	}
	f.backend.setHook(nil)
	if _, err := other.SubmitCommit(context.Background(), b); err != nil {
		t.Fatalf("independent SubmitCommit() = %v", err)
	}
}

// requireReload drives the gate into reload-required via a conflict.
func (f *fixture) requireReload(t *testing.T) {
	t.Helper()
	f.commitBehind(t)
	res, err := f.gate.Commit(f.instructions("conflicted"))
	if !errors.Is(err, session.ErrConflict) || !res.ReloadRequired || res.Accepted {
		t.Fatalf("conflicting Commit() = %+v, %v", res, err)
	}
}

// loseLease makes the next renewal report supersession and waits until the
// gate's ownership context ends.
func (f *fixture) loseLease(t *testing.T) {
	t.Helper()
	f.armed.Store(true)
	f.groupClock.WaitForDeadline(t, f.start.Add(renewInterval))
	f.groupClock.Advance(renewInterval)
	select {
	case <-f.handle.Context().Done():
	case <-time.After(testTimeout):
		t.Fatal("ownership context did not end after lease loss")
	}
}

// recv waits for one value or fails the test.
func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for result")
		var zero T
		return zero
	}
}

type outcome struct {
	res session.CommitResult
	err error
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
