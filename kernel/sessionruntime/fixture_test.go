package sessionruntime_test

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/groupstorage"
	"github.com/stacklok/mecatl/kernel/history"
	resourceid "github.com/stacklok/mecatl/kernel/id"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/resourcegroup"
	"github.com/stacklok/mecatl/kernel/session"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
	"github.com/stacklok/mecatl/kernel/sessionruntime"
	"github.com/stacklok/mecatl/kernel/toolexec"
)

var errStorage = errors.New("injected storage failure")

// appendHook intercepts one History append; next performs the real append
// with the given context.
type appendHook func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error)

// storage instruments every group backend a host resolves: it counts appends
// and releases, lets tests intercept appends and fail renewals, and keeps each
// resource's raw bound backend for out-of-band writes.
type storage struct {
	appends    atomic.Int32
	releases   atomic.Int32
	superseded atomic.Bool
	failRead   atomic.Bool
	// readBlock, when set, blocks the next History read until released.
	readBlock atomic.Pointer[barrier]
	hook      atomic.Pointer[appendHook]

	mu    sync.Mutex
	bound map[resourceid.ID]history.Backend
	log   []appendRecord // every intercepted append, in call order
}

// appendRecord is one intercepted append's expected head and proposal.
type appendRecord struct {
	expected, proposal history.CommitRef
}

// appendLog returns a copy of every intercepted append, in call order.
func (s *storage) appendLog() []appendRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.log)
}

// instrument installs a storage on h; call it before creating Managers.
func (h *host) instrument() *storage {
	s := &storage{bound: map[resourceid.ID]history.Backend{}}
	h.wrap = func(b groupstorage.Backend) groupstorage.Backend { return &instrumented{Backend: b, s: s} }
	return s
}

func (s *storage) setHook(h appendHook) {
	if h == nil {
		s.hook.Store(nil)
		return
	}
	s.hook.Store(&h)
}

// raw returns the latest uninstrumented bound backend of id.
func (s *storage) raw(id resourceid.ID) history.Backend {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bound[id]
}

type instrumented struct {
	groupstorage.Backend
	s *storage
}

func (b *instrumented) Renew(ctx context.Context, gen groupstorage.Generation, ttl time.Duration) error {
	if b.s.superseded.Load() {
		return groupstorage.ErrSuperseded
	}
	return b.Backend.Renew(ctx, gen, ttl)
}

func (b *instrumented) Release(ctx context.Context, gen groupstorage.Generation) error {
	b.s.releases.Add(1)
	return b.Backend.Release(ctx, gen)
}

func (b *instrumented) Bind(gen groupstorage.Generation, id resourceid.ID) history.Backend {
	raw := b.Backend.Bind(gen, id)
	b.s.mu.Lock()
	b.s.bound[id] = raw
	b.s.mu.Unlock()
	return &hookHistory{Backend: raw, s: b.s}
}

type hookHistory struct {
	history.Backend
	s *storage
}

func (b *hookHistory) Append(ctx context.Context, rid resourceid.ID, expected history.CommitRef, c history.ByteCommit) (history.Observation, error) {
	b.s.appends.Add(1)
	b.s.mu.Lock()
	b.s.log = append(b.s.log, appendRecord{expected: expected, proposal: c.Ref})
	b.s.mu.Unlock()
	next := func(ctx context.Context) (history.Observation, error) { return b.Backend.Append(ctx, rid, expected, c) }
	if h := b.s.hook.Load(); h != nil {
		return (*h)(ctx, next)
	}
	return next(ctx)
}

func (b *hookHistory) Read(ctx context.Context, rid resourceid.ID, req history.ByteReadRequest) ([]history.ByteCommit, error) {
	if b.s.failRead.Load() {
		return nil, errStorage
	}
	if rb := b.s.readBlock.Swap(nil); rb != nil {
		close(rb.entered)
		<-rb.release
	}
	return b.Backend.Read(ctx, rid, req)
}

// failAppend fails without appending.
func failAppend(context.Context, func(context.Context) (history.Observation, error)) (history.Observation, error) {
	return history.Observation{}, errStorage
}

// lostAckAppend appends, then reports failure so acceptance is unknown.
func lostAckAppend(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
	if _, err := next(ctx); err != nil {
		return history.Observation{}, err
	}
	return history.Observation{}, errStorage
}

// afterAppend appends, then runs fn before reporting the real outcome.
func afterAppend(fn func()) appendHook {
	return func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
		obs, err := next(ctx)
		fn()
		return obs, err
	}
}

