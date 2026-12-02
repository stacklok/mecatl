package execution_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	executorv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/executor/v1"
	"github.com/stacklok/mecatl/engine/adapter/fsconformance"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/execution"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/fixture"
	commandconformance "github.com/stacklok/mecatl/internal/executor/conformance/commands"
	"github.com/stacklok/mecatl/internal/executor/fake"
)

// host is what a host builds from the shim and engine alone.
type host struct {
	client  *execution.Client
	mu      sync.Mutex
	claim   execution.RunClaimRequest
	context execution.RequestContext
	env     tool.Environment
}

func (h *host) current(context.Context) (execution.RequestContext, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.context, nil
}

func (h *host) accept(claim execution.RunClaim) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.claim.ClaimID = claim.ClaimID
	h.claim.Epoch = claim.Epoch
	h.claim.GrantGeneration = claim.GrantGeneration
	h.context = execution.RequestContext{
		Environment:     claim.Environment,
		Owner:           h.claim.Owner,
		BindingID:       claim.BindingID,
		RunID:           claim.RunID,
		ClaimID:         claim.ClaimID,
		Epoch:           claim.Epoch,
		GrantGeneration: claim.GrantGeneration,
	}
}

var hostOwner = execution.Owner{Issuer: "issuer", Subject: "alice"}

