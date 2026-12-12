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
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/adapter/slogdiag"
)

// replacingBackend answers NotReady to the first notReady AcquireRun calls,
// or to every call when notReady is negative. Call terminalAt answers a
// non-retryable NotReady; calls from hangFrom on block until cancelled. With
// reattach, Attach calls after Bind answer instead.
type replacingBackend struct {
	integrationBackend
	notReady   int
	retryable  bool
	terminalAt int
	hangFrom   int
	reattach   bool
	armed      atomic.Bool
	opsMu      sync.Mutex
	ops        []string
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
	if !b.reattach {
		if refused, err := b.refusal(ctx, operationID); refused {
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
	if b.reattach && b.armed.Load() {
		if refused, err := b.refusal(ctx, "attach"); refused {
			return kubeprovider.Allocation{}, err
		}
	}
	return b.integrationBackend.Attach(ctx, ref, client, owner, binding)
}

func (b *replacingBackend) refusal(ctx context.Context, operationID string) (bool, error) {
	b.opsMu.Lock()
	b.ops = append(b.ops, operationID)
	calls := len(b.ops)
	b.opsMu.Unlock()
	if calls == 2 && b.polled != nil {
		close(b.polled)
	}
	if b.hangFrom > 0 && calls >= b.hangFrom {
		<-ctx.Done()
		return true, ctx.Err()
	}
	if b.notReady < 0 || calls <= b.notReady {
		return true, &kubernetes.Error{
			Code:      kubernetes.CodeNotReady,
			Message:   "PRIVATE-ERROR-SENTINEL",
			Retryable: b.retryable && calls != b.terminalAt,
		}
	}
	return false, nil
}

func (b *replacingBackend) operations() []string {
	b.opsMu.Lock()
	defer b.opsMu.Unlock()
	return append([]string(nil), b.ops...)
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
	provider.runWait = wait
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
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if backend.polled != nil {
		go func() {
			<-backend.polled
			cancel()
		}()
	}
	err = step(ctx, provider, binding, principal)
	if strings.Contains(logs.String(), "PRIVATE") || strings.Contains(logs.String(), "env-real") {
		t.Fatalf("executor wait diagnostics leaked private data: %s", logs.String())
	}
	return logs.String(), err
}

func acquireAfterBind(
	t *testing.T,
	backend *replacingBackend,
	wait time.Duration,
) (server.ExecutionRunHandle, string, error) {
	t.Helper()
	var handle server.ExecutionRunHandle
	logs, err := afterBind(
		t,
		backend,
		wait,
		func(
			ctx context.Context,
			provider *Provider,
			binding server.PlacementBinding,
			principal *session.Principal,
		) error {
			var err error
			handle, err = provider.AcquireRun(ctx, server.ExecutionRunRequest{
				Ref:       binding.Ref,
				Principal: principal,
				BindingID: "PRIVATE-BINDING",
				RunID:     "PRIVATE-RUN",
			})
			return err
		},
	)
	return handle, logs, err
}

func TestAcquireRunWaitsForExecutorReplacement(t *testing.T) {
	backend := &replacingBackend{notReady: 3, retryable: true}
	handle, logs, err := acquireAfterBind(t, backend, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Release(context.Background())
	ops := backend.operations()
	if len(ops) != 4 || ops[0] == "" {
		t.Fatalf("operations = %q, want four polls", ops)
	}
	for _, op := range ops {
		if op != ops[0] {
			t.Fatalf("operations = %q, want one ID on every poll", ops)
		}
	}
	if !strings.Contains(logs, `"outcome":"claimed"`) || !strings.Contains(logs, `"calls":4`) {
		t.Fatalf("run wait not observable: %s", logs)
	}
}

func TestAcquireRunFailsOnNonRetryableNotReady(t *testing.T) {
	backend := &replacingBackend{notReady: -1}
	_, _, err := acquireAfterBind(t, backend, time.Minute)
	if !errors.Is(err, server.ErrPlacementUnavailable) || len(backend.operations()) != 1 {
		t.Fatalf("err=%v calls=%d, want one unavailable call", err, len(backend.operations()))
	}
}

func TestAcquireRunWaitEndsAtDeadline(t *testing.T) {
	backend := &replacingBackend{notReady: -1, retryable: true}
	start := time.Now()
	_, logs, err := acquireAfterBind(t, backend, 400*time.Millisecond)
	if !errors.Is(err, server.ErrPlacementUnavailable) || len(backend.operations()) < 2 {
		t.Fatalf("err=%v calls=%d, want unavailable after polling", err, len(backend.operations()))
	}
	if time.Since(start) > 5*time.Second || !strings.Contains(logs, `"outcome":"deadline"`) {
		t.Fatalf("deadline not honoured or not reported: %s", logs)
	}
}

func TestAcquireRunWaitEndsOnCancellation(t *testing.T) {
	backend := &replacingBackend{notReady: -1, retryable: true, polled: make(chan struct{})}
	_, logs, err := acquireAfterBind(t, backend, time.Minute)
	if !errors.Is(err, server.ErrPlacementUnavailable) || !strings.Contains(logs, "cancelled") {
		t.Fatalf("err=%v, want unavailable on cancellation: %s", err, logs)
	}
}

func TestAcquireRunWaitReportsDeadlineDuringCall(t *testing.T) {
	backend := &replacingBackend{notReady: -1, retryable: true, hangFrom: 2}
	_, logs, err := acquireAfterBind(t, backend, 400*time.Millisecond)
	if !errors.Is(err, server.ErrPlacementUnavailable) || len(backend.operations()) != 2 {
		t.Fatalf("err=%v calls=%d, want unavailable on call 2", err, len(backend.operations()))
	}
	if !strings.Contains(logs, `"outcome":"deadline"`) {
		t.Fatalf("deadline during a call not reported: %s", logs)
	}
}

func TestAcquireRunWaitReportsTerminalRefusal(t *testing.T) {
	backend := &replacingBackend{notReady: -1, retryable: true, terminalAt: 3}
	_, logs, err := acquireAfterBind(t, backend, time.Minute)
	if !errors.Is(err, server.ErrPlacementUnavailable) || len(backend.operations()) != 3 {
		t.Fatalf("err=%v calls=%d, want unavailable on call 3", err, len(backend.operations()))
	}
	if !strings.Contains(logs, `"outcome":"not_ready_nonretryable"`) {
		t.Fatalf("terminal refusal not reported: %s", logs)
	}
}
