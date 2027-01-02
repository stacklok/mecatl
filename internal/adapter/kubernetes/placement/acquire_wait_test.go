package placement

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	kubeclient "github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
	kubeprovider "github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
	"github.com/stacklok/mecatl/internal/adapter/slogdiag"
	"github.com/stacklok/mecatl/serverkit/server"
)

// replacingBackend refuses the first refusals AcquireRun calls, or every call
// when refusals is negative, with code. With attach, Attach calls after Bind
// refuse instead. Call terminalAt answers a non-retryable NotReady; calls from
// hangFrom on block until cancelled.
type replacingBackend struct {
	integrationBackend
	code       kubernetes.ErrorCode
	refusals   int
	terminalAt int
	hangFrom   int
	attach     bool
	armed      atomic.Bool
	callsMu    sync.Mutex
	calls      int
	polled     chan struct{}
}

func (b *replacingBackend) AcquireRun(
	ctx context.Context,
	ref kubernetes.EnvironmentRef,
	client string,
	owner string,
	binding string,
	run string,
	operationID string,
	ttl time.Duration,
) (kubernetes.RunClaim, error) {
	if !b.attach {
		if err := b.refusal(ctx); err != nil {
			return kubernetes.RunClaim{}, err
		}
	}
	return b.integrationBackend.AcquireRun(ctx, ref, client, owner, binding, run, operationID, ttl)
}

func (b *replacingBackend) Attach(
	ctx context.Context,
	ref kubernetes.EnvironmentRef,
	client string,
	owner string,
	binding string,
) (kubeprovider.Allocation, error) {
	if b.attach && b.armed.Load() {
		if err := b.refusal(ctx); err != nil {
			return kubeprovider.Allocation{}, err
		}
	}
	return b.integrationBackend.Attach(ctx, ref, client, owner, binding)
}

func (b *replacingBackend) refusal(ctx context.Context) error {
	b.callsMu.Lock()
	b.calls++
	calls := b.calls
	b.callsMu.Unlock()
	if calls == 2 && b.polled != nil {
		close(b.polled)
	}
	if b.hangFrom > 0 && calls >= b.hangFrom {
		<-ctx.Done()
		return ctx.Err()
	}
	if calls == b.terminalAt {
		return &kubernetes.Error{Code: kubernetes.CodeNotReady, Message: "PRIVATE-ERROR-SENTINEL"}
	}
	if b.refusals < 0 || calls <= b.refusals {
		return &kubernetes.Error{Code: b.code, Message: "PRIVATE-ERROR-SENTINEL", Retryable: true}
	}
	return nil
}

func (b *replacingBackend) callCount() int {
	b.callsMu.Lock()
	defer b.callsMu.Unlock()
	return b.calls
}

type afterBindStep func(
	context.Context,
	*Provider,
	server.PlacementBinding,
	*session.Principal,
) error

// afterBind binds through a real fixture, then runs step and returns the
// provider's diagnostics.
func afterBind(
	t *testing.T,
	backend *replacingBackend,
	wait time.Duration,
	step afterBindStep,
) (string, error) {
	t.Helper()
	fx := startFixture(t, backend, nil)
	t.Cleanup(fx.Stop)
	client, err := kubeclient.New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	provider, err := NewTemplateProvider(client, "coding", codingRevision)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	provider.SetDiagnostics(slogdiag.New(&logs, true, port.LevelDebug))
	principal := &session.Principal{
		Issuer:    "PRIVATE-ISSUER",
		Subject:   "PRIVATE-OWNER",
		GrantType: session.GrantTypeUser,
	}
	binding, err := provider.Bind(t.Context(), server.PlacementBindRequest{
		Selector:  server.DefaultPlacement(),
		Principal: principal,
		BindingID: "PRIVATE-BINDING",
	})
	if err != nil {
		t.Fatal(err)
	}
	backend.armed.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	if backend.polled != nil {
		go func() {
			<-backend.polled
			cancel()
		}()
	}
	err = step(ctx, provider, binding, principal)
	if strings.Contains(logs.String(), "PRIVATE") || strings.Contains(logs.String(), "env-real") {
		t.Fatalf("run wait diagnostics leaked private data: %s", logs.String())
	}
	return logs.String(), err
}

func acquireAfterBind(t *testing.T, backend *replacingBackend) error {
	t.Helper()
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
			handle, err := provider.AcquireRun(ctx, server.ExecutionRunRequest{
				Ref:       binding.Ref,
				Principal: principal,
				BindingID: "PRIVATE-BINDING",
				RunID:     "PRIVATE-RUN",
			})
			if err == nil {
				_ = handle.Release(context.Background())
			}
			return err
		},
	)
	return err
}

func awaitAfterBind(
	t *testing.T,
	backend *replacingBackend,
	wait time.Duration,
) (string, error) {
	t.Helper()
	backend.attach = true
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
			return provider.AwaitExecutor(ctx, server.ExecutorAwaitRequest{
				Ref:       binding.Ref,
				Principal: principal,
				BindingID: "PRIVATE-BINDING",
			})
		},
	)
}

func TestAcquireRunReportsExecutorReplacingAfterOneCall(t *testing.T) {
	backend := &replacingBackend{code: kubernetes.CodeExecutorReplacing, refusals: 3}
	err := acquireAfterBind(t, backend)
	if !errors.Is(err, server.ErrExecutorReplacing) || backend.callCount() != 1 {
		t.Fatalf("err=%v calls=%d, want one executor_replacing call", err, backend.callCount())
	}
	if !errors.Is(err, server.ErrPlacementUnavailable) {
		t.Fatalf("err=%v does not match ErrPlacementUnavailable", err)
	}
}

