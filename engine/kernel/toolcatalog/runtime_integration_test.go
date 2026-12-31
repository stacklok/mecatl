package toolcatalog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolcatalog"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// TestRuntimeDynamicCatalogEndToEnd drives a three-turn SessionRuntime run
// through its Catalog: a filtered initial catalog, a parallel read wave
// followed by a serial ToolSearch-style barrier that hydrates an MCP adapter
// and requests a catalog sync, interceptor rewrite/deny/scrub hooks, and cold
// session.Load + modelrequest.Reconstruct fidelity.
func TestRuntimeDynamicCatalogEndToEnd(t *testing.T) {
	t.Parallel()

	var (
		coord       *toolcatalog.Catalog
		arrived     atomic.Int32
		readsDone   atomic.Int32
		bothReading = make(chan struct{})
		barrierOK   atomic.Int32
		inflight    atomic.Int32 // read_file executes currently running
		serialDone  atomic.Int32 // serial read_file executes finished
		serialOK    atomic.Int32 // serial read_file Prepare/Execute that ran alone after both reads
	)

	workspace := &fakeAdapter{
		id: "workspace",
		// read_file is a parallel read only for {"mode":"read-only"}; the same
		// tool name with {"mode":"serial"} (or no mode) is a serial barrier.
		classify: func(name string, args []byte) toolexec.Concurrency {
			var a struct {
				Mode string `json:"mode"`
			}
			if name == "read_file" && json.Unmarshal(args, &a) == nil && a.Mode == "read-only" {
				return toolexec.ConcurrencyParallelRead
			}
			return toolexec.ConcurrencySerial
		},
		prepare: func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
			if in.Call.Name() == "read_file" && bytes.Contains(in.Call.Arguments().Copy(), []byte(`"mode":"serial"`)) &&
				readsDone.Load() == 2 && inflight.Load() == 0 {
				serialOK.Add(1)
			}
			return defaultPrepare(in)
		},
		execute: func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			if in.Invocation.Name() != "read_file" {
				return returned("ok:" + in.Invocation.Name()), nil
			}
			n := inflight.Add(1)
			defer inflight.Add(-1)
			args, err := in.Invocation.Arguments().MarshalJSON()
			if err != nil || !bytes.Contains(args, []byte(`"root":"/workspace"`)) {
				t.Errorf("read_file effective arguments = %s, %v; want injected root", args, err)
			}
			if bytes.Contains(args, []byte(`"mode":"serial"`)) {
				// The serial read must not start until both parallel reads
				// finished, and must run alone.
				if n == 1 && readsDone.Load() == 2 {
					serialOK.Add(1)
				} else {
					t.Errorf("serial read_file overlapped (inflight=%d readsDone=%d)", n, readsDone.Load())
				}
				defer serialDone.Add(1)
				return returned("serial contents of " + string(args)), nil
			}
			defer readsDone.Add(1)
			// Rendezvous: neither read returns until both are executing, so a
			// serialized wave hangs and fails on the safety timeout.
			if arrived.Add(1) == 2 {
				close(bothReading)
			}
			select {
			case <-bothReading:
			case <-ctx.Done():
				return toolexec.Outcome{}, ctx.Err()
			case <-time.After(testTimeout):
				t.Error("parallel read_file calls never overlapped")
			}
			return returned("contents of " + string(args)), nil
		},
	}
	discovery := &fakeAdapter{
		id: "discovery",
		prepare: func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
			if readsDone.Load() == 2 && serialDone.Load() == 1 {
				barrierOK.Add(1)
			}
			return defaultPrepare(in)
		},
		execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
			if readsDone.Load() == 2 && serialDone.Load() == 1 {
				barrierOK.Add(1)
			}
			if err := coord.Update("mcp", entries("mcp_query")); err != nil {
				return toolexec.Outcome{}, err
			}
			coord.RequestSync()
			return returned("found mcp_query"), nil
		},
	}
	mcp := &fakeAdapter{
		id: "mcp",
		execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
			return returned("rows: RAW_SECRET_TOKEN tail"), nil
		},
	}

	catCfg := toolcatalog.Config{
		Filters: []toolcatalog.CatalogFilter{func(_ context.Context, in toolcatalog.FilterInput) (bool, error) {
			return !slices.Contains(in.Entry.Metadata.Tags, "hidden"), nil
		}},
		PrepareInterceptors: []toolcatalog.PrepareInterceptor{func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
			if in.Call.Name() != "read_file" {
				return next(ctx, in)
			}
			if bytes.Contains(in.Call.Arguments().Copy(), []byte("..")) {
				return notInvokedPrep(session.ToolNotInvokedPolicyRejected), nil
			}
			prep, err := next(ctx, in)
			if err == nil && prep.Invocation != nil {
				prep.Invocation.Arguments["root"] = value.String("/workspace")
			}
			return prep, err
		}},
		ExecuteInterceptors: []toolcatalog.ExecuteInterceptor{scrubInterceptor("RAW_SECRET_TOKEN")},
	}
	hidden := entry("admin_shell")
	hidden.Metadata.Tags = []string{"hidden"}
	setup := func(c *toolcatalog.Catalog) error {
		coord = c
		return errors.Join(
			c.Register(workspace, []toolcatalog.ToolEntry{entry("read_file"), entry("write_file"), hidden}),
			c.Register(discovery, entries("tool_search")),
			c.Register(mcp, nil),
		)
	}

	inv := script(
		callsResp(
			[3]string{"r1", "read_file", `{"mode":"read-only","path":"a.txt"}`},
			[3]string{"r2", "read_file", `{"mode":"read-only","path":"b.txt"}`},
			[3]string{"r3", "read_file", `{"mode":"serial","path":"c.txt"}`},
			[3]string{"s1", "tool_search", `{"query":"database"}`},
		),
		callsResp(
			[3]string{"m1", "mcp_query", `{"sql":"select 1"}`},
			[3]string{"d1", "read_file", `{"path":"../etc/passwd"}`},
		),
		textResp("all done"),
	)
	storage := &recordingStorage{}
	g, store := newStoreGroup(t, storage)
	rt := createBound(t, g, catalogConfig(sessionConfig(), inv, catCfg, setup))
	if coord.SessionID() != rt.SessionID() {
		t.Fatalf("Catalog bound to %v; want runtime session %v", coord.SessionID(), rt.SessionID())
	}

	res := runToEnd(t, rt)
	if res.EndReason != session.RunEndedCompleted || res.Turns != 3 || res.ToolCalls != 6 {
		t.Fatalf("run = %+v; want completed after 3 turns and 6 tool calls", res)
	}
	if got := serialOK.Load(); got != 2 {
		t.Fatalf("serial read_file Prepare/Execute ran alone after both parallel reads %d/2 times; want argument-dependent serial barrier", got)
	}
	if got := barrierOK.Load(); got != 2 {
		t.Fatalf("tool_search Prepare/Execute observed all reads settled %d/2 times; want serial barrier after the read wave", got)
	}

	turn1 := []string{"read_file", "tool_search", "write_file"}
	turn2 := []string{"mcp_query", "read_file", "tool_search", "write_file"}
	reqs := inv.all()
	if len(reqs) != 3 {
		t.Fatalf("invocations = %d; want 3", len(reqs))
	}
	for i, want := range [][]string{turn1, turn2, turn2} {
		if got := requestToolNames(reqs[i]); !slices.Equal(got, want) {
			t.Fatalf("turn %d live request Tools = %v; want %v", i+1, got, want)
		}
	}

	// Cold replay from storage, independent of the live runtime.
	cold := coldSnapshot(t, store, rt)
	requireCatalogsAtomicWithRequests(t, cold, 2)
	mrIDs := modelRequestIDs(cold)
	if len(mrIDs) != 3 {
		t.Fatalf("cold model requests = %d; want 3", len(mrIDs))
	}
	for i, want := range [][]string{turn1, turn2} {
		r, err := modelrequest.Reconstruct(cold, mrIDs[i], sessionConfig().Policy.PayloadLimits)
		if err != nil {
			t.Fatalf("Reconstruct(turn %d) = %v", i+1, err)
		}
		if got := requestToolNames(r); !slices.Equal(got, want) {
			t.Fatalf("reconstructed turn %d Tools = %v; want %v", i+1, got, want)
		}
		requireSameToolDefinitions(t, i+1, reqs[i], r)
	}

	disps := dispositionsByProviderID(cold)
	for _, id := range []string{"r1", "r2", "r3", "s1"} {
		if d := disps[id]; d.Returned == nil {
			t.Fatalf("%s disposition = %+v; want Returned", id, d)
		}
	}
	if got := dispositionText(t, disps["m1"]); got != "rows: [REDACTED] tail" {
		t.Fatalf("mcp_query output = %q; want scrubbed", got)
	}
	if d := disps["d1"]; d.NotInvoked == nil || d.NotInvoked.Reason != session.ToolNotInvokedPolicyRejected {
		t.Fatalf("denied read_file disposition = %+v; want NotInvoked %q", d, session.ToolNotInvokedPolicyRejected)
	}
	if storage.contains("RAW_SECRET_TOKEN") {
		t.Fatal("committed history contains RAW_SECRET_TOKEN")
	}
	if !storage.contains("[REDACTED]") {
		t.Fatal("committed history lacks the scrubbed output")
	}
}

