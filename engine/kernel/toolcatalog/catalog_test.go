package toolcatalog_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolcatalog"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
)

func TestNewValidatesConfig(t *testing.T) {
	t.Parallel()
	allow := func(context.Context, toolcatalog.FilterInput) (bool, error) { return true, nil }
	passPrepare := func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
		return next(ctx, in)
	}
	passExecute := func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
		return next(ctx, in)
	}
	for name, cfg := range map[string]toolcatalog.Config{
		"nil filter":              {Filters: []toolcatalog.CatalogFilter{allow, nil}},
		"nil prepare interceptor": {PrepareInterceptors: []toolcatalog.PrepareInterceptor{passPrepare, nil}},
		"nil execute interceptor": {ExecuteInterceptors: []toolcatalog.ExecuteInterceptor{nil, passExecute}},
		"undefined sync policy":   {SyncPolicy: toolcatalog.SyncOnChange + 1},
		"negative sync policy":    {SyncPolicy: -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, err := toolcatalog.New(sessionid.NewSessionID(), cfg)
			if !errors.Is(err, toolcatalog.ErrInvalid) || c != nil {
				t.Fatalf("New() = %v, %v; want nil, ErrInvalid", c, err)
			}
		})
	}
	t.Run("zero config", func(t *testing.T) {
		t.Parallel()
		sid := sessionid.NewSessionID()
		c := newSessionCatalog(t, sid, toolcatalog.Config{})
		if c.SessionID() != sid {
			t.Fatalf("SessionID() = %v; want %v", c.SessionID(), sid)
		}
		if got := projectedNames(t, c); got != nil {
			t.Fatalf("Project() names = %v; want none", got)
		}
	})
	t.Run("invalid session ID", func(t *testing.T) {
		t.Parallel()
		c, err := toolcatalog.New(sessionid.SessionID{}, toolcatalog.Config{})
		if !errors.Is(err, toolcatalog.ErrInvalid) || c != nil {
			t.Fatalf("New(zero SessionID) = %v, %v; want nil, ErrInvalid", c, err)
		}
	})
}

func TestNewCopiesConfigSlices(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		events []string
	)
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}
	allow := func(context.Context, toolcatalog.FilterInput) (bool, error) { return true, nil }
	deny := func(context.Context, toolcatalog.FilterInput) (bool, error) { return false, nil }
	prepareMark := func(tag string) toolcatalog.PrepareInterceptor {
		return func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
			record(tag)
			return next(ctx, in)
		}
	}
	executeMark := func(tag string) toolcatalog.ExecuteInterceptor {
		return func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
			record(tag)
			return next(ctx, in)
		}
	}
	cfg := toolcatalog.Config{
		Filters:             []toolcatalog.CatalogFilter{allow},
		PrepareInterceptors: []toolcatalog.PrepareInterceptor{prepareMark("prepare-original")},
		ExecuteInterceptors: []toolcatalog.ExecuteInterceptor{executeMark("execute-original")},
	}
	f := newGateFixture(t)
	c := f.catalog(t, cfg)
	cfg.Filters[0] = deny
	cfg.PrepareInterceptors[0] = prepareMark("prepare-mutated")
	cfg.ExecuteInterceptors[0] = executeMark("execute-mutated")

	mustRegister(t, c, &fakeAdapter{id: "ws"}, entries("read"))
	if got := projectedNames(t, c); !slices.Equal(got, []string{"read"}) {
		t.Fatalf("Project() names = %v; want [read] (filter mutation leaked)", got)
	}

	f.commitCatalog(t, catalogOf(entry("read")))
	calls := f.respond(t, [2]string{"read", `{}`})
	if _, err := f.runCall(t, c, calls[0]); err != nil {
		t.Fatalf("Call.Execute() = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"prepare-original", "execute-original"}; !slices.Equal(events, want) {
		t.Fatalf("interceptor events = %v; want %v", events, want)
	}
}

func TestNilAndZeroCatalogFailClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]*toolcatalog.Catalog{
		"nil":  nil,
		"zero": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := c.SessionID(); got != (sessionid.SessionID{}) {
				t.Errorf("SessionID() = %v; want zero", got)
			}
			if err := c.Register(&fakeAdapter{id: "ws"}, entries("read")); !errors.Is(err, toolcatalog.ErrInvalid) {
				t.Errorf("Register() = %v; want ErrInvalid", err)
			}
			if err := c.Update("ws", entries("read")); !errors.Is(err, toolcatalog.ErrInvalid) {
				t.Errorf("Update() = %v; want ErrInvalid", err)
			}
			if err := c.Unregister("ws"); !errors.Is(err, toolcatalog.ErrInvalid) {
				t.Errorf("Unregister() = %v; want ErrInvalid", err)
			}
			if _, err := c.Project(ctx, session.Snapshot{}); !errors.Is(err, toolcatalog.ErrInvalid) {
				t.Errorf("Project() = %v; want ErrInvalid", err)
			}
			if author, err := c.PrepareTurn(ctx, sessionruntime.TurnPrepareInput{Turn: 1}); !errors.Is(err, toolcatalog.ErrInvalid) || author != nil {
				t.Errorf("PrepareTurn() = %v; want nil, ErrInvalid", err)
			}
			if _, err := c.Prepare(ctx, toolexec.PrepareInput{}); !errors.Is(err, toolcatalog.ErrInvalid) {
				t.Errorf("Prepare() = %v; want ErrInvalid", err)
			}
			if _, err := c.Execute(ctx, toolexec.ExecuteInput{}); !errors.Is(err, toolcatalog.ErrInvalid) {
				t.Errorf("Execute() = %v; want ErrInvalid", err)
			}
			if got := c.Classify(toolexec.ClassifyInput{}); got != toolexec.ConcurrencySerial {
				t.Errorf("Classify() = %v; want serial", got)
			}
			c.RequestSync()
		})
	}
}

func TestRegisterRejectsWithoutPartialMutation(t *testing.T) {
	t.Parallel()
	bad := func(name, schema string) toolcatalog.ToolEntry {
		return toolcatalog.ToolEntry{Definition: def(name, "d", schema)}
	}
	cases := []struct {
		name    string
		adapter toolcatalog.Adapter
		entries []toolcatalog.ToolEntry
		want    error
	}{
		{"nil adapter", nil, entries("new"), toolcatalog.ErrInvalid},
		{"empty adapter ID", &fakeAdapter{id: ""}, entries("new"), toolcatalog.ErrInvalid},
		{"invalid UTF-8 adapter ID", &fakeAdapter{id: "bad\xff"}, entries("new"), toolcatalog.ErrInvalid},
		{"duplicate adapter ID", &fakeAdapter{id: "ws"}, entries("new"), toolcatalog.ErrDuplicateAdapter},
		{"empty tool name", &fakeAdapter{id: "mcp"}, []toolcatalog.ToolEntry{entry("new"), bad("", objectSchema)}, toolcatalog.ErrInvalid},
		{"invalid UTF-8 tool name", &fakeAdapter{id: "mcp"}, []toolcatalog.ToolEntry{bad("x\xff", objectSchema)}, toolcatalog.ErrInvalid},
		{"invalid schema JSON", &fakeAdapter{id: "mcp"}, []toolcatalog.ToolEntry{entry("new"), bad("other", `{`)}, toolcatalog.ErrInvalid},
		{"missing schema", &fakeAdapter{id: "mcp"}, []toolcatalog.ToolEntry{bad("other", "")}, toolcatalog.ErrInvalid},
		{"duplicate within entries", &fakeAdapter{id: "mcp"}, entries("new", "other", "new"), toolcatalog.ErrDuplicateTool},
		{"collides with another adapter", &fakeAdapter{id: "mcp"}, entries("new", "read"), toolcatalog.ErrDuplicateTool},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ws := &fakeAdapter{id: "ws"}
			c := newCatalog(t, toolcatalog.Config{})
			mustRegister(t, c, ws, entries("read", "write"))

			if err := c.Register(tc.adapter, tc.entries); !errors.Is(err, tc.want) {
				t.Fatalf("Register() = %v; want %v", err, tc.want)
			}
			if got := projectedNames(t, c); !slices.Equal(got, []string{"read", "write"}) {
				t.Fatalf("Project() names = %v; want unchanged [read write]", got)
			}
			if tc.adapter != nil && tc.adapter.ID() == "mcp" {
				if err := c.Unregister("mcp"); !errors.Is(err, toolcatalog.ErrUnknownAdapter) {
					t.Fatalf("Unregister(mcp) = %v; want ErrUnknownAdapter (partially registered)", err)
				}
			}
			// The existing owner still routes its tools.
			if err := c.Update("ws", entries("read", "write")); err != nil {
				t.Fatalf("Update(ws) = %v", err)
			}
		})
	}
}

