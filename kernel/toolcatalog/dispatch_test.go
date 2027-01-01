package toolcatalog_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/toolcatalog"
	"github.com/stacklok/mecatl/kernel/toolexec"
	"github.com/stacklok/mecatl/kernel/value"
)

const (
	readOnlyArgs  = `{"mode":"read-only"}`
	readWriteArgs = `{"mode":"read-write"}`
	canary        = "SECRET_CANARY"
	rawSecret     = "RAW_SECRET_TOKEN"
)

// countingPrepare is a pass-through PrepareInterceptor that counts calls.
func countingPrepare(n *atomic.Int32) toolcatalog.PrepareInterceptor {
	return func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
		n.Add(1)
		return next(ctx, in)
	}
}

func TestDispatchCatalogGate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// setup registers adapter ws and commits the session catalog.
		setup func(t *testing.T, f *gateFixture, c *toolcatalog.Catalog, ws *fakeAdapter)
	}{
		{"absent catalog", func(t *testing.T, _ *gateFixture, c *toolcatalog.Catalog, ws *fakeAdapter) {
			mustRegister(t, c, ws, entries("read"))
		}},
		{"registered but unadvertised", func(t *testing.T, f *gateFixture, c *toolcatalog.Catalog, ws *fakeAdapter) {
			mustRegister(t, c, ws, entries("read", "write"))
			f.commitCatalog(t, catalogOf(entry("write")))
		}},
		{"advertised but unregistered", func(t *testing.T, f *gateFixture, c *toolcatalog.Catalog, ws *fakeAdapter) {
			mustRegister(t, c, ws, entries("write"))
			f.commitCatalog(t, catalogOf(entry("read"), entry("write")))
		}},
		{"explicit empty catalog", func(t *testing.T, f *gateFixture, c *toolcatalog.Catalog, ws *fakeAdapter) {
			mustRegister(t, c, ws, entries("read"))
			f.commitCatalog(t, session.ToolCatalog{})
		}},
		{"schema mismatch", func(t *testing.T, f *gateFixture, c *toolcatalog.Catalog, ws *fakeAdapter) {
			mustRegister(t, c, ws, []toolcatalog.ToolEntry{{Definition: def("read", "tool read", `{"type":"object","properties":{}}`)}})
			f.commitCatalog(t, catalogOf(entry("read")))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var intercepted atomic.Int32
			f := newGateFixture(t)
			c := f.catalog(t, toolcatalog.Config{PrepareInterceptors: []toolcatalog.PrepareInterceptor{countingPrepare(&intercepted)}})
			ws := &fakeAdapter{id: "ws", classify: func(string, []byte) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }}
			tc.setup(t, f, c, ws)
			calls := f.respond(t, [2]string{"read", `{}`})

			if _, err := f.runBatch(t, c, calls); err != nil {
				t.Fatalf("Batch.Execute() = %v", err)
			}
			f.requireNotInvoked(t, calls[0], session.ToolNotInvokedUnavailable)
			if ws.prepares.Load() != 0 || ws.executes.Load() != 0 || intercepted.Load() != 0 {
				t.Fatalf("prepares=%d executes=%d intercepted=%d; want none", ws.prepares.Load(), ws.executes.Load(), intercepted.Load())
			}
		})
	}
}

func TestClassifyRoutesToOwningAdapter(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{})
	sub := &fakeAdapter{id: "delegation", classify: modeClassify}
	ws := &fakeAdapter{id: "ws"}
	mustRegister(t, c, sub, entries("subagent"))
	mustRegister(t, c, ws, entries("write"))
	calls := f.respond(t,
		[2]string{"subagent", readOnlyArgs},
		[2]string{"subagent", readWriteArgs},
		[2]string{"write", readOnlyArgs},
		[2]string{"unknown", readOnlyArgs},
	)
	snap := f.snapshot(t)
	want := []toolexec.Concurrency{toolexec.ConcurrencyParallelRead, toolexec.ConcurrencySerial, toolexec.ConcurrencySerial, toolexec.ConcurrencySerial}
	for i, call := range calls {
		if got := c.Classify(toolexec.ClassifyInput{Call: requested(t, snap, call)}); got != want[i] {
			t.Fatalf("Classify(call %d) = %v; want %v", i, got, want[i])
		}
	}
	if sub.classifies.Load() != 2 || ws.classifies.Load() != 1 {
		t.Fatalf("classifies: delegation=%d ws=%d; want 2, 1", sub.classifies.Load(), ws.classifies.Load())
	}
}