func TestAcquireRunFailsFastOnRetryableNotReady(t *testing.T) {
	backend := &replacingBackend{code: kubernetes.CodeNotReady, refusals: 3}
	err := acquireAfterBind(t, backend)
	if !errors.Is(err, server.ErrPlacementUnavailable) ||
		errors.Is(err, server.ErrExecutorReplacing) || backend.callCount() != 1 {
		t.Fatalf("err=%v calls=%d, want one unavailable call", err, backend.callCount())
	}
}

func TestAwaitExecutorPollsUntilReplaced(t *testing.T) {
	backend := &replacingBackend{code: kubernetes.CodeExecutorReplacing, refusals: 3}
	logs, err := awaitAfterBind(t, backend, time.Minute)
	if err != nil || backend.callCount() != 4 {
		t.Fatalf("err=%v calls=%d, want four polls", err, backend.callCount())
	}
	if !strings.Contains(logs, "execution run waiting for executor") ||
		!strings.Contains(logs, `"outcome":"ready"`) || !strings.Contains(logs, `"calls":4`) {
		t.Fatalf("executor wait not observable: %s", logs)
	}
}

func TestAwaitExecutorEndsOnOtherRefusal(t *testing.T) {
	backend := &replacingBackend{
		code:       kubernetes.CodeExecutorReplacing,
		refusals:   -1,
		terminalAt: 3,
	}
	logs, err := awaitAfterBind(t, backend, time.Minute)
	if err != nil || backend.callCount() != 3 {
		t.Fatalf("err=%v calls=%d, want nil after three polls", err, backend.callCount())
	}
	if !strings.Contains(logs, `"outcome":"not_ready_nonretryable"`) {
		t.Fatalf("other refusal not reported: %s", logs)
	}
}

func TestAwaitExecutorEndsAtDeadline(t *testing.T) {
	backend := &replacingBackend{code: kubernetes.CodeExecutorReplacing, refusals: -1}
	start := time.Now()
	logs, err := awaitAfterBind(t, backend, 400*time.Millisecond)
	if !errors.Is(err, server.ErrPlacementUnavailable) || backend.callCount() < 2 {
		t.Fatalf("err=%v calls=%d, want unavailable after polling", err, backend.callCount())
	}
	if time.Since(start) > 5*time.Second || !strings.Contains(logs, `"outcome":"deadline"`) {
		t.Fatalf("deadline not honoured or not reported: %s", logs)
	}
}

func TestAwaitExecutorReportsDeadlineDuringCall(t *testing.T) {
	backend := &replacingBackend{code: kubernetes.CodeExecutorReplacing, refusals: -1, hangFrom: 2}
	logs, err := awaitAfterBind(t, backend, 400*time.Millisecond)
	if !errors.Is(err, server.ErrPlacementUnavailable) || backend.callCount() != 2 {
		t.Fatalf("err=%v calls=%d, want unavailable on call 2", err, backend.callCount())
	}
	if !strings.Contains(logs, `"outcome":"deadline"`) {
		t.Fatalf("deadline during a call not reported: %s", logs)
	}
}

// deadlineOnlyContext propagates a deadline on the wire without firing a local
// cancellation timer, deterministically exercising the race where the peer
// enforces the propagated deadline before the caller's ctx.Err() transitions.
type deadlineOnlyContext struct {
	context.Context
	deadline time.Time
}

func (c deadlineOnlyContext) Deadline() (time.Time, bool) { return c.deadline, true }

func TestAwaitExecutorReportsPeerDeadlineBeforeLocalContextEnds(t *testing.T) {
	backend := &replacingBackend{code: kubernetes.CodeExecutorReplacing, refusals: -1, hangFrom: 2, attach: true}
	logs, err := afterBind(
		t,
		backend,
		time.Minute,
		func(
			ctx context.Context,
			provider *Provider,
			binding server.PlacementBinding,
			principal *session.Principal,
		) error {
			peerCtx := deadlineOnlyContext{
				Context:  context.WithoutCancel(ctx),
				deadline: time.Now().Add(200 * time.Millisecond),
			}
			return provider.AwaitExecutor(peerCtx, server.ExecutorAwaitRequest{
				Ref:       binding.Ref,
				Principal: principal,
				BindingID: "PRIVATE-BINDING",
			})
		},
	)
	if !errors.Is(err, server.ErrPlacementUnavailable) || backend.callCount() != 2 {
		t.Fatalf("err=%v calls=%d, want unavailable on call 2", err, backend.callCount())
	}
	if !strings.Contains(logs, `"outcome":"deadline"`) {
		t.Fatalf("peer-enforced deadline not reported: %s", logs)
	}
}

func TestAwaitExecutorEndsOnCancellation(t *testing.T) {
	backend := &replacingBackend{
		code:     kubernetes.CodeExecutorReplacing,
		refusals: -1,
		polled:   make(chan struct{}),
	}
	logs, err := awaitAfterBind(t, backend, time.Minute)
	if !errors.Is(err, server.ErrPlacementUnavailable) ||
		!strings.Contains(logs, `"outcome":"cancelled"`) {
		t.Fatalf("err=%v, want unavailable on cancellation: %s", err, logs)
	}
}
