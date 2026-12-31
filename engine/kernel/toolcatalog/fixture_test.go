package toolcatalog_test

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	engineid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolcatalog"
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

// testTimeout is a wall-clock safety net that fails a hung test; tests never
// rely on it for ordering.
const testTimeout = 10 * time.Second

const objectSchema = `{"type":"object"}`

// frozenClock never advances, so leases never renew and commit attempts never
// time out.
type frozenClock struct{ now time.Time }

func (c frozenClock) Now() time.Time { return c.now }

func (c frozenClock) Wait(ctx context.Context, until time.Time) error {
	if !c.now.Before(until) {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func testClock() frozenClock { return frozenClock{now: time.Unix(1_000_000, 0)} }

// limits bound commits, payloads, model requests, and tool calls.
func limits() codec.Limits {
	return codec.Limits{MaxBytes: 65536, MaxStringBytes: 512, MaxByteStringBytes: 4096, MaxArrayElements: 64, MaxMapPairs: 64, MaxDepth: 16, MaxNodes: 4096, MaxCollectionElements: 1024}
}

func sessionConfig() session.Config {
	l := limits()
	return session.Config{
		Policy:     session.Policy{CommitLimits: l, PayloadLimits: l, MaxRecordsPerCommit: 16, SoftMaxRetainedRecords: 512, SoftMaxPayloadBytes: 1 << 20, SoftMaxDecodedWork: 1 << 30, MaxRetainedRecords: 512, MaxPayloadBytes: 1 << 20, MaxDecodedWork: 1 << 30},
		InstanceID: 1,
		Now:        testClock().Now,
	}
}

func historyPolicy() history.Policy {
	l := limits()
	return history.Policy{CommitLimits: l, RetryWindow: 16, MaxPageBytes: l.MaxBytes, MaxPageCommits: 4}
}

// recordingStorage keeps every appended commit's canonical bytes so tests can
// prove raw secrets never reach durable history.
type recordingStorage struct {
	mu    sync.Mutex
	bytes [][]byte
}

func (s *recordingStorage) contains(needle string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.bytes {
		if bytes.Contains(b, []byte(needle)) {
			return true
		}
	}
	return false
}

type recordingGroup struct {
	groupstorage.Backend
	s *recordingStorage
}

func (g recordingGroup) Bind(gen groupstorage.Generation, id engineid.ID) history.Backend {
	return recordingHistory{Backend: g.Backend.Bind(gen, id), s: g.s}
}

type recordingHistory struct {
	history.Backend
	s *recordingStorage
}

func (h recordingHistory) Append(ctx context.Context, rid engineid.ID, expected history.CommitRef, c history.ByteCommit) (history.Observation, error) {
	h.s.mu.Lock()
	h.s.bytes = append(h.s.bytes, bytes.Clone(c.Bytes))
	h.s.mu.Unlock()
	return h.Backend.Append(ctx, rid, expected, c)
}

// newGroup opens a fresh resource group over an in-memory store whose appends
// are recorded in s.
func newGroup(t *testing.T, s *recordingStorage) *resourcegroup.Group {
	t.Helper()
	g, _ := newStoreGroup(t, s)
	return g
}

// newStoreGroup is newGroup that also returns the underlying store so tests
// can replay committed history independently of any live runtime.
func newStoreGroup(t *testing.T, s *recordingStorage) (*resourcegroup.Group, *mem.Store) {
	t.Helper()
	store := mem.New(testClock().Now)
	g, err := newManager(t, store, s).Load(context.Background(), groupid.NewGroupID())
	if err != nil {
		t.Fatal(err)
	}
	return g, store
}

// newManager opens a Manager over store whose appends are recorded in s, so a
// group shut down by one Manager can be cold-loaded by another.
func newManager(t *testing.T, store *mem.Store, s *recordingStorage) *resourcegroup.Manager {
	t.Helper()
	clock := testClock()
	m, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{
		ResolveStorage: func(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
			b, err := store.OpenGroup(ctx, gid)
			if err != nil {
				return nil, err
			}
			return recordingGroup{Backend: b, s: s}, nil
		},
		Clock:           clock,
		LeaseDuration:   10 * time.Second,
		RenewInterval:   4 * time.Second,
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
	return m
}

// --- SessionRuntime fixture (pre-turn catalog sync) ---

// newRuntime creates a SessionRuntime in g for running PrepareTurn authoring
// closures through SessionRuntime.Commit.
func newRuntime(t *testing.T, g *resourcegroup.Group) *sessionruntime.SessionRuntime {
	t.Helper()
	rt, _, err := sessionruntime.Create(context.Background(), g, sessionruntime.StaticConfig(sessionruntime.Config{
		Session:           sessionConfig(),
		History:           historyPolicy(),
		Clock:             testClock(),
		CommitTimeout:     5 * time.Second,
		SettlementTimeout: time.Hour,
	}))
	if err != nil {
		t.Fatalf("sessionruntime.Create() = %v", err)
	}
	return rt
}

func rtSnapshot(t *testing.T, rt *sessionruntime.SessionRuntime) session.Snapshot {
	t.Helper()
	s, err := rt.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	return s
}

// prepareTurn runs c.PrepareTurn against rt's current accepted snapshot.
func prepareTurn(t *testing.T, c *toolcatalog.Catalog, rt *sessionruntime.SessionRuntime, turn int) func(*sessionruntime.Authoring) error {
	t.Helper()
	author, err := c.PrepareTurn(context.Background(), sessionruntime.TurnPrepareInput{Snapshot: rtSnapshot(t, rt), Turn: turn, Limits: limits()})
	if err != nil {
		t.Fatalf("PrepareTurn(turn %d) = %v", turn, err)
	}
	return author
}

// apply commits author's records through rt.
func apply(t *testing.T, rt *sessionruntime.SessionRuntime, author func(*sessionruntime.Authoring) error) {
	t.Helper()
	if _, err := rt.Commit(context.Background(), author); err != nil {
		t.Fatalf("Commit() = %v", err)
	}
}

// commitUnrelated advances rt's head without touching its catalog.
func commitUnrelated(t *testing.T, rt *sessionruntime.SessionRuntime, text string) {
	t.Helper()
	apply(t, rt, func(a *sessionruntime.Authoring) error {
		return a.ReplaceUserInstructions(session.UserInstructions{Blocks: []session.InstructionBlock{{
			Key:    "test/user",
			Parts:  []session.ContentPart{{Text: new(text)}},
			Source: session.ContentSource{Description: "test", WorkspaceFile: &session.WorkspaceFileSource{Path: "USER.md"}},
		}}})
	})
}

func commitCatalogRT(t *testing.T, rt *sessionruntime.SessionRuntime, cat session.ToolCatalog) {
	t.Helper()
	apply(t, rt, func(a *sessionruntime.Authoring) error { return a.ReplaceToolCatalog(cat) })
}

// --- Gate fixture (dispatch through toolexec) ---

// gateFixture hosts one created, model-bound Session behind a Gate whose
// appended commit bytes are recorded.
type gateFixture struct {
	gate    *sessiongate.Gate
	sid     sessionid.SessionID
	storage *recordingStorage
}

func newGateFixture(t *testing.T) *gateFixture {
	t.Helper()
	f := &gateFixture{storage: &recordingStorage{}, sid: sessionid.NewSessionID()}
	g := newGroup(t, f.storage)
	gate, err := resourcegroup.Create(context.Background(), g, f.sid.ResourceID(), func(h *resourcegroup.Handle) (*sessiongate.Gate, error) {
		hist, err := history.New(h.Backend(), historyPolicy())
		if err != nil {
			return nil, err
		}
		sess, err := session.New(hist, f.sid, sessionConfig())
		if err != nil {
			return nil, err
		}
		return sessiongate.New(h, sess, sessiongate.Config{Clock: testClock(), CommitTimeout: 5 * time.Second})
	})
	if err != nil {
		t.Fatal(err)
	}
	f.gate = gate
	f.commit(t, func(b *session.SessionCommit) error {
		if err := b.Create(); err != nil {
			return err
		}
		return b.ReplaceModelBinding(f.sid, session.ModelBinding{Route: "test", APIFlavor: "test-api", Model: "test-model"})
	})
	return f
}

// catalog returns a Catalog bound to f's session.
func (f *gateFixture) catalog(t *testing.T, cfg toolcatalog.Config) *toolcatalog.Catalog {
	t.Helper()
	return newSessionCatalog(t, f.sid, cfg)
}

func (f *gateFixture) commit(t *testing.T, fn func(*session.SessionCommit) error) {
	t.Helper()
	if _, err := f.gate.Commit(fn); err != nil {
		t.Fatalf("gate Commit() = %v", err)
	}
}

func (f *gateFixture) commitCatalog(t *testing.T, cat session.ToolCatalog) {
	t.Helper()
	f.commit(t, func(b *session.SessionCommit) error { return b.ReplaceToolCatalog(f.sid, cat) })
}

func (f *gateFixture) snapshot(t *testing.T) session.Snapshot {
	t.Helper()
	s, err := f.gate.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	return s
}

type modelInvoker func() (modelexec.Outcome, error)

func (m modelInvoker) Invoke(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
	return m()
}

// respond starts a run whose accepted model response requests calls (each
// given as name and raw JSON arguments) and returns their identities.
func (f *gateFixture) respond(t *testing.T, calls ...[2]string) []session.RequestedCallID {
	t.Helper()
	items := make([]session.ResponseItem, len(calls))
	for i, c := range calls {
		items[i] = session.ResponseItem{Call: &session.RequestedCall{ProviderCallID: "call-" + c[0] + "-" + string(rune('a'+i)), Name: c[0], Arguments: []byte(c[1])}}
	}
	resp := &session.ModelResponse{Terminal: session.ResponseTerminalNormal, Items: items}
	inv := modelInvoker(func() (modelexec.Outcome, error) { return modelexec.Outcome{Response: resp}, nil })
	it, err := modelexec.New(f.gate, inv, modelexec.StepInput{Prepare: startRun, Limits: limits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := it.Execute(context.Background())
	if err != nil {
		t.Fatalf("model Execute() = %+v, %v", res, err)
	}
	if len(res.RequestedCalls) != len(calls) {
		t.Fatalf("RequestedCalls = %v; want %d", res.RequestedCalls, len(calls))
	}
	return res.RequestedCalls
}

func startRun(b *session.SessionCommit) error {
	run, err := b.StartRun()
	if err != nil {
		return err
	}
	uid, err := b.AddUserInput(run, session.UserInput{Parts: []session.ContentPart{{Text: new("hello")}}})
	if err != nil {
		return err
	}
	return b.AddEffectiveInput(run, session.EffectiveInput{Inputs: []session.InputItem{{UserInputID: new(uid.RunRelative())}}})
}

// requested returns call's accepted RequestedCallView in s.
func requested(t *testing.T, s session.Snapshot, call session.RequestedCallID) session.RequestedCallView {
	t.Helper()
	for r := range s.Records() {
		if resp, ok := r.ModelResponse(); ok && resp.RequestID() == call.RequestID() {
			for v := range resp.Calls() {
				if v.ID() == call {
					return v
				}
			}
		}
	}
	t.Fatalf("requested call %v not found", call)
	return session.RequestedCallView{}
}

// commitInvocation commits inv for call and returns its accepted view.
func (f *gateFixture) commitInvocation(t *testing.T, call session.RequestedCallID, inv session.ToolInvocation) session.ToolInvocationView {
	t.Helper()
	f.commit(t, func(b *session.SessionCommit) error { return b.AddToolInvocation(call, inv) })
	for r := range f.snapshot(t).Records() {
		if v, ok := r.ToolInvocation(); ok && v.CallID() == call {
			return v
		}
	}
	t.Fatal("committed invocation not found")
	return session.ToolInvocationView{}
}

// disposition returns call's accepted disposition in f's snapshot.
func (f *gateFixture) disposition(t *testing.T, call session.RequestedCallID) session.ToolDisposition {
	t.Helper()
	for r := range f.snapshot(t).Records() {
		if v, ok := r.ToolDisposition(); ok && v.CallID() == call {
			return v.MutableClone()
		}
	}
	t.Fatalf("no accepted disposition for %v", call)
	return session.ToolDisposition{}
}

// requireNotInvoked checks that call settled NotInvoked with reason.
func (f *gateFixture) requireNotInvoked(t *testing.T, call session.RequestedCallID, reason session.ToolNotInvokedReason) {
	t.Helper()
	d := f.disposition(t, call)
	if d.NotInvoked == nil || d.NotInvoked.Reason != reason {
		t.Fatalf("disposition = %+v; want NotInvoked %q", d, reason)
	}
}

// returnedText returns the first text part of call's Returned disposition.
func (f *gateFixture) returnedText(t *testing.T, call session.RequestedCallID) string {
	t.Helper()
	d := f.disposition(t, call)
	if d.Returned == nil || len(d.Returned.Output.Parts) == 0 || d.Returned.Output.Parts[0].Content == nil || d.Returned.Output.Parts[0].Content.Text == nil {
		t.Fatalf("disposition = %+v; want Returned text", d)
	}
	return *d.Returned.Output.Parts[0].Content.Text
}

// runCall drives call through a real toolexec.Call with exec.
func (f *gateFixture) runCall(t *testing.T, exec toolexec.Executor, call session.RequestedCallID) (toolexec.Result, error) {
	t.Helper()
	c, err := toolexec.New(f.gate, exec, toolexec.StepInput{CallID: call, Limits: limits()})
	if err != nil {
		t.Fatalf("toolexec.New() = %v", err)
	}
	return c.Execute(context.Background())
}

// runBatch drives calls through a real toolexec.Batch with exec.
func (f *gateFixture) runBatch(t *testing.T, exec toolexec.Executor, calls []session.RequestedCallID) (toolexec.BatchResult, error) {
	t.Helper()
	b, err := toolexec.NewBatch(f.gate, exec, toolexec.BatchInput{Calls: calls, Limits: limits()})
	if err != nil {
		t.Fatalf("toolexec.NewBatch() = %v", err)
	}
	return b.Execute(context.Background())
}

// --- Test adapters ---

// fakeAdapter is a configurable Adapter that counts calls. By default it
// classifies serial, prepares the requested name with parsed arguments, and
// returns "ok:<name>".
type fakeAdapter struct {
	id       string
	classify func(name string, args []byte) toolexec.Concurrency
	prepare  func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error)
	execute  func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error)

	classifies, prepares, executes atomic.Int32
}

func (a *fakeAdapter) ID() string { return a.id }

func (a *fakeAdapter) Classify(name string, args []byte) toolexec.Concurrency {
	a.classifies.Add(1)
	if a.classify != nil {
		return a.classify(name, args)
	}
	return toolexec.ConcurrencySerial
}

func (a *fakeAdapter) Prepare(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	a.prepares.Add(1)
	if a.prepare != nil {
		return a.prepare(ctx, in)
	}
	return defaultPrepare(in)
}

func (a *fakeAdapter) Execute(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	a.executes.Add(1)
	if a.execute != nil {
		return a.execute(ctx, in)
	}
	return returned("ok:" + in.Invocation.Name()), nil
}

func defaultPrepare(in toolexec.PrepareInput) (toolexec.Preparation, error) {
	args, err := value.ParseJSONObject(in.Call.Arguments().Copy(), in.Limits)
	if err != nil {
		return toolexec.Preparation{}, err
	}
	return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: args}}, nil
}

// modeClassify classifies {"mode":"read-only"} as a parallel read and
// anything else as serial.
func modeClassify(_ string, args []byte) toolexec.Concurrency {
	if bytes.Contains(args, []byte(`"mode":"read-only"`)) && !bytes.Contains(args, []byte(`read-write`)) {
		return toolexec.ConcurrencyParallelRead
	}
	return toolexec.ConcurrencySerial
}

// funcExec is a toolexec.Executor built from functions, used to interpose
// registry mutations between Catalog dispatch phases.
type funcExec struct {
	classify func(toolexec.ClassifyInput) toolexec.Concurrency
	prepare  func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error)
	execute  func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error)
}