// TestRuntimeRequestSyncSurvivesLimitCloseout proves a RequestSync survives a
// run closed with RunEndedLimit because the oversized catalog never committed,
// publishes the corrected inventory on the next run without a second
// RequestSync, and is then acknowledged so later drift stays unpublished.
func TestRuntimeRequestSyncSurvivesLimitCloseout(t *testing.T) {
	t.Parallel()

	oversized := strings.Repeat("x", 6000)
	var coord *toolcatalog.Catalog
	dyn := &fakeAdapter{
		id: "dyn",
		execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
			if err := coord.Update("dyn", []toolcatalog.ToolEntry{entry("refresh"), widgetEntry(oversized)}); err != nil {
				return toolexec.Outcome{}, err
			}
			coord.RequestSync()
			return returned("refreshed"), nil
		},
	}

	// Payload records are capped at 4096 bytes while single strings may reach
	// 8192, so only the oversized catalog record trips MaxBytes.
	scfg := sessionConfig()
	scfg.Policy.CommitLimits.MaxStringBytes = 8192
	scfg.Policy.PayloadLimits.MaxStringBytes = 8192
	scfg.Policy.PayloadLimits.MaxBytes = 4096
	inv := script(
		callsResp([3]string{"c1", "refresh", `{}`}),
		textResp("run 2"),
		textResp("run 3"),
	)
	fn := catalogConfig(scfg, inv, toolcatalog.Config{}, func(c *toolcatalog.Catalog) error {
		coord = c
		return c.Register(dyn, []toolcatalog.ToolEntry{entry("refresh"), widgetEntry("v1")})
	})
	rt := createBound(t, newGroup(t, &recordingStorage{}), func(ctx context.Context, id sessionid.SessionID) (sessionruntime.Config, error) {
		cfg, err := fn(ctx, id)
		cfg.History.CommitLimits = scfg.Policy.CommitLimits
		return cfg, err
	})

	// Run 1: Turn 1 publishes v1; Turn 2's oversized catalog fails authoring.
	run, err := rt.StartRun(userRun("refresh"))
	if err != nil {
		t.Fatalf("StartRun(run 1) = %v", err)
	}
	res, err := run.Wait(context.Background())
	if !errors.Is(err, codec.ErrLimitExceeded) || res.EndReason != session.RunEndedLimit || res.Turns != 1 {
		t.Fatalf("run 1 = %+v, %v; want RunEndedLimit after 1 turn with ErrLimitExceeded", res, err)
	}
	snap := rtSnapshot(t, rt)
	if snap.ActiveRun() != (session.RunID{}) {
		t.Fatal("run 1 still active after limit closeout")
	}
	if got := catalogDescription(t, snap, "widget"); got != "v1" {
		t.Fatalf("catalog widget description after run 1 = %q; want v1 (oversized never committed)", got)
	}

	// Corrected inventory without a second RequestSync publishes on Run 2
	// Turn 1, although SyncExplicitOnly never publishes unrequested drift.
	if err := coord.Update("dyn", []toolcatalog.ToolEntry{entry("refresh"), widgetEntry("v2")}); err != nil {
		t.Fatal(err)
	}
	if res := runToEnd(t, rt); res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run 2 = %+v; want completed", res)
	}
	if got := requestToolDescription(t, inv.all()[1], "widget"); got != "v2" {
		t.Fatalf("run 2 request widget description = %q; want v2", got)
	}
	if got := catalogDescription(t, rtSnapshot(t, rt), "widget"); got != "v2" {
		t.Fatalf("accepted widget description after run 2 = %q; want v2", got)
	}

	// Unrequested drift stays unpublished once v2 is acknowledged.
	if err := coord.Update("dyn", []toolcatalog.ToolEntry{entry("refresh"), widgetEntry("v3")}); err != nil {
		t.Fatal(err)
	}
	if res := runToEnd(t, rt); res.EndReason != session.RunEndedCompleted {
		t.Fatalf("run 3 = %+v; want completed", res)
	}
	if got := requestToolDescription(t, inv.all()[2], "widget"); got != "v2" {
		t.Fatalf("run 3 request widget description = %q; want v2 (drift unpublished)", got)
	}
	if got := catalogDescription(t, rtSnapshot(t, rt), "widget"); got != "v2" {
		t.Fatalf("accepted widget description after run 3 = %q; want v2", got)
	}
}

