package app

import (
	"context"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// originNoticeShutdownBudget is how long shutdown waits for origin-session
// notice runs. It matches the scheduler's stopFireGrace. A run still going
// after the budget is left running: it is a real turn in the user's chat.
const originNoticeShutdownBudget = 10 * time.Second

const originNoticeOverdueMsg = "delivery: origin notice run exceeded fire timeout; leaving the origin turn running"

const originNoticeShutdownMsg = "delivery: shutdown budget elapsed; abandoning in-flight origin runs"

// originNoticeRunner runs origin-session notice turns off the fire path.
// A nil runner means the caller runs the turn inline, which is what existing
// delivery callers do.
//
// Each fire's result notice is sequenced after its start notice. A slow run
// is not cancelled; once it passes the schedule's fire timeout the runner
// logs a single warning.
type originNoticeRunner struct {
	diag    port.Diagnostics
	mu      sync.Mutex
	pending map[string]*originNoticeSlot
	wg      sync.WaitGroup
}

type originNoticeSlot struct {
	done chan struct{}
}

func newOriginNoticeRunner(diag port.Diagnostics) *originNoticeRunner {
	if diag == nil {
		diag = port.NopDiagnostics{}
	}
	return &originNoticeRunner{
		diag:    diag,
		pending: map[string]*originNoticeSlot{},
	}
}

func scheduleFireTimeout(spec time.Duration) time.Duration {
	if spec > 0 {
		return spec
	}
	return defaultFireTimeout
}

// dispatchOriginDrive runs drive inline when runner is nil. Otherwise it
// detaches the turn from the fire context so a fire deadline or tick cancel
// does not cancel the user's origin chat.
func dispatchOriginDrive(runner *originNoticeRunner, runCtx, markCtx context.Context, fire port.ScheduleFire, timeout time.Duration, kind string, drive func(runCtx, markCtx context.Context)) {
	if runner == nil {
		drive(runCtx, markCtx)
		return
	}
	runner.start(fire, timeout, kind, func() {
		detached := context.WithoutCancel(runCtx)
		drive(detached, detached)
	})
}

func (r *originNoticeRunner) hasInFlight(fireID string) bool {
	if r == nil || fireID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.pending[fireID]
	return ok
}

func (r *originNoticeRunner) start(fire port.ScheduleFire, timeout time.Duration, kind string, drive func()) {
	r.mu.Lock()
	var prev <-chan struct{}
	if slot := r.pending[fire.ID]; slot != nil {
		prev = slot.done
	}
	next := &originNoticeSlot{done: make(chan struct{})}
	r.pending[fire.ID] = next
	r.wg.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.wg.Done()
		defer close(next.done)
		if prev != nil {
			<-prev
		}
		stopWarn := r.watchTimeout(fire, timeout, kind)
		defer stopWarn()
		drive()
		r.mu.Lock()
		if r.pending[fire.ID] == next {
			delete(r.pending, fire.ID)
		}
		r.mu.Unlock()
	}()
}

func (r *originNoticeRunner) watchTimeout(fire port.ScheduleFire, timeout time.Duration, kind string) func() {
	if timeout <= 0 {
		return func() {}
	}
	timer := time.AfterFunc(timeout, func() {
		r.diag.Log(context.Background(), port.LevelWarn, originNoticeOverdueMsg,
			"schedule", fire.ScheduleName, "fire", fire.ID, "kind", kind, "timeout", timeout.String())
	})
	return func() { timer.Stop() }
}

// Wait blocks until in-flight origin notice runs finish or budget elapses.
// It does not cancel them.
func (r *originNoticeRunner) Wait(budget time.Duration) {
	if r == nil {
		return
	}
	if budget <= 0 {
		budget = originNoticeShutdownBudget
	}
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(budget):
		r.diag.Log(context.Background(), port.LevelWarn, originNoticeShutdownMsg, "budget", budget.String())
	}
}

// driveOriginNotice starts the origin turn and drains it through MarkDelivered.
// runCtx drives StartRunContent; markCtx covers the queue bookkeeping and the
// failure logs. Callers pass the same context for both when the turn is detached.
func driveOriginNotice(runCtx, markCtx context.Context, svc *server.Service, queue port.DeliveryQueue, diag port.Diagnostics, origin session.SessionID, note string, seq uint64, sched port.Schedule, fire port.ScheduleFire, failMsg, kind string) {
	run, err := svc.StartRunContent(runCtx, origin, note, nil)
	if err != nil {
		diag.Log(markCtx, port.LevelWarn, failMsg, originNoticeArgs(sched, fire, origin, kind, "err", err.Error())...)
		return
	}
	// Drain to channel close so the engine's terminal save has landed, and
	// publish each event so a live subscriber sees the delivery card.
	for ev := range run.Events() {
		svc.PublishSessionEvent(origin, ev)
	}
	svc.FinishRun(origin, run)
	if err := queue.MarkDelivered(markCtx, origin, seq); err != nil {
		diag.Log(markCtx, port.LevelWarn, "delivery: mark-delivered after drive failed (note may double-drain)",
			originNoticeArgs(sched, fire, origin, kind, "seq", seq, "err", err.Error())...)
	}
}

func originNoticeArgs(sched port.Schedule, fire port.ScheduleFire, origin session.SessionID, kind string, extra ...any) []any {
	args := []any{"schedule", sched.Spec.Name, "fire", fire.ID, "origin", string(origin)}
	if kind != "" {
		args = append(args, "kind", kind)
	}
	return append(args, extra...)
}