func TestRegisterDetachesCallerEntries(t *testing.T) {
	t.Parallel()
	c := newCatalog(t, toolcatalog.Config{})
	es := []toolcatalog.ToolEntry{{Definition: def("read", "d", objectSchema), Metadata: toolcatalog.ToolMetadata{Tags: []string{"fs"}}}}
	mustRegister(t, c, &fakeAdapter{id: "ws"}, es)
	es[0].Definition.Name = "hijack"
	es[0].Definition.ArgumentSchema[0] = '['
	es[0].Metadata.Tags[0] = "mutated"

	var seen []string
	c2 := newCatalog(t, toolcatalog.Config{Filters: []toolcatalog.CatalogFilter{func(_ context.Context, in toolcatalog.FilterInput) (bool, error) {
		seen = append(seen, in.Entry.Metadata.Tags...)
		return true, nil
	}}})
	es2 := []toolcatalog.ToolEntry{{Definition: def("read", "d", objectSchema), Metadata: toolcatalog.ToolMetadata{Tags: []string{"fs"}}}}
	mustRegister(t, c2, &fakeAdapter{id: "ws"}, es2)
	es2[0].Metadata.Tags[0] = "mutated"

	cat, err := c.Project(context.Background(), emptySnapshot(t, c.SessionID()))
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Tools) != 1 || cat.Tools[0].Name != "read" || string(cat.Tools[0].ArgumentSchema) != objectSchema {
		t.Fatalf("Project() = %+v; caller mutation leaked", cat.Tools)
	}
	projectedNames(t, c2)
	if !slices.Equal(seen, []string{"fs"}) {
		t.Fatalf("filter saw tags %v; want [fs]", seen)
	}
}

func TestRegisterZeroToolsThenUpdate(t *testing.T) {
	t.Parallel()
	c := newCatalog(t, toolcatalog.Config{})
	mustRegister(t, c, &fakeAdapter{id: "mcp"}, nil)
	if got := projectedNames(t, c); got != nil {
		t.Fatalf("Project() names = %v; want none", got)
	}
	if err := c.Register(&fakeAdapter{id: "mcp"}, nil); !errors.Is(err, toolcatalog.ErrDuplicateAdapter) {
		t.Fatalf("second Register() = %v; want ErrDuplicateAdapter", err)
	}
	if err := c.Update("mcp", entries("search", "fetch")); err != nil {
		t.Fatalf("Update() = %v", err)
	}
	if got := projectedNames(t, c); !slices.Equal(got, []string{"fetch", "search"}) {
		t.Fatalf("Project() names = %v; want [fetch search]", got)
	}
}

func TestUpdateReplacesOwnedToolsAtomically(t *testing.T) {
	t.Parallel()
	c := newCatalog(t, toolcatalog.Config{})
	mustRegister(t, c, &fakeAdapter{id: "ws"}, entries("read", "write"))
	mustRegister(t, c, &fakeAdapter{id: "mcp"}, entries("search"))

	changed := toolcatalog.ToolEntry{Definition: def("write", "new description", `{"type":"object","properties":{}}`)}
	if err := c.Update("ws", []toolcatalog.ToolEntry{changed, entry("list")}); err != nil {
		t.Fatalf("Update() = %v", err)
	}
	cat, err := c.Project(context.Background(), emptySnapshot(t, c.SessionID()))
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(cat.Tools); !slices.Equal(got, []string{"list", "search", "write"}) {
		t.Fatalf("Project() names = %v; want [list search write]", got)
	}
	if w := cat.Tools[2]; w.Description != "new description" || string(w.ArgumentSchema) != `{"type":"object","properties":{}}` {
		t.Fatalf("updated write = %+v", w)
	}
	// A released name can be claimed by another adapter.
	if err := c.Update("mcp", entries("search", "read")); err != nil {
		t.Fatalf("Update(mcp claims released read) = %v", err)
	}
	if err := c.Update("ws", nil); err != nil {
		t.Fatalf("Update(ws, nil) = %v", err)
	}
	if got := projectedNames(t, c); !slices.Equal(got, []string{"read", "search"}) {
		t.Fatalf("Project() names = %v; want [read search]", got)
	}
}