func TestDispatchAdapterPinning(t *testing.T) {
	t.Parallel()

	// pinned returns a catalog with adapter a owning "read", a session
	// advertising it, and calls already classified before any swap. Classify
	// is pure, so only Prepare pins a call.
	pinned := func(t *testing.T, n int) (*toolcatalog.Catalog, *fakeAdapter, *gateFixture, []session.RequestedCallID) {
		t.Helper()
		f := newGateFixture(t)
		c := f.catalog(t, toolcatalog.Config{})
		a := &fakeAdapter{id: "a"}
		mustRegister(t, c, a, entries("read"))
		f.commitCatalog(t, catalogOf(entry("read")))
		specs := make([][2]string, n)
		for i := range specs {
			specs[i] = [2]string{"read", `{}`}
		}
		calls := f.respond(t, specs...)
		snap := f.snapshot(t)
		for _, call := range calls {
			c.Classify(toolexec.ClassifyInput{Call: requested(t, snap, call)})
		}
		return c, a, f, calls
	}

	for _, newID := range []string{"b", "a"} {
		t.Run("classify then swap owner to "+newID, func(t *testing.T) {
			t.Parallel()
			c, a, f, calls := pinned(t, 1)
			if err := c.Unregister("a"); err != nil {
				t.Fatal(err)
			}
			b := &fakeAdapter{id: newID}
			mustRegister(t, c, b, entries("read"))
			if _, err := f.runCall(t, c, calls[0]); err != nil {
				t.Fatal(err)
			}
			if got := f.returnedText(t, calls[0]); got != "ok:read" {
				t.Fatalf("result = %q; want the new adapter's result", got)
			}
			if a.prepares.Load()+a.executes.Load() != 0 || b.prepares.Load() != 1 || b.executes.Load() != 1 {
				t.Fatalf("old prepares=%d executes=%d, new prepares=%d executes=%d; want only the new adapter", a.prepares.Load(), a.executes.Load(), b.prepares.Load(), b.executes.Load())
			}
		})
	}

	t.Run("classify then Update", func(t *testing.T) {
		t.Parallel()
		c, a, f, calls := pinned(t, 1)
		if err := c.Update("a", entries("read", "extra")); err != nil {
			t.Fatal(err)
		}
		if _, err := f.runCall(t, c, calls[0]); err != nil {
			t.Fatal(err)
		}
		if got := f.returnedText(t, calls[0]); got != "ok:read" || a.executes.Load() != 1 {
			t.Fatalf("result = %q executes=%d; want adapter a result", got, a.executes.Load())
		}
	})

	t.Run("prepare then unregister without re-registering", func(t *testing.T) {
		t.Parallel()
		c, a, f, calls := pinned(t, 1)
		exec := funcExec{
			classify: c.Classify,
			prepare: func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				prep, err := c.Prepare(ctx, in)
				if uerr := c.Unregister("a"); uerr != nil {
					t.Error(uerr)
				}
				return prep, err
			},
			execute: c.Execute,
		}
		if _, err := f.runCall(t, exec, calls[0]); err != nil {
			t.Fatal(err)
		}
		f.requireNotInvoked(t, calls[0], session.ToolNotInvokedUnavailable)
		if a.prepares.Load() != 1 || a.executes.Load() != 0 {
			t.Fatalf("a prepares=%d executes=%d; want 1, 0", a.prepares.Load(), a.executes.Load())
		}
	})

	t.Run("prepare then swap owner", func(t *testing.T) {
		t.Parallel()
		c, a, f, calls := pinned(t, 1)
		b := &fakeAdapter{id: "b"}
		exec := funcExec{
			classify: c.Classify,
			prepare: func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				prep, err := c.Prepare(ctx, in)
				if uerr := c.Unregister("a"); uerr != nil {
					t.Error(uerr)
				}
				if rerr := c.Register(b, entries("read")); rerr != nil {
					t.Error(rerr)
				}
				return prep, err
			},
			execute: c.Execute,
		}
		if _, err := f.runCall(t, exec, calls[0]); err != nil {
			t.Fatal(err)
		}
		f.requireNotInvoked(t, calls[0], session.ToolNotInvokedUnavailable)
		if a.prepares.Load() != 1 || a.executes.Load() != 0 || b.prepares.Load()+b.executes.Load() != 0 {
			t.Fatalf("a prepares=%d executes=%d, b prepares=%d executes=%d; want only a prepared", a.prepares.Load(), a.executes.Load(), b.prepares.Load(), b.executes.Load())
		}
	})

	t.Run("prepare then re-register same ID", func(t *testing.T) {
		t.Parallel()
		var oldExecs, newExecs atomic.Int32
		newValue := func(execs *atomic.Int32) valueAdapter {
			return valueAdapter{id: "a", tags: []string{"x"}, onExec: func() { execs.Add(1) }, classify: modeClassify}
		}
		f := newGateFixture(t)
		c := f.catalog(t, toolcatalog.Config{})
		mustRegister(t, c, newValue(&oldExecs), entries("echo"))
		f.commitCatalog(t, catalogOf(entry("echo")))
		calls := f.respond(t, [2]string{"echo", readOnlyArgs})
		exec := funcExec{
			classify: c.Classify,
			prepare: func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				prep, err := c.Prepare(ctx, in)
				// A fresh uncomparable adapter under the same ID is a new
				// registration; the pin must fail closed by registration identity.
				if uerr := c.Unregister("a"); uerr != nil {
					t.Error(uerr)
				}
				if rerr := c.Register(newValue(&newExecs), entries("echo")); rerr != nil {
					t.Error(rerr)
				}
				return prep, err
			},
			execute: c.Execute,
		}
		if _, err := f.runCall(t, exec, calls[0]); err != nil {
			t.Fatal(err)
		}
		f.requireNotInvoked(t, calls[0], session.ToolNotInvokedUnavailable)
		if oldExecs.Load() != 0 || newExecs.Load() != 0 {
			t.Fatalf("executes old=%d new=%d; want none across a re-registration", oldExecs.Load(), newExecs.Load())
		}
	})

	t.Run("prepare then re-register same ID pointer adapter", func(t *testing.T) {
		t.Parallel()
		c, a, f, calls := pinned(t, 2)
		again := &fakeAdapter{id: "a"}
		exec := funcExec{
			classify: c.Classify,
			prepare: func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				prep, err := c.Prepare(ctx, in)
				if in.Call.ID() == calls[0] {
					if uerr := c.Unregister("a"); uerr != nil {
						t.Error(uerr)
					}
					if rerr := c.Register(again, entries("read")); rerr != nil {
						t.Error(rerr)
					}
				}
				return prep, err
			},
			execute: c.Execute,
		}
		// Only the call prepared before the swap settles Unavailable; the
		// batch continues and the next call runs on the new registration.
		if res, err := f.runBatch(t, exec, calls); err != nil || res.Settled != 2 {
			t.Fatalf("Batch.Execute() = %+v, %v; want 2 settled", res, err)
		}
		f.requireNotInvoked(t, calls[0], session.ToolNotInvokedUnavailable)
		if got := f.returnedText(t, calls[1]); got != "ok:read" {
			t.Fatalf("second call = %q; want ok:read", got)
		}
		if a.prepares.Load() != 1 || a.executes.Load() != 0 || again.prepares.Load() != 1 || again.executes.Load() != 1 {
			t.Fatalf("old prepares=%d executes=%d, new prepares=%d executes=%d", a.prepares.Load(), a.executes.Load(), again.prepares.Load(), again.executes.Load())
		}
	})

	t.Run("prepare then re-register isolates other adapters' pins", func(t *testing.T) {
		t.Parallel()
		f := newGateFixture(t)
		c := f.catalog(t, toolcatalog.Config{})
		a := &fakeAdapter{id: "a"}
		b := &fakeAdapter{id: "b"}
		again := &fakeAdapter{id: "a"}
		mustRegister(t, c, a, entries("read"))
		mustRegister(t, c, b, entries("other"))
		f.commitCatalog(t, catalogOf(entry("read"), entry("other")))
		calls := f.respond(t, [2]string{"read", `{}`}, [2]string{"other", `{}`})
		snap := f.snapshot(t)

		prepA, err := c.Prepare(context.Background(), toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits()})
		if err != nil || prepReason(t, prepA) != "" {
			t.Fatalf("Prepare(a) = %+v, %v", prepA, err)
		}
		prepB, err := c.Prepare(context.Background(), toolexec.PrepareInput{Call: requested(t, snap, calls[1]), Snapshot: snap, Limits: limits()})
		if err != nil || prepReason(t, prepB) != "" {
			t.Fatalf("Prepare(b) = %+v, %v", prepB, err)
		}
		if err := c.Unregister("a"); err != nil {
			t.Fatal(err)
		}
		mustRegister(t, c, again, entries("read"))

		invA := f.commitInvocation(t, calls[0], *prepA.Invocation)
		outA, err := c.Execute(context.Background(), toolexec.ExecuteInput{Invocation: invA, Limits: limits()})
		if err != nil || outA.NotInvoked == nil || outA.NotInvoked.Reason != session.ToolNotInvokedUnavailable {
			t.Fatalf("Execute(a) = %+v, %v; want ToolNotInvokedUnavailable", outA, err)
		}
		invB := f.commitInvocation(t, calls[1], *prepB.Invocation)
		outB, err := c.Execute(context.Background(), toolexec.ExecuteInput{Invocation: invB, Limits: limits()})
		if err != nil || outB.Returned == nil {
			t.Fatalf("Execute(b) = %+v, %v; want Returned on unaffected adapter b", outB, err)
		}
		if a.executes.Load() != 0 || again.executes.Load() != 0 || b.executes.Load() != 1 {
			t.Fatalf("executes a=%d again=%d b=%d; want 0, 0, 1", a.executes.Load(), again.executes.Load(), b.executes.Load())
		}
	})

	t.Run("prepare then Update keeps the pin", func(t *testing.T) {
		t.Parallel()
		c, a, f, calls := pinned(t, 1)
		exec := funcExec{
			classify: c.Classify,
			prepare: func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				prep, err := c.Prepare(ctx, in)
				if uerr := c.Update("a", entries("read", "extra")); uerr != nil {
					t.Error(uerr)
				}
				return prep, err
			},
			execute: c.Execute,
		}
		if _, err := f.runCall(t, exec, calls[0]); err != nil {
			t.Fatal(err)
		}
		if got := f.returnedText(t, calls[0]); got != "ok:read" || a.executes.Load() != 1 {
			t.Fatalf("result = %q executes=%d; want the prepared adapter's result", got, a.executes.Load())
		}
	})

	t.Run("prepare then Update removing tool settles Unavailable", func(t *testing.T) {
		t.Parallel()
		c, a, f, calls := pinned(t, 1)
		exec := funcExec{
			classify: c.Classify,
			prepare: func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				prep, err := c.Prepare(ctx, in)
				if uerr := c.Update("a", entries("other")); uerr != nil {
					t.Error(uerr)
				}
				return prep, err
			},
			execute: c.Execute,
		}
		if _, err := f.runCall(t, exec, calls[0]); err != nil {
			t.Fatal(err)
		}
		f.requireNotInvoked(t, calls[0], session.ToolNotInvokedUnavailable)
		if a.executes.Load() != 0 {
			t.Fatalf("executes = %d; want 0 after Update removed tool", a.executes.Load())
		}
	})

	t.Run("execute without prepare", func(t *testing.T) {
		t.Parallel()
		c, a, f, calls := pinned(t, 1)
		exec := funcExec{
			classify: c.Classify,
			prepare: func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				return defaultPrepare(in) // bypasses the Catalog's pin
			},
			execute: c.Execute,
		}
		if _, err := f.runCall(t, exec, calls[0]); err != nil {
			t.Fatal(err)
		}
		f.requireNotInvoked(t, calls[0], session.ToolNotInvokedUnavailable)
		if a.executes.Load() != 0 {
			t.Fatal("adapter executed without a prepared pin")
		}
	})

	t.Run("pin is consumed by execute", func(t *testing.T) {
		t.Parallel()
		c, a, f, calls := pinned(t, 1)
		snap := f.snapshot(t)
		prep, err := c.Prepare(context.Background(), toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits()})
		if err != nil || prepReason(t, prep) != "" {
			t.Fatalf("Prepare() = %+v, %v", prep, err)
		}
		inv := f.commitInvocation(t, calls[0], *prep.Invocation)
		for i, want := range []bool{true, false} {
			out, err := c.Execute(context.Background(), toolexec.ExecuteInput{Invocation: inv, Limits: limits()})
			if err != nil || (out.Returned != nil) != want {
				t.Fatalf("Execute #%d = %+v, %v; want returned=%t", i, out, err, want)
			}
		}
		if a.executes.Load() != 1 {
			t.Fatalf("executes = %d; want exactly once", a.executes.Load())
		}
	})
}