// nth applies h to the nth append after installation and passes others
// through.
func nth(n int32, h appendHook) appendHook {
	var seen atomic.Int32
	return func(ctx context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
		if seen.Add(1) == n {
			return h(ctx, next)
		}
		return next(ctx)
	}
}

// barrier blocks an operation until released.
type barrier struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBarrier(t *testing.T) *barrier {
	b := &barrier{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(b.open) // never strand a blocked goroutine past the test
	return b
}

// open releases the barrier; it is idempotent.
func (b *barrier) open() { b.once.Do(func() { close(b.release) }) }

// await blocks the test until the barrier is entered.
func (b *barrier) await(t *testing.T) {
	t.Helper()
	select {
	case <-b.entered:
	case <-time.After(testTimeout):
		t.Fatal("barrier not entered")
	}
}

// hook enters the barrier, waits for release, then appends ignoring the
// attempt's context, like a storage call that is already in flight.
func (b *barrier) hook() appendHook {
	return func(_ context.Context, next func(context.Context) (history.Observation, error)) (history.Observation, error) {
		close(b.entered)
		<-b.release
		return next(context.Background())
	}
}

// invoker counts calls and delegates to fn, recording each request and context.
// It streams nothing unless stream is set, in which case stream runs first
// with the Interaction's emit.
type invoker struct {
	calls  atomic.Int32
	fn     func(ctx context.Context, req modelrequest.Request) (modelexec.Outcome, error)
	stream func(emit func(modelexec.Progress))

	mu  sync.Mutex
	req modelrequest.Request
	ctx context.Context
}

func (i *invoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	i.calls.Add(1)
	i.mu.Lock()
	i.req, i.ctx = req, ctx
	i.mu.Unlock()
	if i.stream != nil {
		i.stream(emit)
	}
	return i.fn(ctx, req)
}

// last returns the latest request and context.
func (i *invoker) last() (modelrequest.Request, context.Context) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.req, i.ctx
}

// returning builds an invoker that returns out with a nil error.
func returning(out modelexec.Outcome) *invoker {
	return &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) { return out, nil }}
}

// omitPrivate is a ModelPolicy that accepts every binding unchanged and drops
// private replay data no selector matches.
type omitPrivate struct{}

func (omitPrivate) NormalizeBinding(b session.ModelBinding) (session.ModelBinding, error) {
	return b, nil
}

func (omitPrivate) ReplayParameters(session.ModelBindingView, []modelrequestformat.PrivateReplaySelector) (modelrequestformat.ParametersV1, error) {
	return modelrequestformat.ParametersV1{OmitUnmatchedPrivate: true}, nil
}

// withOmitPrivate is a newPrepared tweak installing omitPrivate.
func withOmitPrivate(c *sessionruntime.Config) { c.ModelPolicy = omitPrivate{} }

// binding is the test model binding.
func binding() session.ModelBinding {
	return session.ModelBinding{Route: "test", APIFlavor: "test-api", Model: "test-model"}
}

// rootInstructions returns one root instruction block with text.
func rootInstructions(text string) session.RootInstructions {
	return session.RootInstructions{Blocks: []session.InstructionBlock{{
		Key:    "test/root",
		Parts:  []session.ContentPart{{Text: new(text)}},
		Source: session.ContentSource{Description: "test", WorkspaceFile: &session.WorkspaceFileSource{Path: "AGENTS.md"}},
	}}}
}

// prepared is a hosted, model-bound runtime.
type prepared struct {
	h     *host
	m     *resourcegroup.Manager
	g     *resourcegroup.Group
	rt    *sessionruntime.SessionRuntime
	sid   sessionid.SessionID
	inv   modelexec.Invoker
	store *storage
	// start is when g claimed its lease; its first renewal is due at
	// start+renewInterval.
	start time.Time
}

// newPrepared creates an instrumented host, group, and runtime with inv that
// has committed a ModelBinding and RootInstructions (three records).
func newPrepared(t *testing.T, inv modelexec.Invoker, tweak func(*sessionruntime.Config)) *prepared {
	t.Helper()
	h := newHost()
	h.tweak = tweak
	p := &prepared{h: h, store: h.instrument(), inv: inv, start: h.clock.Now()}
	p.m, p.g = h.group(t)
	p.rt, p.sid = p.create(t, p.g)
	return p
}

// create adds a bound runtime with p's Invoker to g.
func (p *prepared) create(t *testing.T, g *resourcegroup.Group) (*sessionruntime.SessionRuntime, sessionid.SessionID) {
	t.Helper()
	rt, sid, err := sessionruntime.Create(context.Background(), g, sessionruntime.StaticConfig(p.config()))
	if err != nil {
		t.Fatalf("Create() = %v", err)
	}
	if _, err := rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		if err := a.ReplaceModelBinding(binding()); err != nil {
			return err
		}
		return a.ReplaceRootInstructions(rootInstructions("be helpful"))
	}); err != nil {
		t.Fatalf("setup Commit() = %v", err)
	}
	return rt, sid
}