// TestRuntimeRequestSyncDuringToolBatchNotSwallowed proves a RequestSync made
// during a tool batch, after that turn already committed a requested
// publication, still publishes on the next turn: acknowledging the earlier
// publication must not acknowledge the later request.
func TestRuntimeRequestSyncDuringToolBatchNotSwallowed(t *testing.T) {
	t.Parallel()

	var coord *toolcatalog.Catalog
	dyn := &fakeAdapter{
		id: "dyn",
		execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) {
			if err := coord.Update("dyn", []toolcatalog.ToolEntry{entry("refresh"), widgetEntry("v3")}); err != nil {
				return toolexec.Outcome{}, err
			}
			coord.RequestSync()
			return returned("refreshed"), nil
		},
	}
	inv := script(
		textResp("run 1"),
		callsResp([3]string{"c1", "refresh", `{}`}),
		textResp("run 2 done"),
		textResp("run 3"),
	)
	rt := createBound(t, newGroup(t, &recordingStorage{}), catalogConfig(sessionConfig(), inv, toolcatalog.Config{}, func(c *toolcatalog.Catalog) error {
		coord = c
		return c.Register(dyn, []toolcatalog.ToolEntry{entry("refresh"), widgetEntry("v1")})
	}))

	runToEnd(t, rt)
	if err := coord.Update("dyn", []toolcatalog.ToolEntry{entry("refresh"), widgetEntry("v2")}); err != nil {
		t.Fatal(err)
	}
	coord.RequestSync()

	// Turn 1 publishes v2 for the first request; its tool batch moves to v3
	// and requests again, which Turn 2 must publish.
	if res := runToEnd(t, rt); res.Turns != 2 {
		t.Fatalf("run 2 = %+v; want 2 turns", res)
	}
	reqs := inv.all()
	for i, want := range map[int]string{0: "v1", 1: "v2", 2: "v3"} {
		if got := requestToolDescription(t, reqs[i], "widget"); got != want {
			t.Fatalf("request %d widget description = %q; want %q", i+1, got, want)
		}
	}

	// Both requests are acknowledged: unrequested drift stays unpublished.
	if err := coord.Update("dyn", []toolcatalog.ToolEntry{entry("refresh"), widgetEntry("v4")}); err != nil {
		t.Fatal(err)
	}
	runToEnd(t, rt)
	if got := requestToolDescription(t, inv.all()[3], "widget"); got != "v3" {
		t.Fatalf("run 3 request widget description = %q; want v3 (drift unpublished)", got)
	}
}

