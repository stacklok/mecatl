package placement

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

func reattachAfterBind(
	t *testing.T,
	backend *replacingBackend,
	wait time.Duration,
) (string, error) {
	t.Helper()
	backend.reattach = true
	return afterBind(
		t,
		backend,
		wait,
		func(
			ctx context.Context,
			provider *Provider,
			binding server.PlacementBinding,
			principal *session.Principal,
		) error {
			reattached, err := provider.Reattach(ctx, server.PlacementReattachRequest{
				Ref:       binding.Ref,
				Principal: principal,
				BindingID: "PRIVATE-BINDING",
			})
			if err == nil && reattached.Ref != binding.Ref {
				t.Fatalf("reattached %+v, want %+v", reattached.Ref, binding.Ref)
			}
			return err
		},
	)
}

func TestReattachWaitsForExecutorReplacement(t *testing.T) {
	backend := &replacingBackend{notReady: 3, retryable: true}
	logs, err := reattachAfterBind(t, backend, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if calls := len(backend.operations()); calls != 4 {
		t.Fatalf("calls = %d, want four polls", calls)
	}
	if !strings.Contains(logs, "execution reattach waiting for executor") ||
		!strings.Contains(logs, `"outcome":"attached"`) || !strings.Contains(logs, `"calls":4`) {
		t.Fatalf("reattach wait not observable: %s", logs)
	}
}

func TestReattachFailsOnNonRetryableNotReady(t *testing.T) {
	backend := &replacingBackend{notReady: -1}
	logs, err := reattachAfterBind(t, backend, time.Minute)
	if !errors.Is(err, server.ErrPlacementUnavailable) || len(backend.operations()) != 1 {
		t.Fatalf("err=%v calls=%d, want one unavailable call", err, len(backend.operations()))
	}
	if strings.Contains(logs, "execution reattach") {
		t.Fatalf("an immediate refusal logged a wait: %s", logs)
	}
}

func TestReattachWaitEndsAtDeadline(t *testing.T) {
	backend := &replacingBackend{notReady: -1, retryable: true}
	start := time.Now()
	logs, err := reattachAfterBind(t, backend, 400*time.Millisecond)
	if !errors.Is(err, server.ErrPlacementUnavailable) || len(backend.operations()) < 2 {
		t.Fatalf("err=%v calls=%d, want unavailable after polling", err, len(backend.operations()))
	}
	if time.Since(start) > 5*time.Second || !strings.Contains(logs, `"outcome":"deadline"`) {
		t.Fatalf("deadline not honoured or not reported: %s", logs)
	}
}

func TestReattachWaitEndsOnCancellation(t *testing.T) {
	backend := &replacingBackend{notReady: -1, retryable: true, polled: make(chan struct{})}
	logs, err := reattachAfterBind(t, backend, time.Minute)
	if !errors.Is(err, server.ErrPlacementUnavailable) ||
		!strings.Contains(logs, `"outcome":"cancelled"`) {
		t.Fatalf("err=%v, want unavailable on cancellation: %s", err, logs)
	}
}

func TestReattachWaitReportsTerminalRefusal(t *testing.T) {
	backend := &replacingBackend{notReady: -1, retryable: true, terminalAt: 3}
	logs, err := reattachAfterBind(t, backend, time.Minute)
	if !errors.Is(err, server.ErrPlacementUnavailable) || len(backend.operations()) != 3 {
		t.Fatalf("err=%v calls=%d, want unavailable on call 3", err, len(backend.operations()))
	}
	if !strings.Contains(logs, `"outcome":"not_ready_nonretryable"`) {
		t.Fatalf("terminal refusal not reported: %s", logs)
	}
}
