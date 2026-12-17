package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/stacklok/mecatl/engine/port"
)

func TestOriginNoticeRunner_ResultFollowsStart(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	runner := newOriginNoticeRunner(port.NopDiagnostics{})
	fire := port.ScheduleFire{ID: "fire-1", ScheduleName: "sched"}
	var mu sync.Mutex
	var order []string
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() { close(release) })
		runner.Wait(2 * time.Second)
	})

	runner.start(fire, time.Hour, "fire started", func() {
		close(entered)
		<-release
		mu.Lock()
		order = append(order, "start")
		mu.Unlock()
	})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("start notice did not begin")
	}
	runner.start(fire, time.Hour, "fire result", func() {
		mu.Lock()
		order = append(order, "result")
		mu.Unlock()
	})

	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	if len(order) != 0 {
		t.Fatalf("result ran before the start notice finished: %v", order)
	}
	mu.Unlock()

	once.Do(func() { close(release) })
	runner.Wait(2 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != "start" || order[1] != "result" {
		t.Fatalf("notice order = %v, want [start result]", order)
	}
}

func TestOriginNoticeRunner_WarnsOnceAndShutdownLeavesTheRun(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) })

	diag := &syncDiag{}
	runner := newOriginNoticeRunner(diag)
	release := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() { close(release) })
		runner.Wait(2 * time.Second)
	})

	runner.start(port.ScheduleFire{ID: "f", ScheduleName: "s"}, 20*time.Millisecond, "fire started", func() {
		close(entered)
		<-release
	})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("origin run did not start")
	}
	if !eventually(2*time.Second, func() bool { return diag.warnCount(originNoticeOverdueMsg) == 1 }) {
		t.Fatalf("overdue warnings = %d, want 1", diag.warnCount(originNoticeOverdueMsg))
	}
	time.Sleep(40 * time.Millisecond)
	if n := diag.warnCount(originNoticeOverdueMsg); n != 1 {
		t.Fatalf("overdue warning fired %d times, want 1", n)
	}

	runner.Wait(15 * time.Millisecond)
	if diag.warnCount(originNoticeShutdownMsg) != 1 {
		t.Fatalf("shutdown warnings = %d, want 1", diag.warnCount(originNoticeShutdownMsg))
	}
	once.Do(func() { close(release) })
	runner.Wait(2 * time.Second)
	if diag.warnCount(originNoticeOverdueMsg) != 1 {
		t.Fatal("releasing the origin run cancelled it or warned again")
	}
}

type syncDiag struct {
	mu sync.Mutex
	captureDiag
}

func (d *syncDiag) Log(ctx context.Context, level port.Level, msg string, args ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.captureDiag.Log(ctx, level, msg, args...)
}

func (d *syncDiag) warnCount(substr string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.captureDiag.warnCount(substr)
}
