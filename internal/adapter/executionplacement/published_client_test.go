package executionplacement

import (
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/stacklok/mecatl/engine/adapter/fsconformance"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/adapter/memledger"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/environment/executionclient"
	"github.com/stacklok/mecatl/environment/executionclient/executionenv"
	executorv1 "github.com/stacklok/mecatl/environment/executionclient/gen/mecatl/executor/v1"
	"github.com/stacklok/mecatl/internal/adapter/executioncontroller"
	"github.com/stacklok/mecatl/internal/adapter/executionprovidertest"
	"github.com/stacklok/mecatl/internal/executorrpc/commandconformance"
	"github.com/stacklok/mecatl/internal/executorrpc/commandserver"
	"github.com/stacklok/mecatl/internal/executorrpc/fileserver"
	"github.com/stacklok/mecatl/internal/executorrpc/memexecutor"
)

// hostRun is what a host outside this repository builds from the published
// client alone: an ensured environment, a run claim and its tool.Environment.
type hostRun struct {
	client  *executionclient.Client
	claim   executionenv.RunClaimRequest
	mu      sync.Mutex
	context executionenv.RequestContext
	env     tool.Environment
}

// fencingBackend fences an environment whose command outcome is unknown.
type fencingBackend struct{ integrationBackend }

func (*fencingBackend) FenceOutcomeUnknown(
	context.Context,
	string,
	executioncontroller.ExecutorPin,
) error {
	return nil
}

func (r *hostRun) current(context.Context) (executionenv.RequestContext, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.context, nil
}

func startHostRun(t *testing.T, runner *memexecutor.Runner) *hostRun {
	t.Helper()
	files, err := fileserver.New(
		memfs.NewWorkspace(remoteRoot),
		fileserver.WithPathEscapeErrors(memfs.ErrPathEscape),
	)
	if err != nil {
		t.Fatal(err)
	}
	commands, err := commandserver.New(runner)
	if err != nil {
		t.Fatal(err)
	}
	executor := serveExecutor(t, func(s *grpc.Server) {
		executorv1.RegisterFileServiceServer(s, files)
		executorv1.RegisterCommandServiceServer(s, commands)
	})
	fx := executionprovidertest.StartFixture(t, &fencingBackend{}, nil, executor)
	t.Cleanup(fx.Stop)
	client, err := executionclient.New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if err := client.CheckExecutorServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	owner := executionenv.Owner{Issuer: "issuer", Subject: "alice"}
	ensured, err := client.EnsureTemplate(
		t.Context(),
		"host",
		"coding",
		codingRevision,
		owner,
		"op-ensure",
	)
	if err != nil {
		t.Fatal(err)
	}
	attached, err := client.Attach(t.Context(), executionenv.AttachEnvironmentRequest{
		Context: executionenv.RequestContext{
			Environment: ensured.Environment,
			Owner:       owner,
			BindingID:   "host",
		},
		Purpose: executionenv.PurposeSession,
	})
	if err != nil || attached.Environment != ensured.Environment {
		t.Fatalf("attach = %+v, %v", attached, err)
	}
	run := &hostRun{client: client, claim: executionenv.RunClaimRequest{
		Environment: ensured.Environment,
		Owner:       owner,
		BindingID:   "host",
		RunID:       "run-host",
		OperationID: "op-run",
		TTL:         executionenv.DefaultRunTTL,
	}}
	claim, err := client.AcquireRun(t.Context(), run.claim)
	if err != nil {
		t.Fatal(err)
	}
	run.accept(claim)
	run.env, err = tool.NewEnvironment(
		session.EnvironmentRef{
			Kind:     "kubernetes",
			ID:       claim.Environment.ID,
			Revision: claim.Environment.Revision,
		},
		client.RunWorkspace(run.current),
		memledger.New(),
		client.RunCommands(run.current),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.ReleaseRun(context.Background(), run.claim) })
	return run
}

func (r *hostRun) accept(claim executionenv.RunClaim) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.claim.ClaimID, r.claim.Epoch = claim.ClaimID, claim.Epoch
	r.claim.GrantGeneration = claim.GrantGeneration
	r.context = executionenv.RequestContext{
		Environment:     claim.Environment,
		Owner:           r.claim.Owner,
		BindingID:       claim.BindingID,
		RunID:           claim.RunID,
		ClaimID:         claim.ClaimID,
		Epoch:           claim.Epoch,
		GrantGeneration: claim.GrantGeneration,
	}
}

func TestPublishedClientHostRunLifecycle(t *testing.T) {
	runner := memexecutor.NewRunner()
	runner.Script("echo hi", memexecutor.Exit("hi\n", "", 0))
	run := startHostRun(t, runner)
	if _, err := run.env.Workspace().CreateFile(t.Context(), "a.txt", []byte("a")); err != nil {
		t.Fatal(err)
	}
	renewed, err := run.client.RenewRun(t.Context(), run.claim)
	if err != nil {
		t.Fatal(err)
	}
	run.accept(renewed)
	got, err := run.env.CommandRunner().Run(t.Context(), "echo hi")
	if err != nil || got.Stdout != "hi\n" || got.ExitCode != 0 {
		t.Fatalf("command after renewal = %+v, %v", got, err)
	}
	if err := run.client.ReleaseRun(t.Context(), run.claim); err != nil {
		t.Fatal(err)
	}
}

func TestPublishedClientWorkspaceConformance(t *testing.T) {
	workspace := func(t *testing.T) tool.Workspace {
		return startHostRun(t, memexecutor.NewRunner()).env.Workspace()
	}
	t.Run("Workspace", func(t *testing.T) { fsconformance.Run(t, workspace) })
	t.Run("Namespace", func(t *testing.T) { fsconformance.RunNamespace(t, workspace) })
}

func TestPublishedClientCommandConformance(t *testing.T) {
	var run *hostRun
	var runner *memexecutor.Runner
	commandconformance.Run(t, commandconformance.Harness{
		Client: func(t *testing.T) executorv1.CommandServiceClient {
			runner = memexecutor.NewRunner()
			runner.Script("succeed", memexecutor.Exit("out", "err", 0))
			runner.Script("fail", memexecutor.Exit("", "", 3))
			runner.Script("block", memexecutor.Block("ready"))
			runner.Script("survivor", memexecutor.OutcomeUnknown(memexecutor.Exit("", "", 0)))
			run = startHostRun(t, runner)
			return executorv1.NewCommandServiceClient(run.client)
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
			rc, err := run.current(ctx)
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