func (p *prepared) config() sessionruntime.Config {
	cfg := p.h.config()
	cfg.Invoker = p.inv
	return cfg
}

// snapshot returns the runtime's accepted Snapshot.
func (p *prepared) snapshot(t *testing.T) session.Snapshot {
	t.Helper()
	s, err := p.rt.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	return s
}

// loaded replays sid from the shared store, independently of any runtime.
func (p *prepared) loaded(t *testing.T, sid sessionid.SessionID) session.Snapshot {
	t.Helper()
	ctx := context.Background()
	gb, err := p.h.store.OpenGroup(ctx, p.g.GroupID())
	if err != nil {
		t.Fatal(err)
	}
	hist, err := history.New(gb.Bind(1, sid.ResourceID()), p.config().History) // reads ignore the generation
	if err != nil {
		t.Fatal(err)
	}
	s, err := session.Load(ctx, hist, sid, p.config().Session)
	if err != nil {
		t.Fatalf("session.Load() = %v", err)
	}
	return s.Snapshot()
}

// commitBehind appends one commit to sid through an independent Session over
// the raw backend, so the runtime's head becomes stale.
func (p *prepared) commitBehind(t *testing.T, sid sessionid.SessionID) {
	t.Helper()
	ctx := context.Background()
	cfg := p.config()
	hist, err := history.New(p.store.raw(sid.ResourceID()), cfg.History)
	if err != nil {
		t.Fatal(err)
	}
	other, err := session.Load(ctx, hist, sid, cfg.Session)
	if err != nil {
		t.Fatal(err)
	}
	b, err := other.BeginCommit()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.ReplaceRootInstructions(sid, rootInstructions("behind")); err != nil {
		t.Fatal(err)
	}
	if _, err := other.SubmitCommit(ctx, b); err != nil {
		t.Fatalf("independent SubmitCommit() = %v", err)
	}
}

// loseLease makes renewal report supersession and waits until p's group has
// lost its lease. Safe off the test goroutine.
func (p *prepared) loseLease() error {
	p.store.superseded.Store(true)
	if err := p.h.clock.waitForDeadline(p.start.Add(renewInterval)); err != nil {
		return err
	}
	p.h.clock.Advance(renewInterval)
	return spin(func() bool { return errors.Is(p.g.Err(), resourcegroup.ErrLeaseLost) })
}

// spin polls cond until it holds; the wall-clock bound only fails hung tests.
func spin(cond func() bool) error {
	deadline := time.Now().Add(testTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			return errors.New("condition not reached")
		}
		runtime.Gosched()
	}
	return nil
}

// awaitClosing waits until rt's Shutdown has begun.
func awaitClosing(rt *sessionruntime.SessionRuntime) error {
	return spin(func() bool {
		_, err := rt.Snapshot()
		return errors.Is(err, resourcegroup.ErrGroupShuttingDown)
	})
}

// userRun returns run input with one user submission.
func userRun(text string) sessionruntime.RunInput {
	return sessionruntime.RunInput{UserInput: &session.UserInput{Parts: []session.ContentPart{{Text: new(text)}}}}
}

// textResponse returns a normal one-item text response.
func textResponse(text string) *session.ModelResponse {
	return &session.ModelResponse{
		Terminal: session.ResponseTerminalNormal,
		Items:    []session.ResponseItem{{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new(text)}}}}},
	}
}

// richResponse returns a response with content, three calls, evidence and
// private data, so traversal covers nonempty siblings.
func richResponse() *session.ModelResponse {
	return &session.ModelResponse{
		Terminal:           session.ResponseTerminalNormal,
		ProviderStopReason: new("tool_use"),
		Items: []session.ResponseItem{
			{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new("calling tools")}}}},
			{Call: &session.RequestedCall{ProviderCallID: "call-a", Name: "read", Arguments: []byte(`{"path":"a"}`)}},
			{Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: []session.ContentPart{{Text: new("thinking")}}}, Private: &session.OpaqueProviderData{Adapter: "test", Kind: "blob", Version: 1, Data: []byte("private-bytes")}},
			{Call: &session.RequestedCall{ProviderCallID: "call-b", Name: "write", Arguments: []byte(`{"path":"b"}`)}},
			{Call: &session.RequestedCall{ProviderCallID: "call-c", Name: "list", Arguments: []byte(`{}`)}},
		},
		Evidence: &session.ObservedEvidence{Detail: new("observed"), Correlation: new("corr-1")},
	}
}

