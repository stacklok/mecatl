package toolexec_test

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/id"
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
	"github.com/stacklok/mecatl/engine/kernel/toolexec"
	"github.com/stacklok/mecatl/engine/kernel/value"
)

const (
	leaseDuration = 10 * time.Second
	renewInterval = 4 * time.Second
	commitTimeout = 5 * time.Second
	// testTimeout is a wall-clock safety net that fails a hung test; tests never
	// rely on it for ordering.
	testTimeout = 10 * time.Second
)

var (
	errStorage = errors.New("injected storage failure")
	errPrepare = errors.New("prepare failed")
	errExecute = errors.New("execute failed")
)

// fakeClock is a deterministic resourcegroup.Clock advanced explicitly by tests.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters map[*clockWaiter]struct{}
	changed chan struct{} // closed and replaced whenever waiters change
}

type clockWaiter struct {
	until time.Time
	ch    chan struct{}
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_000_000, 0), waiters: map[*clockWaiter]struct{}{}, changed: make(chan struct{})}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Wait(ctx context.Context, until time.Time) error {
	c.mu.Lock()
	if !c.now.Before(until) {
		c.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	w := &clockWaiter{until: until, ch: make(chan struct{})}
	c.waiters[w] = struct{}{}
	c.broadcastLocked()
	c.mu.Unlock()
	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.waiters, w)
		c.broadcastLocked()
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *fakeClock) broadcastLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// Advance moves time forward and wakes every waiter whose deadline is reached.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for w := range c.waiters {
		if !c.now.Before(w.until) {
			close(w.ch)
			delete(c.waiters, w)
		}
	}
	c.broadcastLocked()
}

// waitForDeadline blocks until some goroutine waits for exactly at.
func (c *fakeClock) waitForDeadline(at time.Time) error {
	timeout := time.After(testTimeout)
	for {
		c.mu.Lock()
		found := false
		for w := range c.waiters {
			found = found || w.until.Equal(at)
		}
		changed := c.changed
		c.mu.Unlock()
		if found {
			return nil
		}
		select {
		case <-changed:
		case <-timeout:
			return errors.New("timed out waiting for clock deadline")
		}
	}
}

// appendHook intercepts one History append; next performs the real append.
type appendHook func(ctx context.Context, next func() (history.Observation, error)) (history.Observation, error)

// hookBackend counts appends, records their proposals, and lets tests
// intercept them.
type hookBackend struct {
	history.Backend
	appends atomic.Int32
	hook    atomic.Pointer[appendHook]
	mu      sync.Mutex
	refs    []history.CommitRef // proposal of every Append, in call order
}

func (b *hookBackend) Append(ctx context.Context, rid id.ID, expected history.CommitRef, c history.ByteCommit) (history.Observation, error) {
	b.appends.Add(1)
	b.mu.Lock()
	b.refs = append(b.refs, c.Ref)
	b.mu.Unlock()
	next := func() (history.Observation, error) { return b.Backend.Append(ctx, rid, expected, c) }
	if h := b.hook.Load(); h != nil {
		return (*h)(ctx, next)
	}
	return next()
}

// proposals returns a copy of every Append's proposal, in call order.
func (b *hookBackend) proposals() []history.CommitRef {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]history.CommitRef(nil), b.refs...)
}

func (b *hookBackend) setHook(h appendHook) {
	if h == nil {
		b.hook.Store(nil)
		return
	}
	b.hook.Store(&h)
}

// failAppend reports failure without appending, so acceptance is unknown.
func failAppend(context.Context, func() (history.Observation, error)) (history.Observation, error) {
	return history.Observation{}, errStorage
}

// lostAckAppend appends, then reports failure so acceptance is unknown.
func lostAckAppend(_ context.Context, next func() (history.Observation, error)) (history.Observation, error) {
	if _, err := next(); err != nil {
		return history.Observation{}, err
	}
	return history.Observation{}, errStorage
}

// afterAppend appends, then runs fn before reporting the real outcome.
func afterAppend(fn func()) appendHook {
	return func(_ context.Context, next func() (history.Observation, error)) (history.Observation, error) {
		obs, err := next()
		fn()
		return obs, err
	}
}

// supersedeRenewals makes lease renewal report supersession once armed.
type supersedeRenewals struct {
	groupstorage.Backend
	armed *atomic.Bool
}

func (b supersedeRenewals) Renew(ctx context.Context, gen groupstorage.Generation, ttl time.Duration) error {
	if b.armed.Load() {
		return groupstorage.ErrSuperseded
	}
	return b.Backend.Renew(ctx, gen, ttl)
}