// TestRuntimeConfigFuncBindsCatalogPerSession proves a ConfigFunc builds one
// Catalog bound to each created or cold-loaded session, hot Loads and Get
// reuse the resident runtime without constructing another Catalog, sync state
// stays per session, and ConfigFunc failures leave no resident runtime.
func TestRuntimeConfigFuncBindsCatalogPerSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var (
		mu       sync.Mutex
		built    []*toolcatalog.Catalog
		catalogs = map[sessionid.SessionID]*toolcatalog.Catalog{}
	)
	inv := modelInvoker(func() (modelexec.Outcome, error) { return modelexec.Outcome{Response: textResp("ok")}, nil })
	fn := catalogConfig(sessionConfig(), inv, toolcatalog.Config{}, func(c *toolcatalog.Catalog) error {
		mu.Lock()
		built = append(built, c)
		catalogs[c.SessionID()] = c
		mu.Unlock()
		return c.Register(&fakeAdapter{id: "ws"}, entries("alpha"))
	})
	catalogFor := func(id sessionid.SessionID) (*toolcatalog.Catalog, int) {
		mu.Lock()
		defer mu.Unlock()
		return catalogs[id], len(built)
	}

	storage := &recordingStorage{}
	store := mem.New(testClock().Now)
	gid := groupid.NewGroupID()
	g, err := newManager(t, store, storage).Load(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	rtA, rtB := createBound(t, g, fn), createBound(t, g, fn)
	catA, n := catalogFor(rtA.SessionID())
	catB, _ := catalogFor(rtB.SessionID())
	if n != 2 || catA == nil || catB == nil || catA == catB || catA.SessionID() != rtA.SessionID() || catB.SessionID() != rtB.SessionID() {
		t.Fatalf("built %d catalogs; want one bound to each created session", n)
	}
	for _, rt := range []*sessionruntime.SessionRuntime{rtA, rtB} {
		runToEnd(t, rt)
		if got := catalogNames(t, rtSnapshot(t, rt)); !slices.Equal(got, []string{"alpha"}) {
			t.Fatalf("initial catalog = %v; want [alpha]", got)
		}
	}

	// A's RequestSync publishes only for A; B's unrequested drift stays put.
	for _, c := range []*toolcatalog.Catalog{catA, catB} {
		if err := c.Update("ws", entries("alpha", "beta")); err != nil {
			t.Fatal(err)
		}
	}
	catA.RequestSync()
	runToEnd(t, rtA)
	runToEnd(t, rtB)
	if got := catalogNames(t, rtSnapshot(t, rtA)); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("A catalog = %v; want [alpha beta]", got)
	}
	if got := catalogNames(t, rtSnapshot(t, rtB)); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("B catalog = %v; want [alpha] (A's RequestSync leaked)", got)
	}

	// Resident: Get and hot Load return rtA without calling ConfigFunc.
	if got, ok, err := sessionruntime.Get(g, rtA.SessionID()); err != nil || !ok || got != rtA {
		t.Fatalf("Get(A) = %p, %t, %v; want resident runtime", got, ok, err)
	}
	if got, err := sessionruntime.Load(ctx, g, rtA.SessionID(), fn); err != nil || got != rtA {
		t.Fatalf("hot Load(A) = %p, %v; want resident runtime", got, err)
	}
	if _, n := catalogFor(rtA.SessionID()); n != 2 {
		t.Fatalf("hot Load built %d catalogs; want still 2", n)
	}

	// Cold: a fresh group replays A and binds a new Catalog to the same ID.
	if err := g.Shutdown(ctx); err != nil {
		t.Fatalf("Group Shutdown() = %v", err)
	}
	g2, err := newManager(t, store, storage).Load(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := sessionruntime.Get(g2, rtA.SessionID()); err != nil || ok || got != nil {
		t.Fatalf("Get(A) before cold Load = %p, %t, %v; want absent", got, ok, err)
	}
	coldA, err := sessionruntime.Load(ctx, g2, rtA.SessionID(), fn)
	if err != nil {
		t.Fatalf("cold Load(A) = %v", err)
	}
	coldCat, n := catalogFor(rtA.SessionID())
	if n != 3 || coldCat == catA || coldCat.SessionID() != rtA.SessionID() {
		t.Fatalf("cold Load built %d catalogs (fresh=%t); want a third bound to A", n, coldCat != catA)
	}
	if got, ok, err := sessionruntime.Get(g2, rtA.SessionID()); err != nil || !ok || got != coldA {
		t.Fatalf("Get(A) after cold Load = %p, %t, %v; want loaded runtime", got, ok, err)
	}
	// The fresh Catalog projects only [alpha]; the accepted catalog is cache-stable.
	runToEnd(t, coldA)
	if got := catalogNames(t, rtSnapshot(t, coldA)); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("cold A catalog = %v; want accepted [alpha beta] unchanged", got)
	}

	// ConfigFunc failures fail Create and cold Load cleanly.
	errBoom := errors.New("config failed")
	failing := func(context.Context, sessionid.SessionID) (sessionruntime.Config, error) {
		return sessionruntime.Config{}, errBoom
	}
	if rt, id, err := sessionruntime.Create(ctx, g2, failing); !errors.Is(err, errBoom) || rt != nil || id != (sessionid.SessionID{}) {
		t.Fatalf("Create(failing ConfigFunc) = %p, %v, %v; want nil, zero, errBoom", rt, id, err)
	}
	badPolicy := catalogConfig(sessionConfig(), inv, toolcatalog.Config{SyncPolicy: toolcatalog.SyncOnChange + 1}, nil)
	if rt, id, err := sessionruntime.Create(ctx, g2, badPolicy); !errors.Is(err, toolcatalog.ErrInvalid) || rt != nil || id != (sessionid.SessionID{}) {
		t.Fatalf("Create(invalid SyncPolicy) = %p, %v, %v; want nil, zero, toolcatalog.ErrInvalid", rt, id, err)
	}
	if rt, err := sessionruntime.Load(ctx, g2, rtB.SessionID(), failing); !errors.Is(err, errBoom) || rt != nil {
		t.Fatalf("cold Load(failing ConfigFunc) = %p, %v; want nil, errBoom", rt, err)
	}
	if got, ok, err := sessionruntime.Get(g2, rtB.SessionID()); err != nil || ok || got != nil {
		t.Fatalf("Get(B) after failed Load = %p, %t, %v; want absent", got, ok, err)
	}
	if _, err := sessionruntime.Load(ctx, g2, rtB.SessionID(), fn); err != nil {
		t.Fatalf("Load(B) after failed Load = %v", err)
	}
	if c, _ := catalogFor(rtB.SessionID()); c == catB || c.SessionID() != rtB.SessionID() {
		t.Fatal("Load(B) did not bind a fresh Catalog to B")
	}
}