// TestCatalogFilterIsAdvertisementOnly proves filters run only when projecting
// an advertisement: dispatch of an already-advertised, registered tool never
// consults them, even when they would now hide it.
func TestCatalogFilterIsAdvertisementOnly(t *testing.T) {
	t.Parallel()
	var filtered atomic.Int32
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{Filters: []toolcatalog.CatalogFilter{func(context.Context, toolcatalog.FilterInput) (bool, error) {
		filtered.Add(1)
		return false, nil
	}}})
	ws := &fakeAdapter{id: "ws", classify: modeClassify}
	mustRegister(t, c, ws, entries("alpha"))
	f.commitCatalog(t, catalogOf(entry("alpha")))
	calls := f.respond(t, [2]string{"alpha", readOnlyArgs})

	res, err := f.runBatch(t, c, calls)
	if err != nil || res.Settled != 1 {
		t.Fatalf("Batch.Execute() = %+v, %v; want 1 settled", res, err)
	}
	if d := f.disposition(t, calls[0]); d.Returned == nil || d.Returned.Status != session.ToolReturnSuccess {
		t.Fatalf("disposition = %+v; want Returned success", d)
	}
	if ws.classifies.Load() == 0 || ws.prepares.Load() != 1 || ws.executes.Load() != 1 {
		t.Fatalf("classifies=%d prepares=%d executes=%d; want dispatch through the adapter", ws.classifies.Load(), ws.prepares.Load(), ws.executes.Load())
	}
	if got := filtered.Load(); got != 0 {
		t.Fatalf("filter ran %d times during dispatch; want 0", got)
	}
}

func TestDispatchBatchRejectsReclassificationAfterUpdate(t *testing.T) {
	t.Parallel()
	var serialOnly atomic.Bool
	sub := &fakeAdapter{id: "delegation", classify: func(name string, args []byte) toolexec.Concurrency {
		if serialOnly.Load() {
			return toolexec.ConcurrencySerial
		}
		return modeClassify(name, args)
	}}
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{})
	mustRegister(t, c, sub, entries("subagent"))
	f.commitCatalog(t, catalogOf(entry("subagent")))
	calls := f.respond(t, [2]string{"subagent", readOnlyArgs}, [2]string{"subagent", readOnlyArgs})

	var (
		mu            sync.Mutex
		concurrencies []toolexec.Concurrency
		once          sync.Once
	)
	exec := funcExec{
		classify: func(in toolexec.ClassifyInput) toolexec.Concurrency {
			concurrency := c.Classify(in)
			mu.Lock()
			concurrencies = append(concurrencies, concurrency)
			mu.Unlock()
			return concurrency
		},
		prepare: func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
			once.Do(func() {
				// The adapter's rule changes under the same registration.
				if err := c.Update("delegation", entries("subagent")); err != nil {
					t.Error(err)
				}
				serialOnly.Store(true)
			})
			return c.Prepare(ctx, in)
		},
		execute: c.Execute,
	}
	res, err := f.runBatch(t, exec, calls)
	if err != nil {
		t.Fatalf("Batch.Execute() = %+v, %v", res, err)
	}
	mu.Lock()
	gotConcurrencies := slices.Clone(concurrencies)
	mu.Unlock()
	if !slices.Equal(gotConcurrencies, []toolexec.Concurrency{toolexec.ConcurrencyParallelRead, toolexec.ConcurrencyParallelRead}) {
		t.Fatalf("scheduled concurrencies = %v; want both parallel reads", gotConcurrencies)
	}
	for _, call := range calls {
		f.requireNotInvoked(t, call, session.ToolNotInvokedPolicyRejected)
	}
	if sub.executes.Load() != 0 {
		t.Fatal("a reclassified mutation executed inside a parallel read wave")
	}
}

