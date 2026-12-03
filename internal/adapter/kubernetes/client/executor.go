package client

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	executionv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/execution/v1"
	executorv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/executor/v1"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	execclient "github.com/stacklok/mecatl/internal/executor/client"
)

// ErrExecutorServicesMissing reports a provider that does not serve the
// executor FileService and CommandService, such as one from an older release.
var ErrExecutorServicesMissing = errors.New(
	"execution provider does not serve the executor file and command services",
)

var errRequestContextMissing = errors.New("execution client: no request context func")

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

// RequestContextFunc returns the request context of the run a file or command
// call belongs to.
type RequestContextFunc func(context.Context) (kubernetes.RequestContext, error)

// Workspace returns the files of the run rc names, through the provider.
func (c *Client) Workspace(rc kubernetes.RequestContext) *execclient.Workspace {
	return c.RunWorkspace(fixedContext(rc))
}

// Commands returns the foreground commands of the run rc names, through the provider.
func (c *Client) Commands(rc kubernetes.RequestContext) *execclient.Runner {
	return c.RunCommands(fixedContext(rc))
}

// RunWorkspace is Workspace for the run that current returns at each call.
func (c *Client) RunWorkspace(current RequestContextFunc) *execclient.Workspace {
	return execclient.NewWorkspace(c, remoteRoot, executorRequestContext(current))
}

// RunCommands is Commands for the run that current returns at each call.
func (c *Client) RunCommands(current RequestContextFunc) *execclient.Runner {
	return execclient.NewRunner(c, remoteRoot, executorRequestContext(current))
}

func fixedContext(rc kubernetes.RequestContext) RequestContextFunc {
	return func(context.Context) (kubernetes.RequestContext, error) { return rc, nil }
}

func executorRequestContext(current RequestContextFunc) execclient.RequestContextFunc {
	if current == nil {
		return func(context.Context) (*executorv1.RequestContext, error) {
			return nil, errRequestContextMissing
		}
	}
	return func(ctx context.Context) (*executorv1.RequestContext, error) {
		rc, err := current(ctx)
		if err != nil {
			return nil, err
		}
		return executorContext(rc), nil
	}
}

func executorContext(rc kubernetes.RequestContext) *executorv1.RequestContext {
	return &executorv1.RequestContext{
		Environment: &executorv1.EnvironmentRef{
			Id:       rc.Environment.ID,
			Revision: rc.Environment.Revision,
		},
		Owner:           &executorv1.Owner{Issuer: rc.Owner.Issuer, Subject: rc.Owner.Subject},
		BindingId:       rc.BindingID,
		Epoch:           rc.Epoch,
		RunId:           rc.RunID,
		ClaimId:         rc.ClaimID,
		GrantGeneration: rc.GrantGeneration,
	}
}

// Refusal returns the provider's refusal of a file or command call that never
// reached the executor, and nil for any other error.
func Refusal(err error) *kubernetes.Error {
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
	code := kubernetes.ErrorCode(detail.GetCode())
	if !code.Valid() || st.Code() != grpcCodeForError(code) {
		return nil
	}
	return &kubernetes.Error{
		Code:      code,
		Message:   genericProviderMessage,
		Retryable: detail.GetRetryable(),
	}
}