// hosted registers a Gate as the group resource; hold, if non-nil, delays the
// gate's Shutdown so tests can observe lease loss before teardown closes it.
type hosted struct {
	*sessiongate.Gate
	hold chan struct{}
}

func (h *hosted) Shutdown(ctx context.Context) error {
	if h.hold != nil {
		<-h.hold
	}
	return h.Gate.Shutdown(ctx)
}

// fixture hosts one created, model-bound Session behind a Gate in a real
// resource group, with an active run whose latest accepted response requests
// the calls in calls.
type fixture struct {
	groupClock  *fakeClock
	gateClock   *fakeClock
	start       time.Time
	armed       atomic.Bool
	ticks       atomic.Int64
	retryWindow int64
	handle      *resourcegroup.Handle
	backend     *hookBackend
	gate        *sessiongate.Gate
	sid         sessionid.SessionID
	calls       []session.RequestedCallID
}

type fixtureOptions struct {
	hold        bool
	retryWindow int64
	onCommit    func(prev, next session.Snapshot, res session.CommitResult)
}

type fixtureOption func(*fixtureOptions)

// withShutdownHold delays the gate's group-driven Shutdown until test cleanup.
func withShutdownHold(o *fixtureOptions) { o.hold = true }

// withRetryWindow sets the History retry window.
func withRetryWindow(n int64) fixtureOption { return func(o *fixtureOptions) { o.retryWindow = n } }

// withOnCommit registers a Gate.OnCommit observer on the fixture's gate.
func withOnCommit(fn func(prev, next session.Snapshot, res session.CommitResult)) fixtureOption {
	return func(o *fixtureOptions) { o.onCommit = fn }
}

