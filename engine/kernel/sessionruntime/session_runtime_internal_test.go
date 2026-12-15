package sessionruntime

import (
	"context"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

// TestOwnershipEndedRefusesWork uses the zero Handle, whose Context is already
// canceled, to reach the lease-loss checks without teardown racing them. The
// ownership check precedes any gate access, so a zero Gate suffices.
func TestOwnershipEndedRefusesWork(t *testing.T) {
	r := &SessionRuntime{handle: &resourcegroup.Handle{}, sessionID: sessionid.NewSessionID(), gate: &sessiongate.Gate{}, stateChanged: make(chan struct{})}
	snap, err := r.Snapshot()
	if !errors.Is(err, context.Canceled) || snap.SessionID() != (sessionid.SessionID{}) {
		t.Fatalf("Snapshot() = %v, %v; want zero, context.Canceled", snap.SessionID(), err)
	}
	ctx := context.Background()
	if _, _, err := r.Subscribe(SubscribeOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Subscribe() = %v", err)
	}
	if active, ok := r.ActiveRun(); ok {
		t.Fatalf("ActiveRun() = %v", active)
	}
	if err := r.Reload(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Reload() = %v", err)
	}
	if _, err := r.Commit(ctx, func(*Authoring) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit() = %v", err)
	}
	if _, err := r.WaitCommit(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitCommit() = %v", err)
	}
	if _, err := r.RetryCommit(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RetryCommit() = %v", err)
	}
	// A run handle whose runtime lost ownership refuses control first.
	run := &Run{rt: r, state: RunStatePaused, step: &runStep{done: make(chan struct{})}}
	r.run, r.mode = run, modeRun
	if err := run.RetryCommit(); !errors.Is(err, context.Canceled) {
		t.Fatalf("RetryCommit() = %v", err)
	}
	if err := run.Cancel(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Cancel() = %v", err)
	}
}

func TestRunStageString(t *testing.T) {
	for s, want := range map[RunStage]string{
		RunStageInitial:       "initial",
		RunStageRequestCommit: "request-commit",
		RunStageAdmission:     "admission",
		RunStageInvoke:        "invoke",
		RunStageOutcomeCommit: "outcome-commit",
		RunStageCaptureFailed: "capture-failed",
		RunStageCloseout:      "closeout",
		RunStageCompleted:     "completed",
		RunStage(99):          "RunStage(99)",
	} {
		if got := s.String(); got != want {
			t.Errorf("RunStage(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}