// TestRuntimeCanaryErrorsNeverEscape drives adapter and interceptor failures
// (including on a Turn k+1 batch) that end runs with RunEndedError, and proves
// their raw error text reaches neither run errors, runtime events, nor
// committed history.
func TestRuntimeCanaryErrorsNeverEscape(t *testing.T) {
	t.Parallel()
	const canary = "SECRET_CANARY"

	adapter := &fakeAdapter{
		id: "flaky",
		prepare: func(_ context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
			if in.Call.Name() == "bad_prepare" {
				return toolexec.Preparation{}, errors.New("prepare leaked " + canary)
			}
			return defaultPrepare(in)
		},
		execute: func(_ context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
			if in.Invocation.Name() != "bad_execute" {
				return returned("ok"), nil
			}
			// Wrapping ErrWorkAbandoned under a live ctx must neither leave the
			// call unsettled nor forward the text.
			return toolexec.Outcome{}, fmt.Errorf("execute leaked %s: %w", canary, toolexec.ErrWorkAbandoned)
		},
	}
	catCfg := toolcatalog.Config{
		PrepareInterceptors: []toolcatalog.PrepareInterceptor{func(ctx context.Context, in toolcatalog.PrepareContext, next toolcatalog.PrepareFunc) (toolexec.Preparation, error) {
			if in.Call.Name() == "bad_policy" {
				return toolexec.Preparation{}, fmt.Errorf("interceptor leaked %s: %w", canary, toolexec.ErrCancelled)
			}
			return next(ctx, in)
		}},
	}
	setup := func(c *toolcatalog.Catalog) error {
		return c.Register(adapter, entries("ok", "bad_prepare", "bad_execute", "bad_policy"))
	}

	runs := []struct {
		name    string
		turns   int
		wantErr error
	}{
		// Turn 1 succeeds; Turn 2's batch fails in the adapter's Prepare.
		{"turn k+1 prepare failure", 2, toolcatalog.ErrPrepareFailed},
		{"execute failure", 1, toolcatalog.ErrExecuteFailed},
		{"interceptor failure", 1, toolcatalog.ErrPrepareFailed},
	}
	inv := script(
		callsResp([3]string{"k1", "ok", `{}`}),
		callsResp([3]string{"p1", "bad_prepare", `{}`}),
		callsResp([3]string{"e1", "bad_execute", `{}`}),
		callsResp([3]string{"i1", "bad_policy", `{}`}),
	)
	storage := &recordingStorage{}
	g, store := newStoreGroup(t, storage)
	rt := createBound(t, g, catalogConfig(sessionConfig(), inv, catCfg, setup))

	_, sub, err := rt.Subscribe(sessionruntime.SubscribeOptions{Buffer: 4096})
	if err != nil {
		t.Fatalf("Subscribe() = %v", err)
	}
	t.Cleanup(sub.Close)

	for _, r := range runs {
		run, err := rt.StartRun(userRun("go"))
		if err != nil {
			t.Fatalf("%s: StartRun() = %v", r.name, err)
		}
		res, err := run.Wait(context.Background())
		if !errors.Is(err, r.wantErr) || res.EndReason != session.RunEndedError || res.Turns != r.turns {
			t.Fatalf("%s: run = %+v, %v; want RunEndedError after %d turns with %v", r.name, res, err, r.turns, r.wantErr)
		}
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("%s: Wait() error leaked %s: %v", r.name, canary, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	var events, ended int
	for ended < len(runs) {
		ev, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("Next() after %d events = %v", events, err)
		}
		events++
		var texts []string
		texts = append(texts, ev.Summary())
		if e := ev.RunEnded; e != nil {
			ended++
			texts = append(texts, fmt.Sprintf("%+v", *e), errText(e.Err), errText(e.Result.UsageErr))
		}
		if e := ev.RunPaused; e != nil {
			texts = append(texts, fmt.Sprintf("%+v", *e), errText(e.Err), errText(e.Result.UsageErr))
		}
		for _, s := range texts {
			if strings.Contains(s, canary) {
				t.Fatalf("event %v leaked %s: %s", ev.Kind, canary, s)
			}
		}
	}

	disps := dispositionsByProviderID(coldSnapshot(t, store, rt))
	for id, wantReason := range map[string]session.ToolNotInvokedReason{
		"p1": session.ToolNotInvokedInfrastructureFailed,
		"i1": session.ToolNotInvokedInfrastructureFailed,
	} {
		if d := disps[id]; d.NotInvoked == nil || d.NotInvoked.Reason != wantReason {
			t.Fatalf("%s disposition = %+v; want NotInvoked %q", id, d, wantReason)
		}
	}
	if d := disps["e1"]; d.Indeterminate == nil {
		t.Fatalf("e1 disposition = %+v; want Indeterminate", d)
	}
	if storage.contains(canary) {
		t.Fatalf("committed history contains %s", canary)
	}
}

// --- Runtime composition helpers ---

// scriptedInvoker answers the nth model invocation with resps[n-1], records
// every request, and fails unscripted invocations so a run never hangs.
type scriptedInvoker struct {
	resps []*session.ModelResponse

	mu   sync.Mutex
	reqs []modelrequest.Request
}

func script(resps ...*session.ModelResponse) *scriptedInvoker {
	return &scriptedInvoker{resps: resps}
}

func (s *scriptedInvoker) Invoke(_ context.Context, req modelrequest.Request, _ func(modelexec.Progress)) (modelexec.Outcome, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	n := len(s.reqs)
	s.mu.Unlock()
	if n > len(s.resps) {
		return modelexec.Outcome{}, errors.New("unscripted model turn")
	}
	return modelexec.Outcome{Response: s.resps[n-1]}, nil
}

func (s *scriptedInvoker) all() []modelrequest.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs)
}

