package server_test

import (
	"context"
	"errors"
	"iter"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/adapter/cronparse"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/adapter/permstore"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// This file proves the ScheduleFirer port without importing the concrete
// scheduler: every scheduler here is a fake.

// fireNowRejection stands in for a scheduler sentinel: the scheduler's own text,
// unwrapping to the engine/port sentinel the server recognises. The texts are the
// ones internal/adapter/scheduler gives its sentinels; they are part of the
// message a client sees, so they are pinned below.
type fireNowRejection struct {
	msg  string
	port error
}

func (e *fireNowRejection) Error() string { return e.msg }
func (e *fireNowRejection) Unwrap() error { return e.port }

// recordingFirer is a ScheduleFirer that records its calls in order and answers
// FireNow with a fixed result.
type recordingFirer struct {
	mu       sync.Mutex
	calls    []string
	fireErr  error
	fire     port.ScheduleFire
	fireName string
	onStop   func()
}

var _ server.ScheduleFirer = (*recordingFirer)(nil)

func (f *recordingFirer) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *recordingFirer) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *recordingFirer) FireNow(_ context.Context, name string, _ time.Time) (port.ScheduleFire, error) {
	f.record("FireNow")
	f.mu.Lock()
	f.fireName = name
	f.mu.Unlock()
	return f.fire, f.fireErr
}

func (f *recordingFirer) Stop() error {
	if f.onStop != nil {
		f.onStop()
	}
	f.record("Stop")
	return nil
}

func (f *recordingFirer) Drain() { f.record("Drain") }

func TestScheduleFirerFireNowMapsSentinels(t *testing.T) {
	t.Parallel()
	const prefix = "scheduler: "
	tests := []struct {
		name    string
		err     error
		want    error
		wantMsg string
	}{
		{
			name:    "disabled",
			err:     &fireNowRejection{msg: prefix + "fire-now rejected (schedule disabled)", port: port.ErrFireNowDisabled},
			want:    server.ErrScheduleDisabled,
			wantMsg: "server: schedule is disabled: scheduler: fire-now rejected (schedule disabled)",
		},
		{
			name:    "overlap",
			err:     &fireNowRejection{msg: prefix + "fire-now skipped (prior fire still running)", port: port.ErrFireNowOverlap},
			want:    server.ErrFireNowOverlap,
			wantMsg: "server: fire-now skipped (prior fire still running): port: fire-now skipped (prior fire still running): scheduler: fire-now skipped (prior fire still running)",
		},
		{
			name:    "exhausted",
			err:     &fireNowRejection{msg: prefix + "fire-now rejected (one-shot already fired)", port: port.ErrFireNowExhausted},
			want:    server.ErrScheduleExhausted,
			wantMsg: "server: one-shot schedule already fired: scheduler: fire-now rejected (one-shot already fired)",
		},
		{
			name:    "not leader",
			err:     &fireNowRejection{msg: prefix + "not the leader (a peer replica is; retry against the leader)", port: port.ErrFireNowNotLeader},
			want:    server.ErrScheduleNotLeader,
			wantMsg: "server: not the scheduler leader: scheduler: not the leader (a peer replica is; retry against the leader)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Unix(1_700_000_000, 0)
			svc, _ := newScheduleService(t, now)
			ctx := context.Background()
			if _, err := svc.CreateSchedule(ctx, testSchedule("fired")); err != nil {
				t.Fatalf("CreateSchedule: %v", err)
			}
			firer := &recordingFirer{fireErr: tc.err}
			svc.SetScheduler(firer)

			_, err := svc.FireNow(ctx, "fired")
			if !errors.Is(err, tc.want) {
				t.Fatalf("FireNow err = %v, want errors.Is %v", err, tc.want)
			}
			if got := err.Error(); got != tc.wantMsg {
				t.Fatalf("FireNow err text = %q, want %q", got, tc.wantMsg)
			}
		})
	}
}