func newFixture(t *testing.T, opts ...fixtureOption) *fixture {
	t.Helper()
	o := fixtureOptions{retryWindow: 16}
	for _, opt := range opts {
		opt(&o)
	}
	f := &fixture{groupClock: newFakeClock(), gateClock: newFakeClock(), retryWindow: o.retryWindow}
	f.start = f.groupClock.Now()
	store := mem.New(f.groupClock.Now)
	m, err := resourcegroup.NewManager(resourcegroup.ManagerConfig{
		ResolveStorage: func(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
			b, err := store.OpenGroup(ctx, gid)
			if err != nil {
				return nil, err
			}
			return supersedeRenewals{b, &f.armed}, nil
		},
		Clock:           f.groupClock,
		LeaseDuration:   leaseDuration,
		RenewInterval:   renewInterval,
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
	var hold chan struct{}
	if o.hold {
		hold = make(chan struct{})
		t.Cleanup(func() { close(hold) }) // runs before the Manager cleanup
	}
	group, err := m.Load(context.Background(), groupid.NewGroupID())
	if err != nil {
		t.Fatal(err)
	}
	f.sid = sessionid.NewSessionID()
	h, err := resourcegroup.Create(context.Background(), group, f.sid.ResourceID(), func(h *resourcegroup.Handle) (*hosted, error) {
		f.handle = h
		f.backend = &hookBackend{Backend: h.Backend()}
		sess, err := session.New(f.history(), f.sid, f.sessionConfig())
		if err != nil {
			return nil, err
		}
		gate, err := sessiongate.New(h, sess, sessiongate.Config{
			Clock:         f.gateClock,
			CommitTimeout: commitTimeout,
			Reload:        f.load,
			OnCommit:      o.onCommit,
		})
		if err != nil {
			return nil, err
		}
		return &hosted{Gate: gate, hold: hold}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.gate = h.Gate
	if _, err := f.gate.Commit(func(b *session.SessionCommit) error {
		if err := b.Create(); err != nil {
			return err
		}
		return b.ReplaceModelBinding(f.sid, session.ModelBinding{Route: "test", APIFlavor: "test-api", Model: "test-model"})
	}); err != nil {
		t.Fatalf("setup Commit() = %v", err)
	}
	f.calls = f.respond(t, prepareRun, toolResponse())
	f.backend.appends.Store(0)
	return f
}

// commitLimits bound each History commit; Calls use them too.
func commitLimits() codec.Limits {
	return codec.Limits{MaxBytes: 4096, MaxStringBytes: 128, MaxByteStringBytes: 1024, MaxArrayElements: 16, MaxMapPairs: 16, MaxDepth: 8, MaxNodes: 512, MaxCollectionElements: 128}
}

// payloadLimits exceed commitLimits so a payload can be individually
// admissible yet fail commit preflight before append.
func payloadLimits() codec.Limits {
	l := commitLimits()
	l.MaxBytes, l.MaxByteStringBytes = 16384, 4096
	return l
}

// modelLimits bound model turns, whose follow-up request projection nests
// deeper than tool payloads.
func modelLimits() codec.Limits {
	l := payloadLimits()
	l.MaxDepth = 16
	return l
}

func (f *fixture) history() *history.History {
	limits := commitLimits()
	h, err := history.New(f.backend, history.Policy{CommitLimits: limits, RetryWindow: f.retryWindow, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2})
	if err != nil {
		panic(err)
	}
	return h
}

func (f *fixture) sessionConfig() session.Config {
	return session.Config{
		Policy:     session.Policy{CommitLimits: commitLimits(), PayloadLimits: payloadLimits(), MaxRecordsPerCommit: 16, SoftMaxRetainedRecords: 128, SoftMaxPayloadBytes: 65536, SoftMaxDecodedWork: 1 << 24, MaxRetainedRecords: 128, MaxPayloadBytes: 65536, MaxDecodedWork: 1 << 24},
		InstanceID: 1,
		Now:        func() time.Time { return time.Unix(f.ticks.Add(1), 0) },
	}
}

// load replays the Session from the gate's backend.
func (f *fixture) load(ctx context.Context) (*session.Session, error) {
	return session.Load(ctx, f.history(), f.sid, f.sessionConfig())
}

// loaded returns a fresh storage-backed Snapshot.
func (f *fixture) loaded(t *testing.T) session.Snapshot {
	t.Helper()
	s, err := f.load(context.Background())
	if err != nil {
		t.Fatalf("Load() = %v", err)
	}
	return s.Snapshot()
}

// snapshot returns the gate's cached accepted Snapshot.
func (f *fixture) snapshot(t *testing.T) session.Snapshot {
	t.Helper()
	s, err := f.gate.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() = %v", err)
	}
	return s
}

// both returns the gate's cached and a storage-backed Snapshot.
func (f *fixture) both(t *testing.T) []session.Snapshot {
	t.Helper()
	return []session.Snapshot{f.snapshot(t), f.loaded(t)}
}

// respond runs one real model interaction whose response is resp and
// returns its requested call identities.
func (f *fixture) respond(t *testing.T, prepare func(*session.SessionCommit) error, resp *session.ModelResponse) []session.RequestedCallID {
	t.Helper()
	inv := modelInvoker(func() (modelexec.Outcome, error) { return modelexec.Outcome{Response: resp}, nil })
	it, err := modelexec.New(f.gate, inv, modelexec.StepInput{Prepare: prepare, Limits: modelLimits()})
	if err != nil {
		t.Fatal(err)
	}
	res, err := it.Execute(context.Background())
	if err != nil {
		t.Fatalf("model Execute() = %+v, %v", res, err)
	}
	return res.RequestedCalls
}

// settle commits d for call directly through the gate.
func (f *fixture) settle(t *testing.T, call session.RequestedCallID, d session.ToolDisposition) {
	t.Helper()
	if _, err := f.gate.Commit(func(b *session.SessionCommit) error { return b.AddToolDisposition(call, d) }); err != nil {
		t.Fatalf("settle Commit() = %v", err)
	}
}

// commitBehind appends one commit through an independent Session so the
// gate's view of the head becomes stale.
func (f *fixture) commitBehind(t *testing.T) {
	t.Helper()
	other, err := f.load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, err := other.BeginCommit()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.ReplaceRootInstructions(f.sid, session.RootInstructions{Blocks: []session.InstructionBlock{{
		Key:    "test/root",
		Parts:  []session.ContentPart{{Text: new("behind")}},
		Source: session.ContentSource{Description: "test", WorkspaceFile: &session.WorkspaceFileSource{Path: "AGENTS.md"}},
	}}}); err != nil {
		t.Fatal(err)
	}
	f.backend.setHook(nil)
	if _, err := other.SubmitCommit(context.Background(), b); err != nil {
		t.Fatalf("independent SubmitCommit() = %v", err)
	}
}

// loseLease makes the next renewal report supersession and waits until the
// gate's ownership context ends. It is safe off the test goroutine.
func (f *fixture) loseLease() error {
	f.armed.Store(true)
	if err := f.groupClock.waitForDeadline(f.start.Add(renewInterval)); err != nil {
		return err
	}
	f.groupClock.Advance(renewInterval)
	select {
	case <-f.handle.Context().Done():
		return nil
	case <-time.After(testTimeout):
		return errors.New("ownership context did not end after lease loss")
	}
}

// shutdown closes the gate from another goroutine and waits until it reports
// Shutdown. Safe off the test goroutine.
func (f *fixture) shutdown() error {
	go func() { _ = f.gate.Shutdown(context.Background()) }()
	deadline := time.Now().Add(testTimeout)
	for {
		if _, err := f.gate.Snapshot(); errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("gate did not close")
		}
		runtime.Gosched()
	}
}

// prepareRun starts a run with one user input selected as effective input.
func prepareRun(b *session.SessionCommit) error {
	run, err := b.StartRun()
	if err != nil {
		return err
	}
	uid, err := b.AddUserInput(run, session.UserInput{Parts: []session.ContentPart{{Text: new("hello model")}}})
	if err != nil {
		return err
	}
	return b.AddEffectiveInput(run, session.EffectiveInput{Inputs: []session.InputItem{{UserInputID: new(uid.RunRelative())}}})
}

// modelInvoker is a modelexec.Invoker backed by a function.
type modelInvoker func() (modelexec.Outcome, error)

func (m modelInvoker) Invoke(context.Context, modelrequest.Request, func(modelexec.Progress)) (modelexec.Outcome, error) {
	return m()
}

// toolResponse returns a response with content between three requested calls,
// so lookups cover nonempty siblings.
func toolResponse() *session.ModelResponse {
	return &session.ModelResponse{
		Terminal: session.ResponseTerminalNormal,
		Items: []session.ResponseItem{
			{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new("calling tools")}}}},
			{Call: &session.RequestedCall{ProviderCallID: "call-a", Name: "read", Arguments: []byte(`{"path":"a"}`)}},
			{Call: &session.RequestedCall{ProviderCallID: "call-b", Name: "write", Arguments: []byte(`{"path":"b","text":"hi"}`)}},
			{Content: &session.ResponseContent{Kind: session.ResponseContentReasoning, Parts: []session.ContentPart{{Text: new("thinking")}}}},
			{Call: &session.RequestedCall{ProviderCallID: "call-c", Name: "list", Arguments: []byte(`{}`)}},
		},
	}
}

