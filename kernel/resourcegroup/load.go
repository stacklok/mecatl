package resourcegroup

import (
	"context"

	resourceid "github.com/stacklok/mecatl/kernel/id"
)

// Load returns the resident resource id in g, constructing it with fn if it is
// neither resident nor constructing. Concurrent Loads, and Loads joining an
// in-flight Create, share one constructor; the first constructor's fn wins.
// ctx bounds only this caller's wait: once construction starts it runs to
// completion using h.Context(), even if every waiter cancels, and installs the
// result while the Group is active.
//
// A nil or typed-nil result with a nil error is ErrInvalid. A panic in fn is
// re-raised in every waiting caller and leaves no slot behind. Failed
// constructions remove the slot without caching the error. A resident of
// another type returns ErrResourceTypeMismatch. Shutdown in progress returns
// ErrGroupShuttingDown. A nil/zero g, zero id, or nil fn returns ErrInvalid.
func Load[T Resource](ctx context.Context, g *Group, id resourceid.ID, fn func(h *Handle) (T, error)) (T, error) {
	var zero T
	if g == nil || g.manager == nil || id == (resourceid.ID{}) || fn == nil {
		return zero, ErrInvalid
	}
	res, f, err := g.lookupOrStartResource(ctx, id, adapt(fn))
	if err != nil {
		return zero, err
	}
	if res != nil {
		return asResource[T](res)
	}
	return awaitResource[T](ctx, f)
}

// Create constructs resource id in g with fn, failing with ErrResourceExists
// if id is already resident or constructing. Waiting, panic, failure, and
// result semantics match Load, and later Loads may join this construction.
func Create[T Resource](ctx context.Context, g *Group, id resourceid.ID, fn func(h *Handle) (T, error)) (T, error) {
	var zero T
	if g == nil || g.manager == nil || id == (resourceid.ID{}) || fn == nil {
		return zero, ErrInvalid
	}
	f, err := g.startCreateResource(ctx, id, adapt(fn))
	if err != nil {
		return zero, err
	}
	return awaitResource[T](ctx, f)
}

// Get returns the currently resident resource id in g without triggering cold
// construction. Returns (res, true, nil) when resident, (zero, false, nil) when
// absent or still constructing, ErrGroupShuttingDown if g is shutting down,
// ErrInvalid on nil/zero g or zero id, and ErrResourceTypeMismatch if the
// resident resource has another concrete type.
func Get[T Resource](g *Group, id resourceid.ID) (T, bool, error) {
	var zero T
	if g == nil || g.manager == nil || id == (resourceid.ID{}) {
		return zero, false, ErrInvalid
	}
	g.mu.Lock()
	if g.shuttingDown {
		g.mu.Unlock()
		return zero, false, ErrGroupShuttingDown
	}
	var res Resource
	if slot := g.resources[id]; slot != nil {
		res = slot.resident
	}
	g.mu.Unlock()
	if res == nil {
		return zero, false, nil
	}
	typed, err := asResource[T](res)
	if err != nil {
		return zero, false, err
	}
	return typed, true, nil
}

// --- Package-internal caller surface ---

// resourceSlot is one resource ID's entry in Group.resources: exactly one of
// resident and loading is set. Guarded by Group.mu.
type resourceSlot struct {
	resident Resource
	loading  *resourceFlight
}

// --- File-private state and helpers ---

// resourceFlight is one shared constructor run. Fields other than done are
// written once before done closes and read-only afterwards.
type resourceFlight struct {
	res      Resource
	err      error
	panicked bool
	panicVal any
	done     chan struct{}
}

// lookupOrStartResource returns id's resident resource, joins an in-flight
// construction, or starts a new resourceFlight under g.mu.
func (g *Group) lookupOrStartResource(ctx context.Context, id resourceid.ID, ctor func(*Handle) (Resource, error)) (Resource, *resourceFlight, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shuttingDown {
		return nil, nil, ErrGroupShuttingDown
	}
	slot := g.resources[id]
	if slot != nil && slot.resident != nil {
		return slot.resident, nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if slot != nil {
		return nil, slot.loading, nil
	}
	return nil, g.startFlight(id, ctor), nil
}

// startCreateResource starts a new resourceFlight for id under g.mu, failing
// if admission is closed or id already has a slot.
func (g *Group) startCreateResource(ctx context.Context, id resourceid.ID, ctor func(*Handle) (Resource, error)) (*resourceFlight, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shuttingDown {
		return nil, ErrGroupShuttingDown
	}
	if g.resources[id] != nil {
		return nil, ErrResourceExists
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return g.startFlight(id, ctor), nil
}

// adapt erases fn's result type and rejects nil results.
func adapt[T Resource](fn func(*Handle) (T, error)) func(*Handle) (Resource, error) {
	return func(h *Handle) (Resource, error) {
		res, err := fn(h)
		if err != nil {
			return nil, err
		}
		if isNilResource(res) {
			return nil, ErrInvalid
		}
		return res, nil
	}
}

// startFlight installs a constructing slot for id and starts its constructor.
// The caller holds g.mu with admission open.
func (g *Group) startFlight(id resourceid.ID, ctor func(*Handle) (Resource, error)) *resourceFlight {
	f := &resourceFlight{done: make(chan struct{})}
	g.resources[id] = &resourceSlot{loading: f}
	g.ctors.Add(1)
	go g.construct(id, f, ctor)
	return f
}

// construct runs ctor and publishes its outcome. Success installs the resource
// while admission is open; otherwise a successful result is shut down with a
// canceled context before ctors.Done runs. Failure and panic remove the slot.
func (g *Group) construct(id resourceid.ID, f *resourceFlight, ctor func(*Handle) (Resource, error)) {
	defer g.ctors.Done()
	h := &Handle{gid: g.gid, id: id, ctx: g.liveCtx, backend: g.backend.Bind(g.gen, id)}
	res, panicked, panicVal, err := runConstructor(h, ctor)

	var late Resource
	g.mu.Lock()
	switch {
	case panicked:
		delete(g.resources, id)
		f.panicked, f.panicVal = true, panicVal
	case err != nil:
		delete(g.resources, id)
		f.err = err
	case g.shuttingDown:
		delete(g.resources, id)
		f.err = ErrGroupShuttingDown
		late = res
	default:
		g.resources[id] = &resourceSlot{resident: res}
		f.res = res
	}
	close(f.done)
	g.mu.Unlock()
	if late != nil {
		_ = safeShutdown(canceledCtx, late)
	}
}

// runConstructor calls ctor, recovering a panic into panicked and panicVal.
func runConstructor(h *Handle, ctor func(*Handle) (Resource, error)) (res Resource, panicked bool, panicVal any, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, panicked, panicVal, err = nil, true, r, nil
		}
	}()
	res, err = ctor(h)
	return res, false, nil, err
}

// awaitResource waits for f or ctx.
func awaitResource[T Resource](ctx context.Context, f *resourceFlight) (T, error) {
	var zero T
	select {
	case <-f.done:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	if f.panicked {
		panic(f.panicVal)
	}
	if f.err != nil {
		return zero, f.err
	}
	return asResource[T](f.res)
}

// asResource asserts r to T or returns ErrResourceTypeMismatch.
func asResource[T Resource](r Resource) (T, error) {
	res, ok := r.(T)
	if !ok {
		var zero T
		return zero, ErrResourceTypeMismatch
	}
	return res, nil
}
