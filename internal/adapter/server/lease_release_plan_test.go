package server_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/memlease"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// planGateProvider answers its first free turns at once and holds every later
// turn (the proceed run's) open until release is closed, so a test can look at the lease
// while the proceed run exists but has not finished.
type planGateProvider struct {
	free    int32
	inner   *mockllm.Provider
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newPlanGateProvider(free int32, turns ...mockllm.Turn) *planGateProvider {
	return &planGateProvider{free: free, inner: mockllm.New(turns...), entered: make(chan struct{}), release: make(chan struct{})}
}

func (p *planGateProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	if p.calls.Add(1) > p.free {
		p.once.Do(func() { close(p.entered) })
		select {
		case <-p.release:
		case <-ctx.Done():
		}
	}
	return p.inner.Stream(ctx, req)
}

func (*planGateProvider) Capabilities() port.ProviderCapabilities { return port.ProviderCapabilities{} }

type planReplica struct {
	store *memstore.Store
	svc   *server.Service
	lease *idleLease
	log   port.EventLog
}

type planOptions struct {
	// headless builds the engine and service the way a headless deployment with
	// plan auto-approve does.
	headless bool
	mutate   func(*server.Config)
}

// newPlanReplica builds one service with LeaseReleaseWhenIdle on, a plan-capable
// engine and a lease that records its calls.
func newPlanReplica(t *testing.T, llm port.LLMProvider, o planOptions) *planReplica {
	t.Helper()
	clock := newIdleClock()
	store := memstore.New()
	events := memstore.NewEventLog()
	lease := newIdleLease(memlease.New(clock, time.Hour))
	cat := tool.NewCatalog()
	cat.MustRegister(agent.NewPresentPlanTool())
	eng := agent.NewEngine(agent.Deps{
		LLM: llm, Catalog: cat, Policy: permpolicy.NewPolicy(allowRules(), nil), Model: "test-model",
		Interactive: !o.headless, PlanModeAutoApprove: o.headless, Store: store,
	})
	cfg := server.Config{
		Engine: eng, Store: store, EventLog: events,
		SessionLease: lease, LeaseOwner: "plan-replica", LeaseTTL: time.Hour, LeaseRenewInterval: 30 * time.Minute,
		Now: clock.Now, LeaseReleaseWhenIdle: true, PlanModeAutoApprove: o.headless,
	}
	if o.mutate != nil {
		o.mutate(&cfg)
	}
	svc, err := newPlacementTestService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	return &planReplica{store: store, svc: svc, lease: lease, log: events}
}

// refuseDefaultMode makes the server refuse the default mode a plan approval
// switches the session to, so the proceed run cannot start.
func refuseDefaultMode(cfg *server.Config) {
	cfg.MaxAllowedMode = session.ModePlan
	cfg.DefaultMode = session.ModePlan
}

func planFailureEvents(t *testing.T, log port.EventLog, id session.SessionID) int {
	t.Helper()
	n := 0
	for ev, err := range log.Read(context.Background(), id) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == session.EvPlanContinuationFailed {
			n++
		}
	}
	return n
}