// TestDispatchSwapBetweenClassifyAndPrepare proves Classify pins nothing: an
// adapter re-registered after Batch classified a parallel read serves the call
// through the full Prepare path, subject to the advertised schema and the
// scheduled class.
func TestDispatchSwapBetweenClassifyAndPrepare(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		classify func(string, []byte) toolexec.Concurrency
		schema   string
		// want is the NotInvoked reason, or "" for a returned result.
		want                   session.ToolNotInvokedReason
		wantPrepares, wantExec int32
	}{
		{"matching schema", modeClassify, objectSchema, "", 1, 1},
		{"reclassified serial", nil, objectSchema, session.ToolNotInvokedPolicyRejected, 1, 0},
		{"changed schema", modeClassify, `{"type":"object","properties":{}}`, session.ToolNotInvokedUnavailable, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newGateFixture(t)
			var interceptorRuns atomic.Int32
			c := f.catalog(t, toolcatalog.Config{
				PrepareInterceptors: []toolcatalog.PrepareInterceptor{
					func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
						interceptorRuns.Add(1)
						return next(ctx, in)
					},
				},
			})
			old := &fakeAdapter{id: "a", classify: modeClassify}
			mustRegister(t, c, old, entries("read"))
			f.commitCatalog(t, catalogOf(entry("read")))
			calls := f.respond(t, [2]string{"read", readOnlyArgs})
			replacement := &fakeAdapter{id: "a", classify: tc.classify}
			var concurrencies []toolexec.Concurrency
			exec := funcExec{
				classify: c.Classify,
				prepare: func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
					concurrencies = append(concurrencies, in.Concurrency)
					if err := c.Unregister("a"); err != nil {
						t.Error(err)
					}
					if err := c.Register(replacement, []toolcatalog.ToolEntry{{Definition: def("read", "tool read", tc.schema)}}); err != nil {
						t.Error(err)
					}
					return c.Prepare(ctx, in)
				},
				execute: c.Execute,
			}
			if _, err := f.runBatch(t, exec, calls); err != nil {
				t.Fatalf("Batch.Execute() = %v", err)
			}
			if !slices.Equal(concurrencies, []toolexec.Concurrency{toolexec.ConcurrencyParallelRead}) {
				t.Fatalf("scheduled concurrencies = %v; want one parallel read", concurrencies)
			}
			if tc.want == "" {
				if got := f.returnedText(t, calls[0]); got != "ok:read" {
					t.Fatalf("result = %q; want ok:read", got)
				}
			} else {
				f.requireNotInvoked(t, calls[0], tc.want)
			}
			if old.prepares.Load()+old.executes.Load() != 0 ||
				interceptorRuns.Load() != tc.wantPrepares ||
				replacement.prepares.Load() != tc.wantPrepares || replacement.executes.Load() != tc.wantExec {
				t.Fatalf("old prepares=%d executes=%d, interceptors=%d, new prepares=%d executes=%d; want new %d/%d",
					old.prepares.Load(), old.executes.Load(), interceptorRuns.Load(), replacement.prepares.Load(), replacement.executes.Load(), tc.wantPrepares, tc.wantExec)
			}
		})
	}
}

func TestPrepareRejectsUndefinedConcurrency(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{})
	ws := &fakeAdapter{id: "ws"}
	mustRegister(t, c, ws, entries("read"))
	f.commitCatalog(t, catalogOf(entry("read")))
	calls := f.respond(t, [2]string{"read", `{}`})
	snap := f.snapshot(t)
	for _, concurrency := range []toolexec.Concurrency{-1, 2} {
		in := toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits(), Concurrency: concurrency}
		if _, err := c.Prepare(context.Background(), in); !errors.Is(err, toolcatalog.ErrInvalid) {
			t.Fatalf("Prepare(Concurrency=%v) = %v; want ErrInvalid", concurrency, err)
		}
	}
	if ws.prepares.Load() != 0 {
		t.Fatalf("adapter prepares = %d; want 0", ws.prepares.Load())
	}
}

