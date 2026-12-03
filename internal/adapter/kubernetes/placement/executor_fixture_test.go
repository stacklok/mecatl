package placement

import (
	"context"
	"io"
	"sync"
	"testing"

	"google.golang.org/grpc"

	executorv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/executor/v1"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/fixture"
)

const (
	remoteRoot               = "/workspace"
	opFileRead               = "file.read"
	opFileResolveAuthority   = "file.resolve_authority"
	opCommandStart           = "command.start"
	executorRemoteRootTarget = remoteRoot + "/main.go"
)

type executorCall struct {
	Operation string
	Command   string
}

// recordingExecutor answers reads and commands with fixed content and records
// each call; with executed set, it reports each call there and waits for release.
type recordingExecutor struct {
	executorv1.UnimplementedFileServiceServer
	executorv1.UnimplementedCommandServiceServer
	data, version  []byte
	stdout, stderr string
	mu             sync.Mutex
	operations     []string
	executed       chan executorCall
	release        <-chan struct{}
}

func (e *recordingExecutor) conn(t *testing.T) grpc.ClientConnInterface {
	t.Helper()
	return fixture.ServeExecutor(t, func(s *grpc.Server) {
		executorv1.RegisterFileServiceServer(s, e)
		executorv1.RegisterCommandServiceServer(s, e)
	})
}

func (e *recordingExecutor) record(ctx context.Context, call executorCall) error {
	e.mu.Lock()
	e.operations = append(e.operations, call.Operation)
	e.mu.Unlock()
	if e.executed == nil {
		return nil
	}
	select {
	case e.executed <- call:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-e.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func orDefault[T ~[]byte | ~string](v T, fallback T) T {
	if len(v) == 0 {
		return fallback
	}
	return v
}

func (e *recordingExecutor) ResolveAuthorityPath(
	ctx context.Context,
	_ *executorv1.ResolveAuthorityPathRequest,
) (*executorv1.ResolveAuthorityPathResponse, error) {
	if err := e.record(ctx, executorCall{Operation: opFileResolveAuthority}); err != nil {
		return nil, err
	}
	return &executorv1.ResolveAuthorityPathResponse{
		Target:    executorRemoteRootTarget,
		Workspace: remoteRoot,
	}, nil
}

func (e *recordingExecutor) ReadFile(
	_ *executorv1.ReadFileRequest,
	stream grpc.ServerStreamingServer[executorv1.ReadFileResponse],
) error {
	if err := e.record(stream.Context(), executorCall{Operation: opFileRead}); err != nil {
		return err
	}
	return stream.Send(&executorv1.ReadFileResponse{
		Data:    orDefault(e.data, []byte("package main\n")),
		Version: &executorv1.FileVersion{Token: orDefault(e.version, []byte("v1"))},
	})
}

func (e *recordingExecutor) RunCommand(
	stream grpc.BidiStreamingServer[executorv1.RunCommandRequest, executorv1.RunCommandResponse],
) error {
	first, err := stream.Recv()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	call := executorCall{Operation: opCommandStart, Command: first.GetStart().GetCommand()}
	if err := e.record(stream.Context(), call); err != nil {
		return err
	}
	for _, event := range []*executorv1.RunCommandResponse{
		{Event: &executorv1.RunCommandResponse_Started{Started: &executorv1.CommandStarted{}}},
		{
			Event: &executorv1.RunCommandResponse_Stdout{
				Stdout: []byte(orDefault(e.stdout, "out\xff")),
			},
		},
		{
			Event: &executorv1.RunCommandResponse_Stderr{
				Stderr: []byte(orDefault(e.stderr, "err\xe2")),
			},
		},
		{Event: &executorv1.RunCommandResponse_Result{Result: &executorv1.CommandResult{
			State: executorv1.CommandState_COMMAND_STATE_SUCCEEDED,
		}}},
	} {
		if err := stream.Send(event); err != nil {
			return err
		}
	}
	return nil
}
