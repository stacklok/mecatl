// Package fake is a test-only executor over memfs and scripted commands.
package fake

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	executorv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/executor/v1"
	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/internal/executor/server/commands"
	"github.com/stacklok/mecatl/internal/executor/server/files"
)

// Executor configures NewClient; a nil service stays unregistered.
type Executor struct {
	Files          *memfs.Workspace
	FileOptions    []files.Option
	Commands       *Runner
	CommandOptions []commands.Option
}

// NewClient serves e in process for the test's lifetime.
func NewClient(t testing.TB, e Executor) *grpc.ClientConn {
	t.Helper()
	gs := grpc.NewServer()
	if e.Files != nil {
		opts := append(
			[]files.Option{files.WithPathEscapeErrors(memfs.ErrPathEscape)},
			e.FileOptions...,
		)
		srv, err := files.New(e.Files, opts...)
		if err != nil {
			t.Fatal(err)
		}
		executorv1.RegisterFileServiceServer(gs, srv)
	}
	if e.Commands != nil {
		srv, err := commands.New(e.Commands, e.CommandOptions...)
		if err != nil {
			t.Fatal(err)
		}
		executorv1.RegisterCommandServiceServer(gs, srv)
	}
	lis := bufconn.Listen(1 << 20)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///memexecutor",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}