// callsResp builds a normal response requesting calls given as provider call
// ID, tool name, and raw JSON arguments.
func callsResp(calls ...[3]string) *session.ModelResponse {
	resp := &session.ModelResponse{Terminal: session.ResponseTerminalNormal}
	for _, c := range calls {
		resp.Items = append(resp.Items, session.ResponseItem{Call: &session.RequestedCall{ProviderCallID: c[0], Name: c[1], Arguments: []byte(c[2])}})
	}
	return resp
}

func widgetEntry(desc string) toolcatalog.ToolEntry {
	return toolcatalog.ToolEntry{Definition: def("widget", desc, objectSchema)}
}

func textResp(text string) *session.ModelResponse {
	return &session.ModelResponse{
		Terminal: session.ResponseTerminalNormal,
		Items:    []session.ResponseItem{{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new(text)}}}}},
	}
}

func userRun(text string) sessionruntime.RunInput {
	return sessionruntime.RunInput{UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new(text)}}}}
}

// catalogConfig returns a ConfigFunc that binds a new Catalog built from cfg to
// each constructed session, populates it with setup (which may be nil), and
// wires it as both PrepareTurn and ToolExecutor.
func catalogConfig(scfg session.Config, inv modelexec.Invoker, cfg toolcatalog.Config, setup func(*toolcatalog.Catalog) error) sessionruntime.ConfigFunc {
	return func(_ context.Context, id sessionid.SessionID) (sessionruntime.Config, error) {
		c, err := toolcatalog.New(id, cfg)
		if err != nil {
			return sessionruntime.Config{}, err
		}
		if setup != nil {
			if err := setup(c); err != nil {
				return sessionruntime.Config{}, err
			}
		}
		return sessionruntime.Config{
			Session:           scfg,
			History:           historyPolicy(),
			Clock:             testClock(),
			CommitTimeout:     5 * time.Second,
			SettlementTimeout: time.Hour,
			Invoker:           inv,
			ToolExecutor:      c,
			PrepareTurn:       c.PrepareTurn,
		}, nil
	}
}

