package modelexec_test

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
)

const (
	leaseDuration = 10 * time.Second
	renewInterval = 4 * time.Second
	commitTimeout = 5 * time.Second
	// testTimeout is a wall-clock safety net that fails a hung test; tests never
	// rely on it for ordering.
	testTimeout = 10 * time.Second
)

var errStorage = errors.New("injected storage failure")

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
// resource group.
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
}

type fixtureOptions struct {
	hold        bool
	noBinding   bool
	route       string
	retryWindow int64
}

type fixtureOption func(*fixtureOptions)

// withShutdownHold delays the gate's group-driven Shutdown until test cleanup.
func withShutdownHold(o *fixtureOptions) { o.hold = true }

// withoutBinding leaves the Session without a ModelBinding.
func withoutBinding(o *fixtureOptions) { o.noBinding = true }

// withBindingRoute sets the ModelBinding route (default "test").
func withBindingRoute(route string) fixtureOption { return func(o *fixtureOptions) { o.route = route } }

// withRetryWindow sets the History retry window.
func withRetryWindow(n int64) fixtureOption { return func(o *fixtureOptions) { o.retryWindow = n } }

func newFixture(t *testing.T, opts ...fixtureOption) *fixture {
	t.Helper()
	o := fixtureOptions{route: "test", retryWindow: 16}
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
		if o.noBinding {
			return nil
		}
		return b.ReplaceModelBinding(f.sid, session.ModelBinding{Route: o.route, APIFlavor: "test-api", Model: "test-model"})
	}); err != nil {
		t.Fatalf("setup Commit() = %v", err)
	}
	f.backend.appends.Store(0)
	return f
}

// commitLimits bound each History commit; the Interaction uses them too.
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

func (f *fixture) history() *history.History {
	limits := commitLimits()
	h, err := history.New(f.backend, history.Policy{CommitLimits: limits, RetryWindow: f.retryWindow, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2})
	if err != nil {
		panic(err)
	}
	return h
}

// sessionConfig samples a strictly increasing clock, so a resubmitted proposal
// with an unchanged reference proves its timestamp was not resampled.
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

// awaitClosed spins until the gate reports Shutdown. Safe off the test
// goroutine.
func (f *fixture) awaitClosed() error {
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

// stepInput returns a valid StepInput that starts a fresh run.
func stepInput() modelexec.StepInput {
	return modelexec.StepInput{Prepare: prepareRun, Limits: commitLimits()}
}

// invoker counts calls and delegates to fn, recording each request, whether
// its context was live during the call, and its emit callback.
type invoker struct {
	calls   int
	req     modelrequest.Request
	ctx     context.Context
	liveCtx bool
	emit    func(modelexec.Progress)
	fn      func(ctx context.Context, req modelrequest.Request) (modelexec.Outcome, error)
}

func (i *invoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	i.calls++
	i.req, i.ctx, i.liveCtx, i.emit = req, ctx, ctx.Err() == nil, emit
	return i.fn(ctx, req)
}

// streamer is an Invoker whose function receives emit.
type streamer func(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error)

func (s streamer) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	return s(ctx, req, emit)
}

// returning builds an invoker that returns out with a nil error.
func returning(out modelexec.Outcome) *invoker {
	return &invoker{fn: func(context.Context, modelrequest.Request) (modelexec.Outcome, error) { return out, nil }}
}

func newInteraction(t *testing.T, f *fixture, inv modelexec.Invoker, input modelexec.StepInput) *modelexec.Interaction {
	t.Helper()
	it, err := modelexec.New(f.gate, inv, input)
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	return it
}

// textResponse returns a normal one-item text response.
func textResponse(text string) *session.ModelResponse {
	return &session.ModelResponse{
		Terminal: session.ResponseTerminalNormal,
		Items:    []session.ResponseItem{{Content: &session.ResponseContent{Kind: session.ResponseContentOutput, Parts: []session.ContentPart{{Text: new(text)}}}}},
	}
}

// richResponse returns a response with content, calls, evidence and private
// data, so traversal covers nonempty siblings.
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

// longRoute is a maximal binding route whose defaulting pushes routelessUsage
// and unlabeledUsage over limits.
var longRoute = string(bigBytes(128))

// routelessUsage returns labeledUsage(16) without selected routes: within
// commitLimits as a standalone report, but over them once every bucket
// defaults to longRoute.
func routelessUsage() *session.UsageReport {
	r := labeledUsage(16)
	for i := range r.Buckets {
		r.Buckets[i].SelectedRoute = nil
	}
	return r
}

// unlabeledUsage returns an active report of 10 empty buckets: its payload
// commits alongside a response, but not once every bucket defaults to
// longRoute, which exceeds the commit's byte-string limit.
func unlabeledUsage() *session.UsageReport {
	return &session.UsageReport{State: session.UsageReportActive, Buckets: make([]session.UsageBucket, 10)}
}

// mixedRouteUsage returns an active report with one unlabeled bucket and one
// explicitly labeled "fallback".
func mixedRouteUsage() *session.UsageReport {
	return &session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{
		{SelectedModel: new("test-model"), Counters: session.UsageCounters{Input: new(int64(10))}},
		{SelectedRoute: new("fallback"), Counters: session.UsageCounters{Output: new(int64(5))}},
	}}
}

// withSelectedRoute returns a clone of r with nil bucket routes set to route.
func withSelectedRoute(r *session.UsageReport, route string) session.UsageReport {
	c := r.Clone()
	for i := range c.Buckets {
		if c.Buckets[i].SelectedRoute == nil {
			c.Buckets[i].SelectedRoute = new(route)
		}
	}
	return c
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

// records summarizes accepted kinds after the setup commit.
type records struct {
	requests, responses, failures, usages, ended, dispositions int
}

func countRecords(s session.Snapshot) records {
	var r records
	for v := range s.Records() {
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

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