func TestUpdateRejectsWithoutPartialMutation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		id      string
		entries []toolcatalog.ToolEntry
		want    error
	}{
		{"empty ID", "", entries("read"), toolcatalog.ErrInvalid},
		{"invalid UTF-8 ID", "ws\xff", entries("read"), toolcatalog.ErrInvalid},
		{"unknown adapter", "nope", entries("read"), toolcatalog.ErrUnknownAdapter},
		{"invalid definition", "ws", []toolcatalog.ToolEntry{entry("read"), {Definition: def("bad", "d", "not json")}}, toolcatalog.ErrInvalid},
		{"duplicate within entries", "ws", entries("read", "list", "read"), toolcatalog.ErrDuplicateTool},
		{"owned by another adapter", "ws", entries("read", "search"), toolcatalog.ErrDuplicateTool},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCatalog(t, toolcatalog.Config{})
			mustRegister(t, c, &fakeAdapter{id: "ws"}, entries("read", "write"))
			mustRegister(t, c, &fakeAdapter{id: "mcp"}, entries("search"))
			if err := c.Update(tc.id, tc.entries); !errors.Is(err, tc.want) {
				t.Fatalf("Update() = %v; want %v", err, tc.want)
			}
			if got := projectedNames(t, c); !slices.Equal(got, []string{"read", "search", "write"}) {
				t.Fatalf("Project() names = %v; want unchanged", got)
			}
		})
	}
}

func TestUnregister(t *testing.T) {
	t.Parallel()
	c := newCatalog(t, toolcatalog.Config{})
	mustRegister(t, c, &fakeAdapter{id: "ws"}, entries("read", "write"))
	mustRegister(t, c, &fakeAdapter{id: "mcp"}, entries("search"))

	for _, tc := range []struct {
		id   string
		want error
	}{
		{"", toolcatalog.ErrInvalid},
		{"ws\xff", toolcatalog.ErrInvalid},
		{"nope", toolcatalog.ErrUnknownAdapter},
	} {
		if err := c.Unregister(tc.id); !errors.Is(err, tc.want) {
			t.Fatalf("Unregister(%q) = %v; want %v", tc.id, err, tc.want)
		}
	}
	if got := projectedNames(t, c); !slices.Equal(got, []string{"read", "search", "write"}) {
		t.Fatalf("Project() names = %v; want unchanged", got)
	}

	if err := c.Unregister("ws"); err != nil {
		t.Fatalf("Unregister(ws) = %v", err)
	}
	if got := projectedNames(t, c); !slices.Equal(got, []string{"search"}) {
		t.Fatalf("Project() names = %v; want [search]", got)
	}
	if err := c.Unregister("ws"); !errors.Is(err, toolcatalog.ErrUnknownAdapter) {
		t.Fatalf("second Unregister(ws) = %v; want ErrUnknownAdapter", err)
	}
	if err := c.Update("ws", entries("read")); !errors.Is(err, toolcatalog.ErrUnknownAdapter) {
		t.Fatalf("Update(unregistered) = %v; want ErrUnknownAdapter", err)
	}
	// Released ID and names can be registered again.
	mustRegister(t, c, &fakeAdapter{id: "ws"}, entries("read"))
	if got := projectedNames(t, c); !slices.Equal(got, []string{"read", "search"}) {
		t.Fatalf("Project() names = %v; want [read search]", got)
	}
}

func TestProjectIsNameSortedRegardlessOfRegistrationOrder(t *testing.T) {
	t.Parallel()
	want := []string{"alpha", "beta", "mid", "zeta"}
	a := newCatalog(t, toolcatalog.Config{})
	mustRegister(t, a, &fakeAdapter{id: "z"}, entries("zeta", "alpha"))
	mustRegister(t, a, &fakeAdapter{id: "m"}, entries("mid", "beta"))
	b := newCatalog(t, toolcatalog.Config{})
	mustRegister(t, b, &fakeAdapter{id: "m"}, entries("beta", "mid"))
	mustRegister(t, b, &fakeAdapter{id: "z"}, entries("alpha", "zeta"))
	for range 3 {
		if got := projectedNames(t, a); !slices.Equal(got, want) {
			t.Fatalf("a Project() = %v; want %v", got, want)
		}
		if got := projectedNames(t, b); !slices.Equal(got, want) {
			t.Fatalf("b Project() = %v; want %v", got, want)
		}
	}
}

