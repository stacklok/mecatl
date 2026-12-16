package server_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// replacingRunProvider refuses AcquireRun, and Reattach, with
// ErrExecutorReplacing while the matching counter is non-zero, counting down
// when positive.
type replacingRunProvider struct {
	nativeRunProvider
	refusals         atomic.Int64
	reattachRefusals atomic.Int64
	reattaches       atomic.Int64
	awaitHook        func(context.Context) error
	awaits           atomic.Int64
}

func countDown(n *atomic.Int64) bool {
	left := n.Load()
	if left > 0 {
		n.Add(-1)
	}
	return left != 0
}

func (p *replacingRunProvider) Reattach(
	ctx context.Context,
	req server.PlacementReattachRequest,
) (server.PlacementBinding, error) {
	p.reattaches.Add(1)
	if countDown(&p.reattachRefusals) {
		return server.PlacementBinding{}, server.ErrExecutorReplacing
	}
	return p.nativeRunProvider.Reattach(ctx, req)
}

func (p *replacingRunProvider) AcquireRun(
	ctx context.Context,
	req server.ExecutionRunRequest,
) (server.ExecutionRunHandle, error) {
	if countDown(&p.refusals) {
		p.acquires.Add(1)
		return nil, server.ErrExecutorReplacing
	}
	return p.nativeRunProvider.AcquireRun(ctx, req)
}

func (p *replacingRunProvider) AwaitExecutor(
	ctx context.Context,
	req server.ExecutorAwaitRequest,
) error {
	p.awaits.Add(1)
	if req.Ref != p.ref || req.BindingID == "" {
		return errors.New("unexpected await request")
	}
	if p.awaitHook != nil {
		return p.awaitHook(ctx)
	}
	return nil
}

func newReplacingRunProvider() *replacingRunProvider {
	return &replacingRunProvider{nativeRunProvider: nativeRunProvider{ref: replacingRef}}
}

var replacingRef = session.EnvironmentRef{
	Kind:     session.EnvironmentKind("kubernetes"),
	ID:       "env",
	Revision: "rev",
}