// usageReport returns an active report with selected labels and counters.
func usageReport() *session.UsageReport {
	return &session.UsageReport{
		State:   session.UsageReportActive,
		Buckets: []session.UsageBucket{{SelectedRoute: new("test-route"), SelectedModel: new("test-model"), Counters: session.UsageCounters{Input: new(int64(10)), Output: new(int64(5))}}},
	}
}

// labeledUsage returns a valid active report of n buckets, each carrying
// 128-byte selected route and model labels, for exercising size limits.
func labeledUsage(n int) *session.UsageReport {
	label := string(bigBytes(128))
	buckets := make([]session.UsageBucket, n)
	for i := range buckets {
		buckets[i] = session.UsageBucket{SelectedRoute: new(label), SelectedModel: new(label)}
	}
	return &session.UsageReport{State: session.UsageReportActive, Buckets: buckets}
}

// failure returns a normalized invocation failure.
func failure() *session.InvocationFailure {
	return &session.InvocationFailure{Class: session.InvocationFailureTransport, Explanation: new("connection reset"), Evidence: &session.ObservedEvidence{Detail: new("reset")}}
}

// bigBytes returns n bytes of a recognizable secret marker.
func bigBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = "SECRET"[i%6]
	}
	return b
}

// records summarizes accepted record kinds.
type records struct {
	runs, inputs, requests, responses, failures, usages, ended, dispositions int
}

func countRecords(s session.Snapshot) records {
	var r records
	for v := range s.Records() {
		if _, ok := v.RunStarted(); ok {
			r.runs++
		}
		if _, ok := v.UserInput(); ok {
			r.inputs++
		}
		if _, ok := v.ModelRequest(); ok {
			r.requests++
		}
		if _, ok := v.ModelResponse(); ok {
			r.responses++
		}
		if _, ok := v.InvocationFailure(); ok {
			r.failures++
		}
		if _, ok := v.Usage(); ok {
			r.usages++
		}
		if _, ok := v.RunEnded(); ok {
			r.ended++
		}
		if _, ok := v.ToolDisposition(); ok {
			r.dispositions++
		}
	}
	return r
}

// lastResponse returns the last accepted ModelResponse.
func lastResponse(t *testing.T, s session.Snapshot) session.ModelResponseView {
	t.Helper()
	for i := s.RecordCount() - 1; i >= 0; i-- {
		if v, ok := s.RecordAt(i).ModelResponse(); ok {
			return v
		}
	}
	t.Fatal("no accepted ModelResponse")
	return session.ModelResponseView{}
}

// lastUsage returns the last accepted Usage.
func lastUsage(t *testing.T, s session.Snapshot) session.UsageView {
	t.Helper()
	for i := s.RecordCount() - 1; i >= 0; i-- {
		if v, ok := s.RecordAt(i).Usage(); ok {
			return v
		}
	}
	t.Fatal("no accepted Usage")
	return session.UsageView{}
}

// lastEnding returns the last accepted RunEnded.
func lastEnding(t *testing.T, s session.Snapshot) session.RunEndedView {
	t.Helper()
	for i := s.RecordCount() - 1; i >= 0; i-- {
		if v, ok := s.RecordAt(i).RunEnded(); ok {
			return v
		}
	}
	t.Fatal("no accepted RunEnded")
	return session.RunEndedView{}
}

// requireResponse checks that s retains want for request, byte-for-byte.
func requireResponse(t *testing.T, s session.Snapshot, request session.ModelRequestID, want session.ModelResponse) {
	t.Helper()
	v := lastResponse(t, s)
	if v.RequestID() != request {
		t.Fatalf("response request = %v, want %v", v.RequestID(), request)
	}
	got := v.MutableClone()
	got.RunID, got.RequestID = 0, 0
	if !got.Equal(want) {
		t.Fatalf("accepted response = %+v, want %+v", got, want)
	}
}

// requireEnded checks that s holds no active run and that its last ending
// closed run with reason.
func requireEnded(t *testing.T, s session.Snapshot, run session.RunID, reason session.RunEndedReason) session.RunEndedView {
	t.Helper()
	end := lastEnding(t, s)
	if s.ActiveRun() != (session.RunID{}) || end.RunID() != run || end.Reason() != reason {
		t.Fatalf("active = %v, ending = %v %q; want %v %q", s.ActiveRun(), end.RunID(), end.Reason(), run, reason)
	}
	return end
}

