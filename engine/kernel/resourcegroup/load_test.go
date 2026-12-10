package resourcegroup_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
)

// gatedConstructor returns a constructor that counts calls, signals entered on
// its first call, and waits for unblock, ignoring initCtx.
func gatedConstructor() (fn func(context.Context, *resourcegroup.Handle) (*testResource, error), calls *atomic.Int32, entered <-chan struct{}, unblock chan<- struct{}) {
	calls = new(atomic.Int32)
	in, out := make(chan struct{}), make(chan struct{})
	fn = func(initCtx context.Context, h *resourcegroup.Handle) (*testResource, error) {
		if calls.Add(1) == 1 {
			close(in)
			<-out
		}
		return newResource(initCtx, h), nil
	}
	return fn, calls, in, out
}

// mustNotConstruct fails the test if called.
func mustNotConstruct(t *testing.T) func(context.Context, *resourcegroup.Handle) (*testResource, error) {
	return func(context.Context, *resourcegroup.Handle) (*testResource, error) {
		t.Error("unexpected constructor call")
		return nil, errors.New("unexpected constructor call")
	}
}

func loadAsync(ctx context.Context, g *resourcegroup.Group, id engineid.ID, fn func(context.Context, *resourcegroup.Handle) (*testResource, error)) <-chan result[*testResource] {
	return goResult(func() (*testResource, error) { return resourcegroup.Load(ctx, g, id, fn) })
}

func TestLoadCoalesces(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := engineid.New(testKind)
	fn, calls, entered, unblock := gatedConstructor()
	const n = 5
	results := make([]<-chan result[*testResource], n)
	for i := range n {
		results[i] = loadAsync(context.Background(), g, id, fn)
	}
	recv(t, entered)
	eventually(t, "all waiters joined", func() bool { return resourcegroup.ResourceWaiters(g, id) == n })
	close(unblock)
	first := recv(t, results[0])
	if first.err != nil || first.v == nil {
		t.Fatalf("Load() = %v, %v", first.v, first.err)
	}
	for _, ch := range results[1:] {
		if got := recv(t, ch); got.v != first.v || got.err != nil {
			t.Fatalf("Load() = %p, %v; want %p", got.v, got.err, first.v)
		}
	}
	if got, err := resourcegroup.Load(context.Background(), g, id, mustNotConstruct(t)); got != first.v || err != nil {
		t.Fatalf("resident Load() = %p, %v", got, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("constructor calls = %d", calls.Load())
	}
}

func TestLoadJoinsCreate(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := engineid.New(testKind)
	fn, _, entered, unblock := gatedConstructor()
	created := goResult(func() (*testResource, error) { return resourcegroup.Create(context.Background(), g, id, fn) })
	recv(t, entered)
	if _, err := resourcegroup.Create(context.Background(), g, id, construct); err != resourcegroup.ErrResourceExists {
		t.Fatalf("Create(in flight) = %v", err)
	}
	loaded := loadAsync(context.Background(), g, id, mustNotConstruct(t))
	eventually(t, "Load joined", func() bool { return resourcegroup.ResourceWaiters(g, id) == 2 })
	close(unblock)
	c, l := recv(t, created), recv(t, loaded)
	if c.err != nil || l.err != nil || c.v != l.v {
		t.Fatalf("Create() = %p, %v; Load() = %p, %v", c.v, c.err, l.v, l.err)
	}
	if _, err := resourcegroup.Create(context.Background(), g, id, construct); err != resourcegroup.ErrResourceExists {
		t.Fatalf("Create(resident) = %v", err)
	}
}

func TestLoadTypeMismatch(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := engineid.New(testKind)
	fn, _, entered, unblock := gatedConstructor()
	created := goResult(func() (*testResource, error) { return resourcegroup.Create(context.Background(), g, id, fn) })
	recv(t, entered)
	other := func(context.Context, *resourcegroup.Handle) (*otherResource, error) { return &otherResource{}, nil }
	joined := goResult(func() (*otherResource, error) { return resourcegroup.Load(context.Background(), g, id, other) })
	eventually(t, "Load joined", func() bool { return resourcegroup.ResourceWaiters(g, id) == 2 })
	close(unblock)
	if got := recv(t, created); got.err != nil {
		t.Fatal(got.err)
	}
	if got := recv(t, joined); got.v != nil || got.err != resourcegroup.ErrResourceTypeMismatch {
		t.Fatalf("joined Load() = %v, %v", got.v, got.err)
	}
	if got, err := resourcegroup.Load(context.Background(), g, id, other); got != nil || err != resourcegroup.ErrResourceTypeMismatch {
		t.Fatalf("resident Load() = %v, %v", got, err)
	}
}

func TestLoadWaiterCancellationKeepsConstruction(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := engineid.New(testKind)
	fn, _, entered, unblock := gatedConstructor()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := loadAsync(ctx, g, id, fn)
	kept := loadAsync(context.Background(), g, id, fn)
	recv(t, entered)
	eventually(t, "both waiters joined", func() bool { return resourcegroup.ResourceWaiters(g, id) == 2 })
	cancel()
	if got := recv(t, canceled); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled Load() = %v, %v", got.v, got.err)
	}
	close(unblock)
	got := recv(t, kept)
	if got.err != nil || got.v.initErr != nil {
		t.Fatalf("kept Load() = %v, %v; initCtx canceled by a non-final waiter", got.v, got.err)
	}
}