// executor counts calls and delegates to optional functions; by default it
// prepares the requested name with empty arguments and returns text output.
type executor struct {
	prepares, executes int
	prepareIn          toolexec.PrepareInput
	executeIn          toolexec.ExecuteInput
	executeCtx         context.Context
	liveCtx            bool
	prepare            func(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error)
	execute            func(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error)
}

func (*executor) Classify(toolexec.ClassifyInput) toolexec.Concurrency {
	return toolexec.ConcurrencySerial
}

func (e *executor) Prepare(ctx context.Context, in toolexec.PrepareInput) (toolexec.Preparation, error) {
	e.prepares++
	e.prepareIn = in
	if e.prepare != nil {
		return e.prepare(ctx, in)
	}
	return toolexec.Preparation{Invocation: &session.ToolInvocation{Name: in.Call.Name(), Arguments: value.Map{}}}, nil
}

func (e *executor) Execute(ctx context.Context, in toolexec.ExecuteInput) (toolexec.Outcome, error) {
	e.executes++
	e.executeIn, e.executeCtx, e.liveCtx = in, ctx, ctx.Err() == nil
	if e.execute != nil {
		return e.execute(ctx, in)
	}
	return returned(session.ToolReturnSuccess, "ok"), nil
}

// preparing returns an executor whose Prepare returns p.
func preparing(p toolexec.Preparation) *executor {
	return &executor{prepare: func(context.Context, toolexec.PrepareInput) (toolexec.Preparation, error) { return p, nil }}
}

// executing returns an executor whose Execute returns out.
func executing(out toolexec.Outcome) *executor {
	return &executor{execute: func(context.Context, toolexec.ExecuteInput) (toolexec.Outcome, error) { return out, nil }}
}

// returned builds a complete one-part text outcome.
func returned(status session.ToolReturnStatus, text string) toolexec.Outcome {
	return toolexec.Outcome{Returned: &session.ToolReturned{Status: status, Output: textOutput(session.ToolCaptureComplete, text)}}
}

func textOutput(capture session.ToolCaptureState, text string) session.ToolOutput {
	return session.ToolOutput{Capture: capture, Parts: []session.ToolOutputPart{{Content: &session.ContentPart{Text: new(text)}}}}
}

func notInvoked(reason session.ToolNotInvokedReason) session.ToolDisposition {
	return session.ToolDisposition{NotInvoked: &session.ToolNotInvoked{Reason: reason}}
}

func indeterminate(reason session.ToolIndeterminateReason) session.ToolDisposition {
	return session.ToolDisposition{Indeterminate: &session.ToolIndeterminate{Reason: reason, Output: session.ToolOutput{Capture: session.ToolCaptureOmitted}}}
}