func TestDispatchArgumentDependentScheduling(t *testing.T) {
	t.Parallel()
	var (
		calls       []session.RequestedCallID
		inflight    atomic.Int32
		readsDone   atomic.Int32
		mu          sync.Mutex
		readsIn     int
		bothReading = make(chan struct{})
		violations  []string
	)
	violate := func(msg string) {
		mu.Lock()
		violations = append(violations, msg)
		mu.Unlock()
	}
	sub := &fakeAdapter{id: "delegation", classify: modeClassify}
	sub.execute = func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		switch in.Invocation.CallID() {
		case calls[0], calls[1]:
			mu.Lock()
			readsIn++
			if readsIn == 2 {
				close(bothReading)
			}
			mu.Unlock()
			// Rendezvous: neither read returns until both run concurrently.
			select {
			case <-bothReading:
			case <-ctx.Done():
				return toolexec.Outcome{}, ctx.Err()
			case <-time.After(testTimeout):
				violate("parallel reads never overlapped")
			}
			readsDone.Add(1)
			return returned("read"), nil
		default:
			if n != 1 || readsDone.Load() != 2 {
				violate(fmt.Sprintf("serial call overlapped (inflight=%d readsDone=%d)", n, readsDone.Load()))
			}
			return returned("write"), nil
		}
	}
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{})
	mustRegister(t, c, sub, entries("subagent"))
	f.commitCatalog(t, catalogOf(entry("subagent")))
	calls = f.respond(t,
		[2]string{"subagent", readOnlyArgs},
		[2]string{"subagent", readOnlyArgs},
		[2]string{"subagent", readWriteArgs},
		[2]string{"unknown", readOnlyArgs},
	)

	res, err := f.runBatch(t, c, calls)
	if err != nil || res.Settled != 4 {
		t.Fatalf("Batch.Execute() = %+v, %v; want 4 settled", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(violations) != 0 {
		t.Fatalf("scheduling violations: %v", violations)
	}
	for i, want := range []string{"read", "read", "write"} {
		if got := f.returnedText(t, calls[i]); got != want {
			t.Fatalf("call %d = %q; want %q", i, got, want)
		}
	}
	f.requireNotInvoked(t, calls[3], session.ToolNotInvokedUnavailable)
}

func TestPrepareInterceptorChain(t *testing.T) {
	t.Parallel()

	// setup registers subagent (argument-classified) and returns the
	// catalog, adapter, fixture, and requested subagent calls with args.
	setup := func(t *testing.T, cfg toolcatalog.Config, args ...string) (*toolcatalog.Catalog, *fakeAdapter, *gateFixture, []session.RequestedCallID) {
		t.Helper()
		f := newGateFixture(t)
		c := f.catalog(t, cfg)
		sub := &fakeAdapter{id: "delegation", classify: modeClassify}
		mustRegister(t, c, sub, []toolcatalog.ToolEntry{{Definition: def("subagent", "d", objectSchema), Metadata: toolcatalog.ToolMetadata{ReadOnly: true, Tags: []string{"delegation"}}}, entry("other")})
		f.commitCatalog(t, catalogOf(entry("subagent"), entry("other")))
		specs := make([][2]string, len(args))
		for i, a := range args {
			specs[i] = [2]string{"subagent", a}
		}
		return c, sub, f, f.respond(t, specs...)
	}
	// prepare prepares call as a parallel read, as Batch would schedule it.
	prepare := func(t *testing.T, c *toolcatalog.Catalog, f *gateFixture, call session.RequestedCallID) toolexec.Preparation {
		t.Helper()
		snap := f.snapshot(t)
		prep, err := c.Prepare(context.Background(), toolexec.PrepareInput{
			Call: requested(t, snap, call), Snapshot: snap, Limits: limits(), Concurrency: toolexec.ConcurrencyParallelRead,
		})
		if err != nil {
			t.Fatalf("Prepare() = %v", err)
		}
		return prep
	}
	rewrite := func(fn func(inv *session.ToolInvocation)) toolcatalog.PrepareInterceptor {
		return func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
			prep, err := next(ctx, in)
			if err == nil && prep.Invocation != nil {
				fn(prep.Invocation)
			}
			return prep, err
		}
	}

	t.Run("outer to inner order and context", func(t *testing.T) {
		t.Parallel()
		var (
			order []string
			seen  toolcatalog.PrepareContext
		)
		mark := func(tag string) toolcatalog.PrepareInterceptor {
			return func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
				order = append(order, tag+">")
				seen = in
				prep, err := next(ctx, in)
				order = append(order, "<"+tag)
				return prep, err
			}
		}
		c, sub, f, calls := setup(t, toolcatalog.Config{PrepareInterceptors: []toolcatalog.PrepareInterceptor{mark("outer"), mark("inner")}}, readOnlyArgs)
		sub.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
			order = append(order, "adapter")
			return defaultPrepare(in)
		}
		if reason := prepReason(t, prepare(t, c, f, calls[0])); reason != "" {
			t.Fatalf("Prepare() rejected: %q", reason)
		}
		if want := []string{"outer>", "inner>", "adapter", "<inner", "<outer"}; !slices.Equal(order, want) {
			t.Fatalf("order = %v; want %v", order, want)
		}
		if seen.AdapterID != "delegation" || seen.Advertised.Name() != "subagent" || seen.Concurrency != toolexec.ConcurrencyParallelRead ||
			!seen.Metadata.ReadOnly || !slices.Equal(seen.Metadata.Tags, []string{"delegation"}) || seen.Call.ID() != calls[0] {
			t.Fatalf("PrepareContext = %+v", seen)
		}
	})

	t.Run("fast-fail deny skips inner stages", func(t *testing.T) {
		t.Parallel()
		for _, reason := range []session.ToolNotInvokedReason{session.ToolNotInvokedPolicyRejected, session.ToolNotInvokedUserDenied} {
			var inner atomic.Int32
			deny := func(context.Context, toolcatalog.PrepareContext, toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
				return notInvokedPrep(reason), nil
			}
			c, sub, f, calls := setup(t, toolcatalog.Config{PrepareInterceptors: []toolcatalog.PrepareInterceptor{deny, countingPrepare(&inner)}}, readOnlyArgs)
			if _, err := f.runCall(t, c, calls[0]); err != nil {
				t.Fatal(err)
			}
			f.requireNotInvoked(t, calls[0], reason)
			if inner.Load() != 0 || sub.prepares.Load() != 0 || sub.executes.Load() != 0 {
				t.Fatalf("%s: inner=%d prepares=%d executes=%d; want none", reason, inner.Load(), sub.prepares.Load(), sub.executes.Load())
			}
		}
	})

	t.Run("tool name rewrite rejected", func(t *testing.T) {
		t.Parallel()
		c, sub, f, calls := setup(t, toolcatalog.Config{PrepareInterceptors: []toolcatalog.PrepareInterceptor{rewrite(func(inv *session.ToolInvocation) { inv.Name = "other" })}}, readWriteArgs)
		if _, err := f.runCall(t, c, calls[0]); err != nil {
			t.Fatal(err)
		}
		f.requireNotInvoked(t, calls[0], session.ToolNotInvokedPolicyRejected)
		if sub.executes.Load() != 0 {
			t.Fatal("hijacked invocation executed")
		}
	})

	t.Run("oversized rewrite fails bounded before reclassification", func(t *testing.T) {
		t.Parallel()
		huge := strings.Repeat("x", limits().MaxStringBytes+1)
		c, sub, f, calls := setup(t, toolcatalog.Config{PrepareInterceptors: []toolcatalog.PrepareInterceptor{rewrite(func(inv *session.ToolInvocation) {
			inv.Arguments = value.Map{"mode": value.String("read-only"), "pad": value.String(huge)}
		})}}, readOnlyArgs)
		classifiesBefore := sub.classifies.Load()
		if reason := prepReason(t, prepare(t, c, f, calls[0])); reason != session.ToolNotInvokedPreparationFailed {
			t.Fatalf("Prepare() reason = %q; want PreparationFailed", reason)
		}
		if sub.classifies.Load() != classifiesBefore {
			t.Fatal("oversized arguments were marshaled and reclassified")
		}
	})

	t.Run("escalating rewrite rejected", func(t *testing.T) {
		t.Parallel()
		c, sub, f, calls := setup(t, toolcatalog.Config{PrepareInterceptors: []toolcatalog.PrepareInterceptor{rewrite(func(inv *session.ToolInvocation) {
			inv.Arguments = value.Map{"mode": value.String("read-write")}
		})}}, readOnlyArgs)
		if _, err := f.runBatch(t, c, calls); err != nil {
			t.Fatal(err)
		}
		f.requireNotInvoked(t, calls[0], session.ToolNotInvokedPolicyRejected)
		if sub.executes.Load() != 0 {
			t.Fatal("escalated invocation executed")
		}
	})

	t.Run("non-escalating rewrites succeed", func(t *testing.T) {
		t.Parallel()
		// A parallel read is rewritten to still-read arguments; a serial call
		// may be rewritten freely.
		audit := func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
			prep, err := next(ctx, in)
			if err == nil && prep.Invocation != nil {
				mode := "anything"
				if in.Concurrency == toolexec.ConcurrencyParallelRead {
					mode = "read-only"
				}
				prep.Invocation.Arguments = value.Map{"mode": value.String(mode), "audited": value.Bool(true)}
			}
			return prep, err
		}
		c, sub, f, calls := setup(t, toolcatalog.Config{PrepareInterceptors: []toolcatalog.PrepareInterceptor{audit}}, readOnlyArgs, readWriteArgs)
		if _, err := f.runBatch(t, c, calls); err != nil {
			t.Fatal(err)
		}
		for _, call := range calls {
			if got := f.returnedText(t, call); got != "ok:subagent" {
				t.Fatalf("call result = %q", got)
			}
		}
		if sub.executes.Load() != 2 {
			t.Fatalf("executes = %d; want 2", sub.executes.Load())
		}
	})
}

func TestExecuteInterceptorChain(t *testing.T) {
	t.Parallel()
	var (
		order []string
		seen  toolcatalog.ExecuteContext
	)
	mark := func(tag string) toolcatalog.ExecuteInterceptor {
		return func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
			order = append(order, tag+">")
			seen = in
			out, err := next(ctx, in)
			order = append(order, "<"+tag)
			return out, err
		}
	}
	// scrub rewrites raw adapter output in memory on the return path.
	scrub := func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
		out, err := next(ctx, in)
		if err != nil || out.Returned == nil {
			return out, err
		}
		parts := make([]session.ToolOutputPart, len(out.Returned.Output.Parts))
		for i, p := range out.Returned.Output.Parts {
			if p.Content != nil && p.Content.Text != nil {
				p = session.ToolOutputPart{Content: &session.ContentPart{Text: new(strings.ReplaceAll(*p.Content.Text, rawSecret, "[REDACTED]"))}}
			}
			parts[i] = p
		}
		ret := *out.Returned
		ret.Output.Parts = parts
		return toolexec.Outcome{Returned: &ret}, nil
	}
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{ExecuteInterceptors: []toolcatalog.ExecuteInterceptor{mark("outer"), scrub, mark("inner")}})
	ws := &fakeAdapter{id: "ws", execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
		order = append(order, "adapter")
		return returned("data " + rawSecret + " end"), nil
	}}
	mustRegister(t, c, ws, []toolcatalog.ToolEntry{{Definition: def("read", "d", objectSchema), Metadata: toolcatalog.ToolMetadata{Tags: []string{"fs"}}}})
	f.commitCatalog(t, catalogOf(entry("read")))
	calls := f.respond(t, [2]string{"read", `{}`})

	if _, err := f.runCall(t, c, calls[0]); err != nil {
		t.Fatal(err)
	}
	if want := []string{"outer>", "inner>", "adapter", "<inner", "<outer"}; !slices.Equal(order, want) {
		t.Fatalf("order = %v; want %v", order, want)
	}
	if seen.AdapterID != "ws" || !slices.Equal(seen.Metadata.Tags, []string{"fs"}) || seen.Invocation.CallID() != calls[0] {
		t.Fatalf("ExecuteContext = %+v", seen)
	}
	if got := f.returnedText(t, calls[0]); got != "data [REDACTED] end" {
		t.Fatalf("committed output = %q; want scrubbed", got)
	}
	if f.storage.ContainsAttempted(rawSecret) {
		t.Fatal("raw adapter output reached durable history")
	}
}