func TestLoadLateSuccessAfterAllWaitersCancel(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := engineid.New(testKind)
	fn, _, entered, unblock := gatedConstructor()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := loadAsync(ctx, g, id, fn)
	recv(t, entered)
	cancel()
	if got := recv(t, canceled); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled Load() = %v", got.err)
	}
	// A new Load waits for the canceled construction instead of joining it.
	next := loadAsync(context.Background(), g, id, mustNotConstruct(t))
	close(unblock)
	got := recv(t, next)
	if got.err != nil || got.v == nil || got.v.initErr == nil {
		t.Fatalf("next Load() = %v, %v; want the late, canceled-init resource", got.v, got.err)
	}
}

func TestLoadRetriesAfterCanceledConstructionFails(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := engineid.New(testKind)
	entered, initCanceled, unblock := make(chan struct{}), make(chan struct{}), make(chan struct{})
	honoring := func(initCtx context.Context, _ *resourcegroup.Handle) (*testResource, error) {
		close(entered)
		<-initCtx.Done()
		close(initCanceled)
		<-unblock
		return nil, initCtx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	canceled := loadAsync(ctx, g, id, honoring)
	recv(t, entered)
	cancel()
	recv(t, canceled)
	recv(t, initCanceled)
	// First flight is canceling with 0 waiters, still blocked on unblock.
	if got := resourcegroup.ResourceWaiters(g, id); got != 0 {
		t.Fatalf("ResourceWaiters = %d, want 0", got)
	}
	retried := loadAsync(context.Background(), g, id, construct)
	// Wait until the new loader is actually blocked in Load/awaitResource before unblocking.
	waitForBlockedIn(t, "resourcegroup.Load[")
	if got := resourcegroup.ResourceWaiters(g, id); got != 0 {
		t.Fatalf("new Load joined canceling flight: waiters=%d", got)
	}
	close(unblock)
	got := recv(t, retried)
	if got.err != nil || got.v == nil {
		t.Fatalf("retried Load() = %v, %v", got.v, got.err)
	}
}

func TestLoadLateSuccessDuringShutdown(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	g := h.load(h.manager())
	waited, abandoned := engineid.New(testKind), engineid.New(testKind)
	waitedIn := make(chan struct{})
	waitedFn := func(initCtx context.Context, h *resourcegroup.Handle) (*testResource, error) {
		close(waitedIn)
		<-initCtx.Done() // canceled by teardown
		return newResource(initCtx, h), nil
	}
	abandonedFn, _, abandonedIn, abandonedGo := gatedConstructor()
	var late [2]atomic.Pointer[testResource]
	capture := func(i int, fn func(context.Context, *resourcegroup.Handle) (*testResource, error)) func(context.Context, *resourcegroup.Handle) (*testResource, error) {
		return func(ctx context.Context, h *resourcegroup.Handle) (*testResource, error) {
			r, err := fn(ctx, h)
			late[i].Store(r)
			return r, err
		}
	}
	waiter := loadAsync(context.Background(), g, waited, capture(0, waitedFn))
	ctx, cancel := context.WithCancel(context.Background())
	gone := loadAsync(ctx, g, abandoned, capture(1, abandonedFn))
	recv(t, waitedIn)
	recv(t, abandonedIn)
	cancel()
	recv(t, gone)

	shutdown := make(chan error, 1)
	go func() { shutdown <- g.Shutdown(context.Background()) }()
	eventually(t, "shutdown admission closed", func() bool {
		_, err := resourcegroup.Load(context.Background(), g, engineid.New(testKind), construct)
		return err == resourcegroup.ErrGroupShuttingDown
	})
	if _, err := resourcegroup.Create(context.Background(), g, engineid.New(testKind), construct); err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("Create() during shutdown = %v", err)
	}
	close(abandonedGo)
	if got := recv(t, waiter); got.v != nil || got.err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("waiting Load() = %v, %v", got.v, got.err)
	}
	// Teardown waits for late results to be shut down, with a canceled ctx.
	if err := recv(t, shutdown); err != nil {
		t.Fatal(err)
	}
	for i := range late {
		r := late[i].Load()
		if r.shutdownCalls.Load() != 1 {
			t.Fatalf("late resource %d shut down %d times", i, r.shutdownCalls.Load())
		}
		if ctx := recv(t, r.shutdownCtx); ctx.Err() == nil {
			t.Fatalf("late resource %d shut down with live ctx", i)
		}
		if r.initErr == nil {
			t.Fatalf("late resource %d initCtx not canceled by teardown", i)
		}
	}
	if b.releases.Load() != 1 {
		t.Fatalf("releases = %d", b.releases.Load())
	}
}