// startPlanRun starts a plan run and returns it parked at its plan ask. With
// exact set the server owns the plan continuation; without it the client does.
func startPlanRun(t *testing.T, r *planReplica, exact bool) (session.SessionID, *agent.Run, string) {
	t.Helper()
	sess, err := r.svc.CreateSession(t.Context(), session.ModePlan, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	start := r.svc.StartRunContent
	if exact {
		start = r.svc.StartInteractiveRunContentWithPlanContinuation
	}
	run, err := start(context.Background(), sess.ID, "make a plan", nil)
	if err != nil {
		t.Fatal(err)
	}
	askID, _ := awaitLivePlanAsk(t, run, "c1", "one")
	r.svc.Persist(t.Context(), sess.ID)
	return sess.ID, run, askID
}

func parkedPlanSession(t *testing.T, r *planReplica, id session.SessionID) *session.Session {
	t.Helper()
	// A durable approval: the run that parked it has settled and is gone.
	parked := makePlanControlSession(t, id)
	if err := r.store.Save(t.Context(), parked); err != nil {
		t.Fatal(err)
	}
	return parked
}

func waitPlanReleases(t *testing.T, r *planReplica, want int) {
	t.Helper()
	waitIdleReleases(t, r.lease, want)
}

// TestLeaseReleaseWhenIdleKeepsLeaseAcrossPlanContinuation: an accepted plan approval
// is two runs for one turn. The lease is not released between them, so another
// replica cannot win it and fail the proceed run; the proceed run's own settle
// releases.
func TestLeaseReleaseWhenIdleKeepsLeaseAcrossPlanContinuation(t *testing.T) {
	llm := newPlanGateProvider(1, mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)), mockllm.TextTurn("executed"))
	r := newPlanReplica(t, llm, planOptions{})
	id, run, askID := startPlanRun(t, r, true)

	if _, err := r.svc.ResolvePlanAsk(t.Context(), id, run.RunID(), askID, session.VerdictAllowOnce); err != nil {
		t.Fatal(err)
	}
	if evs := drainApprovedEvents(t, run.Events()); !hasResultWithStop(evs, session.StopPlanApproved) {
		t.Fatalf("plan run stops = %v, want plan_approved", stopReasonsOf(evs))
	}
	r.svc.FinishRun(id, run)

	// The proceed run is now at the model: the plan run has ended and the
	// proceed run has started.
	waitForSignal(t, llm.entered, "the proceed run to reach the model")
	if _, releases, _ := r.lease.counts(); releases != 0 {
		t.Fatalf("lease released %d times between the plan run and the proceed run, want 0", releases)
	}
	if r.lease.free(t, id) {
		t.Fatal("another replica could take the lease between the plan run and the proceed run")
	}

	close(llm.release)
	waitPlanReleases(t, r, 1)
	if !r.lease.free(t, id) {
		t.Fatal("lease still held after the proceed run settled")
	}
	if n := planFailureEvents(t, r.log, id); n != 0 {
		t.Fatalf("plan.continuation_failed events = %d, want 0", n)
	}
	got, err := r.svc.GetSession(t.Context(), id)
	if err != nil || got.State != session.StateCompleted || got.Mode != session.ModeDefault {
		t.Fatalf("session after the proceed run = %v %v, %v", got.State, got.Mode, err)
	}
}

// TestLeaseReleaseWhenIdleReleasesPlanRunWithoutReservedContinuation: a plan run that
// is denied, cancelled or fails has no reserved continuation, so it leaves through
// FinishRun, which releases. (The branch of finishExactPlanRun for a reserved
// continuation that ends at another stop is covered by the internal test next to
// the authorization ones.)
func TestLeaseReleaseWhenIdleReleasesPlanRunWithoutReservedContinuation(t *testing.T) {
	t.Run("denied", func(t *testing.T) {
		llm := mockllm.New(mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)))
		r := newPlanReplica(t, llm, planOptions{})
		id, run, askID := startPlanRun(t, r, true)
		if _, err := r.svc.ResolvePlanAsk(t.Context(), id, run.RunID(), askID, session.VerdictDeny); err != nil {
			t.Fatal(err)
		}
		if evs := drainApprovedEvents(t, run.Events()); !hasResultWithStop(evs, session.StopPlanIterate) {
			t.Fatalf("denied plan stops = %v, want plan_iterate", stopReasonsOf(evs))
		}
		r.svc.FinishRun(id, run)
		assertPlanReleased(t, r, id)
	})
	t.Run("cancelled", func(t *testing.T) {
		llm := mockllm.New(mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)))
		r := newPlanReplica(t, llm, planOptions{})
		id, run, _ := startPlanRun(t, r, true)
		run.Cancel()
		drainApprovedEvents(t, run.Events())
		r.svc.FinishRun(id, run)
		assertPlanReleased(t, r, id)
	})
	t.Run("failed", func(t *testing.T) {
		llm := mockllm.New(mockllm.ErrorTurn(errors.New("provider down")))
		r := newPlanReplica(t, llm, planOptions{})
		sess, err := r.svc.CreateSession(t.Context(), session.ModePlan, session.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		run, err := r.svc.StartInteractiveRunContentWithPlanContinuation(context.Background(), sess.ID, "make a plan", nil)
		if err != nil {
			t.Fatal(err)
		}
		if evs := drainApprovedEvents(t, run.Events()); !hasResultWithStop(evs, session.StopError) {
			t.Fatalf("failed plan stops = %v, want error", stopReasonsOf(evs))
		}
		r.svc.FinishRun(sess.ID, run)
		assertPlanReleased(t, r, sess.ID)
		if n := planFailureEvents(t, r.log, sess.ID); n != 0 {
			t.Fatalf("plan.continuation_failed events = %d, want 0", n)
		}
	})
}