// cancelledErr reports whether err is a Run.Cancel ending's error:
// context.Canceled, never resourcegroup.ErrGroupShuttingDown.
func cancelledErr(err error) bool {
	return errors.Is(err, context.Canceled) && !errors.Is(err, resourcegroup.ErrGroupShuttingDown)
}

// shutdownErr reports whether err is a Shutdown closeout's error, matching
// both context.Canceled and resourcegroup.ErrGroupShuttingDown.
func shutdownErr(err error) bool {
	return errors.Is(err, context.Canceled) && errors.Is(err, resourcegroup.ErrGroupShuttingDown)
}

// requireSignalCause checks the context.Cause an Invoker or Executor observed:
// Shutdown's matches resourcegroup.ErrGroupShuttingDown (not context.Canceled
// or toolexec.ErrCancelled); Run.Cancel's matches context.Canceled and
// toolexec.ErrCancelled (not resourcegroup.ErrGroupShuttingDown).
func requireSignalCause(t *testing.T, cause error, shutdown bool) {
	t.Helper()
	shutting, cancelled := errors.Is(cause, resourcegroup.ErrGroupShuttingDown), errors.Is(cause, toolexec.ErrCancelled)
	if shutdown && (!shutting || cancelled || errors.Is(cause, context.Canceled)) ||
		!shutdown && (!errors.Is(cause, context.Canceled) || !cancelled || shutting) {
		t.Fatalf("context.Cause = %v; shutdown=%t", cause, shutdown)
	}
}

// mustIdle proves the runtime is idle by committing an empty-effect batch.
func mustIdle(t *testing.T, rt *sessionruntime.SessionRuntime) {
	t.Helper()
	if _, err := rt.Commit(context.Background(), func(a *sessionruntime.Authoring) error {
		return a.ReplaceRootInstructions(rootInstructions("idle"))
	}); err != nil {
		t.Fatalf("runtime not idle: Commit() = %v", err)
	}
}

// startRun launches in and fails the test if StartRun refuses it.
func startRun(t *testing.T, rt *sessionruntime.SessionRuntime, in sessionruntime.RunInput) *sessionruntime.Run {
	t.Helper()
	run, err := rt.StartRun(in)
	if err != nil || run == nil {
		t.Fatalf("StartRun() = %v, %v", run, err)
	}
	return run
}

// runWait launches in and waits for its first step to settle, as a
// synchronous caller would; a refused launch returns a zero result.
func runWait(rt *sessionruntime.SessionRuntime, in sessionruntime.RunInput) (sessionruntime.RunResult, error) {
	run, err := rt.StartRun(in)
	if err != nil {
		return sessionruntime.RunResult{}, err
	}
	return run.Wait(context.Background())
}

// retryWait retries a paused run's commit and waits for the retried step to settle.
func retryWait(t *testing.T, run *sessionruntime.Run) (sessionruntime.RunResult, error) {
	t.Helper()
	if err := run.RetryCommit(); err != nil {
		t.Fatalf("RetryCommit() = %v", err)
	}
	return run.Wait(context.Background())
}

// requireRunDone checks that run reached RunStateDone, that its control
// methods report ErrRunEnded, and that the runtime owns no run.
func requireRunDone(t *testing.T, rt *sessionruntime.SessionRuntime, run *sessionruntime.Run) {
	t.Helper()
	if st := run.Status(); st.State != sessionruntime.RunStateDone {
		t.Fatalf("Status() = %+v, want done", st)
	}
	if err := run.Cancel(); !errors.Is(err, sessionruntime.ErrRunEnded) {
		t.Fatalf("Cancel() after end = %v", err)
	}
	if err := run.RetryCommit(); !errors.Is(err, sessionruntime.ErrRunEnded) {
		t.Fatalf("RetryCommit() after end = %v", err)
	}
	if active, ok := rt.ActiveRun(); ok || active != nil {
		t.Fatalf("ActiveRun() = %v, %v after end", active, ok)
	}
}

// waitAsync waits for run's current step on its own goroutine.
func waitAsync(ctx context.Context, run *sessionruntime.Run) <-chan runOutcome {
	ch := make(chan runOutcome, 1)
	go func() {
		res, err := run.Wait(ctx)
		ch <- runOutcome{res, err}
	}()
	return ch
}

type runOutcome struct {
	res sessionruntime.RunResult
	err error
}

// receive waits for one outcome; the wall-clock bound only fails hung tests.
func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for result")
	}
	var zero T
	return zero
}

// within runs fn on its own goroutine and returns its result, so an operation
// that must not block fails the test instead of hanging it.
func within[T any](t *testing.T, fn func() T) T {
	t.Helper()
	ch := make(chan T, 1)
	go func() { ch <- fn() }()
	return receive(t, ch)
}
