package resourcegroup_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/groupstorage/mem"
	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

const (
	leaseDuration   = 10 * time.Second
	renewInterval   = 4 * time.Second
	attemptTimeout  = time.Second
	retryInterval   = 500 * time.Millisecond
	shutdownTimeout = 3 * time.Second
	testKind        = engineid.Kind("TST")
)

var errTransient = errors.New("transient storage failure")

// TestMain fails the package if any resourcegroup goroutine outlives the tests.
func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 {
		if leaked := leakedGoroutines(); leaked != "" {
			fmt.Fprintf(os.Stderr, "leaked resourcegroup goroutines:\n%s\n", leaked)
			code = 1
		}
	}
	os.Exit(code)
}

// leakedGoroutines polls briefly for goroutines still running package code.
func leakedGoroutines() string {
	deadline := time.Now().Add(testTimeout)
	for {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		var leaked []string
		for g := range strings.SplitSeq(string(buf), "\n\n") {
			if strings.Contains(g, "/engine/kernel/resourcegroup.") {
				leaked = append(leaked, g)
			}
		}
		if len(leaked) == 0 || time.Now().After(deadline) {
			return strings.Join(leaked, "\n\n")
		}
		runtime.Gosched()
	}
}

// waitForBlockedIn waits until some goroutine is blocked in a select whose
// stack contains frame. Used to pin wait-then-retry barriers deterministically.
func waitForBlockedIn(t *testing.T, frame string) {
	t.Helper()
	eventually(t, "goroutine blocked in "+frame, func() bool {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		for g := range strings.SplitSeq(string(buf), "\n\n") {
			if strings.Contains(g, "[select]:") && strings.Contains(g, frame) {
				return true
			}
		}
		return false
	})
}

// faultBackend wraps a mem backend, counting calls and running optional hooks
// in place of the delegated call. Hooks are set before the backend is used.
type faultBackend struct {
	groupstorage.Backend
	claims, renews, releases atomic.Int32

	mu     sync.Mutex
	acqs   []groupstorage.AcquisitionID
	gens   []groupstorage.Generation
	events []string

	claim   func(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error)
	renew   func(ctx context.Context, gen groupstorage.Generation, ttl time.Duration) error
	release func(ctx context.Context, gen groupstorage.Generation) error
}

func (b *faultBackend) record(event string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, event)
}

func (b *faultBackend) Events() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.events...)
}

func (b *faultBackend) Claim(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
	b.claims.Add(1)
	b.mu.Lock()
	b.acqs = append(b.acqs, acq)
	b.mu.Unlock()
	if b.claim != nil {
		return b.claim(ctx, acq, ttl)
	}
	return b.Backend.Claim(ctx, acq, ttl)
}

// innerClaim delegates and records the granted generation.
func (b *faultBackend) innerClaim(ctx context.Context, acq groupstorage.AcquisitionID, ttl time.Duration) (groupstorage.Generation, error) {
	gen, err := b.Backend.Claim(ctx, acq, ttl)
	b.mu.Lock()
	b.gens = append(b.gens, gen)
	b.mu.Unlock()
	return gen, err
}

func (b *faultBackend) Renew(ctx context.Context, gen groupstorage.Generation, ttl time.Duration) error {
	b.renews.Add(1)
	b.record("renew")
	if b.renew != nil {
		return b.renew(ctx, gen, ttl)
	}
	return b.Backend.Renew(ctx, gen, ttl)
}

func (b *faultBackend) Release(ctx context.Context, gen groupstorage.Generation) error {
	b.releases.Add(1)
	b.record("release")
	if b.release != nil {
		return b.release(ctx, gen)
	}
	return b.Backend.Release(ctx, gen)
}

// harness wires a Manager to a fake clock and mem store through faultBackends.
type harness struct {
	t     *testing.T
	clock *fakeClock
	store *mem.Store
	cfg   resourcegroup.ManagerConfig
	gid   groupid.GroupID

	mu       sync.Mutex
	backends map[groupid.GroupID]*faultBackend
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		t:        t,
		clock:    newFakeClock(),
		gid:      groupid.NewGroupID(),
		backends: make(map[groupid.GroupID]*faultBackend),
	}
	h.store = mem.New(h.clock.Now)
	h.cfg = resourcegroup.ManagerConfig{
		ResolveStorage:  h.resolve,
		Clock:           h.clock,
		LeaseDuration:   leaseDuration,
		RenewInterval:   renewInterval,
		AttemptTimeout:  attemptTimeout,
		RetryInterval:   retryInterval,
		ShutdownTimeout: shutdownTimeout,
	}
	return h
}