func TestLoadConstructorPanic(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := engineid.New(testKind)
	entered, unblock := make(chan struct{}), make(chan struct{})
	panicking := func(context.Context, *resourcegroup.Handle) (*testResource, error) {
		close(entered)
		<-unblock
		panic("constructor boom")
	}
	recovered := make(chan any, 2)
	for range 2 {
		go func() {
			defer func() { recovered <- recover() }()
			_, _ = resourcegroup.Load(context.Background(), g, id, panicking)
		}()
	}
	recv(t, entered)
	eventually(t, "both waiters joined", func() bool { return resourcegroup.ResourceWaiters(g, id) == 2 })
	close(unblock)
	for range 2 {
		if got := recv(t, recovered); got != "constructor boom" {
			t.Fatalf("recovered %v", got)
		}
	}
	if got, err := resourcegroup.Load(context.Background(), g, id, construct); err != nil || got == nil {
		t.Fatalf("Load() after panic = %v, %v", got, err)
	}
}

func TestLoadConstructorPanicWithoutWaiters(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := engineid.New(testKind)
	entered, unblock := make(chan struct{}), make(chan struct{})
	panicking := func(context.Context, *resourcegroup.Handle) (*testResource, error) {
		close(entered)
		<-unblock
		panic("constructor boom")
	}
	ctx, cancel := context.WithCancel(context.Background())
	gone := loadAsync(ctx, g, id, panicking)
	recv(t, entered)
	cancel()
	if got := recv(t, gone); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled Load() = %v", got.err)
	}
	next := loadAsync(context.Background(), g, id, construct)
	close(unblock)
	if got := recv(t, next); got.err != nil || got.v == nil {
		t.Fatalf("Load() after quiet panic = %v, %v", got.v, got.err)
	}
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConstructorErrors(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	failure := errors.New("construct failed")
	for name, test := range map[string]struct {
		fn     func(context.Context, *resourcegroup.Handle) (*testResource, error)
		target error
	}{
		"error":     {func(context.Context, *resourcegroup.Handle) (*testResource, error) { return nil, failure }, failure},
		"typed nil": {func(context.Context, *resourcegroup.Handle) (*testResource, error) { return nil, nil }, resourcegroup.ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			id := engineid.New(testKind)
			if got, err := resourcegroup.Load(context.Background(), g, id, test.fn); got != nil || !errors.Is(err, test.target) {
				t.Fatalf("Load() = %v, %v", got, err)
			}
			if got, err := resourcegroup.Create(context.Background(), g, id, test.fn); got != nil || !errors.Is(err, test.target) {
				t.Fatalf("Create() = %v, %v", got, err)
			}
			// The failed slot is gone.
			if got, err := resourcegroup.Create(context.Background(), g, id, construct); err != nil || got == nil {
				t.Fatalf("Create() after failure = %v, %v", got, err)
			}
		})
	}
	// A nil interface result is invalid too.
	nilIface := func(context.Context, *resourcegroup.Handle) (resourcegroup.Resource, error) { return nil, nil }
	if got, err := resourcegroup.Load(context.Background(), g, engineid.New(testKind), nilIface); got != nil || err != resourcegroup.ErrInvalid {
		t.Fatalf("Load(nil interface) = %v, %v", got, err)
	}
}