// TestLeaseReleaseWhenIdleReleasesWhenPlanContinuationFailsToStart: when the proceed
// run cannot start, nothing is left to release the lease the plan run kept, so
// the failure does.
func TestLeaseReleaseWhenIdleReleasesWhenPlanContinuationFailsToStart(t *testing.T) {
	llm := mockllm.New(mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)), mockllm.TextTurn("never runs"))
	r := newPlanReplica(t, llm, planOptions{mutate: refuseDefaultMode})
	id, run, askID := startPlanRun(t, r, true)
	if _, err := r.svc.ResolvePlanAsk(t.Context(), id, run.RunID(), askID, session.VerdictAllowOnce); err != nil {
		t.Fatal(err)
	}
	drainApprovedEvents(t, run.Events())
	r.svc.FinishRun(id, run)

	if !eventually(5*time.Second, func() bool { return planFailureEvents(t, r.log, id) == 1 }) {
		t.Fatal("the continuation did not fail to start; the scenario no longer exercises a failed start")
	}
	waitPlanReleases(t, r, 1)
	if !r.lease.free(t, id) {
		t.Fatal("lease still held after the continuation failed to start")
	}
}

func assertPlanReleased(t *testing.T, r *planReplica, id session.SessionID) {
	t.Helper()
	waitPlanReleases(t, r, 1)
	if !r.lease.free(t, id) {
		t.Fatal("lease still held after the plan run settled")
	}
}

// TestLeaseReleaseWhenIdleClientDrivenPlanApprovalReleases: a plan approval that the
// client continues with its own prompt (the run is not server-owned) releases
// like any other run, so that prompt can be served by any replica.
func TestLeaseReleaseWhenIdleClientDrivenPlanApprovalReleases(t *testing.T) {
	llm := mockllm.New(mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)), mockllm.TextTurn("executed"))
	r := newPlanReplica(t, llm, planOptions{})
	id, run, askID := startPlanRun(t, r, false)
	if _, err := r.svc.ApproveRun(t.Context(), id, askID, session.VerdictAllowOnce, run.RunID()); err != nil {
		t.Fatal(err)
	}
	if evs := drainApprovedEvents(t, run.Events()); !hasResultWithStop(evs, session.StopPlanApproved) {
		t.Fatalf("plan run stops = %v, want plan_approved", stopReasonsOf(evs))
	}
	r.svc.FinishRun(id, run)
	assertPlanReleased(t, r, id)
}

// TestLeaseReleaseWhenIdleKeepsLeaseWhileAutoApproveContinuationPending: a plan run
// that settles at plan_approved while a headless auto-approve continuation is
// pending keeps the lease for it, whichever of the settle and the continuation's
// start comes first, and releases it when the hold ends with no proceed run.
// The hold is taken by hand to fix the order.
func TestLeaseReleaseWhenIdleKeepsLeaseWhileAutoApproveContinuationPending(t *testing.T) {
	llm := mockllm.New(mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)), mockllm.TextTurn("executed"))
	r := newPlanReplica(t, llm, planOptions{})
	id, run, askID := startPlanRun(t, r, false)
	endHold := r.svc.HoldLeaseForTest(id)
	defer endHold()
	if _, err := r.svc.ApproveRun(t.Context(), id, askID, session.VerdictAllowOnce, run.RunID()); err != nil {
		t.Fatal(err)
	}
	if evs := drainApprovedEvents(t, run.Events()); !hasResultWithStop(evs, session.StopPlanApproved) {
		t.Fatalf("plan run stops = %v, want plan_approved", stopReasonsOf(evs))
	}
	r.svc.FinishRun(id, run)
	if _, releases, _ := r.lease.counts(); releases != 0 || r.lease.free(t, id) {
		t.Fatalf("the plan run released the lease (releases=%d) with an auto-approve continuation pending", releases)
	}
	endHold()
	assertPlanReleased(t, r, id)
}

