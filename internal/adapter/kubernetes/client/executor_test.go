package client

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	executorv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/executor/v1"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/fixture"
	kubeprovider "github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
	"github.com/stacklok/mecatl/internal/executor/fake"
	commandsserver "github.com/stacklok/mecatl/internal/executor/server/commands"
	filesserver "github.com/stacklok/mecatl/internal/executor/server/files"
)

func TestCheckExecutorServicesReportsAnOlderProvider(t *testing.T) {
	for name, services := range map[string]bool{"current": true, "older provider": false} {
		t.Run(name, func(t *testing.T) {
			opts := fixture.Options{NoExecutorServices: !services}
			fx := fixture.ServeProvider(t, struct{ kubeprovider.Backend }{}, opts)
			t.Cleanup(fx.Stop)
			client, err := New(fx.Endpoint, fx.ClientTLS)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.Close)
			err = client.CheckExecutorServices(t.Context())
			if services && err != nil {
				t.Fatalf("check = %v", err)
			}
			if !services && (!errors.Is(err, ErrExecutorServicesMissing) ||
				err.Error() != ErrExecutorServicesMissing.Error()) {
				t.Fatalf("check against an older provider = %v", err)
			}
		})
	}
}

// routingBackend routes every run to the executor and records the run IDs.
type routingBackend struct {
	kubeprovider.Backend
	mu   sync.Mutex
	runs []string
}

func (b *routingBackend) ExecutorRoute(
	_ context.Context,
	_ string,
	_ string,
	rc kubernetes.RequestContext,
	_ string,
) (kubeprovider.ExecutorRoute, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.runs = append(b.runs, rc.RunID)
	return kubeprovider.ExecutorRoute{
		MaxFileBytes:       kubernetes.MaxFileBytes,
		MaxCommandBytes:    kubernetes.MaxCommandBytes,
		MaxCommandDuration: time.Minute,
	}, nil
}

func (b *routingBackend) routedRuns() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Compact(slices.Clone(b.runs))
}

func TestRunWorkspaceAndCommandsReadTheContextPerCall(t *testing.T) {
	files, err := filesserver.New(
		memfs.NewWorkspace(remoteRoot),
		filesserver.WithPathEscapeErrors(memfs.ErrPathEscape),
	)
	if err != nil {
		t.Fatal(err)
	}
	runner := fake.NewRunner()
	runner.Script("true", fake.Exit("", "", 0))
	commands, err := commandsserver.New(runner)
	if err != nil {
		t.Fatal(err)
	}
	executor := fixture.ServeExecutor(t, func(s *grpc.Server) {
		executorv1.RegisterFileServiceServer(s, files)
		executorv1.RegisterCommandServiceServer(s, commands)
	})
	backend := &routingBackend{}
	fx := fixture.ServeProvider(t, backend, fixture.Options{Executor: executor})
	t.Cleanup(fx.Stop)
	client, err := New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	lost := errors.New("run context lost")
	var current struct {
		sync.Mutex
		rc  kubernetes.RequestContext
		err error
	}
	current.rc = kubernetes.RequestContext{
		Environment:     kubernetes.EnvironmentRef{ID: "env", Revision: "rev"},
		Owner:           kubernetes.Owner{Issuer: "issuer", Subject: "alice"},
		BindingID:       "binding",
		RunID:           "run-1",
		ClaimID:         "claim",
		Epoch:           1,
		GrantGeneration: 1,
	}
	set := func(id string, err error) {
		current.Lock()
		defer current.Unlock()
		current.rc.RunID, current.err = id, err
	}
	get := func(context.Context) (kubernetes.RequestContext, error) {
		current.Lock()
		defer current.Unlock()
		return current.rc, current.err
	}
	ws, cmds := client.RunWorkspace(get), client.RunCommands(get)
	if _, err := ws.Stat(t.Context(), "absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Stat = %v, want not found", err)
	}
	set("run-2", nil)
	if _, err := cmds.Run(t.Context(), "true"); err != nil {
		t.Fatalf("Run = %v", err)
	}
	set("run-3", lost)
	if _, err := ws.Stat(t.Context(), "absent"); !errors.Is(err, lost) {
		t.Fatalf("Stat without a context = %v, want %v", err, lost)
	}
	if got := backend.routedRuns(); !slices.Equal(got, []string{"run-1", "run-2"}) {
		t.Fatalf("routed runs = %v, want each call's current run", got)
	}
}

func TestRunWorkspaceRejectsANilContextFunc(t *testing.T) {
	fx := fixture.ServeProvider(t, &routingBackend{}, fixture.Options{})
	t.Cleanup(fx.Stop)
	client, err := New(fx.Endpoint, fx.ClientTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	_, err = client.RunWorkspace(nil).Stat(t.Context(), "f")
	if !errors.Is(err, errRequestContextMissing) {
		t.Fatalf("Stat = %v, want %v", err, errRequestContextMissing)
	}
	_, err = client.RunCommands(nil).Run(t.Context(), "true")
	if !errors.Is(err, errRequestContextMissing) {
		t.Fatalf("Run = %v, want %v", err, errRequestContextMissing)
	}
}