// createBound creates a SessionRuntime in g and commits its model binding.
func createBound(t *testing.T, g *resourcegroup.Group, fn sessionruntime.ConfigFunc) *sessionruntime.SessionRuntime {
	t.Helper()
	rt, _, err := sessionruntime.Create(context.Background(), g, fn)
	if err != nil {
		t.Fatalf("sessionruntime.Create() = %v", err)
	}
	apply(t, rt, func(a *sessionruntime.Authoring) error {
		return a.ReplaceModelBinding(session.ModelBinding{Route: "test", APIFlavor: "test-api", Model: "test-model"})
	})
	return rt
}

// runToEnd starts one run and waits for it, failing on any run error.
func runToEnd(t *testing.T, rt *sessionruntime.SessionRuntime) sessionruntime.RunResult {
	t.Helper()
	run, err := rt.StartRun(userRun("go"))
	if err != nil {
		t.Fatalf("StartRun() = %v", err)
	}
	res, err := run.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait() = %+v, %v", res, err)
	}
	return res
}

// coldSnapshot replays rt's session from store with a fresh session.Load,
// independently of the live runtime.
func coldSnapshot(t *testing.T, store *mem.Store, rt *sessionruntime.SessionRuntime) session.Snapshot {
	t.Helper()
	ctx := context.Background()
	gb, err := store.OpenGroup(ctx, rt.GroupID())
	if err != nil {
		t.Fatal(err)
	}
	sid := rt.SessionID()
	hist, err := history.New(gb.Bind(1, sid.ResourceID()), historyPolicy()) // reads ignore the generation
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Load(ctx, hist, sid, sessionConfig())
	if err != nil {
		t.Fatalf("session.Load() = %v", err)
	}
	return s.Snapshot()
}

// scrubInterceptor redacts secret from returned text in memory before the
// outcome reaches toolexec.
func scrubInterceptor(secret string) toolcatalog.ExecuteInterceptor {
	return func(ctx context.Context, in toolcatalog.ExecuteContext, next toolcatalog.ExecuteFunc) (toolexec.Outcome, error) {
		out, err := next(ctx, in)
		if err != nil || out.Returned == nil {
			return out, err
		}
		parts := slices.Clone(out.Returned.Output.Parts)
		for i, p := range parts {
			if p.Content != nil && p.Content.Text != nil {
				parts[i].Content = &session.ContentPart{Text: new(strings.ReplaceAll(*p.Content.Text, secret, "[REDACTED]"))}
			}
		}
		out.Returned.Output.Parts = parts
		return out, nil
	}
}