func (e funcExec) Classify(in toolexec.ClassifyInput) toolexec.Concurrency { return e.classify(in) }

func (e funcExec) Prepare(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	return e.prepare(ctx, in)
}

func (e funcExec) Execute(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	return e.execute(ctx, in)
}

// --- Builders and assertions ---

func def(name, desc, schema string) session.ToolDefinition {
	return session.ToolDefinition{Name: name, Description: desc, ArgumentSchema: []byte(schema)}
}

func entry(name string) toolcatalog.ToolEntry {
	return toolcatalog.ToolEntry{Definition: def(name, "tool "+name, objectSchema)}
}

func entries(names ...string) []toolcatalog.ToolEntry {
	out := make([]toolcatalog.ToolEntry, len(names))
	for i, n := range names {
		out[i] = entry(n)
	}
	return out
}

// catalogOf returns the catalog definitions entries would project.
func catalogOf(es ...toolcatalog.ToolEntry) session.ToolCatalog {
	tools := make([]session.ToolDefinition, len(es))
	for i, e := range es {
		tools[i] = e.Definition.Clone()
	}
	return session.ToolCatalog{Tools: tools}
}

func returned(text string) toolexec.Outcome {
	return toolexec.Outcome{Returned: &session.ToolReturned{
		Status: session.ToolReturnSuccess,
		Output: session.ToolOutput{Capture: session.ToolCaptureComplete, Parts: []session.ToolOutputPart{{Content: &session.ContentPart{Text: new(text)}}}},
	}}
}