// TestLeaseReleaseWhenIdleLegacyApprovePlan: the ApprovePlan RPC runs the resumed plan
// run and then starts the proceed run itself.
func TestLeaseReleaseWhenIdleLegacyApprovePlan(t *testing.T) {
	t.Run("keeps the lease across the two runs", func(t *testing.T) {
		llm := newPlanGateProvider(0, mockllm.TextTurn("executed"))
		r := newPlanReplica(t, llm, planOptions{})
		parked := parkedPlanSession(t, r, "legacy-approve-plan")

		events, err := r.svc.ApprovePlan(t.Context(), parked.ID, session.ModeDefault, "")
		if err != nil {
			t.Fatal(err)
		}
		waitForSignal(t, llm.entered, "the proceed run to reach the model")
		if _, releases, _ := r.lease.counts(); releases != 0 {
			t.Fatalf("lease released between the resumed plan run and the proceed run: releases = %d, want 0", releases)
		}
		if r.lease.free(t, parked.ID) {
			t.Fatal("another replica could take the lease between the two runs of ApprovePlan")
		}
		close(llm.release)
		evs := drainApprovedEvents(t, events)
		if !hasResultWithStop(evs, session.StopPlanApproved) || !hasResultWithStop(evs, session.StopEndTurn) {
			t.Fatalf("ApprovePlan stops = %v, want plan_approved then end_turn", stopReasonsOf(evs))
		}
		assertPlanReleased(t, r, parked.ID)
	})
	t.Run("deny starts no proceed run and releases", func(t *testing.T) {
		llm := mockllm.New(mockllm.TextTurn("never runs"))
		r := newPlanReplica(t, llm, planOptions{})
		parked := parkedPlanSession(t, r, "legacy-approve-deny")
		events, err := r.svc.ApprovePlan(t.Context(), parked.ID, session.ModePlan, "")
		if err != nil {
			t.Fatal(err)
		}
		if evs := drainApprovedEvents(t, events); !hasResultWithStop(evs, session.StopPlanIterate) {
			t.Fatalf("denied ApprovePlan stops = %v, want plan_iterate", stopReasonsOf(evs))
		}
		assertPlanReleased(t, r, parked.ID)
		if llm.Calls() != 0 {
			t.Fatalf("model calls after a denied plan = %d, want 0", llm.Calls())
		}
	})
	t.Run("failed proceed start releases", func(t *testing.T) {
		llm := mockllm.New(mockllm.TextTurn("never runs"))
		r := newPlanReplica(t, llm, planOptions{mutate: refuseDefaultMode})
		parked := parkedPlanSession(t, r, "legacy-approve-fail")
		events, err := r.svc.ApprovePlan(t.Context(), parked.ID, session.ModeDefault, "")
		if err != nil {
			t.Fatal(err)
		}
		evs := drainApprovedEvents(t, events)
		if !hasResultWithStop(evs, session.StopPlanApproved) || !hasResultWithStop(evs, session.StopError) {
			t.Fatalf("ApprovePlan stops = %v, want plan_approved then the failed start", stopReasonsOf(evs))
		}
		assertPlanReleased(t, r, parked.ID)
	})
}