func stepInput(call session.RequestedCallID) toolexec.StepInput {
	return toolexec.StepInput{CallID: call, Limits: commitLimits()}
}

func newCall(t *testing.T, f *fixture, exec toolexec.Executor, in toolexec.StepInput) *toolexec.Call {
	t.Helper()
	c, err := toolexec.New(f.gate, exec, in)
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	return c
}

// stages records Observer.OnStage notifications.
type stages []toolexec.Stage

func (s *stages) observer() toolexec.Observer {
	return toolexec.Observer{OnStage: func(st toolexec.Stage) { *s = append(*s, st) }}
}

// invocationOf returns call's accepted invocation in s, if any.
func invocationOf(s session.Snapshot, call session.RequestedCallID) (session.ToolInvocationView, bool) {
	for r := range s.Records() {
		if v, ok := r.ToolInvocation(); ok && v.CallID() == call {
			return v, true
		}
	}
	return session.ToolInvocationView{}, false
}

// dispositionOf returns call's accepted disposition in s, if any.
func dispositionOf(s session.Snapshot, call session.RequestedCallID) (session.ToolDispositionView, bool) {
	for r := range s.Records() {
		if v, ok := r.ToolDisposition(); ok && v.CallID() == call {
			return v, true
		}
	}
	return session.ToolDispositionView{}, false
}

// requireDisposition checks that every snapshot retains want for call.
func requireDisposition(t *testing.T, snaps []session.Snapshot, call session.RequestedCallID, want session.ToolDisposition) {
	t.Helper()
	for _, s := range snaps {
		v, ok := dispositionOf(s, call)
		if !ok {
			t.Fatal("no accepted disposition")
		}
		got := v.MutableClone()
		got.RunID, got.RequestID, got.CallID = 0, 0, 0
		if !got.Equal(want) {
			t.Fatalf("accepted disposition = %+v, want %+v", got, want)
		}
	}
}

// requireInvocation checks that every snapshot retains want for call.
func requireInvocation(t *testing.T, snaps []session.Snapshot, call session.RequestedCallID, want session.ToolInvocation) {
	t.Helper()
	for _, s := range snaps {
		v, ok := invocationOf(s, call)
		if !ok {
			t.Fatal("no accepted invocation")
		}
		got := v.MutableClone()
		got.RunID, got.RequestID, got.CallID = 0, 0, 0
		if !got.Equal(want) {
			t.Fatalf("accepted invocation = %+v, want %+v", got, want)
		}
	}
}

// toolRecords counts accepted tool facts.
func toolRecords(s session.Snapshot) (invocations, dispositions int) {
	for r := range s.Records() {
		if _, ok := r.ToolInvocation(); ok {
			invocations++
		}
		if _, ok := r.ToolDisposition(); ok {
			dispositions++
		}
	}
	return invocations, dispositions
}

// bigText returns n bytes of a recognizable secret marker.
func bigText(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = "SECRET"[i%6]
	}
	return string(b)
}

// cancelCause is one operation-context cancellation cause and the reasons
// toolexec must record for calls it stops.
type cancelCause struct {
	name          string
	cause         error // passed to the CancelCauseFunc; nil means context.Canceled
	notInvoked    session.ToolNotInvokedReason
	indeterminate session.ToolIndeterminateReason
}

var errOtherCause = errors.New("other cancel cause")

func cancelCauses() []cancelCause {
	cancelled := func(name string, cause error) cancelCause {
		return cancelCause{name, cause, session.ToolNotInvokedCancelled, session.ToolIndeterminateCancelled}
	}
	interrupted := func(name string, cause error) cancelCause {
		return cancelCause{name, cause, session.ToolNotInvokedInterrupted, session.ToolIndeterminateExecutorLost}
	}
	return []cancelCause{
		interrupted("plain", nil),
		interrupted("deadline", context.DeadlineExceeded),
		interrupted("custom cause", errOtherCause),
		cancelled("cancelled", toolexec.ErrCancelled),
		cancelled("joined cancelled", errors.Join(errOtherCause, toolexec.ErrCancelled)),
	}
}

// requireCause checks that got is the cause c cancels with.
func (c cancelCause) requireCause(t *testing.T, got error) {
	t.Helper()
	want := c.cause
	if want == nil {
		want = context.Canceled
	}
	if got != want {
		t.Fatalf("context cause = %v, want %v", got, want)
	}
}

// requireCanceledErr checks that a driver returned opCtx's Err, never the cause.
func requireCanceledErr(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, context.Canceled) || errors.Is(err, toolexec.ErrCancelled) || errors.Is(err, errOtherCause) {
		t.Fatalf("err = %v, want context.Canceled only", err)
	}
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
