package server_test

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

// TestScheduleNoSchedulerVariants covers the no-scheduler-wired case: a Service
// whose store does NOT expose a ScheduleStore (memstore) honestly reports the
// schedule RPCs as Unimplemented (CreateSchedule) / Unimplemented (FireNow with
// no scheduler). It reuses the lightweight newService helper (memstore-backed).
func TestScheduleNoSchedulerVariants(t *testing.T) {
	ctx := context.Background()
	svc := newService(t, mockllm.New(), allowRules())
	srv := server.NewScheduleServer(svc)

	// CreateSchedule → Unimplemented (memstore exposes no ScheduleStore).
	if _, err := srv.CreateSchedule(ctx, &mecatlv1.CreateScheduleRequest{
		Spec: &mecatlv1.ScheduleSpec{
			Name:    "no-sched-store",
			Prompt:  "x",
			Mode:    mecatlv1.PermissionMode_PERMISSION_MODE_PLAN,
			Trigger: &mecatlv1.TriggerSpec{Cron: "@every 1m"},
		},
	}); err == nil || status.Code(err) != codes.Unimplemented {
		t.Fatalf("CreateSchedule without ScheduleStore: err=%v, want Unimplemented", err)
	}

	// FireNow → Unimplemented (scheduler is nil).
	if _, err := srv.FireNow(ctx, &mecatlv1.FireNowRequest{Name: "no-such"}); err == nil ||
		status.Code(err) != codes.Unimplemented {
		t.Fatalf("FireNow without scheduler: err=%v, want Unimplemented", err)
	}

	// ListSchedules / GetSchedule / DeleteSchedule → Unimplemented too.
	if _, err := srv.ListSchedules(ctx, &mecatlv1.ListSchedulesRequest{}); err == nil ||
		status.Code(err) != codes.Unimplemented {
		t.Fatalf("ListSchedules without ScheduleStore: err=%v, want Unimplemented", err)
	}
	if _, err := srv.GetSchedule(ctx, &mecatlv1.GetScheduleRequest{Name: "x"}); err == nil ||
		status.Code(err) != codes.Unimplemented {
		t.Fatalf("GetSchedule without ScheduleStore: err=%v, want Unimplemented", err)
	}
}