func requestToolNames(req modelrequest.Request) []string {
	var names []string
	for _, d := range req.Tools().All() {
		names = append(names, d.Name())
	}
	return names
}

// requireSameToolDefinitions checks reconstructed carries exactly live's tool
// definitions: names, descriptions, and ArgumentSchema bytes, in order.
func requireSameToolDefinitions(t *testing.T, turn int, live, reconstructed modelrequest.Request) {
	t.Helper()
	toolViews := func(req modelrequest.Request) (out []modelrequest.ToolDefinitionView) {
		for _, d := range req.Tools().All() {
			out = append(out, d)
		}
		return out
	}
	l, r := toolViews(live), toolViews(reconstructed)
	if len(l) == 0 || len(l) != len(r) {
		t.Fatalf("turn %d tools: live=%d reconstructed=%d; want equal and non-empty", turn, len(l), len(r))
	}
	for i := range l {
		if l[i].Name() != r[i].Name() || l[i].Description() != r[i].Description() || l[i].Description() == "" ||
			!bytes.Equal(l[i].ArgumentSchema().Copy(), r[i].ArgumentSchema().Copy()) || len(l[i].ArgumentSchema().Copy()) == 0 {
			t.Fatalf("turn %d tool %d: live {%s %q %s} != reconstructed {%s %q %s}", turn, i,
				l[i].Name(), l[i].Description(), l[i].ArgumentSchema().Copy(),
				r[i].Name(), r[i].Description(), r[i].ArgumentSchema().Copy())
		}
	}
}

func requestToolDescription(t *testing.T, req modelrequest.Request, name string) string {
	t.Helper()
	for _, d := range req.Tools().All() {
		if d.Name() == name {
			return d.Description()
		}
	}
	t.Fatalf("request has no tool %q", name)
	return ""
}

func catalogDescription(t *testing.T, s session.Snapshot, name string) string {
	t.Helper()
	cat, ok := s.ToolCatalog()
	if !ok {
		t.Fatal("snapshot has no ToolCatalog")
	}
	for _, d := range cat.Tools().All() {
		if d.Name() == name {
			return d.Description()
		}
	}
	t.Fatalf("catalog has no tool %q", name)
	return ""
}

func modelRequestIDs(s session.Snapshot) []session.ModelRequestID {
	var out []session.ModelRequestID
	for r := range s.Records() {
		if v, ok := r.ModelRequest(); ok {
			out = append(out, v.ID())
		}
	}
	return out
}

// requireCatalogsAtomicWithRequests checks s holds want ToolCatalog records,
// each accepted in the same commit as a ModelRequest.
func requireCatalogsAtomicWithRequests(t *testing.T, s session.Snapshot, want int) {
	t.Helper()
	requestCommits := map[history.CommitRef]bool{}
	var catalogCommits []history.CommitRef
	for r := range s.Records() {
		meta, ok := r.Commit()
		if !ok {
			t.Fatal("accepted record lacks commit metadata")
		}
		if _, ok := r.ModelRequest(); ok {
			requestCommits[meta.Ref()] = true
		}
		if _, ok := r.ToolCatalog(); ok {
			catalogCommits = append(catalogCommits, meta.Ref())
		}
	}
	if len(catalogCommits) != want {
		t.Fatalf("ToolCatalog records = %d; want %d", len(catalogCommits), want)
	}
	for i, ref := range catalogCommits {
		if !requestCommits[ref] {
			t.Fatalf("ToolCatalog record %d committed apart from any ModelRequest", i+1)
		}
	}
}

// dispositionsByProviderID maps each settled call's provider call ID to its
// accepted disposition.
func dispositionsByProviderID(s session.Snapshot) map[string]session.ToolDisposition {
	ids := map[session.RequestedCallID]string{}
	out := map[string]session.ToolDisposition{}
	for r := range s.Records() {
		if resp, ok := r.ModelResponse(); ok {
			for c := range resp.Calls() {
				ids[c.ID()] = c.ProviderCallID()
			}
		}
		if d, ok := r.ToolDisposition(); ok {
			out[ids[d.CallID()]] = d.MutableClone()
		}
	}
	return out
}

func dispositionText(t *testing.T, d session.ToolDisposition) string {
	t.Helper()
	if d.Returned == nil || len(d.Returned.Output.Parts) == 0 || d.Returned.Output.Parts[0].Content == nil || d.Returned.Output.Parts[0].Content.Text == nil {
		t.Fatalf("disposition = %+v; want Returned text", d)
	}
	return *d.Returned.Output.Parts[0].Content.Text
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
