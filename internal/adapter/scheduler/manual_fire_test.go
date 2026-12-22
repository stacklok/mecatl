package scheduler_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/memschedulestore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/scheduler"
)

// TestManualFireIsMarked pins that the fire FireNow starts tells its
// FireFunc it was started by hand and the tick loop's does not, through the
// same fire path, and that a failed fire's record keeps the authority,
// ending, and missing tools the FireFunc reported.
func TestManualFireIsMarked(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	store := memschedulestore.New()
	var manual []bool
	refused := errors.New("refused: needs owner action")
	s := scheduler.New(scheduler.Config{
		Store: store, Clock: clk, TickInterval: time.Hour, MaxConcurrentFires: 4,
		Fire: func(ctx context.Context, sched port.Schedule, now time.Time) (port.ScheduleFire, error) {
			manual = append(manual, scheduler.ManualFire(ctx))
			fire := port.ScheduleFire{
				ID: "fire-" + now.Format("150405"), ScheduleName: sched.Spec.Name, FiredAt: now,
				Authority: port.FireAuthorityScheduleGrant, Ending: port.FireEndingNeedsOwnerAction, MissingTools: []string{"calendar.agenda"},
			}
			return fire, refused
		},
	})
	t.Cleanup(func() { _ = s.Stop() })
	if err := store.Save(context.Background(), port.Schedule{
		Spec:  port.ScheduleSpec{Name: "nightly", Prompt: "x", Trigger: port.TriggerSpec{Cron: "* * * * *"}},
		State: port.ScheduleState{NextFireAt: clk.Now(), Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}
	s.RunOnceForTest(context.Background())
	clk.advance(time.Second)
	fired, err := s.FireNow(context.Background(), "nightly", clk.Now())
	if !errors.Is(err, refused) {
		t.Fatalf("FireNow = %v, want the fire's error", err)
	}
	if len(manual) != 2 || manual[0] || !manual[1] {
		t.Fatalf("fires saw manual = %v, want the tick's unmarked and FireNow's marked", manual)
	}
	got, err := store.LoadFire(context.Background(), fired.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Stop != session.StopError || got.Authority != port.FireAuthorityScheduleGrant || got.Ending != port.FireEndingNeedsOwnerAction ||
		!slices.Equal(got.MissingTools, []string{"calendar.agenda"}) {
		t.Fatalf("recorded fire = %+v, want a failed fire keeping its authority, ending, and missing tools", got)
	}
}
