package placement

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

func reattachAfterBind(t *testing.T, backend *replacingBackend) error {
	t.Helper()
	backend.attach = true
	_, err := afterBind(
		t,
		backend,
		time.Minute,
		func(
			ctx context.Context,
			provider *Provider,
			binding server.PlacementBinding,
			principal *session.Principal,
		) error {
			_, err := provider.Reattach(ctx, server.PlacementReattachRequest{
				Ref:       binding.Ref,
				Principal: principal,
				BindingID: "PRIVATE-BINDING",
			})
			return err
		},
	)
	return err
}

func TestReattachReportsExecutorReplacingAfterOneCall(t *testing.T) {
	backend := &replacingBackend{code: kubernetes.CodeExecutorReplacing, refusals: 3}
	err := reattachAfterBind(t, backend)
	if !errors.Is(err, server.ErrExecutorReplacing) || backend.callCount() != 1 {
		t.Fatalf("err=%v calls=%d, want one executor_replacing call", err, backend.callCount())
	}
}

func TestReattachFailsFastOnRetryableNotReady(t *testing.T) {
	backend := &replacingBackend{code: kubernetes.CodeNotReady, refusals: 3}
	err := reattachAfterBind(t, backend)
	if !errors.Is(err, server.ErrPlacementUnavailable) ||
		errors.Is(err, server.ErrExecutorReplacing) || backend.callCount() != 1 {
		t.Fatalf("err=%v calls=%d, want one unavailable call", err, backend.callCount())
	}
}