// TestExecuteInterceptorBoundsOversizedOutput proves an ExecuteInterceptor
// bounds raw adapter output against in.Limits in memory before the outcome
// returns to toolexec, so the oversized payload never reaches history.
func TestExecuteInterceptorBoundsOversizedOutput(t *testing.T) {
	t.Parallel()
	maxStr := limits().MaxStringBytes
	oversized := rawSecret + strings.Repeat("x", maxStr)
	bound := func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
		out, err := next(ctx, in)
		if err != nil || out.Returned == nil {
			return out, err
		}
		// Keep only whole parts that fit the string limit.
		bounded := session.ToolOutput{Capture: out.Returned.Output.Capture}
		for _, p := range out.Returned.Output.Parts {
			if p.Content != nil && p.Content.Text != nil && len(*p.Content.Text) > in.Limits.MaxStringBytes {
				bounded.Capture = session.ToolCaptureTruncated
				continue
			}
			bounded.Parts = append(bounded.Parts, p)
		}
		return toolexec.Outcome{Returned: &session.ToolReturned{Status: out.Returned.Status, Output: bounded}}, nil
	}
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{ExecuteInterceptors: []toolcatalog.ExecuteInterceptor{bound}})
	ws := &fakeAdapter{id: "ws", execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
		text := func(s string) session.ToolOutputPart {
			return session.ToolOutputPart{Content: &session.ContentPart{Text: new(s)}}
		}
		return toolexec.Outcome{Returned: &session.ToolReturned{
			Status: session.ToolReturnSuccess,
			Output: session.ToolOutput{Capture: session.ToolCaptureComplete, Parts: []session.ToolOutputPart{text("head"), text(oversized), text("tail")}},
		}}, nil
	}}
	mustRegister(t, c, ws, entries("read"))
	f.commitCatalog(t, catalogOf(entry("read")))
	calls := f.respond(t, [2]string{"read", `{}`}, [2]string{"read", `{}`})

	// In RAM: the Outcome leaving the Catalog is already bounded.
	snap := f.snapshot(t)
	prep, err := c.Prepare(context.Background(), toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits()})
	if err != nil || prepReason(t, prep) != "" {
		t.Fatalf("Prepare() = %+v, %v", prep, err)
	}
	inv := f.commitInvocation(t, calls[0], *prep.Invocation)
	out, err := c.Execute(context.Background(), toolexec.ExecuteInput{Invocation: inv, Limits: limits()})
	if err != nil || out.Returned == nil || out.Returned.Output.Capture != session.ToolCaptureTruncated || len(out.Returned.Output.Parts) != 2 {
		t.Fatalf("Execute() = %+v, %v; want truncated output with 2 whole parts", out, err)
	}
	for _, p := range out.Returned.Output.Parts {
		if len(*p.Content.Text) > maxStr || strings.Contains(*p.Content.Text, rawSecret) {
			t.Fatalf("output part %q exceeds the bound or leaks raw output", *p.Content.Text)
		}
	}

	// Through a real Call, the committed disposition is the bounded outcome.
	if _, err := f.runCall(t, c, calls[1]); err != nil {
		t.Fatal(err)
	}
	d := f.disposition(t, calls[1])
	if d.Returned == nil || d.Returned.Status != session.ToolReturnSuccess ||
		d.Returned.Output.Capture != session.ToolCaptureTruncated || len(d.Returned.Output.Parts) != 2 {
		t.Fatalf("disposition = %+v; want success with truncated 2-part output", d)
	}
	if f.storage.ContainsAttempted(rawSecret) {
		t.Fatal("raw oversized adapter output reached durable history")
	}
}

func TestExecuteInterceptorEnforcesAtMostOnceAndCommittedInput(t *testing.T) {
	t.Parallel()
	var secondErr error
	retryTwice := func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
		// Attempting to swap ExecuteInput must not alter what the adapter sees.
		swapped := in
		swapped.ExecuteInput = toolexec.ExecuteInput{}
		first, err := next(ctx, swapped)
		if err != nil {
			return toolexec.Outcome{}, err
		}
		_, secondErr = next(ctx, in)
		return first, nil
	}
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{ExecuteInterceptors: []toolcatalog.ExecuteInterceptor{retryTwice}})
	var seenCallID session.RequestedCallID
	ws := &fakeAdapter{id: "ws", execute: func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
		seenCallID = in.Invocation.CallID()
		return returned("once"), nil
	}}
	mustRegister(t, c, ws, entries("read"))
	f.commitCatalog(t, catalogOf(entry("read")))
	calls := f.respond(t, [2]string{"read", `{}`})

	// Nil context is rejected fail-closed for Prepare and Execute.
	snap := f.snapshot(t)
	//nolint:staticcheck // intentionally testing nil-context fail-closed contract
	if _, err := c.Prepare(nil, toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits()}); !errors.Is(err, toolcatalog.ErrInvalid) {
		t.Fatalf("Prepare(nil ctx) = %v; want ErrInvalid", err)
	}
	prep, err := c.Prepare(context.Background(), toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits()})
	if err != nil || prepReason(t, prep) != "" {
		t.Fatalf("Prepare() = %+v, %v", prep, err)
	}
	inv := f.commitInvocation(t, calls[0], *prep.Invocation)
	//nolint:staticcheck // intentionally testing nil-context fail-closed contract
	if _, err := c.Execute(nil, toolexec.ExecuteInput{Invocation: inv, Limits: limits()}); !errors.Is(err, toolcatalog.ErrInvalid) {
		t.Fatalf("Execute(nil ctx) = %v; want ErrInvalid", err)
	}

	out, err := c.Execute(context.Background(), toolexec.ExecuteInput{Invocation: inv, Limits: limits()})
	if err != nil || out.Returned == nil {
		t.Fatalf("Execute() = %+v, %v", out, err)
	}
	if ws.executes.Load() != 1 {
		t.Fatalf("adapter executes = %d; want 1", ws.executes.Load())
	}
	if seenCallID != calls[0] {
		t.Fatalf("adapter saw CallID %v; want committed %v", seenCallID, calls[0])
	}
	if !errors.Is(secondErr, toolcatalog.ErrExecuteFailed) {
		t.Fatalf("second next() err = %v; want ErrExecuteFailed", secondErr)
	}
}

