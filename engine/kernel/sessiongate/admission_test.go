package sessiongate_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessiongate"
)

func TestAdmitWhenIdle(t *testing.T) {
	f := newFixture(t)
	adm, err := f.gate.Admit(context.Background())
	if err != nil {
		t.Fatalf("Admit() = %v", err)
	}
	if err := adm.Context().Err(); err != nil {
		t.Fatalf("admission context = %v", err)
	}
	// Admit holds no lock across caller work.
	if snap, err := f.gate.Snapshot(); err != nil || snap.Head().Sequence != 1 {
		t.Fatalf("Snapshot() while admitted = %v, %v", snap.Head(), err)
	}
	second, err := f.gate.Admit(context.Background())
	if err != nil {
		t.Fatalf("second Admit() = %v", err)
	}
	second.Release()
	adm.Release()
	adm.Release()
	if !errors.Is(adm.Context().Err(), context.Canceled) {
		t.Fatalf("released admission context = %v", adm.Context().Err())
	}
	if err := f.gate.Shutdown(canceledContext()); err != nil {
		t.Fatalf("Shutdown() after Release = %v", err)
	}
}

func TestAdmissionEndsWithOperationContext(t *testing.T) {
	f := newFixture(t)
	errStop := errors.New("operator stop")
	opCtx, cancel := context.WithCancelCause(context.Background())
	adm, err := f.gate.Admit(opCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer adm.Release()
	cancel(errStop)
	<-adm.Context().Done()
	if cause := context.Cause(adm.Context()); !errors.Is(cause, errStop) {
		t.Fatalf("admission cause = %v", cause)
	}
}

func TestNilAndZeroAdmissionsAreSafe(t *testing.T) {
	for name, a := range map[string]*sessiongate.Admission{"nil": nil, "zero": {}} {
		if err := a.Context().Err(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: Context().Err() = %v", name, err)
		}
		a.Release()
	}
}

func TestAdmitRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("closed", func(t *testing.T) {
		f := newFixture(t)
		if err := f.gate.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.gate.Admit(ctx); !errors.Is(err, resourcegroup.ErrGroupShuttingDown) {
			t.Fatalf("Admit() = %v", err)
		}
	})
	t.Run("lease lost", func(t *testing.T) {
		f := newFixture(t, withShutdownHold)
		f.loseLease(t)
		if _, err := f.gate.Admit(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Admit() = %v", err)
		}
	})
	t.Run("canceled operation", func(t *testing.T) {
		f := newFixture(t)
		if _, err := f.gate.Admit(canceledContext()); !errors.Is(err, context.Canceled) {
			t.Fatalf("Admit() = %v", err)
		}
	})
	t.Run("reload required", func(t *testing.T) {
		f := newFixture(t)
		f.requireReload(t)
		if _, err := f.gate.Admit(ctx); !errors.Is(err, session.ErrReloadRequired) {
			t.Fatalf("Admit() = %v", err)
		}
	})
	t.Run("authoring", func(t *testing.T) {
		f := newFixture(t)
		_, err := f.gate.Commit(func(b *session.SessionCommit) error {
			if _, err := f.gate.Admit(ctx); !errors.Is(err, sessiongate.ErrBusy) {
				t.Errorf("Admit() = %v", err)
			}
			return f.instructions("x")(b)
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("in-flight commit", func(t *testing.T) {
		f := newFixture(t)
		release := make(chan struct{})
		done := startBlockedCommit(t, f, release)
		if _, err := f.gate.Admit(ctx); !errors.Is(err, sessiongate.ErrBusy) {
			t.Fatalf("Admit() = %v", err)
		}
		close(release)
		if got := recv(t, done); got.err != nil || !got.res.Accepted {
			t.Fatalf("Commit() = %+v, %v", got.res, got.err)
		}
	})
	t.Run("pending commit", func(t *testing.T) {
		f := newFixture(t)
		f.backend.setHook(failAppend)
		if _, err := f.gate.Commit(f.instructions("x")); !errors.Is(err, session.ErrAcceptanceUnknown) {
			t.Fatal(err)
		}
		if _, err := f.gate.Admit(ctx); !errors.Is(err, sessiongate.ErrPendingCommit) {
			t.Fatalf("Admit() = %v", err)
		}
	})
	t.Run("reloading", func(t *testing.T) {
		f := newFixture(t)
		f.requireReload(t)
		f.reload = func(ctx context.Context) (*session.Session, error) {
			// Reload-required is reported first; the slot is still occupied.
			if _, err := f.gate.Admit(ctx); err == nil {
				t.Error("Admit() during Reload succeeded")
			}
			sess, err := f.load(ctx)
			return sess, err
		}
		if err := f.gate.Reload(ctx); err != nil {
			t.Fatal(err)
		}
		if a, err := f.gate.Admit(ctx); err != nil {
			t.Fatalf("Admit() after Reload = %v", err)
		} else {
			a.Release()
		}
	})
}