// converseHeadlessPlan drives one headless Converse prompt to the end of its
// stream, with the plan auto-approve observer armed.
func converseHeadlessPlan(t *testing.T, r *planReplica) session.SessionID {
	t.Helper()
	sess, err := r.svc.CreateSession(t.Context(), session.ModePlan, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	converseHeadlessPlanIn(t, r, sess.ID)
	return sess.ID
}

// converseHeadlessPlanIn is converseHeadlessPlan for a session the test created.
func converseHeadlessPlanIn(t *testing.T, r *planReplica, id session.SessionID) {
	t.Helper()
	client, closeClient := dialGRPC(t, r.svc)
	t.Cleanup(closeClient)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	stream, err := client.Converse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&mecatlv1.ConverseRequest{Kind: &mecatlv1.ConverseRequest_Prompt{Prompt: &mecatlv1.Prompt{SessionId: string(id), Text: "make a plan"}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	approved := false
	for {
		response, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("headless plan stream did not terminate: %v", err)
		}
		if ev := response.GetEvent(); ev.GetType() == string(session.EvResult) && ev.GetResult().GetStop() == string(session.StopPlanApproved) {
			approved = true
		}
	}
	if !approved {
		t.Fatal("headless auto-approve did not end the plan run at plan_approved")
	}
}

// TestLeaseReleaseWhenIdleHeadlessAutoApprove: the plan run settles at plan_approved
// through the ordinary relay, and a goroutine starts the proceed run later, so
// the settle cannot know it follows. The lease is kept for it; the proceed run's
// settle releases, and a proceed run that fails to start releases.
func TestLeaseReleaseWhenIdleHeadlessAutoApprove(t *testing.T) {
	t.Run("keeps the lease for the proceed run", func(t *testing.T) {
		llm := newPlanGateProvider(1, mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)), mockllm.TextTurn("executed"))
		r := newPlanReplica(t, llm, planOptions{headless: true})
		id := converseHeadlessPlan(t, r)

		waitForSignal(t, llm.entered, "the auto-approved proceed run to reach the model")
		if _, releases, _ := r.lease.counts(); releases != 0 {
			t.Fatalf("lease released %d times between the plan run and the auto-approved proceed run, want 0", releases)
		}
		if r.lease.free(t, id) {
			t.Fatal("another replica could take the lease between the two runs of an auto-approved plan")
		}
		close(llm.release)
		waitPlanReleases(t, r, 1)
	})
	t.Run("failed proceed start releases", func(t *testing.T) {
		llm := mockllm.New(mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)), mockllm.TextTurn("never runs"))
		r := newPlanReplica(t, llm, planOptions{headless: true, mutate: refuseDefaultMode})
		id := converseHeadlessPlan(t, r)
		waitPlanReleases(t, r, 1)
		if !r.lease.free(t, id) {
			t.Fatal("lease still held after the auto-approved proceed run failed to start")
		}
	})
}

// TestLeaseReleaseWhenIdleAnotherReplicaResumesDurableApproval: an approval parked in
// StateAwaiting needs no lease to survive: a replica that holds none resumes it
// by taking the lease itself, and gives it back when the turn is done.
func TestLeaseReleaseWhenIdleAnotherReplicaResumesDurableApproval(t *testing.T) {
	llm := mockllm.New(mockllm.TextTurn("executed"))
	r := newPlanReplica(t, llm, planOptions{})
	parked := parkedPlanSession(t, r, "durable-approval")
	if !r.lease.free(t, parked.ID) {
		t.Fatal("precondition: nobody holds the lease of a parked, durable approval")
	}
	if _, err := r.svc.ResolvePlanAsk(t.Context(), parked.ID, parked.RunID(), "plan-ask", session.VerdictAllowOnce); err != nil {
		t.Fatalf("resolving the durable approval on a replica that held no lease: %v", err)
	}
	waitExactPlanProceed(t, r.svc, parked.ID, parked.RunID(), session.ModeDefault, llm, 1)
	waitPlanReleases(t, r, 1)
}

// resultCountingLog counts the result events appended to the durable log.
type resultCountingLog struct {
	port.EventLog
	results atomic.Int32
}

func (l *resultCountingLog) Append(ctx context.Context, id session.SessionID, ev session.Event) error {
	err := l.EventLog.Append(ctx, id, ev)
	if err == nil && ev.Type == session.EvResult {
		l.results.Add(1)
	}
	return err
}