func TestPrepareInterceptorNextGuards(t *testing.T) {
	t.Parallel()
	type mode int
	const (
		duplicate mode = iota
		innerDuplicate
		shortCircuitRetained
		innerShortCircuitCalledByOuter
		retainedAfterCompletion
		inFlightOnReturn
	)
	run := func(t *testing.T, m mode) {
		var (
			innerRuns           atomic.Int32
			outerNext, innerNxt toolcatalog.PrepareFunc
			secondErr           error
		)
		entered := make(chan struct{})
		release := make(chan struct{})
		bgDone := make(chan struct{})
		outer := func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
			outerNext = next
			switch m {
			case duplicate:
				first, err := next(ctx, in)
				_, secondErr = next(ctx, in)
				return first, err
			case shortCircuitRetained:
				return notInvokedPrep(session.ToolNotInvokedPolicyRejected), nil
			case innerShortCircuitCalledByOuter:
				first, err := next(ctx, in)
				_, secondErr = innerNxt(ctx, in)
				return first, err
			case inFlightOnReturn:
				go func() {
					defer close(bgDone)
					_, _ = next(ctx, in)
				}()
				<-entered
				return notInvokedPrep(session.ToolNotInvokedPolicyRejected), nil
			}
			return next(ctx, in)
		}
		inner := func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
			innerRuns.Add(1)
			innerNxt = next
			switch m {
			case innerDuplicate:
				first, err := next(ctx, in)
				_, secondErr = next(ctx, in)
				return first, err
			case innerShortCircuitCalledByOuter:
				return notInvokedPrep(session.ToolNotInvokedPolicyRejected), nil
			}
			return next(ctx, in)
		}
		f := newGateFixture(t)
		c := f.catalog(t, toolcatalog.Config{PrepareInterceptors: []toolcatalog.PrepareInterceptor{outer, inner}})
		ws := &fakeAdapter{id: "ws"}
		if m == inFlightOnReturn {
			ws.prepare = func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
				close(entered)
				<-release
				return defaultPrepare(in)
			}
		}
		mustRegister(t, c, ws, entries("read"))
		f.commitCatalog(t, catalogOf(entry("read")))
		calls := f.respond(t, [2]string{"read", `{}`})
		snap := f.snapshot(t)
		in := toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits()}
		prep, err := c.Prepare(context.Background(), in)
		if m == inFlightOnReturn {
			close(release)
			<-bgDone
			if !errors.Is(err, toolcatalog.ErrPrepareFailed) {
				t.Fatalf("Prepare() err = %v; want ErrPrepareFailed when next still in flight", err)
			}
			if innerRuns.Load() != 1 || ws.prepares.Load() != 1 {
				t.Fatalf("inner=%d adapter prepares=%d; want 1, 1", innerRuns.Load(), ws.prepares.Load())
			}
			return
		}
		if err != nil {
			t.Fatalf("Prepare() = %v", err)
		}
		pctx := toolcatalog.PrepareContext{PrepareInput: in}

		var wantInner, wantAdapter int32 = 1, 1
		switch m {
		case duplicate, innerDuplicate:
			if !errors.Is(secondErr, toolcatalog.ErrPrepareFailed) || prepReason(t, prep) != "" {
				t.Fatalf("second next() = %v, first reason %q; want ErrPrepareFailed after success", secondErr, prepReason(t, prep))
			}
		case shortCircuitRetained:
			wantInner, wantAdapter = 0, 0
			if _, err := outerNext(context.Background(), pctx); !errors.Is(err, toolcatalog.ErrPrepareFailed) {
				t.Fatalf("late outer next() = %v; want ErrPrepareFailed", err)
			}
		case innerShortCircuitCalledByOuter:
			wantInner, wantAdapter = 1, 0
			if !errors.Is(secondErr, toolcatalog.ErrPrepareFailed) {
				t.Fatalf("late inner next() from outer = %v; want ErrPrepareFailed", secondErr)
			}
		case retainedAfterCompletion:
			for name, next := range map[string]toolcatalog.PrepareFunc{"outer": outerNext, "inner": innerNxt} {
				if _, err := next(context.Background(), pctx); !errors.Is(err, toolcatalog.ErrPrepareFailed) {
					t.Fatalf("late %s next() = %v; want ErrPrepareFailed", name, err)
				}
			}
		}
		if innerRuns.Load() != wantInner || ws.prepares.Load() != wantAdapter {
			t.Fatalf("inner=%d adapter prepares=%d; want %d, %d", innerRuns.Load(), ws.prepares.Load(), wantInner, wantAdapter)
		}
	}
	t.Run("duplicate next", func(t *testing.T) { t.Parallel(); run(t, duplicate) })
	t.Run("inner duplicate next", func(t *testing.T) { t.Parallel(); run(t, innerDuplicate) })
	t.Run("retained next after short-circuit", func(t *testing.T) { t.Parallel(); run(t, shortCircuitRetained) })
	t.Run("inner short-circuit next called after inner returns", func(t *testing.T) { t.Parallel(); run(t, innerShortCircuitCalledByOuter) })
	t.Run("retained next after completion", func(t *testing.T) { t.Parallel(); run(t, retainedAfterCompletion) })
	t.Run("next still in flight on return", func(t *testing.T) { t.Parallel(); run(t, inFlightOnReturn) })
}

func TestExecuteInterceptorNextGuards(t *testing.T) {
	t.Parallel()
	type mode int
	const (
		duplicate mode = iota
		innerDuplicate
		shortCircuitRetained
		innerShortCircuitCalledByOuter
		retainedAfterCompletion
		inFlightOnReturn
	)
	run := func(t *testing.T, m mode) {
		var (
			innerRuns           atomic.Int32
			outerNext, innerNxt toolcatalog.ExecuteFunc
			secondErr           error
		)
		entered := make(chan struct{})
		release := make(chan struct{})
		bgDone := make(chan struct{})
		outer := func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
			outerNext = next
			switch m {
			case duplicate:
				first, err := next(ctx, in)
				_, secondErr = next(ctx, in)
				return first, err
			case shortCircuitRetained:
				return returned("short-circuit"), nil
			case innerShortCircuitCalledByOuter:
				first, err := next(ctx, in)
				_, secondErr = innerNxt(ctx, in)
				return first, err
			case inFlightOnReturn:
				go func() {
					defer close(bgDone)
					_, _ = next(ctx, in)
				}()
				<-entered
				return returned("forged-early"), nil
			}
			return next(ctx, in)
		}
		inner := func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
			innerRuns.Add(1)
			innerNxt = next
			switch m {
			case innerDuplicate:
				first, err := next(ctx, in)
				_, secondErr = next(ctx, in)
				return first, err
			case innerShortCircuitCalledByOuter:
				return returned("inner-short-circuit"), nil
			}
			return next(ctx, in)
		}
		f := newGateFixture(t)
		c := f.catalog(t, toolcatalog.Config{ExecuteInterceptors: []toolcatalog.ExecuteInterceptor{outer, inner}})
		ws := &fakeAdapter{id: "ws"}
		if m == inFlightOnReturn {
			ws.execute = func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
				close(entered)
				<-release
				return returned("ok:" + in.Invocation.Name()), nil
			}
		}
		mustRegister(t, c, ws, entries("read"))
		f.commitCatalog(t, catalogOf(entry("read")))
		calls := f.respond(t, [2]string{"read", `{}`})
		snap := f.snapshot(t)
		prep, err := c.Prepare(context.Background(), toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits()})
		if err != nil || prepReason(t, prep) != "" {
			t.Fatalf("Prepare() = %+v, %v", prep, err)
		}
		in := toolexec.ExecuteInput{Invocation: f.commitInvocation(t, calls[0], *prep.Invocation), Limits: limits()}
		out, err := c.Execute(context.Background(), in)
		if m == inFlightOnReturn {
			close(release)
			<-bgDone
			if !errors.Is(err, toolcatalog.ErrExecuteFailed) {
				t.Fatalf("Execute() err = %v; want ErrExecuteFailed when next still in flight", err)
			}
			if innerRuns.Load() != 1 || ws.executes.Load() != 1 {
				t.Fatalf("inner=%d adapter executes=%d; want 1, 1", innerRuns.Load(), ws.executes.Load())
			}
			return
		}
		if err != nil || out.Returned == nil {
			t.Fatalf("Execute() = %+v, %v", out, err)
		}
		ectx := toolcatalog.ExecuteContext{ExecuteInput: in}

		var wantInner, wantAdapter int32 = 1, 1
		switch m {
		case duplicate, innerDuplicate:
			if !errors.Is(secondErr, toolcatalog.ErrExecuteFailed) {
				t.Fatalf("second next() = %v; want ErrExecuteFailed", secondErr)
			}
		case shortCircuitRetained:
			wantInner, wantAdapter = 0, 0
			if _, err := outerNext(context.Background(), ectx); !errors.Is(err, toolcatalog.ErrExecuteFailed) {
				t.Fatalf("late outer next() = %v; want ErrExecuteFailed", err)
			}
		case innerShortCircuitCalledByOuter:
			wantInner, wantAdapter = 1, 0
			if !errors.Is(secondErr, toolcatalog.ErrExecuteFailed) {
				t.Fatalf("late inner next() from outer = %v; want ErrExecuteFailed", secondErr)
			}
		case retainedAfterCompletion:
			for name, next := range map[string]toolcatalog.ExecuteFunc{"outer": outerNext, "inner": innerNxt} {
				if _, err := next(context.Background(), ectx); !errors.Is(err, toolcatalog.ErrExecuteFailed) {
					t.Fatalf("late %s next() = %v; want ErrExecuteFailed", name, err)
				}
			}
		}
		if innerRuns.Load() != wantInner || ws.executes.Load() != wantAdapter {
			t.Fatalf("inner=%d adapter executes=%d; want %d, %d", innerRuns.Load(), ws.executes.Load(), wantInner, wantAdapter)
		}
	}
	t.Run("duplicate next", func(t *testing.T) { t.Parallel(); run(t, duplicate) })
	t.Run("inner duplicate next", func(t *testing.T) { t.Parallel(); run(t, innerDuplicate) })
	t.Run("retained next after short-circuit", func(t *testing.T) { t.Parallel(); run(t, shortCircuitRetained) })
	t.Run("inner short-circuit next called after inner returns", func(t *testing.T) { t.Parallel(); run(t, innerShortCircuitCalledByOuter) })
	t.Run("retained next after completion", func(t *testing.T) { t.Parallel(); run(t, retainedAfterCompletion) })
	t.Run("next still in flight on return", func(t *testing.T) { t.Parallel(); run(t, inFlightOnReturn) })
}

