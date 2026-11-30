package executionclient

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/stacklok/mecatl/environment/executionclient/executionenv"
	"github.com/stacklok/mecatl/environment/executionclient/executorclient"
	executionv1 "github.com/stacklok/mecatl/environment/executionclient/gen/mecatl/execution/v1"
	executorv1 "github.com/stacklok/mecatl/environment/executionclient/gen/mecatl/executor/v1"
)

// ErrExecutorServicesMissing reports a provider that does not serve the
// executor FileService and CommandService, such as one from an older release.
var ErrExecutorServicesMissing = errors.New(
	"execution provider does not serve the executor file and command services",
)

// CheckExecutorServices reports whether the provider serves file and command calls.
func (c *Client) CheckExecutorServices(ctx context.Context) error {
	health := healthpb.NewHealthClient(c)
	for _, service := range []string{
		executorv1.FileService_ServiceDesc.ServiceName,
		executorv1.CommandService_ServiceDesc.ServiceName,
	} {
		resp, err := health.Check(ctx, &healthpb.HealthCheckRequest{Service: service})
		switch status.Code(err) {
		case codes.OK:
		case codes.Unimplemented, codes.NotFound:
			return ErrExecutorServicesMissing
		default:
			return decodeError(ctx, err)
		}
		if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			return ErrExecutorServicesMissing
		}
	}
	return nil
}

// RequestContextFunc returns the run credentials for each file or command call.
type RequestContextFunc func(context.Context) (executionenv.RequestContext, error)

// Workspace returns the files of the run rc names, through the provider.
func (c *Client) Workspace(rc executionenv.RequestContext) *executorclient.Workspace {
	return c.RunWorkspace(fixedContext(rc))
}

// Commands returns the foreground commands of the run rc names, through the provider.
func (c *Client) Commands(rc executionenv.RequestContext) *executorclient.Runner {
	return c.RunCommands(fixedContext(rc))
}

// RunWorkspace returns the files of the run current names at each call.
func (c *Client) RunWorkspace(current RequestContextFunc) *executorclient.Workspace {
	return executorclient.NewWorkspace(c, remoteRoot, executorRequestContext(current))
}

// RunCommands returns the foreground commands of the run current names at each call.
func (c *Client) RunCommands(current RequestContextFunc) *executorclient.Runner {
	return executorclient.NewRunner(c, remoteRoot, executorRequestContext(current))
}

func fixedContext(rc executionenv.RequestContext) RequestContextFunc {
	return func(context.Context) (executionenv.RequestContext, error) { return rc, nil }
}

func executorRequestContext(current RequestContextFunc) executorclient.RequestContextFunc {
	return func(ctx context.Context) (*executorv1.RequestContext, error) {
		rc, err := current(ctx)
		if err != nil {
			return nil, err
		}
		return executorContext(rc), nil
	}
}

// Refusal returns the provider's refusal of a file or command call that never
// reached the executor, and nil for any other error.
func Refusal(err error) *executionenv.Error {
	st, ok := status.FromError(err)
	if !ok {
		return nil
	}
	var forwarded bool
	var detail *executionv1.ErrorDetail
	for _, d := range st.Details() {
		switch d := d.(type) {
		case *executorv1.ErrorDetail:
			forwarded = forwarded ||
				d.GetReason() == executorv1.ErrorReason_ERROR_REASON_NOT_FORWARDED
		case *executionv1.ErrorDetail:
			detail = d
		}
	}
	if !forwarded || detail == nil {
		return nil
	}
	code := executionenv.ErrorCode(detail.GetCode())
	if !code.Valid() || st.Code() != grpcCodeForError(code) {
		return nil
	}
	return &executionenv.Error{
		Code:      code,
		Message:   GenericProviderMessage,
		Retryable: detail.GetRetryable(),
	}
}