func connect(t *testing.T, srv fixture.Server) *execution.Client {
	t.Helper()
	client, err := execution.New(srv.Endpoint, srv.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if err := client.CheckExecutorServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	return client
}

func ensure(t *testing.T, client *execution.Client) execution.ReferenceRequest {
	t.Helper()
	ensured, err := client.EnsureTemplate(
		t.Context(),
		"binding",
		templateID,
		templateRevision,
		hostOwner,
		"op-ensure",
		execution.CapabilityFilesystem,
		execution.CapabilityForegroundCommand,
	)
	if err != nil || !ensured.Ready {
		t.Fatalf("ensure = %+v, %v", ensured, err)
	}
	return execution.ReferenceRequest{
		Environment: ensured.Environment,
		Owner:       hostOwner,
		BindingID:   "binding",
		OperationID: "op-ensure",
	}
}

func claimRequest(ref execution.ReferenceRequest, run string) execution.RunClaimRequest {
	return execution.RunClaimRequest{
		Environment: ref.Environment,
		Owner:       ref.Owner,
		BindingID:   ref.BindingID,
		RunID:       run,
		OperationID: "op-" + run,
		TTL:         execution.DefaultRunTTL,
	}
}

func attachRequest(ref execution.ReferenceRequest) execution.AttachEnvironmentRequest {
	return execution.AttachEnvironmentRequest{
		Context: execution.RequestContext{
			Environment: ref.Environment,
			Owner:       ref.Owner,
			BindingID:   ref.BindingID,
		},
		Purpose: execution.PurposeSession,
	}
}

func startRun(
	t *testing.T,
	client *execution.Client,
	ref execution.ReferenceRequest,
	run string,
) *host {
	t.Helper()
	attached, err := client.Attach(t.Context(), attachRequest(ref))
	if err != nil || attached.Environment != ref.Environment {
		t.Fatalf("attach = %+v, %v", attached, err)
	}
	h := &host{client: client, claim: claimRequest(ref, run)}
	claim, err := client.AcquireRun(t.Context(), h.claim)
	if err != nil {
		t.Fatal(err)
	}
	h.accept(claim)
	h.env, err = tool.NewEnvironment(
		session.EnvironmentRef{
			Kind:     "kubernetes",
			ID:       claim.Environment.ID,
			Revision: claim.Environment.Revision,
		},
		client.Workspace(h.current),
		memledger.New(),
		client.Commands(h.current),
	)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func startHost(t *testing.T, srv fixture.Server) *host {
	t.Helper()
	client := connect(t, srv)
	ref := ensure(t, client)
	if err := client.CommitReference(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	return startRun(t, client, ref, "run")
}

func refusalCode(err error) execution.ErrorCode {
	var refusal *execution.Error
	if !errors.As(err, &refusal) {
		return ""
	}
	return refusal.Code
}

func TestHostCommittedReferenceKeepsFiles(t *testing.T) {
	client := connect(t, provider(t, &backend{}, fake.NewRunner()))
	ref := ensure(t, client)
	if err := client.CommitReference(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	first := startRun(t, client, ref, "run-1")
	_, err := first.env.Workspace().CreateFile(t.Context(), "kept.txt", []byte("kept"))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.ReleaseRun(t.Context(), first.claim); err != nil {
		t.Fatal(err)
	}
	second := startRun(t, client, ref, "run-2")
	data, err := second.env.Workspace().Read(t.Context(), "kept.txt")
	if err != nil || string(data) != "kept" {
		t.Fatalf("read in a later run = %q, %v", data, err)
	}
}

func TestHostAbortedReferenceIsGone(t *testing.T) {
	client := connect(t, provider(t, &backend{}, fake.NewRunner()))
	ref := ensure(t, client)
	_, err := client.AcquireRun(t.Context(), claimRequest(ref, "run"))
	if refusalCode(err) != execution.CodeNotFound {
		t.Fatalf("acquire before commit = %v", err)
	}
	if err := client.AbortReference(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	_, err = client.Attach(t.Context(), attachRequest(ref))
	if refusalCode(err) != execution.CodeNotFound {
		t.Fatalf("attach after abort = %v", err)
	}
}

func TestHostRunLifecycle(t *testing.T) {
	runner := fake.NewRunner()
	runner.Script("echo hi", fake.Exit("hi\n", "", 0))
	h := startHost(t, provider(t, &backend{}, runner))
	ws := h.env.Workspace()
	if _, err := ws.CreateFile(t.Context(), "a.txt", []byte("a")); err != nil {
		t.Fatal(err)
	}
	renewed, err := h.client.RenewRun(t.Context(), h.claim)
	if err != nil {
		t.Fatal(err)
	}
	h.accept(renewed)
	got, err := h.env.CommandRunner().Run(t.Context(), "echo hi")
	if err != nil || got.Stdout != "hi\n" || got.ExitCode != 0 {
		t.Fatalf("command after renewal = %+v, %v", got, err)
	}
	if data, err := ws.Read(t.Context(), "a.txt"); err != nil || string(data) != "a" {
		t.Fatalf("read after renewal = %q, %v", data, err)
	}
	if err := h.client.ReleaseRun(t.Context(), h.claim); err != nil {
		t.Fatal(err)
	}
	_, err = ws.Read(t.Context(), "a.txt")
	refusal := execution.Refusal(err)
	if refusal == nil || refusal.Code != execution.CodePermissionDenied {
		t.Fatalf("read after release = %v, refusal %+v", err, refusal)
	}
}

func TestHostRecognisesAnOlderProvider(t *testing.T) {
	opts := fixture.Options{NoExecutorServices: true}
	srv := fixture.ServeProvider(t, &backend{}, opts)
	t.Cleanup(srv.Stop)
	client, err := execution.New(srv.Endpoint, srv.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	err = client.CheckExecutorServices(t.Context())
	if !errors.Is(err, execution.ErrExecutorServicesMissing) {
		t.Fatalf("check = %v", err)
	}
}

func TestHostClosesANilClient(*testing.T) {
	var client *execution.Client
	client.Close()
}

func TestHostWorkspaceConformance(t *testing.T) {
	workspace := func(t *testing.T) tool.Workspace {
		return startHost(t, provider(t, &backend{}, fake.NewRunner())).env.Workspace()
	}
	t.Run("Workspace", func(t *testing.T) { fsconformance.Run(t, workspace) })
	t.Run("Namespace", func(t *testing.T) { fsconformance.RunNamespace(t, workspace) })
}

func TestHostCommandConformance(t *testing.T) {
	var h *host
	var runner *fake.Runner
	commandconformance.Run(t, commandconformance.Harness{
		Client: func(t *testing.T) executorv1.CommandServiceClient {
			runner = fake.NewRunner()
			runner.Script("succeed", fake.Exit("out", "err", 0))
			runner.Script("fail", fake.Exit("", "", 3))
			runner.Script("block", fake.Block("ready"))
			runner.Script("survivor", fake.OutcomeUnknown(fake.Exit("", "", 0)))
			h = startHost(t, provider(t, &backend{}, runner))
			return executorv1.NewCommandServiceClient(execution.Connection(h.client))
		},
		Succeed:        "succeed",
		Fail:           "fail",
		Block:          "block",
		BlockWithChild: "block",
		ChildGone: func(ctx context.Context) error {
			for runner.Running() != 0 {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				time.Sleep(time.Millisecond)
			}
			return nil
		},
		Survivor: "survivor",
		Context: func(ctx context.Context) (*executorv1.RequestContext, error) {
			rc, err := h.current(ctx)
			if err != nil {
				return nil, err
			}
			return &executorv1.RequestContext{
				Environment: &executorv1.EnvironmentRef{
					Id:       rc.Environment.ID,
					Revision: rc.Environment.Revision,
				},
				Owner: &executorv1.Owner{
					Issuer:  rc.Owner.Issuer,
					Subject: rc.Owner.Subject,
				},
				BindingId:       rc.BindingID,
				Epoch:           rc.Epoch,
				RunId:           rc.RunID,
				ClaimId:         rc.ClaimID,
				GrantGeneration: rc.GrantGeneration,
			}, nil
		},
	})
}