func TestProjectEvaluatesFiltersInOrder(t *testing.T) {
	t.Parallel()
	errFilter := errors.New("filter failed")
	var (
		calls  []string
		failOn string
	)
	planMode := func(_ context.Context, in toolcatalog.FilterInput) (bool, error) {
		calls = append(calls, "plan:"+in.AdapterID+"/"+in.Entry.Definition.Name)
		if in.Entry.Definition.Name == failOn {
			return false, errFilter
		}
		return in.Entry.Metadata.ReadOnly, nil
	}
	ceiling := func(_ context.Context, in toolcatalog.FilterInput) (bool, error) {
		calls = append(calls, "ceiling:"+in.Entry.Definition.Name)
		return in.Entry.Definition.Name != "grep", nil
	}
	c := newCatalog(t, toolcatalog.Config{Filters: []toolcatalog.CatalogFilter{planMode, ceiling}})
	ro := func(name string) toolcatalog.ToolEntry {
		e := entry(name)
		e.Metadata.ReadOnly = true
		return e
	}
	mustRegister(t, c, &fakeAdapter{id: "ws"}, []toolcatalog.ToolEntry{ro("read"), entry("write"), ro("grep")})

	if got := projectedNames(t, c); !slices.Equal(got, []string{"read"}) {
		t.Fatalf("Project() names = %v; want [read]", got)
	}
	want := []string{"plan:ws/grep", "ceiling:grep", "plan:ws/read", "ceiling:read", "plan:ws/write"}
	if !slices.Equal(calls, want) {
		t.Fatalf("filter calls = %v; want %v (in order, short-circuited)", calls, want)
	}

	calls, failOn = nil, "read"
	if _, err := c.Project(context.Background(), emptySnapshot(t, c.SessionID())); !errors.Is(err, errFilter) {
		t.Fatalf("Project() = %v; want filter error", err)
	}
	if want := []string{"plan:ws/grep", "ceiling:grep", "plan:ws/read"}; !slices.Equal(calls, want) {
		t.Fatalf("filter calls = %v; want %v (stop at first error)", calls, want)
	}
}

func TestProjectDetachesState(t *testing.T) {
	t.Parallel()
	c := newCatalog(t, toolcatalog.Config{Filters: []toolcatalog.CatalogFilter{func(_ context.Context, in toolcatalog.FilterInput) (bool, error) {
		// A misbehaving filter mutating its input must not corrupt state.
		in.Entry.Definition.ArgumentSchema[0] = 'X'
		in.Entry.Metadata.Tags[0] = "mutated"
		return true, nil
	}}})
	mustRegister(t, c, &fakeAdapter{id: "ws"}, []toolcatalog.ToolEntry{{
		Definition: def("read", "d", objectSchema),
		Metadata:   toolcatalog.ToolMetadata{Tags: []string{"fs"}},
	}})
	first, err := c.Project(context.Background(), emptySnapshot(t, c.SessionID()))
	if err != nil {
		t.Fatal(err)
	}
	first.Tools[0].ArgumentSchema[0] = 'Y'
	first.Tools[0].Name = "hijack"

	second, err := c.Project(context.Background(), emptySnapshot(t, c.SessionID()))
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Tools) != 1 || second.Tools[0].Name != "read" || string(second.Tools[0].ArgumentSchema) != objectSchema {
		t.Fatalf("second Project() = %+v; state corrupted", second.Tools)
	}

	// Registration metadata reaches interceptors unchanged.
	var tags []string
	f := newGateFixture(t)
	c2 := f.catalog(t, toolcatalog.Config{
		Filters: []toolcatalog.CatalogFilter{func(_ context.Context, in toolcatalog.FilterInput) (bool, error) {
			in.Entry.Metadata.Tags[0] = "mutated"
			return true, nil
		}},
		PrepareInterceptors: []toolcatalog.PrepareInterceptor{func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
			tags = slices.Clone(in.Metadata.Tags)
			in.Metadata.Tags[0] = "mutated-again"
			return next(ctx, in)
		}},
	})
	mustRegister(t, c2, &fakeAdapter{id: "ws"}, []toolcatalog.ToolEntry{{
		Definition: def("read", "d", objectSchema),
		Metadata:   toolcatalog.ToolMetadata{Tags: []string{"fs"}},
	}})
	projectedNames(t, c2)
	f.commitCatalog(t, catalogOf(entry("read")))
	calls := f.respond(t, [2]string{"read", `{}`}, [2]string{"read", `{}`})
	for _, call := range calls {
		if _, err := f.runCall(t, c2, call); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(tags, []string{"fs"}) {
			t.Fatalf("interceptor saw tags %v; want [fs]", tags)
		}
	}
}

