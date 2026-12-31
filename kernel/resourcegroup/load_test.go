package resourcegroup_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/contentid"
	"github.com/stacklok/mecatl/kernel/groupstorage"
	"github.com/stacklok/mecatl/kernel/history"
	resourceid "github.com/stacklok/mecatl/kernel/id"
	"github.com/stacklok/mecatl/kernel/resourcegroup"
)

// gatedConstructor returns a constructor that counts calls, signals entered on
// its first call, and waits for unblock.
func gatedConstructor() (fn func(*resourcegroup.Handle) (*testResource, error), calls *atomic.Int32, entered <-chan struct{}, unblock chan<- struct{}) {
	calls = new(atomic.Int32)
	in, out := make(chan struct{}), make(chan struct{})
	fn = func(h *resourcegroup.Handle) (*testResource, error) {
		if calls.Add(1) == 1 {
			close(in)
			<-out
		}
		return newResource(h), nil
	}
	return fn, calls, in, out
}

// mustNotConstruct fails the test if called.
func mustNotConstruct(t *testing.T) func(*resourcegroup.Handle) (*testResource, error) {
	return func(*resourcegroup.Handle) (*testResource, error) {
		t.Error("unexpected constructor call")
		return nil, errors.New("unexpected constructor call")
	}
}

func loadAsync(ctx context.Context, g *resourcegroup.Group, id resourceid.ID, fn func(*resourcegroup.Handle) (*testResource, error)) <-chan result[*testResource] {
	return goResult(func() (*testResource, error) { return resourcegroup.Load(ctx, g, id, fn) })
}

func TestLoadCoalesces(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := resourceid.New(testKind)
	fn, calls, entered, unblock := gatedConstructor()
	const n = 5
	results := make([]<-chan result[*testResource], n)
	for i := range n {
		results[i] = loadAsync(context.Background(), g, id, fn)
	}
	recv(t, entered)
	waitForBlockedCount(t, "resourcegroup.awaitResource[", n)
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
	id := resourceid.New(testKind)
	fn, _, entered, unblock := gatedConstructor()
	created := goResult(func() (*testResource, error) { return resourcegroup.Create(context.Background(), g, id, fn) })
	recv(t, entered)
	if _, err := resourcegroup.Create(context.Background(), g, id, construct); err != resourcegroup.ErrResourceExists {
		t.Fatalf("Create(in flight) = %v", err)
	}
	loaded := loadAsync(context.Background(), g, id, mustNotConstruct(t))
	waitForBlockedCount(t, "resourcegroup.awaitResource[", 2)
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
	id := resourceid.New(testKind)
	fn, _, entered, unblock := gatedConstructor()
	created := goResult(func() (*testResource, error) { return resourcegroup.Create(context.Background(), g, id, fn) })
	recv(t, entered)
	other := func(*resourcegroup.Handle) (*otherResource, error) { return &otherResource{}, nil }
	joined := goResult(func() (*otherResource, error) { return resourcegroup.Load(context.Background(), g, id, other) })
	waitForBlockedCount(t, "resourcegroup.awaitResource[", 2)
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
	id := resourceid.New(testKind)
	fn, _, entered, unblock := gatedConstructor()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := loadAsync(ctx, g, id, fn)
	kept := loadAsync(context.Background(), g, id, fn)
	recv(t, entered)
	waitForBlockedCount(t, "resourcegroup.awaitResource[", 2)
	cancel()
	if got := recv(t, canceled); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled Load() = %v, %v", got.v, got.err)
	}
	close(unblock)
	got := recv(t, kept)
	if got.err != nil || got.v.h.Context().Err() != nil {
		t.Fatalf("kept Load() = %v, %v; Handle.Context canceled by waiter", got.v, got.err)
	}
}