func notInvokedPrep(reason session.ToolNotInvokedReason) toolexec.Preparation {
	return toolexec.Preparation{NotInvoked: &session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: reason}}}
}

// prepReason returns prep's NotInvoked reason, or "" for an invocation.
func prepReason(t *testing.T, prep toolexec.Preparation) session.ToolNotInvokedReason {
	t.Helper()
	switch {
	case prep.Invocation != nil && prep.NotInvoked == nil:
		return ""
	case prep.NotInvoked != nil && prep.Invocation == nil && prep.NotInvoked.NotInvoked != nil:
		return prep.NotInvoked.NotInvoked.Reason
	}
	t.Fatalf("malformed Preparation %+v", prep)
	return ""
}

// newCatalog returns a Catalog bound to a fresh session that has no history,
// for registry and projection checks that need no accepted snapshot.
func newCatalog(t *testing.T, cfg toolcatalog.Config) *toolcatalog.Catalog {
	t.Helper()
	return newSessionCatalog(t, sessionid.NewSessionID(), cfg)
}

func newSessionCatalog(t *testing.T, sid sessionid.SessionID, cfg toolcatalog.Config) *toolcatalog.Catalog {
	t.Helper()
	c, err := toolcatalog.New(sid, cfg)
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	return c
}

// emptySnapshot returns the uncreated, history-free snapshot of sid.
func emptySnapshot(t *testing.T, sid sessionid.SessionID) session.Snapshot {
	t.Helper()
	hist, err := history.New(mem.NewUnfenced(), historyPolicy())
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.New(hist, sid, sessionConfig())
	if err != nil {
		t.Fatal(err)
	}
	return s.Snapshot()
}

func mustRegister(t *testing.T, c *toolcatalog.Catalog, a toolcatalog.Adapter, es []toolcatalog.ToolEntry) {
	t.Helper()
	if err := c.Register(a, es); err != nil {
		t.Fatalf("Register(%s) = %v", a.ID(), err)
	}
}

// projectedNames returns the names c projects for its session's empty snapshot.
func projectedNames(t *testing.T, c *toolcatalog.Catalog) []string {
	t.Helper()
	cat, err := c.Project(context.Background(), emptySnapshot(t, c.SessionID()))
	if err != nil {
		t.Fatalf("Project() = %v", err)
	}
	return toolNames(cat.Tools)
}

func toolNames(tools []session.ToolDefinition) []string {
	var names []string
	for _, d := range tools {
		names = append(names, d.Name)
	}
	return names
}

func catalogNames(t *testing.T, s session.Snapshot) []string {
	t.Helper()
	cat, ok := s.ToolCatalog()
	if !ok {
		t.Fatal("snapshot has no ToolCatalog")
	}
	var names []string
	for _, d := range cat.Tools().All() {
		names = append(names, d.Name())
	}
	return names
}
