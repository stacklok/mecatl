package resourcegroup

import (
	"context"

	engineid "github.com/stacklok/mecatl/engine/id"
)

// resourceSlot is one resource ID's entry in Group.resources: exactly one of
// resident and loading is set. Guarded by Group.mu.
type resourceSlot struct {
	resident Resource
	loading  *resourceFlight
}

// resourceFlight is one shared constructor run. cancel and done are immutable;
// other fields are guarded by Group.mu and final once done closes.
type resourceFlight struct {
	cancel    context.CancelFunc
	waiters   int
	canceling bool // initCtx canceled; new loaders wait for done and retry
	finished  bool
	res       Resource
	err       error
	panicked  bool
	panicVal  any
	done      chan struct{}
}

// Load returns the resident resource id in g, constructing it with fn if it is
// neither resident nor constructing. Concurrent Loads, and Loads joining an
// in-flight Create, share one constructor; the first constructor's fn wins.
// ctx bounds only this caller's wait: construction continues while any waiter
// remains and is canceled through initCtx when the last waiter leaves. A
// result arriving after that still becomes resident while the Group is active.
//
// fn's initCtx is canceled when every waiter leaves or teardown begins. A nil
// or typed-nil result with a nil error is ErrInvalid. A panic in fn is
// re-raised in every waiter and leaves no slot behind. A resident of another
// type returns ErrResourceTypeMismatch. Shutdown in progress returns
// ErrGroupShuttingDown. A nil/zero g, zero id, or nil fn returns ErrInvalid.
func Load[T Resource](ctx context.Context, g *Group, id engineid.ID, fn func(initCtx context.Context, h *Handle) (T, error)) (T, error) {
	var zero T
	if g == nil || g.manager == nil || id == (engineid.ID{}) || fn == nil {
		return zero, ErrInvalid
	}
	for {
		g.mu.Lock()
		if g.shuttingDown {
			g.mu.Unlock()
			return zero, ErrGroupShuttingDown
		}
		slot := g.resources[id]
		switch {
		case slot != nil && slot.resident != nil:
			r := slot.resident
			g.mu.Unlock()
			return asResource[T](r)
		case slot != nil && slot.loading.canceling:
			done := slot.loading.done
			g.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return zero, ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			g.mu.Unlock()
			return zero, err
		}
		var f *resourceFlight
		if slot != nil {
			f = slot.loading
			f.waiters++
		} else {
			f = g.startFlight(id, adapt(fn))
		}
		g.mu.Unlock()
		return awaitResource[T](ctx, g, f)
	}
}

// Create constructs resource id in g with fn, failing with ErrResourceExists
// if id is already resident or constructing. Waiting, cancellation, panic,
// and result semantics match Load, and later Loads may join this construction.
func Create[T Resource](ctx context.Context, g *Group, id engineid.ID, fn func(initCtx context.Context, h *Handle) (T, error)) (T, error) {
	var zero T
	if g == nil || g.manager == nil || id == (engineid.ID{}) || fn == nil {
		return zero, ErrInvalid
	}
	g.mu.Lock()
	if g.shuttingDown {
		g.mu.Unlock()
		return zero, ErrGroupShuttingDown
	}
	if g.resources[id] != nil {
		g.mu.Unlock()
		return zero, ErrResourceExists
	}
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return zero, err
	}
	f := g.startFlight(id, adapt(fn))
	g.mu.Unlock()
	return awaitResource[T](ctx, g, f)
}

// adapt erases fn's result type and rejects nil results.
func adapt[T Resource](fn func(context.Context, *Handle) (T, error)) func(context.Context, *Handle) (Resource, error) {
	return func(ctx context.Context, h *Handle) (Resource, error) {
		res, err := fn(ctx, h)
		if err != nil {
			return nil, err
		}
		if isNilResource(res) {
			return nil, ErrInvalid
		}
		return res, nil
	}
}

// startFlight installs a constructing slot for id with one waiter and starts
// its constructor. The caller holds g.mu with admission open.
func (g *Group) startFlight(id engineid.ID, ctor func(context.Context, *Handle) (Resource, error)) *resourceFlight {
	initCtx, cancel := context.WithCancel(g.liveCtx)
	f := &resourceFlight{
		cancel:  cancel,
		waiters: 1,
		done:    make(chan struct{}),
	}
	g.resources[id] = &resourceSlot{loading: f}
	g.ctors.Add(1)
	go g.construct(initCtx, id, f, ctor)
	return f
}

// construct runs ctor and publishes its outcome. Success installs the resource
// while admission is open; otherwise a successful result is shut down with a
// canceled context before ctors.Done runs. Failure and panic remove the slot.
func (g *Group) construct(initCtx context.Context, id engineid.ID, f *resourceFlight, ctor func(context.Context, *Handle) (Resource, error)) {
	defer g.ctors.Done()
	defer f.cancel()
	h := &Handle{gid: g.gid, id: id, ctx: g.liveCtx, backend: g.backend.Bind(g.gen, id)}
	res, panicked, panicVal, err := runConstructor(initCtx, h, ctor)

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
	f.finished = true
	close(f.done)
	g.mu.Unlock()
	if late != nil {
		_ = safeShutdown(canceledCtx, late)
	}
}

// runConstructor calls ctor, recovering a panic into panicked and panicVal.
func runConstructor(ctx context.Context, h *Handle, ctor func(context.Context, *Handle) (Resource, error)) (res Resource, panicked bool, panicVal any, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, panicked, panicVal, err = nil, true, r, nil
		}
	}()
	res, err = ctor(ctx, h)
	return res, false, nil, err
}

// awaitResource waits for f on behalf of one counted waiter. The last waiter
// to leave cancels construction; a waiter whose ctx ends after f finished
// still receives a successful result.
func awaitResource[T Resource](ctx context.Context, g *Group, f *resourceFlight) (T, error) {
	var zero T
	select {
	case <-f.done:
	case <-ctx.Done():
		g.mu.Lock()
		if !f.finished {
			f.waiters--
			if f.waiters == 0 {
				f.canceling = true
				f.cancel()
			}
			g.mu.Unlock()
			return zero, ctx.Err()
		}
		g.mu.Unlock()
		if f.res == nil {
			return zero, ctx.Err()
		}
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