func replacingService(
	t *testing.T,
	access server.ExecutionAccess,
	provider server.PlacementProvider,
	store *memstore.Store,
	llm *mockllm.Provider,
	tools ...tool.Tool,
) *server.Service {
	t.Helper()
	cat := tool.NewCatalog()
	cat.MustRegister(agent.NewPresentPlanTool())
	for _, tl := range tools {
		cat.MustRegister(tl)
	}
	engine := agent.NewEngine(agent.Deps{
		LLM: llm, Catalog: cat, Policy: permpolicy.NewPolicy(allowRules(), nil),
		Model: "test-model", Interactive: true, Store: store,
	})
	svc, err := newPlacementTestService(server.Config{
		Engine: engine, Store: store, EventLog: memstore.NewEventLog(),
		PlacementProvider: provider, PlacementScope: "test", ExecutionAccess: access,
		SharedEngineRoot: "/native", DefaultLimits: session.Limits{MaxTurns: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	return svc
}

func replacingSession(t *testing.T, store *memstore.Store, id session.SessionID) *session.Session {
	t.Helper()
	sess := session.New(id, session.ModeDefault, replacingRef, session.Limits{MaxTurns: 2},
		time.Unix(1, 0))
	if err := store.Save(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

// gatedAwait blocks AwaitExecutor until gate closes, signalling entered.
func gatedAwait(entered chan<- struct{}, gate <-chan struct{}) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type runResult struct {
	run *agent.Run
	err error
}

func startPrompt(ctx context.Context, svc *server.Service, id session.SessionID) <-chan runResult {
	done := make(chan runResult, 1)
	go func() {
		run, err := svc.StartRunContent(ctx, id, "hello", nil)
		done <- runResult{run: run, err: err}
	}()
	return done
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen", what)
		panic("unreachable")
	}
}

func promptly(t *testing.T, what string, call func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatalf("%s blocked while a prompt waited for its executor", what)
		return nil
	}
}

func finish(t *testing.T, svc *server.Service, id session.SessionID, r runResult) {
	t.Helper()
	if r.err != nil {
		t.Fatal(r.err)
	}
	for range r.run.Events() {
	}
	svc.FinishRun(id, r.run)
}

func TestPromptWaitsForExecutorReplacementWithoutSessionLock(t *testing.T) {
	provider := newReplacingRunProvider()
	provider.refusals.Store(2)
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	provider.awaitHook = gatedAwait(entered, gate)
	store := memstore.New()
	svc := replacingService(t, provider, provider, store, mockllm.New(mockllm.TextTurn("hi")))
	sess := replacingSession(t, store, "replacing-prompt")

	done := startPrompt(t.Context(), svc, sess.ID)
	receive(t, entered, "executor wait")
	if _, ok := svc.LookupRun(sess.ID); ok {
		t.Fatal("a prompt waiting for its executor registered a run")
	}
	err := promptly(t, "RenameSession", func() error {
		_, err := svc.RenameSession(t.Context(), sess.ID, "renamed")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = promptly(t, "LoadSession", func() error {
		_, err := svc.LoadSession(t.Context(), sess.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	close(gate)
	finish(t, svc, sess.ID, receive(t, done, "prompt start"))
	if provider.acquires.Load() != 3 || provider.awaits.Load() != 2 {
		t.Fatalf("acquires=%d awaits=%d, want 3/2", provider.acquires.Load(),
			provider.awaits.Load())
	}
}

func TestPromptWaitsWhenReattachReportsReplacing(t *testing.T) {
	provider := newReplacingRunProvider()
	provider.reattachRefusals.Store(2)
	store := memstore.New()
	svc := replacingService(t, provider, provider, store, mockllm.New(mockllm.TextTurn("hi")))
	sess := replacingSession(t, store, "replacing-reattach")

	finish(t, svc, sess.ID, receive(t, startPrompt(t.Context(), svc, sess.ID), "prompt start"))
	if provider.reattaches.Load() != 3 || provider.awaits.Load() != 2 ||
		provider.acquires.Load() != 1 {
		t.Fatalf("reattaches=%d awaits=%d acquires=%d, want 3/2/1", provider.reattaches.Load(),
			provider.awaits.Load(), provider.acquires.Load())
	}
}

func TestSessionTeardownDuringExecutorWait(t *testing.T) {
	teardowns := map[string]func(*server.Service, session.SessionID) error{
		"end": func(svc *server.Service, id session.SessionID) error {
			return svc.EndSession(context.Background(), id)
		},
		"delete": func(svc *server.Service, id session.SessionID) error {
			return svc.DeleteSession(context.Background(), id)
		},
	}
	for name, teardown := range teardowns {
		t.Run(name, func(t *testing.T) {
			provider := newReplacingRunProvider()
			provider.refusals.Store(-1)
			entered, gate := make(chan struct{}, 1), make(chan struct{})
			provider.awaitHook = gatedAwait(entered, gate)
			store := memstore.New()
			svc := replacingService(t, provider, provider, store, mockllm.New())
			svc.SetExecutorWaitForTest(time.Second)
			sess := replacingSession(t, store, session.SessionID("replacing-"+name))

			done := startPrompt(t.Context(), svc, sess.ID)
			receive(t, entered, "executor wait")
			_ = promptly(t, name, func() error { return teardown(svc, sess.ID) })
			close(gate)
			if r := receive(t, done, "prompt end"); r.err == nil {
				t.Fatal("prompt started while the executor was still being replaced")
			}
		})
	}
}

func TestPromptExecutorWaitEnds(t *testing.T) {
	cases := map[string]struct {
		hook        func(*server.Service, context.CancelFunc) func(context.Context) error
		wait        time.Duration
		want        error
		maxAcquires int64
	}{
		"deadline": {
			wait:        500 * time.Millisecond,
			maxAcquires: 10,
			hook: func(*server.Service, context.CancelFunc) func(context.Context) error {
				return nil
			},
			want: server.ErrPlacementUnavailable,
		},
		"caller cancellation": {
			wait: time.Minute,
			hook: func(_ *server.Service, cancel context.CancelFunc) func(context.Context) error {
				return func(ctx context.Context) error {
					cancel()
					<-ctx.Done()
					return ctx.Err()
				}
			},
			want: server.ErrPlacementUnavailable,
		},
		"drain": {
			wait: time.Minute,
			hook: func(svc *server.Service, _ context.CancelFunc) func(context.Context) error {
				return func(ctx context.Context) error {
					go svc.Drain()
					<-ctx.Done()
					return ctx.Err()
				}
			},
			want: server.ErrUnavailable,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			provider := newReplacingRunProvider()
			provider.refusals.Store(-1)
			store := memstore.New()
			svc := replacingService(t, provider, provider, store, mockllm.New())
			svc.SetExecutorWaitForTest(tc.wait)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			provider.awaitHook = tc.hook(svc, cancel)
			sess := replacingSession(t, store, "replacing-ends")

			start := time.Now()
			r := receive(t, startPrompt(ctx, svc, sess.ID), "prompt end")
			if !errors.Is(r.err, tc.want) || time.Since(start) > 3*time.Second {
				t.Fatalf("err=%v after %v, want %v", r.err, time.Since(start), tc.want)
			}
			if provider.awaits.Load() == 0 {
				t.Fatal("prompt did not wait for its executor")
			}
			if tc.maxAcquires > 0 && provider.acquires.Load() > tc.maxAcquires {
				t.Fatalf("acquires=%d, want a backoff between re-entries", provider.acquires.Load())
			}
		})
	}
}

func TestOtherUnavailabilityFailsFast(t *testing.T) {
	provider := newReplacingRunProvider()
	provider.acquireErr = server.ErrPlacementUnavailable
	store := memstore.New()
	svc := replacingService(t, provider, provider, store, mockllm.New())
	sess := replacingSession(t, store, "replacing-other")
	r := receive(t, startPrompt(t.Context(), svc, sess.ID), "prompt end")
	if !errors.Is(r.err, server.ErrPlacementUnavailable) ||
		errors.Is(r.err, server.ErrExecutorReplacing) || provider.awaits.Load() != 0 {
		t.Fatalf("err=%v awaits=%d, want unavailable without a wait", r.err, provider.awaits.Load())
	}
}

func TestExecutorReplacingFailsFastWithoutAwaiter(t *testing.T) {
	provider := &nativeRunProvider{ref: replacingRef, acquireErr: server.ErrExecutorReplacing}
	store := memstore.New()
	svc := replacingService(t, provider, provider, store, mockllm.New())
	sess := replacingSession(t, store, "replacing-no-awaiter")
	r := receive(t, startPrompt(t.Context(), svc, sess.ID), "prompt end")
	if !errors.Is(r.err, server.ErrExecutorReplacing) || provider.acquires.Load() != 1 {
		t.Fatalf("err=%v acquires=%d, want one executor_replacing", r.err, provider.acquires.Load())
	}
}

func TestNonRunPathReturnsExecutorReplacing(t *testing.T) {
	provider := newReplacingRunProvider()
	provider.reattachRefusals.Store(-1)
	store := memstore.New()
	svc := replacingService(t, provider, provider, store, mockllm.New())
	sess := replacingSession(t, store, "replacing-compact")
	start := time.Now()
	_, err := svc.CompactSession(t.Context(), sess.ID, nil)
	if !errors.Is(err, server.ErrExecutorReplacing) || provider.awaits.Load() != 0 ||
		time.Since(start) > time.Second {
		t.Fatalf("err=%v awaits=%d after %v", err, provider.awaits.Load(), time.Since(start))
	}
}

// awaitingAskVisible fails the test unless the durable ask is still pending
// while the resolution waits for the executor.
func awaitingAskVisible(
	t *testing.T,
	store *memstore.Store,
	id session.SessionID,
	askID string,
) func(context.Context) error {
	return func(ctx context.Context) error {
		got, err := store.Load(ctx, id)
		if err != nil {
			return err
		}
		pending, ok := got.PendingAsk()
		if got.State != session.StateAwaiting || !ok || pending.AskID != askID {
			t.Errorf("ask not pending during the wait: state=%q pending=%+v", got.State, pending)
		}
		return nil
	}
}

func TestResolveRunAskReentersAfterExecutorReplacement(t *testing.T) {
	provider := &replacingRunProvider{
		nativeRunProvider: nativeRunProvider{ref: replacingRef, released: make(chan struct{}, 1)},
	}
	provider.refusals.Store(1)
	store := memstore.New()
	parked, ask := makePersistedControlSession(t, "replacing-resolve")
	parked.EnvironmentRef = replacingRef
	if err := store.Save(t.Context(), parked); err != nil {
		t.Fatal(err)
	}
	provider.awaitHook = awaitingAskVisible(t, store, parked.ID, ask.AskID)
	var ran atomic.Int64
	svc := replacingService(t, provider, provider, store, mockllm.New(), &writeAskTool{ran: &ran})

	ack, err := svc.ResolveRunAsk(
		t.Context(),
		parked.ID,
		parked.RunID(),
		ask.AskID,
		session.VerdictAllowOnce,
	)
	if err != nil || ack.RunID != parked.RunID() || ack.AskID != ask.AskID {
		t.Fatalf("ack=%+v err=%v", ack, err)
	}
	receive(t, provider.released, "claim release")
	if ran.Load() != 1 || provider.acquires.Load() != 2 || provider.awaits.Load() != 1 {
		t.Fatalf("executions=%d acquires=%d awaits=%d", ran.Load(), provider.acquires.Load(),
			provider.awaits.Load())
	}
}

func TestApproveRunReentersAfterExecutorReplacement(t *testing.T) {
	provider := newReplacingRunProvider()
	provider.refusals.Store(2)
	store := memstore.New()
	parked, ask := makePersistedControlSession(t, "replacing-approve")
	parked.EnvironmentRef = replacingRef
	if err := store.Save(t.Context(), parked); err != nil {
		t.Fatal(err)
	}
	provider.awaitHook = awaitingAskVisible(t, store, parked.ID, ask.AskID)
	var ran atomic.Int64
	svc := replacingService(t, provider, provider, store, mockllm.New(), &writeAskTool{ran: &ran})

	run, err := svc.ApproveRun(t.Context(), parked.ID, ask.AskID, session.VerdictAllowOnce, "")
	if err != nil || run == nil || run.RunID() != parked.RunID() {
		t.Fatalf("run=%v err=%v", run, err)
	}
	finish(t, svc, parked.ID, runResult{run: run})
	if ran.Load() != 1 || provider.acquires.Load() != 3 || provider.awaits.Load() != 2 {
		t.Fatalf("executions=%d acquires=%d awaits=%d", ran.Load(), provider.acquires.Load(),
			provider.awaits.Load())
	}
}

func TestResolvePlanAskReentersAfterExecutorReplacement(t *testing.T) {
	provider := newReplacingRunProvider()
	provider.refusals.Store(1)
	store := memstore.New()
	parked := makePlanControlSession(t, "replacing-plan")
	parked.EnvironmentRef = replacingRef
	if err := store.Save(t.Context(), parked); err != nil {
		t.Fatal(err)
	}
	provider.awaitHook = awaitingAskVisible(t, store, parked.ID, "plan-ask")
	llm := mockllm.New(mockllm.TextTurn("executed"))
	svc := replacingService(t, provider, provider, store, llm)

	ack, err := svc.ResolvePlanAsk(
		t.Context(),
		parked.ID,
		parked.RunID(),
		"plan-ask",
		session.VerdictAllowOnce,
	)
	if err != nil || ack.RunID != parked.RunID() {
		t.Fatalf("ack=%+v err=%v", ack, err)
	}
	waitExactPlanProceed(t, svc, parked.ID, parked.RunID(), session.ModeDefault, llm, 1)
	if provider.acquires.Load() != 3 || provider.awaits.Load() != 1 {
		t.Fatalf("acquires=%d awaits=%d", provider.acquires.Load(), provider.awaits.Load())
	}
}

// parkedPlanContinuation resolves a parked plan ask and returns once the plan
// run has recorded its result, before its continuation starts.
func parkedPlanContinuation(
	t *testing.T,
	provider *replacingRunProvider,
	llm *mockllm.Provider,
	id session.SessionID,
	configure ...func(*server.Config),
) (*server.Service, *session.Session, *blockingPlanResultLog) {
	t.Helper()
	store := memstore.New()
	parked := makePlanControlSession(t, id)
	parked.EnvironmentRef = replacingRef
	if err := store.Save(t.Context(), parked); err != nil {
		t.Fatal(err)
	}
	log := &blockingPlanResultLog{
		serverLog: memstore.NewEventLog(),
		seen:      make(chan struct{}),
		release:   make(chan struct{}),
	}
	cat := tool.NewCatalog()
	cat.MustRegister(agent.NewPresentPlanTool())
	engine := agent.NewEngine(agent.Deps{
		LLM: llm, Catalog: cat, Policy: permpolicy.NewPolicy(allowRules(), nil),
		Model: "test-model", Interactive: true, Store: store,
	})
	cfg := server.Config{
		Engine: engine, Store: store, EventLog: log, PlacementProvider: provider,
		PlacementScope: "test", ExecutionAccess: provider, SharedEngineRoot: "/native",
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	svc, err := newPlacementTestService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	_, err = svc.ResolvePlanAsk(
		t.Context(),
		parked.ID,
		parked.RunID(),
		"plan-ask",
		session.VerdictAllowOnce,
	)
	if err != nil {
		t.Fatal(err)
	}
	receive(t, log.seen, "plan result")
	return svc, parked, log
}

func TestPlanContinuationReentersAfterExecutorReplacement(t *testing.T) {
	provider := newReplacingRunProvider()
	llm := mockllm.New(mockllm.TextTurn("executed"))
	svc, parked, log := parkedPlanContinuation(t, provider, llm, "replacing-continuation")
	renamed := make(chan error, 1)
	provider.acquireHook = func() {
		go func() {
			_, err := svc.RenameSession(context.Background(), parked.ID, "renamed")
			renamed <- err
		}()
		select {
		case <-renamed:
			t.Error("the re-entered continuation acquired its run without the entry lock")
		case <-time.After(100 * time.Millisecond):
		}
	}
	provider.refusals.Store(1)
	close(log.release)
	waitExactPlanProceed(t, svc, parked.ID, parked.RunID(), session.ModeDefault, llm, 1)
	receive(t, renamed, "rename")
	if provider.acquires.Load() != 3 || provider.awaits.Load() != 1 {
		t.Fatalf("acquires=%d awaits=%d", provider.acquires.Load(), provider.awaits.Load())
	}
}

func TestPromptDuringPlanContinuationWaitSupersedesIt(t *testing.T) {
	provider := newReplacingRunProvider()
	llm := mockllm.New(mockllm.TextTurn("competitor"))
	svc, parked, log := parkedPlanContinuation(t, provider, llm, "replacing-superseded")
	live, unsubscribe, err := svc.Subscribe(t.Context(), parked.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	provider.awaitHook = gatedAwait(entered, gate)
	provider.refusals.Store(1)
	close(log.release)
	receive(t, entered, "continuation wait")
	finish(t, svc, parked.ID, receive(t, startPrompt(t.Context(), svc, parked.ID), "prompt"))
	close(gate)
	for ev := receive(t, live, "event"); ev.Type != session.EvPlanContinuationFailed; {
		ev = receive(t, live, "continuation failure")
	}
	if llm.Calls() != 1 || provider.acquires.Load() != 3 {
		t.Fatalf("model calls=%d acquires=%d", llm.Calls(), provider.acquires.Load())
	}
}

func TestRetryFailedRunReentersAfterExecutorReplacement(t *testing.T) {
	provider := newReplacingRunProvider()
	store := memstore.New()
	retryable := &retryFailure{session.RetryDispositionRetryable, session.StreamProgressPrecommit}
	llm := mockllm.New(mockllm.ErrorTurn(retryable), mockllm.TextTurn("recovered"))
	svc := replacingService(t, provider, provider, store, llm)
	sess := replacingSession(t, store, "replacing-retry")
	failed := receive(t, startPrompt(t.Context(), svc, sess.ID), "failed prompt")
	if failed.err != nil {
		t.Fatal(failed.err)
	}
	for range failed.run.Events() {
	}
	svc.Persist(t.Context(), sess.ID)
	svc.FinishRun(sess.ID, failed.run)

	provider.refusals.Store(1)
	run, err := svc.RetryFailedRun(t.Context(), sess.ID)
	finish(t, svc, sess.ID, runResult{run: run, err: err})
	if provider.acquires.Load() != 3 || provider.awaits.Load() != 1 || llm.Calls() != 2 {
		t.Fatalf("acquires=%d awaits=%d model calls=%d", provider.acquires.Load(),
			provider.awaits.Load(), llm.Calls())
	}
}

func TestScheduledRunListsOnceAfterExecutorReplacement(t *testing.T) {
	provider := newReplacingRunProvider()
	provider.refusals.Store(1)
	mcpBroker := newScheduledBroker()
	mcpBroker.missing = []string{"calendar.list_events"}
	broker := newRecordingBroker()
	llm := mockllm.New(mockllm.TextTurn("done"))
	svc, _ := newScheduledCatalogueService(
		t,
		grantingBroker{recordingBroker: broker},
		mcpBroker,
		llm,
		func(cfg *server.Config) {
			cfg.PlacementProvider, cfg.PlacementScope = provider, "test"
			cfg.ExecutionAccess, cfg.SharedEngineRoot = provider, "/native"
		},
	)
	beginScheduledRun(t, svc, "fire-replacing", setUpNightly(t), false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-replacing")
	run, err := svc.StartScheduledRunContent(t.Context(), sess.ID, "summarize", nil)
	finish(t, svc, sess.ID, runResult{run: run, err: err})
	if n := len(mcpBroker.runListings()); n != 1 || provider.acquires.Load() != 2 {
		t.Fatalf("listings=%d acquires=%d, want 1/2", n, provider.acquires.Load())
	}
	assertRunReports(t, broker, identitybroker.ReportScheduleRunRequest{
		Stage:        identitybroker.ScheduleRunListing,
		MissingTools: []string{"calendar.list_events"},
	})
}

func TestPlanModeDuringPlanContinuationWaitSupersedesIt(t *testing.T) {
	provider := newReplacingRunProvider()
	llm := mockllm.New(mockllm.TextTurn("executed"))
	svc, parked, log := parkedPlanContinuation(t, provider, llm, "replacing-plan-mode")
	live, unsubscribe, err := svc.Subscribe(t.Context(), parked.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	provider.awaitHook = gatedAwait(entered, gate)
	provider.refusals.Store(1)
	close(log.release)
	receive(t, entered, "continuation wait")
	err = promptly(t, "SetMode", func() error {
		_, err := svc.SetMode(context.Background(), parked.ID, session.ModePlan)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	close(gate)
	for ev := receive(t, live, "event"); ev.Type != session.EvPlanContinuationFailed; {
		ev = receive(t, live, "continuation failure")
	}
	if _, ok := svc.LookupRun(parked.ID); ok || llm.Calls() != 0 ||
		provider.acquires.Load() != 2 {
		t.Fatalf("run live=%v model calls=%d acquires=%d", ok, llm.Calls(),
			provider.acquires.Load())
	}
}