// TestLeaseReleaseWhenIdleApprovePlanRelaysRecordTerminalEvents: the relay that
// serves ApprovePlan appends the stream's events to the durable log after the
// service has produced them, and an append is refused once the lease is gone. The
// lease is therefore released only after the relay has appended the last event:
// the terminal result of a denied plan and of a proceed run are both in the log.
// The lease's release waits for those results, so a release that came before the
// appends fails the test.
func TestLeaseReleaseWhenIdleApprovePlanRelaysRecordTerminalEvents(t *testing.T) {
	type transport struct {
		name string
		run  func(t *testing.T, r *planReplica, id session.SessionID, mode mecatlv1.PermissionMode, httpMode string)
	}
	transports := []transport{
		{"grpc", func(t *testing.T, r *planReplica, id session.SessionID, mode mecatlv1.PermissionMode, _ string) {
			client, closeClient := dialGRPC(t, r.svc)
			defer closeClient()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			stream, err := client.ApprovePlan(ctx, &mecatlv1.ApprovePlanRequest{SessionId: string(id), TargetMode: mode})
			if err != nil {
				t.Fatal(err)
			}
			for {
				if _, err := stream.Recv(); err != nil {
					if !errors.Is(err, io.EOF) {
						t.Fatalf("ApprovePlan stream: %v", err)
					}
					return
				}
			}
		}},
		{"http", func(t *testing.T, r *planReplica, id session.SessionID, _ mecatlv1.PermissionMode, httpMode string) {
			srv := httptest.NewServer(server.NewHTTPHandler(r.svc))
			defer srv.Close()
			resp, err := http.Post(srv.URL+"/v1/sessions/"+string(id)+"/plan:approve", "application/json", strings.NewReader(`{"target_mode":"`+httpMode+`"}`))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			parseSSE(t, bufio.NewReader(resp.Body))
		}},
	}
	scenarios := []struct {
		name     string
		mode     mecatlv1.PermissionMode
		httpMode string
		results  int32 // result events the stream carries before the lease may go
		turns    []mockllm.Turn
	}{
		{"denied plan", mecatlv1.PermissionMode_PERMISSION_MODE_PLAN, "plan", 1, []mockllm.Turn{mockllm.TextTurn("never runs")}},
		{"proceed run", mecatlv1.PermissionMode_PERMISSION_MODE_DEFAULT, "default", 2, []mockllm.Turn{mockllm.TextTurn("executed")}},
	}
	for _, tr := range transports {
		for _, sc := range scenarios {
			t.Run(tr.name+"/"+sc.name, func(t *testing.T) {
				log := &resultCountingLog{EventLog: memstore.NewEventLog()}
				r := newPlanReplica(t, mockllm.New(sc.turns...), planOptions{mutate: func(cfg *server.Config) { cfg.EventLog = log }})
				parked := parkedPlanSession(t, r, session.SessionID("relay-"+tr.name))
				r.lease.beforeRelease = func(int) {
					if !eventually(2*time.Second, func() bool { return log.results.Load() >= sc.results }) {
						t.Errorf("the lease was released with %d of %d result events appended: the stream's tail would be refused", log.results.Load(), sc.results)
					}
				}
				tr.run(t, r, parked.ID, sc.mode, sc.httpMode)
				waitPlanReleases(t, r, 1)
				if got := log.results.Load(); got != sc.results {
					t.Fatalf("result events in the durable log = %d, want %d", got, sc.results)
				}
			})
		}
	}
}

// TestLeaseReleaseWhenIdleHeadlessContinuationDoesNotLeakItsMark: a headless
// auto-approve continuation clears its mark when it ends, so the next plan
// approval on the same session that the client continues releases at its settle.
func TestLeaseReleaseWhenIdleHeadlessContinuationDoesNotLeakItsMark(t *testing.T) {
	llm := mockllm.New(
		mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)), mockllm.TextTurn("executed"),
		mockllm.ToolCallTurn(call("c2", "PresentPlan", `{"plan":"two"}`)), mockllm.TextTurn("again"))
	r := newPlanReplica(t, llm, planOptions{headless: true})
	id := converseHeadlessPlan(t, r)
	waitPlanReleases(t, r, 1) // the auto-approved proceed run has settled

	// A second plan on the same session, approved by the client this time.
	if _, err := r.svc.SetMode(t.Context(), id, session.ModePlan); err != nil {
		t.Fatal(err)
	}
	_, releasedSoFar, _ := r.lease.counts() // SetMode took and gave back a scoped lease
	run, err := r.svc.StartRunContent(context.Background(), id, "plan again", nil)
	if err != nil {
		t.Fatal(err)
	}
	askID, _ := awaitLivePlanAsk(t, run, "c2", "two")
	if _, err := r.svc.ApproveRun(t.Context(), id, askID, session.VerdictAllowOnce, run.RunID()); err != nil {
		t.Fatal(err)
	}
	drainApprovedEvents(t, run.Events())
	r.svc.FinishRun(id, run)
	waitPlanReleases(t, r, releasedSoFar+1)
}