func TestLoadLateSuccessAfterAllWaitersCancel(t *testing.T) {
	t.Run("later Load joins in-flight construction", func(t *testing.T) {
		h := newHarness(t)
		g := h.load(h.manager())
		id := resourceid.New(testKind)
		fn, calls, entered, unblock := gatedConstructor()
		ctx, cancel := context.WithCancel(context.Background())
		canceled := loadAsync(ctx, g, id, fn)
		recv(t, entered)
		cancel()
		if got := recv(t, canceled); !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled Load() = %v", got.err)
		}
		// Construction keeps running under Handle.Context; a new Load joins it.
		next := loadAsync(context.Background(), g, id, mustNotConstruct(t))
		waitForBlockedCount(t, "resourcegroup.awaitResource[", 1)
		close(unblock)
		got := recv(t, next)
		if got.err != nil || got.v == nil || got.v.h.Context().Err() != nil || calls.Load() != 1 {
			t.Fatalf("next Load() = %v, %v; calls=%d", got.v, got.err, calls.Load())
		}
	})

	t.Run("completion with no waiters installs resident resource", func(t *testing.T) {
		h := newHarness(t)
		g := h.load(h.manager())
		id := resourceid.New(testKind)
		fn, calls, entered, unblock := gatedConstructor()
		ctx, cancel := context.WithCancel(context.Background())
		canceled := loadAsync(ctx, g, id, fn)
		recv(t, entered)
		cancel()
		if got := recv(t, canceled); !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled Load() = %v", got.err)
		}
		close(unblock)
		eventually(t, "construction installed resident", func() bool { return !resourcegroup.ResourceLoading(g, id) })
		got, err := resourcegroup.Load(context.Background(), g, id, mustNotConstruct(t))
		if err != nil || got == nil || calls.Load() != 1 {
			t.Fatalf("resident Load() = %v, %v; calls=%d", got, err, calls.Load())
		}
	})
}

func TestLoadRetriesAfterFailedConstructionWithoutWaiters(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := resourceid.New(testKind)
	entered, unblock := make(chan struct{}), make(chan struct{})
	failing := func(*resourcegroup.Handle) (*testResource, error) {
		close(entered)
		<-unblock
		return nil, errTransient
	}
	ctx, cancel := context.WithCancel(context.Background())
	canceled := loadAsync(ctx, g, id, failing)
	recv(t, entered)
	cancel()
	if got := recv(t, canceled); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled Load() = %v", got.err)
	}
	close(unblock)
	eventually(t, "failed slot removed", func() bool { return !resourcegroup.ResourceLoading(g, id) })
	got, err := resourcegroup.Load(context.Background(), g, id, construct)
	if err != nil || got == nil {
		t.Fatalf("retried Load() = %v, %v", got, err)
	}
}

func TestLoadLateSuccessDuringShutdown(t *testing.T) {
	h := newHarness(t)
	b := h.backend(h.gid)
	g := h.load(h.manager())
	waited, abandoned := resourceid.New(testKind), resourceid.New(testKind)
	waitedFn, _, waitedIn, waitedGo := gatedConstructor()
	abandonedFn, _, abandonedIn, abandonedGo := gatedConstructor()
	var late [2]atomic.Pointer[testResource]
	capture := func(i int, fn func(*resourcegroup.Handle) (*testResource, error)) func(*resourcegroup.Handle) (*testResource, error) {
		return func(h *resourcegroup.Handle) (*testResource, error) {
			r, err := fn(h)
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
		_, err := resourcegroup.Load(context.Background(), g, resourceid.New(testKind), construct)
		return err == resourcegroup.ErrGroupShuttingDown
	})
	if _, err := resourcegroup.Create(context.Background(), g, resourceid.New(testKind), construct); err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("Create() during shutdown = %v", err)
	}
	close(waitedGo)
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
	}
	if b.releases.Load() != 1 {
		t.Fatalf("releases = %d", b.releases.Load())
	}
}

func TestLoadConstructorObservesHandleContextOnLeaseLoss(t *testing.T) {
	h := newHarness(t)
	start := h.clock.Now()
	g := h.load(h.manager())
	entered := make(chan struct{})
	id := resourceid.New(testKind)
	res := loadAsync(context.Background(), g, id, func(handle *resourcegroup.Handle) (*testResource, error) {
		close(entered)
		<-handle.Context().Done()
		return nil, handle.Context().Err()
	})
	recv(t, entered)
	h.clock.WaitForDeadline(t, start.Add(renewInterval))
	h.clock.Advance(leaseDuration + time.Second)
	if got := recv(t, res); got.v != nil || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("Load() on lease loss = %v, %v", got.v, got.err)
	}
	recv(t, g.Done())
}

