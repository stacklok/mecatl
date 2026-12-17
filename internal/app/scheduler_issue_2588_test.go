package app

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/adapter/memlease"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/wallclock"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/scheduler"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// stallOriginNoticeProvider answers a fire's own turn immediately and blocks
// any origin-session notice turn until release is closed. That is the issue
// #2588 hang: the "fire started" turn in the origin chat never finishes.
type stallOriginNoticeProvider struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (*stallOriginNoticeProvider) Capabilities() port.ProviderCapabilities {
	return port.ProviderCapabilities{}
}

func (p *stallOriginNoticeProvider) Stream(ctx context.Context, req port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	if llmRequestHasOriginNotice(req) {
		return func(yield func(port.Chunk, error) bool) {
			p.once.Do(func() { close(p.entered) })
			select {
			case <-p.release:
			case <-ctx.Done():
				return
			}
			yield(port.Chunk{Kind: port.ChunkText, Text: "origin ack"}, nil)
			yield(port.Chunk{Kind: port.ChunkDone, Stop: session.StopEndTurn}, nil)
		}, nil
	}
	return func(yield func(port.Chunk, error) bool) {
		yield(port.Chunk{Kind: port.ChunkText, Text: "fire done"}, nil)
		yield(port.Chunk{Kind: port.ChunkDone, Stop: session.StopEndTurn}, nil)
	}, nil
}

func llmRequestHasOriginNotice(req port.LLMRequest) bool {
	for _, m := range req.Messages {
		if m.Role == session.RoleUser && strings.Contains(m.Text, "[scheduled task") {
			return true
		}
	}
	return false
}

// TestIssue2588_StalledOriginNoticeDoesNotHoldTheFire is the production failure
// from https://github.com/stacklok/mecatl/issues/2588: a schedule created from
// a chat has an origin session, and the "fire started" turn in that chat never
// finishes. The fire must still complete before its deadline, release its
// lease, and leave the schedule free to fire on the next tick. The origin
// receives the start note before the result note once that turn finishes.
func TestIssue2588_StalledOriginNoticeDoesNotHoldTheFire(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	ctx := context.Background()
	store, err := jsonlstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	llm := &stallOriginNoticeProvider{entered: make(chan struct{}), release: make(chan struct{})}
	diag := &deadlineDiagnostics{messages: make(chan string, 32)}
	lease := memlease.New(wallclock.Clock{}, 30*time.Second)
	queue := NewInMemoryDeliveryQueue(WithDeliveryDiagnostics(diag))
	engine := agent.NewEngine(agent.Deps{
		LLM: llm, Catalog: tool.NewCatalog(),
		Policy: permpolicy.NewPolicy(permpolicy.AllowAllFloorRules(), nil),
		Model:  "test", Store: store, DeliveryQueue: queue,
	})
	svc, err := newTestServerService(server.Config{
		Engine: engine, Store: store, Now: time.Now, EventLog: store, Diagnostics: diag,
		SessionLease: lease, LeaseOwner: "issue-2588", LeaseTTL: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	origin, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}

	const schedName = "origin-stall-2588"
	const fireTimeout = 30 * time.Second
	schedStore := store.ScheduleStore()
	runner := newOriginNoticeRunner(diag)
	clk := &manualClock{t: time.Now().UTC().Truncate(time.Second)}
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(llm.release) })
		runner.Wait(2 * time.Second)
		svc.Close()
	})

	s := scheduler.New(scheduler.Config{
		Store: schedStore, Lease: lease, LeaseOwner: "issue-2588-sched",
		Clock:              clk,
		Fire:               makeFireFunc(svc, schedStore, fireTimeout, deliverFireStartedWithRunner(svc, queue, runner)),
		MaxConcurrentFires: 2, Diagnostics: diag,
		DeliverFireResult: deliverFireResultWithRunner(svc, queue, runner),
	})
	t.Cleanup(func() { _ = s.Stop() })

	now := clk.Now()
	if err := schedStore.Save(ctx, port.Schedule{
		Spec: port.ScheduleSpec{
			Name: schedName, Prompt: "ping", OriginSessionID: origin.ID, Singleton: true,
			Trigger: port.TriggerSpec{Cron: "* * * * *"}, FireTimeout: fireTimeout,
			EnvironmentRef: session.EnvironmentRef{Kind: session.EnvKindLocal, ID: workspace, Revision: "in-tree-v1"},
			PlacementScope: "legacy-local",
		},
		State: port.ScheduleState{Enabled: true, NextFireAt: now},
	}); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var fire port.ScheduleFire
	var fireErr error
	go func() {
		defer close(done)
		fire, fireErr = s.FireNow(ctx, schedName, now)
	}()
	select {
	case <-llm.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("origin notice never started")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("fire still blocked on the origin notice")
	}
	if fireErr != nil || fire.Stop != session.StopEndTurn {
		t.Fatalf("fire = %+v, %v", fire, fireErr)
	}
	if !fire.Deadline.After(now) {
		t.Fatalf("fire deadline %s is not after the fire instant %s", fire.Deadline, now)
	}
	held, err := lease.Acquire(ctx, fire.SessionID, "competitor")
	if err != nil {
		t.Fatalf("lease still held after the fire returned: %v", err)
	}
	if err := lease.Release(ctx, held); err != nil {
		t.Fatal(err)
	}

	loaded, err := schedStore.Load(ctx, schedName)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.State.LastFireStartedAt.IsZero() {
		t.Fatalf("fire still in flight after it returned: %+v", loaded.State)
	}
	// Save preserves firing progress, so advance the scheduler clock past the
	// next cron slot instead of rewriting NextFireAt.
	clk.Advance(2 * time.Minute)
	s.RunOnceForTest(ctx)
	fires, err := schedStore.ListFires(ctx, schedName)
	if err != nil {
		t.Fatal(err)
	}
	terminal := 0
	for _, f := range fires {
		if f.Stop != "" {
			terminal++
		}
	}
	if terminal < 2 {
		t.Fatalf("terminal fires = %d, want the next tick to fire again; %+v", terminal, fires)
	}

	sess, err := svc.GetSession(ctx, origin.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, resultAt := originNoticePositions(sess); resultAt >= 0 {
		t.Fatal("result note was delivered while the start notice was still running")
	}

	releaseOnce.Do(func() { close(llm.release) })
	if !eventually(5*time.Second, func() bool {
		current, loadErr := svc.GetSession(ctx, origin.ID)
		if loadErr != nil {
			return false
		}
		startAt, resultAt := originNoticePositions(current)
		return startAt >= 0 && resultAt > startAt
	}) {
		current, _ := svc.GetSession(ctx, origin.ID)
		t.Fatalf("origin did not receive the start note before the result note: %+v", current.Conversation.Messages)
	}
	if _, err := lease.Acquire(ctx, fire.SessionID, "competitor-after"); errors.Is(err, port.ErrLeaseHeld) {
		t.Fatal("lease re-acquired by the finished fire")
	}
}

func originNoticePositions(s *session.Session) (startAt, resultAt int) {
	startAt, resultAt = -1, -1
	if s == nil || s.Conversation == nil {
		return startAt, resultAt
	}
	n := 0
	for _, m := range s.Conversation.Messages {
		if m.Role != session.RoleUser {
			continue
		}
		if startAt < 0 && strings.Contains(m.Text, "[scheduled task") && strings.Contains(m.Text, "started") {
			startAt = n
		}
		if resultAt < 0 && strings.Contains(m.Text, "completed with stop reason") {
			resultAt = n
		}
		n++
	}
	return startAt, resultAt
}

type manualClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}