func TestProjectContext(t *testing.T) {
	t.Parallel()
	c := newCatalog(t, toolcatalog.Config{})
	mustRegister(t, c, &fakeAdapter{id: "ws"}, entries("read"))
	snap := emptySnapshot(t, c.SessionID())
	var nilCtx context.Context
	if _, err := c.Project(nilCtx, snap); !errors.Is(err, toolcatalog.ErrInvalid) {
		t.Fatalf("Project(nil ctx) = %v; want ErrInvalid", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Project(ctx, snap); !errors.Is(err, context.Canceled) {
		t.Fatalf("Project(canceled) = %v; want context.Canceled", err)
	}

	// Cancellation observed mid-projection stops before later entries.
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	var seen int
	c2 := newCatalog(t, toolcatalog.Config{Filters: []toolcatalog.CatalogFilter{func(context.Context, toolcatalog.FilterInput) (bool, error) {
		seen++
		cancel()
		return true, nil
	}}})
	mustRegister(t, c2, &fakeAdapter{id: "ws"}, entries("a", "b", "c"))
	snap2 := emptySnapshot(t, c2.SessionID())
	if _, err := c2.Project(ctx, snap2); !errors.Is(err, context.Canceled) || seen != 1 {
		t.Fatalf("Project(cancel mid-way) = %v after %d filters; want context.Canceled after 1", err, seen)
	}
	if author, err := c2.PrepareTurn(nilCtx, sessionruntime.TurnPrepareInput{Snapshot: snap2}); !errors.Is(err, toolcatalog.ErrInvalid) || author != nil {
		t.Fatalf("PrepareTurn(nil ctx) = %v; want ErrInvalid", err)
	}
	if author, err := c2.PrepareTurn(ctx, sessionruntime.TurnPrepareInput{Snapshot: snap2}); !errors.Is(err, context.Canceled) || author != nil {
		t.Fatalf("PrepareTurn(canceled) = %v; want context.Canceled", err)
	}
}

// TestSessionMismatchFailsClosed proves a Catalog rejects snapshots, calls,
// and invocations scoped to another session without reaching any adapter.
func TestSessionMismatchFailsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	readAll := func(string, []byte) toolexec.Concurrency { return toolexec.ConcurrencyParallelRead }
	own, other := newGateFixture(t), newGateFixture(t)
	ws := &fakeAdapter{id: "ws", classify: readAll}
	c := own.catalog(t, toolcatalog.Config{})
	mustRegister(t, c, ws, entries("read"))
	otherCatalog := other.catalog(t, toolcatalog.Config{})
	mustRegister(t, otherCatalog, &fakeAdapter{id: "ws", classify: readAll}, entries("read"))

	for _, f := range []*gateFixture{own, other} {
		f.commitCatalog(t, catalogOf(entry("read")))
	}
	ownCall := own.respond(t, [2]string{"read", `{}`})[0]
	otherCalls := other.respond(t, [2]string{"read", `{}`}, [2]string{"read", `{}`})
	ownSnap, otherSnap := own.snapshot(t), other.snapshot(t)
	ownView, otherView := requested(t, ownSnap, ownCall), requested(t, otherSnap, otherCalls[0])

	if _, err := c.Project(ctx, otherSnap); !errors.Is(err, toolcatalog.ErrInvalid) {
		t.Errorf("Project(other session) = %v; want ErrInvalid", err)
	}
	if author, err := c.PrepareTurn(ctx, sessionruntime.TurnPrepareInput{Snapshot: otherSnap, Turn: 1, Limits: limits()}); !errors.Is(err, toolcatalog.ErrInvalid) || author != nil {
		t.Errorf("PrepareTurn(other session) = %v; want nil, ErrInvalid", err)
	}
	if got := c.Classify(toolexec.ClassifyInput{Call: otherView}); got != toolexec.ConcurrencySerial {
		t.Errorf("Classify(other session) = %v; want serial", got)
	}
	for name, in := range map[string]toolexec.PrepareInput{
		"other snapshot and call": {Call: otherView, Snapshot: otherSnap, Limits: limits()},
		"other snapshot":          {Call: ownView, Snapshot: otherSnap, Limits: limits()},
		"other call":              {Call: otherView, Snapshot: ownSnap, Limits: limits()},
	} {
		if _, err := c.Prepare(ctx, in); !errors.Is(err, toolcatalog.ErrInvalid) {
			t.Errorf("Prepare(%s) = %v; want ErrInvalid", name, err)
		}
	}

	// A genuinely prepared invocation of the other session is still foreign.
	prep, err := otherCatalog.Prepare(ctx, toolexec.PrepareInput{Call: requested(t, otherSnap, otherCalls[1]), Snapshot: otherSnap, Limits: limits()})
	if err != nil || prepReason(t, prep) != "" {
		t.Fatalf("other Prepare() = %+v, %v", prep, err)
	}
	inv := other.commitInvocation(t, otherCalls[1], *prep.Invocation)
	if _, err := c.Execute(ctx, toolexec.ExecuteInput{Invocation: inv, Limits: limits()}); !errors.Is(err, toolcatalog.ErrInvalid) {
		t.Errorf("Execute(other session) = %v; want ErrInvalid", err)
	}
	if n := ws.classifies.Load() + ws.prepares.Load() + ws.executes.Load(); n != 0 {
		t.Fatalf("adapter reached %d times by foreign-session input; want 0", n)
	}

	// The foreign Classify left no pin: the own session still dispatches.
	if _, err := own.runCall(t, c, ownCall); err != nil {
		t.Fatal(err)
	}
	if got := own.returnedText(t, ownCall); got != "ok:read" {
		t.Fatalf("own call result = %q; want ok:read", got)
	}
}

// TestPrepareTurnClearsStalePins proves PrepareTurn drops Prepare -> Execute
// pins left by an earlier (for example canceled) batch.
func TestPrepareTurnClearsStalePins(t *testing.T) {
	t.Parallel()
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{})
	a := &fakeAdapter{id: "a"}
	mustRegister(t, c, a, entries("echo"))
	f.commitCatalog(t, catalogOf(entry("echo")))
	call := f.respond(t, [2]string{"echo", `{}`})[0]
	snap := f.snapshot(t)
	prep, err := c.Prepare(context.Background(), toolexec.PrepareInput{Call: requested(t, snap, call), Snapshot: snap, Limits: limits()})
	if err != nil || prepReason(t, prep) != "" {
		t.Fatalf("Prepare() = %+v, %v", prep, err)
	}
	inv := f.commitInvocation(t, call, *prep.Invocation)

	if _, err := c.PrepareTurn(context.Background(), sessionruntime.TurnPrepareInput{Snapshot: f.snapshot(t), Turn: 2, Limits: limits()}); err != nil {
		t.Fatalf("PrepareTurn() = %v", err)
	}
	out, err := c.Execute(context.Background(), toolexec.ExecuteInput{Invocation: inv, Limits: limits()})
	if err != nil || out.NotInvoked == nil || out.NotInvoked.Reason != session.ToolNotInvokedUnavailable {
		t.Fatalf("Execute() = %+v, %v; want Unavailable after PrepareTurn cleared the pin", out, err)
	}
	if a.executes.Load() != 0 {
		t.Fatalf("adapter executes = %d; want 0", a.executes.Load())
	}
}