func TestDispatchSanitizesErrors(t *testing.T) {
	t.Parallel()
	causes := map[string]error{
		"plain":          errors.New("boom " + canary),
		"cancelled":      fmt.Errorf("%s: %w", canary, toolexec.ErrCancelled),
		"work-abandoned": fmt.Errorf("%s: %w", canary, toolexec.ErrWorkAbandoned),
	}
	requireOpaque := func(t *testing.T, err, want error) {
		t.Helper()
		if !errors.Is(err, want) || strings.Contains(err.Error(), canary) ||
			errors.Is(err, toolexec.ErrCancelled) || errors.Is(err, toolexec.ErrWorkAbandoned) {
			t.Fatalf("err = %v; want opaque %v", err, want)
		}
	}
	canceled := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}

	for name, cause := range causes {
		for _, source := range []string{"adapter", "interceptor"} {
			t.Run(name+"/"+source, func(t *testing.T) {
				t.Parallel()

				// build returns a catalog for sid whose Execute (and, unless
				// executeOnly, Prepare) fails with cause from source.
				build := func(t *testing.T, sid sessionid.SessionID, executeOnly bool) *toolcatalog.Catalog {
					ws := &fakeAdapter{id: "ws"}
					cfg := toolcatalog.Config{}
					if source == "adapter" {
						if !executeOnly {
							ws.prepare = func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) {
								return toolexec.Preparation{}, cause
							}
						}
						ws.execute = func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
							return toolexec.Outcome{}, cause
						}
					} else {
						if !executeOnly {
							cfg.PrepareInterceptors = []toolcatalog.PrepareInterceptor{func(context.Context, toolcatalog.PrepareContext, toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
								return toolexec.Preparation{}, cause
							}}
						}
						cfg.ExecuteInterceptors = []toolcatalog.ExecuteInterceptor{func(context.Context, toolcatalog.ExecuteContext, toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
							return toolexec.Outcome{}, cause
						}}
					}
					c := newSessionCatalog(t, sid, cfg)
					mustRegister(t, c, ws, entries("read"))
					return c
				}

				t.Run("prepare", func(t *testing.T) {
					t.Parallel()
					f := newGateFixture(t)
					c := build(t, f.sid, false)
					f.commitCatalog(t, catalogOf(entry("read")))
					calls := f.respond(t, [2]string{"read", `{}`}, [2]string{"read", `{}`})
					snap := f.snapshot(t)

					_, err := c.Prepare(canceled(), toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits()})
					if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), canary) {
						t.Fatalf("Prepare(canceled) = %v; want context.Canceled", err)
					}
					_, err = c.Prepare(context.Background(), toolexec.PrepareInput{Call: requested(t, snap, calls[0]), Snapshot: snap, Limits: limits()})
					requireOpaque(t, err, toolcatalog.ErrPrepareFailed)

					// Through a real Call the sanitized error settles durably.
					_, err = f.runCall(t, c, calls[1])
					requireOpaque(t, err, toolcatalog.ErrPrepareFailed)
					f.requireNotInvoked(t, calls[1], session.ToolNotInvokedInfrastructureFailed)
					if f.storage.ContainsAttempted(canary) {
						t.Fatal("canary reached durable history")
					}
				})

				t.Run("execute", func(t *testing.T) {
					t.Parallel()
					f := newGateFixture(t)
					c := build(t, f.sid, true)
					f.commitCatalog(t, catalogOf(entry("read")))
					calls := f.respond(t, [2]string{"read", `{}`}, [2]string{"read", `{}`})
					snap := f.snapshot(t)
					views := make([]session.ToolInvocationView, 2)
					for i := range views {
						prep, err := c.Prepare(context.Background(), toolexec.PrepareInput{Call: requested(t, snap, calls[i]), Snapshot: snap, Limits: limits()})
						if err != nil || prepReason(t, prep) != "" {
							t.Fatalf("Prepare() = %+v, %v", prep, err)
						}
						views[i] = f.commitInvocation(t, calls[i], *prep.Invocation)
					}

					_, err := c.Execute(canceled(), toolexec.ExecuteInput{Invocation: views[0], Limits: limits()})
					if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), canary) {
						t.Fatalf("Execute(canceled) = %v; want context.Canceled", err)
					}
					_, err = c.Execute(context.Background(), toolexec.ExecuteInput{Invocation: views[1], Limits: limits()})
					requireOpaque(t, err, toolcatalog.ErrExecuteFailed)

					// Through a real Batch, a forged ErrWorkAbandoned cannot leave
					// the call unsettled: it settles Indeterminate.
					fb := newGateFixture(t)
					fb.commitCatalog(t, catalogOf(entry("read")))
					batchCalls := fb.respond(t, [2]string{"read", `{}`})
					res, err := fb.runBatch(t, build(t, fb.sid, true), batchCalls)
					requireOpaque(t, err, toolcatalog.ErrExecuteFailed)
					if len(res.UnsettledInvoked) != 0 || res.Settled != 1 {
						t.Fatalf("BatchResult = %+v; want the call settled", res)
					}
					if d := fb.disposition(t, batchCalls[0]); d.Indeterminate == nil {
						t.Fatalf("disposition = %+v; want Indeterminate", d)
					}
					if f.storage.ContainsAttempted(canary) || fb.storage.ContainsAttempted(canary) {
						t.Fatal("canary reached durable history")
					}
				})
			})
		}
	}
}