func (h *harness) resolve(_ context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
	return h.backend(gid), nil
}

// backend returns gid's faultBackend, creating it on first use.
func (h *harness) backend(gid groupid.GroupID) *faultBackend {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.backends[gid]
	if b == nil {
		inner, err := h.store.OpenGroup(context.Background(), gid)
		if err != nil {
			h.t.Fatal(err)
		}
		b = &faultBackend{Backend: inner}
		h.backends[gid] = b
	}
	return b
}

// manager builds a Manager that is shut down when the test ends.
func (h *harness) manager() *resourcegroup.Manager {
	h.t.Helper()
	m, err := resourcegroup.NewManager(h.cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_ = m.Shutdown(ctx)
		if ctx.Err() != nil {
			h.t.Error("manager shutdown hung")
		}
	})
	return m
}

// load opens h.gid on m and fails the test on error.
func (h *harness) load(m *resourcegroup.Manager) *resourcegroup.Group {
	h.t.Helper()
	g, err := m.Load(context.Background(), h.gid)
	if err != nil {
		h.t.Fatalf("Load() = %v", err)
	}
	return g
}

// testResource records its Handle and Shutdown calls. onShutdown, when set,
// runs after shutdownStarted closes.
type testResource struct {
	h               *resourcegroup.Handle
	initErr         error // initCtx.Err() when construction returned
	shutdownCalls   atomic.Int32
	shutdownStarted chan struct{}
	shutdownCtx     chan context.Context // buffered; receives the Shutdown ctx
	onShutdown      func(ctx context.Context) error
}

func newResource(initCtx context.Context, h *resourcegroup.Handle) *testResource {
	return &testResource{
		h:               h,
		initErr:         initCtx.Err(),
		shutdownStarted: make(chan struct{}),
		shutdownCtx:     make(chan context.Context, 1),
	}
}

func (r *testResource) Shutdown(ctx context.Context) error {
	if r.shutdownCalls.Add(1) == 1 {
		r.shutdownCtx <- ctx
		close(r.shutdownStarted)
	}
	if r.onShutdown != nil {
		return r.onShutdown(ctx)
	}
	return nil
}

// otherResource is a distinct Resource type for mismatch tests.
type otherResource struct{}

func (*otherResource) Shutdown(context.Context) error { return nil }

// construct is a constructor returning a fresh testResource.
func construct(initCtx context.Context, h *resourcegroup.Handle) (*testResource, error) {
	return newResource(initCtx, h), nil
}

// createResource creates a fresh resource in g and fails the test on error.
func createResource(t *testing.T, g *resourcegroup.Group, onShutdown func(context.Context) error) *testResource {
	t.Helper()
	r, err := resourcegroup.Create(context.Background(), g, engineid.New(testKind),
		func(initCtx context.Context, h *resourcegroup.Handle) (*testResource, error) {
			r := newResource(initCtx, h)
			r.onShutdown = onShutdown
			return r, nil
		})
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	return r
}

// recv waits for one value from ch within the safety timeout.
func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for channel")
		panic("unreachable")
	}
}

// eventually waits for cond, yielding between checks, within the safety timeout.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

// appendRoot appends a root commit for b's bound resource.
func appendRoot(b history.Backend, id engineid.ID) error {
	ref := history.CommitRef{Sequence: 1, CID: contentid.Sum([]byte(id.String()))}
	_, err := b.Append(context.Background(), id, history.CommitRef{}, history.ByteCommit{Ref: ref, Bytes: []byte{1}})
	return err
}

// goResult runs fn on a goroutine and returns a channel for its result.
func goResult[T any](fn func() (T, error)) <-chan result[T] {
	ch := make(chan result[T], 1)
	go func() {
		v, err := fn()
		ch <- result[T]{v, err}
	}()
	return ch
}

type result[T any] struct {
	v   T
	err error
}