// TestLeaseReleaseWhenIdleFailedAutoApproveVerdictDoesNotLeakItsMark: an auto-approve
// whose verdict is refused starts no continuation and clears its mark, so the
// client's own approval of the plan on that session releases at its settle.
func TestLeaseReleaseWhenIdleFailedAutoApproveVerdictDoesNotLeakItsMark(t *testing.T) {
	llm := mockllm.New(mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)), mockllm.TextTurn("executed"))
	r := newPlanReplica(t, llm, planOptions{headless: true})
	id, run, askID := startPlanRun(t, r, false)

	// The observer sees an ask that is not the pending one, so the verdict fails.
	r.svc.MaybeAutoApprovePlan(t.Context(), id, session.Event{
		Type: session.EvPermissionAsk,
		Ask:  &session.PendingAsk{AskID: "not-the-pending-ask", Tool: "PresentPlan", Origin: session.ApprovalOriginPlan},
	})
	if _, err := r.svc.ApproveRun(t.Context(), id, askID, session.VerdictAllowOnce, run.RunID()); err != nil {
		t.Fatal(err)
	}
	drainApprovedEvents(t, run.Events())
	r.svc.FinishRun(id, run)
	assertPlanReleased(t, r, id)
}

// TestLeaseReleaseWhenIdleCrossProcessAutoApproveRecordsTerminalEvents: a headless
// auto-approve of a plan parked by a process that is gone resumes it through
// ApprovePlan and drains the stream into the durable log itself. The lease goes
// only after that drain has appended the last event.
func TestLeaseReleaseWhenIdleCrossProcessAutoApproveRecordsTerminalEvents(t *testing.T) {
	log := &resultCountingLog{EventLog: memstore.NewEventLog()}
	r := newPlanReplica(t, mockllm.New(mockllm.TextTurn("executed")), planOptions{headless: true, mutate: func(cfg *server.Config) { cfg.EventLog = log }})
	parked := parkedPlanSession(t, r, "cross-process-auto-approve")
	r.lease.beforeRelease = func(int) {
		if !eventually(2*time.Second, func() bool { return log.results.Load() >= 2 }) {
			t.Errorf("the lease was released with %d of 2 result events appended", log.results.Load())
		}
	}
	r.svc.MaybeAutoApprovePlan(t.Context(), parked.ID, session.Event{
		Type: session.EvPermissionAsk,
		Ask:  &session.PendingAsk{AskID: "plan-ask", Tool: "PresentPlan", Call: "plan-call", Origin: session.ApprovalOriginPlan},
	})
	waitPlanReleases(t, r, 1)
	if got := log.results.Load(); got != 2 {
		t.Fatalf("result events in the durable log = %d, want 2 (plan_approved and the proceed run's end_turn)", got)
	}
}

// An exact plan continuation that gives up the run-entry lock to wait for its
// executor holds the lease through the wait, against a release asked for
// meanwhile, and releases it once it is superseded.
func TestLeaseReleaseWhenIdlePlanContinuationSupersededDuringExecutorWait(t *testing.T) {
	provider := newReplacingRunProvider()
	llm := mockllm.New(mockllm.TextTurn("executed"))
	lease := newIdleLease(memlease.New(newIdleClock(), idleTTL))
	svc, parked, log := parkedPlanContinuation(t, provider, llm, "replacing-lease", func(cfg *server.Config) {
		cfg.SessionLease, cfg.LeaseOwner, cfg.LeaseReleaseWhenIdle = lease, "replica-a", true
	})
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
	if lease.free(t, parked.ID) {
		t.Fatal("the lease was released while the continuation waited for its executor")
	}
	// No run is registered during the wait and the entry lock is free.
	svc.ReleaseLeaseIfSettledForTest(parked.ID)
	if lease.free(t, parked.ID) {
		t.Fatal("a release asked for during the executor wait dropped the continuation's lease")
	}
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
	if !eventually(5*time.Second, func() bool { return lease.free(t, parked.ID) }) {
		t.Fatal("the lease is still held after the superseded continuation failed")
	}
}