func TestLoadConstructorPanic(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := resourceid.New(testKind)
	entered, unblock := make(chan struct{}), make(chan struct{})
	panicking := func(*resourcegroup.Handle) (*testResource, error) {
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
	waitForBlockedCount(t, "resourcegroup.awaitResource[", 2)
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
	id := resourceid.New(testKind)
	entered, unblock := make(chan struct{}), make(chan struct{})
	panicking := func(*resourcegroup.Handle) (*testResource, error) {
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
	close(unblock)
	eventually(t, "panicked slot removed", func() bool { return !resourcegroup.ResourceLoading(g, id) })
	if got, err := resourcegroup.Load(context.Background(), g, id, construct); err != nil || got == nil {
		t.Fatalf("Load() after quiet panic = %v, %v", got, err)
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
		fn     func(*resourcegroup.Handle) (*testResource, error)
		target error
	}{
		"error":     {func(*resourcegroup.Handle) (*testResource, error) { return nil, failure }, failure},
		"typed nil": {func(*resourcegroup.Handle) (*testResource, error) { return nil, nil }, resourcegroup.ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			id := resourceid.New(testKind)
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
	nilIface := func(*resourcegroup.Handle) (resourcegroup.Resource, error) { return nil, nil }
	if got, err := resourcegroup.Load(context.Background(), g, resourceid.New(testKind), nilIface); got != nil || err != resourcegroup.ErrInvalid {
		t.Fatalf("Load(nil interface) = %v, %v", got, err)
	}
}

func TestLoadArgumentValidation(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := resourceid.New(testKind)
	ctx := context.Background()
	if _, err := resourcegroup.Load(ctx, g, resourceid.ID{}, construct); err != resourcegroup.ErrInvalid {
		t.Fatalf("Load(zero id) = %v", err)
	}
	if _, err := resourcegroup.Create(ctx, g, resourceid.ID{}, construct); err != resourcegroup.ErrInvalid {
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
	if _, err := resourcegroup.Load(context.Background(), g, resourceid.New(testKind), mustNotConstruct(t)); err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("Load() = %v", err)
	}
	if _, err := resourcegroup.Create(context.Background(), g, resourceid.New(testKind), mustNotConstruct(t)); err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("Create() = %v", err)
	}
	if got, ok, err := resourcegroup.Get[*testResource](g, resourceid.New(testKind)); got != nil || ok || err != resourcegroup.ErrGroupShuttingDown {
		t.Fatalf("Get() = %v, %v, %v; want nil, false, ErrGroupShuttingDown", got, ok, err)
	}
}

func TestGet(t *testing.T) {
	h := newHarness(t)
	g := h.load(h.manager())
	id := resourceid.New(testKind)

	// Invalid arguments: nil group, zero group, zero id.
	if got, ok, err := resourcegroup.Get[*testResource](nil, id); got != nil || ok || err != resourcegroup.ErrInvalid {
		t.Fatalf("Get(nil g) = %v, %v, %v", got, ok, err)
	}
	if got, ok, err := resourcegroup.Get[*testResource](&resourcegroup.Group{}, id); got != nil || ok || err != resourcegroup.ErrInvalid {
		t.Fatalf("Get(zero g) = %v, %v, %v", got, ok, err)
	}
	if got, ok, err := resourcegroup.Get[*testResource](g, resourceid.ID{}); got != nil || ok || err != resourcegroup.ErrInvalid {
		t.Fatalf("Get(zero id) = %v, %v, %v", got, ok, err)
	}

	// Absent resource returns (zero, false, nil) without triggering construction.
	if got, ok, err := resourcegroup.Get[*testResource](g, id); got != nil || ok || err != nil {
		t.Fatalf("Get(absent) = %v, %v, %v", got, ok, err)
	}

	// While constructing, Get is non-blocking and reports (zero, false, nil).
	fn, _, entered, unblock := gatedConstructor()
	created := goResult(func() (*testResource, error) { return resourcegroup.Create(context.Background(), g, id, fn) })
	recv(t, entered)
	if got, ok, err := resourcegroup.Get[*testResource](g, id); got != nil || ok || err != nil {
		t.Fatalf("Get(constructing) = %v, %v, %v", got, ok, err)
	}
	close(unblock)
	c := recv(t, created)
	if c.err != nil || c.v == nil {
		t.Fatalf("Create() = %v, %v", c.v, c.err)
	}

	// Resident hit returns (res, true, nil).
	if got, ok, err := resourcegroup.Get[*testResource](g, id); got != c.v || !ok || err != nil {
		t.Fatalf("Get(resident) = %p, %v, %v; want %p, true, nil", got, ok, err, c.v)
	}

	// Resident with different concrete type returns ErrResourceTypeMismatch.
	if got, ok, err := resourcegroup.Get[*otherResource](g, id); got != nil || ok || err != resourcegroup.ErrResourceTypeMismatch {
		t.Fatalf("Get(type mismatch) = %v, %v, %v", got, ok, err)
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
	if err := appendRoot(b, resourceid.New(testKind)); !errors.Is(err, groupstorage.ErrInvalid) {
		t.Fatalf("Append(other id) = %v", err)
	}
	if err := g.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.h.Context().Err() == nil {
		t.Fatal("Handle.Context() live after shutdown")
	}
	// The released generation fences appends, as does a successor claim.
	other := resourceid.New(testKind)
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