// TestScheduleFirerFireNowSuccessAndUnknownError: a successful fire comes back
// under the caller's schedule name, and an error that is none of the four
// sentinels is not mapped to one of them.
func TestScheduleFirerFireNowSuccessAndUnknownError(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	svc, _ := newScheduleService(t, now)
	ctx := context.Background()
	if _, err := svc.CreateSchedule(ctx, testSchedule("ok")); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	firer := &recordingFirer{fire: port.ScheduleFire{ID: "f1", ScheduleName: "physical-name"}}
	svc.SetScheduler(firer)
	fire, err := svc.FireNow(ctx, "ok")
	if err != nil {
		t.Fatalf("FireNow: %v", err)
	}
	if fire.ScheduleName != "ok" {
		t.Errorf("fire.ScheduleName = %q, want the caller's name %q", fire.ScheduleName, "ok")
	}

	firer.fireErr = errors.New("boom")
	_, err = svc.FireNow(ctx, "ok")
	if err == nil {
		t.Fatal("FireNow with a plain firer error = nil, want an error")
	}
	for _, sentinel := range []error{server.ErrScheduleDisabled, server.ErrFireNowOverlap, server.ErrScheduleExhausted, server.ErrScheduleNotLeader} {
		if errors.Is(err, sentinel) {
			t.Errorf("a plain firer error matched %v", sentinel)
		}
	}
}