// TestLeaseReleaseWhenIdleApprovePlanHoldsLeaseBetweenRuns: between the resumed
// plan run and the proceed run of ApprovePlan no run is registered and the entry
// lock is free. A duplicate ApprovePlan, or any release asked for there, must
// not drop the lease the proceed run needs.
func TestLeaseReleaseWhenIdleApprovePlanHoldsLeaseBetweenRuns(t *testing.T) {
	llm := mockllm.New(mockllm.TextTurn("executed"))
	r := newPlanReplica(t, llm, planOptions{})
	parked := parkedPlanSession(t, r, "approve-plan-gap")
	var registered, duplicateApproved, freed bool
	r.svc.SetBeforeApprovePlanContinuationStartForTest(func() {
		_, registered = r.svc.LookupRun(parked.ID)
		_, err := r.svc.ApprovePlan(context.Background(), parked.ID, session.ModeDefault, "")
		duplicateApproved = err == nil
		r.svc.ReleaseLeaseIfSettledForTest(parked.ID)
		freed = r.lease.free(t, parked.ID)
	})
	events, err := r.svc.ApprovePlan(t.Context(), parked.ID, session.ModeDefault, "")
	if err != nil {
		t.Fatal(err)
	}
	evs := drainApprovedEvents(t, events)
	if registered {
		t.Fatal("precondition: the resumed plan run was still registered between the two runs")
	}
	if duplicateApproved {
		t.Fatal("a duplicate ApprovePlan between the two runs was accepted")
	}
	if freed {
		t.Fatal("a release asked for between the two runs of ApprovePlan dropped the lease")
	}
	if !hasResultWithStop(evs, session.StopPlanApproved) || !hasResultWithStop(evs, session.StopEndTurn) {
		t.Fatalf("ApprovePlan stops = %v, want plan_approved then end_turn", stopReasonsOf(evs))
	}
	assertPlanReleased(t, r, parked.ID)
}

// TestLeaseReleaseWhenIdleApprovePlanRecordsBeforeReleasing: ApprovePlan appends
// its stream to the durable log itself, so a caller that only drains the channel
// (an embedding host, with no recorder) still finds every event in the log, and
// none twice, after the lease has gone.
func TestLeaseReleaseWhenIdleApprovePlanRecordsBeforeReleasing(t *testing.T) {
	llm := mockllm.New(mockllm.TextTurn("executed"))
	r := newPlanReplica(t, llm, planOptions{})
	parked := parkedPlanSession(t, r, "approve-plan-records")
	events, err := r.svc.ApprovePlan(t.Context(), parked.ID, session.ModeDefault, "")
	if err != nil {
		t.Fatal(err)
	}
	evs := drainApprovedEvents(t, events)
	assertPlanReleased(t, r, parked.ID)
	var stops []session.StopReason
	for ev, err := range r.log.Read(context.Background(), parked.ID) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == session.EvResult && ev.Result != nil {
			stops = append(stops, ev.Result.Stop)
		}
	}
	want := []session.StopReason{session.StopPlanApproved, session.StopEndTurn}
	if !slices.Equal(stops, want) {
		t.Fatalf("result events in the durable log = %v, want %v (stream stops %v)", stops, want, stopReasonsOf(evs))
	}
}

// TestLeaseReleaseWhenIdleHeadlessAutoApproveHoldsLeaseBetweenRuns: while the
// headless auto-approve continuation waits to start the proceed run, the plan
// run has left the registry. A release asked for there must not drop the lease.
func TestLeaseReleaseWhenIdleHeadlessAutoApproveHoldsLeaseBetweenRuns(t *testing.T) {
	llm := mockllm.New(mockllm.ToolCallTurn(call("c1", "PresentPlan", `{"plan":"one"}`)), mockllm.TextTurn("executed"))
	r := newPlanReplica(t, llm, planOptions{headless: true})
	var sessionID atomic.Pointer[session.SessionID]
	var settled, freed atomic.Bool
	r.svc.SetBeforeAutoApproveContinuationStartForTest(func() {
		id := *sessionID.Load()
		settled.Store(eventually(5*time.Second, func() bool {
			_, live := r.svc.LookupRun(id)
			return !live
		}))
		r.svc.ReleaseLeaseIfSettledForTest(id)
		freed.Store(r.lease.free(t, id))
	})
	sess, err := r.svc.CreateSession(t.Context(), session.ModePlan, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	sessionID.Store(&sess.ID)
	converseHeadlessPlanIn(t, r, sess.ID)
	waitPlanReleases(t, r, 1)
	if !settled.Load() {
		t.Fatal("precondition: the plan run was still registered when the proceed run was about to start")
	}
	if freed.Load() {
		t.Fatal("a release asked for between the plan run and the auto-approved proceed run dropped the lease")
	}
	if llm.Calls() != 2 {
		t.Fatalf("model calls = %d, want 2 (the plan and the proceed run)", llm.Calls())
	}
}