func TestLoadArgumentValidation(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := engineid.New(testKind)
	ctx := context.Background()
	if _, err := resourcegroup.Load(ctx, g, engineid.ID{}, construct); err != resourcegroup.ErrInvalid {
		t.Fatalf("Load(zero id) = %v", err)
	}
	if _, err := resourcegroup.Create(ctx, g, engineid.ID{}, construct); err != resourcegroup.ErrInvalid {
		t.Fatalf("Create(zero id) = %v", err)
	}
	if _, err := resourcegroup.Load[*testResource](ctx, g, id, nil); err != resourcegroup.ErrInvalid {
		t.Fatalf("Load(nil fn) = %v", err)
	}
	if _, err := resourcegroup.Create[*testResource](ctx, g, id, nil); err != resourcegroup.ErrInvalid {
		t.Fatalf("Create(nil fn) = %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := resourcegroup.Load(canceled, g, id, mustNotConstruct(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Load(canceled) = %v", err)
	}
	if _, err := resourcegroup.Create(canceled, g, id, mustNotConstruct(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Create(canceled) = %v", err)
	}
}

func TestLoadAfterShutdown(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := resourcegroup.Load(context.Background(), g, engineid.New(testKind), mustNotConstruct(t)); err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("Load() = %v", err)
	}
	if _, err := resourcegroup.Create(context.Background(), g, engineid.New(testKind), mustNotConstruct(t)); err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("Create() = %v", err)
	}
}

func TestHandle(t *testing.T) {
	h := newHarness(t)
	m := h.manager()
	g := h.load(m)
	r := createResource(t, g, nil)
	id := r.h.ResourceID()
	if r.h.GroupID() != h.gid || id.Kind() != testKind || r.h.Context().Err() != nil {
		t.Fatalf("Handle = %v, %v, ctx err %v", r.h.GroupID(), id, r.h.Context().Err())
	}
	b := r.h.Backend()
	if err := appendRoot(b, id); err != nil {
		t.Fatal(err)
	}
	// The backend is bound to this resource ID only.
	if err := appendRoot(b, engineid.New(testKind)); !errors.Is(err, groupstorage.ErrInvalid) {
		t.Fatalf("Append(other id) = %v", err)
	}
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.h.Context().Err() == nil {
		t.Fatal("Handle.Context() live after shutdown")
	}
	// The released generation fences appends, as does a successor claim.
	other := engineid.New(testKind)
	if err := appendRoot(b, other); !errors.Is(err, groupstorage.ErrInvalid) {
		t.Fatalf("Append(other id) after release = %v", err)
	}
	stale := history.CommitRef{Sequence: 1, CID: contentid.Sum([]byte(id.String()))}
	next := history.ByteCommit{Ref: history.CommitRef{Sequence: 2, CID: contentid.Sum([]byte("next"))}, Bytes: []byte{2}}
	if _, err := b.Append(context.Background(), id, stale, next); !errors.Is(err, groupstorage.ErrReleased) {
		t.Fatalf("Append() after release = %v", err)
	}
	h.load(m)
	if _, err := b.Append(context.Background(), id, stale, next); !errors.Is(err, groupstorage.ErrSuperseded) {
		t.Fatalf("Append() after successor claim = %v", err)
	}
}