// valueAdapter is an uncomparable value-type Adapter: comparing two
// interfaces holding it panics.
type valueAdapter struct {
	id       string
	tags     []string
	onExec   func()
	classify func(string, []byte) toolexec.Concurrency
}

func (a valueAdapter) ID() string { return a.id }

func (a valueAdapter) Classify(name string, args []byte) toolexec.Concurrency {
	return a.classify(name, args)
}

func (valueAdapter) Prepare(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	return defaultPrepare(in)
}

func (a valueAdapter) Execute(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	a.onExec()
	return returned("value:" + in.Invocation.Name()), nil
}

func TestUncomparableAdapterNeverPanics(t *testing.T) {
	t.Parallel()
	var execs atomic.Int32
	newValue := func() valueAdapter {
		return valueAdapter{id: "val", tags: []string{"x"}, onExec: func() { execs.Add(1) }, classify: modeClassify}
	}
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{})
	mustRegister(t, c, newValue(), entries("sub"))
	if err := c.Register(newValue(), entries("other")); !errors.Is(err, toolcatalog.ErrDuplicateAdapter) {
		t.Fatalf("duplicate Register() = %v", err)
	}

	f.commitCatalog(t, catalogOf(entry("sub")))
	calls := f.respond(t, [2]string{"sub", `{"mode":"read-only"}`}, [2]string{"sub", `{"mode":"read-only"}`}, [2]string{"sub", `{"mode":"read-only"}`})
	snap := f.snapshot(t)

	if got := c.Classify(toolexec.ClassifyInput{Call: requested(t, snap, calls[0])}); got != toolexec.ConcurrencyParallelRead {
		t.Fatalf("Classify() = %v", got)
	}
	if err := c.Update("val", entries("sub")); err != nil {
		t.Fatalf("Update() = %v", err)
	}
	if _, err := f.runCall(t, c, calls[0]); err != nil {
		t.Fatal(err)
	}
	if got := f.returnedText(t, calls[0]); got != "value:sub" || execs.Load() != 1 {
		t.Fatalf("result = %q execs=%d", got, execs.Load())
	}

	// A prepared pin is checked against a fresh uncomparable value
	// re-registered under the same ID by registration identity, never by
	// interface equality.
	exec := funcExec{
		classify: c.Classify,
		prepare: func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
			prep, err := c.Prepare(ctx, in)
			if uerr := c.Unregister("val"); uerr != nil {
				t.Error(uerr)
			}
			mustRegister(t, c, newValue(), entries("sub"))
			return prep, err
		},
		execute: c.Execute,
	}
	if _, err := f.runCall(t, exec, calls[1]); err != nil {
		t.Fatal(err)
	}
	f.requireNotInvoked(t, calls[1], session.ToolNotInvokedUnavailable)

	if _, err := f.runCall(t, c, calls[2]); err != nil {
		t.Fatal(err)
	}
	if execs.Load() != 2 {
		t.Fatalf("execs = %d; want 2", execs.Load())
	}
	if err := c.Unregister("val"); err != nil {
		t.Fatalf("final Unregister() = %v", err)
	}
}

func TestConcurrentRegistryAndDispatchRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newGateFixture(t)
	c := f.catalog(t, toolcatalog.Config{
		Filters: []toolcatalog.CatalogFilter{func(context.Context, toolcatalog.FilterInput) (bool, error) { return true, nil }},
		PrepareInterceptors: []toolcatalog.PrepareInterceptor{func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
			return next(ctx, in)
		}},
		ExecuteInterceptors: []toolcatalog.ExecuteInterceptor{func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
			return next(ctx, in)
		}},
	})
	ws := &fakeAdapter{id: "ws", classify: modeClassify}
	mustRegister(t, c, ws, entries("read", "sub"))

	f.commitCatalog(t, catalogOf(entry("read"), entry("sub"), entry("dyn")))
	calls := f.respond(t, [2]string{"read", `{}`}, [2]string{"sub", `{"mode":"read-only"}`}, [2]string{"dyn", `{}`})
	snap := f.snapshot(t)
	views := make([]session.RequestedCallView, len(calls))
	for i, call := range calls {
		views[i] = requested(t, snap, call)
	}
	prep, err := c.Prepare(ctx, toolexec.PrepareInput{Call: views[0], Snapshot: snap, Limits: limits()})
	if err != nil || prepReason(t, prep) != "" {
		t.Fatalf("Prepare() = %+v, %v", prep, err)
	}
	inv := f.commitInvocation(t, calls[0], *prep.Invocation)
	snap = f.snapshot(t)

	const iterations = 200
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range iterations {
			dyn := &fakeAdapter{id: "dyn"}
			_ = c.Register(dyn, entries("dyn"))
			_ = c.Update("dyn", entries("dyn", "dyn2"))
			if i%2 == 0 {
				_ = c.Update("ws", entries("read", "sub"))
			}
			_ = c.Unregister("dyn")
		}
	})
	wg.Go(func() {
		for range iterations {
			c.RequestSync()
			_, _ = c.Project(ctx, snap)
			_, _ = c.PrepareTurn(ctx, sessionruntime.TurnPrepareInput{Snapshot: snap, Turn: 2, Limits: limits()})
		}
	})
	for range 2 {
		wg.Go(func() {
			for i := range iterations {
				v := views[i%len(views)]
				c.Classify(toolexec.ClassifyInput{Call: v})
				_, _ = c.Prepare(ctx, toolexec.PrepareInput{Call: v, Snapshot: snap, Limits: limits()})
				_, _ = c.Execute(ctx, toolexec.ExecuteInput{Invocation: inv, Limits: limits()})
			}
		})
	}
	wg.Wait()

	if got := projectedNames(t, c); !slices.Equal(got, []string{"read", "sub"}) {
		t.Fatalf("final Project() = %v; want [read sub]", got)
	}
}