// TestScheduleFirerAbsent: with no firer set the verbs keep their no-scheduler
// answers.
func TestScheduleFirerAbsent(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	ctx := context.Background()

	svc, _ := newScheduleService(t, now)
	if svc.HasScheduler() {
		t.Error("HasScheduler() = true with no firer")
	}
	if _, err := svc.FireNow(ctx, "x"); !errors.Is(err, server.ErrSchedulerNotRunning) {
		t.Errorf("FireNow with a store and no firer: err=%v, want ErrSchedulerNotRunning", err)
	}

	// An untyped nil clears a wired firer.
	svc.SetScheduler(&recordingFirer{})
	if !svc.HasScheduler() {
		t.Error("HasScheduler() = false after SetScheduler(firer)")
	}
	svc.SetScheduler(nil)
	if svc.HasScheduler() {
		t.Error("HasScheduler() = true after SetScheduler(nil)")
	}

	// No schedule-capable store: the verbs report ErrNoScheduleStore.
	noStore, err := newPlacementTestService(server.Config{
		Engine: agent.NewEngine(agent.Deps{
			LLM: &stopOnCancelProvider{}, Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, permstore.New()), Model: "test-model",
		}),
		Store: memstore.New(),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(noStore.Close)
	if _, err := noStore.FireNow(ctx, "x"); !errors.Is(err, server.ErrNoScheduleStore) {
		t.Errorf("FireNow with no schedule store: err=%v, want ErrNoScheduleStore", err)
	}
}

// newScheduleServiceWith builds a schedule-capable Service (a jsonlstore backs
// the ScheduleStore) over the given model provider, with extra Config applied.
func newScheduleServiceWith(t *testing.T, llm port.LLMProvider, configure func(*server.Config)) *server.Service {
	t.Helper()
	store, err := jsonlstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("jsonlstore: %v", err)
	}
	cfg := server.Config{
		Engine: agent.NewEngine(agent.Deps{
			LLM: llm, Catalog: tool.NewCatalog(), Policy: permpolicy.NewPolicy(nil, permstore.New()), Model: "test-model", Store: store,
		}),
		Store:            store,
		SharedEngineRoot: "/ws",
		Now:              func() time.Time { return time.Unix(1_700_000_000, 0) },
	}
	if configure != nil {
		configure(&cfg)
	}
	svc, err := newPlacementTestService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// TestScheduleFirerConfigSchedulerIsSeeded: a firer passed through Config.Scheduler
// is wired by NewService, with no SetScheduler call.
func TestScheduleFirerConfigSchedulerIsSeeded(t *testing.T) {
	t.Parallel()
	firer := &recordingFirer{}
	svc := newScheduleServiceWith(t, &stopOnCancelProvider{}, func(cfg *server.Config) { cfg.Scheduler = firer })
	if !svc.HasScheduler() {
		t.Fatal("HasScheduler() = false with Config.Scheduler set")
	}
	svc.Close()
	if got := firer.log(); len(got) != 2 || got[0] != "Drain" || got[1] != "Stop" {
		t.Errorf("firer calls = %v, want [Drain Stop]", got)
	}
}

// stopOnCancelProvider blocks a run's model call until its context is cancelled
// and records the context, so a test can tell whether the run was cancelled.
type stopOnCancelProvider struct {
	entered chan struct{}
	ctx     atomic.Pointer[context.Context]
}

func (p *stopOnCancelProvider) Stream(ctx context.Context, _ port.LLMRequest) (iter.Seq2[port.Chunk, error], error) {
	p.ctx.Store(&ctx)
	if p.entered != nil {
		close(p.entered)
	}
	return func(yield func(port.Chunk, error) bool) {
		<-ctx.Done()
		yield(port.Chunk{Kind: port.ChunkDone, Stop: session.StopCancelled}, nil)
	}, nil
}

func (*stopOnCancelProvider) Capabilities() port.ProviderCapabilities {
	return port.ProviderCapabilities{}
}

// runCancelled reports whether the model call the provider last served has been
// cancelled.
func (p *stopOnCancelProvider) runCancelled() bool {
	c := p.ctx.Load()
	return c != nil && (*c).Err() != nil
}

// TestScheduleFirerCloseAndDrainOrder: Close drains the firer once and stops it
// once, drain first, and stops it only after the in-flight runs were cancelled.
func TestScheduleFirerCloseAndDrainOrder(t *testing.T) {
	provider := &stopOnCancelProvider{entered: make(chan struct{})}
	svc := newScheduleServiceWith(t, provider, nil)

	firer := &recordingFirer{}
	var runCancelledAtStop atomic.Bool
	firer.onStop = func() { runCancelledAtStop.Store(provider.runCancelled()) }
	svc.SetScheduler(firer)

	sess, err := svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := svc.StartRun(context.Background(), sess.ID, "go")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	<-provider.entered

	svc.Close()
	for range run.Events() {
	}
	svc.FinishRun(sess.ID, run)

	got := firer.log()
	want := []string{"Drain", "Stop"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("firer calls during Close = %v, want %v (each once, drain before stop)", got, want)
	}
	if !runCancelledAtStop.Load() {
		t.Error("the firer was stopped before the in-flight run was cancelled")
	}
}

// TestScheduleFirerDrainArmsTheFirer: a standalone Drain reaches the firer.
func TestScheduleFirerDrainArmsTheFirer(t *testing.T) {
	t.Parallel()
	svc, _ := newScheduleService(t, time.Unix(1_700_000_000, 0))
	firer := &recordingFirer{}
	svc.SetScheduler(firer)
	svc.Drain()
	if got := firer.log(); len(got) != 1 || got[0] != "Drain" {
		t.Fatalf("firer calls after Drain = %v, want [Drain]", got)
	}
}

// TestScheduleFirerTimeZones: the create-seam loads the schedule's zone with the
// shared cronparse loader, so a real zone moves the first fire off UTC and an
// invalid one falls back to UTC.
func TestScheduleFirerTimeZones(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 15, 10, 30, 0, 0, time.UTC)
	ctx := context.Background()
	svc, _ := newScheduleService(t, now)

	newYork, err := svc.CreateSchedule(ctx, port.ScheduleSpec{
		Name: "ny", Prompt: "p", Trigger: port.TriggerSpec{Cron: "0 9 * * *"}, Timezone: "America/New_York", Mutating: true,
	})
	if err != nil {
		t.Fatalf("CreateSchedule ny: %v", err)
	}
	// It is 06:30 EDT, so the next 09:00 EDT is 13:00 UTC today; a UTC fallback
	// would give 09:00 UTC tomorrow.
	if want := time.Date(2026, 7, 15, 13, 0, 0, 0, time.UTC); !newYork.State.NextFireAt.Equal(want) {
		t.Errorf("America/New_York first fire = %v, want %v", newYork.State.NextFireAt, want)
	}

	bad, err := svc.CreateSchedule(ctx, port.ScheduleSpec{
		Name: "bad-zone", Prompt: "p", Trigger: port.TriggerSpec{Cron: "0 9 * * *"}, Timezone: "Not/AZone", Mutating: true,
	})
	if err != nil {
		t.Fatalf("CreateSchedule bad zone: %v", err)
	}
	wantUTC, err := cronparse.NextFire("0 9 * * *", now, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if !bad.State.NextFireAt.Equal(wantUTC) {
		t.Errorf("invalid-zone first fire = %v, want the UTC fire %v", bad.State.NextFireAt, wantUTC)
	}
}
