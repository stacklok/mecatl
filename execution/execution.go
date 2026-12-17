// Package execution is an unstable provider client for Stacklok hosts. No
// compatibility promise.
package execution

import (
	"context"
	"crypto/tls"
	"time"

	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
)

// Client is a connection.
type Client struct {
	client *client.Client
}

// New connects over mTLS.
func New(endpoint string, tlsConfig *tls.Config) (*Client, error) {
	c, err := client.New(endpoint, tlsConfig)
	if err != nil {
		return nil, err
	}
	return &Client{client: c}, nil
}

// NewWithTLSFiles connects with reloadable files.
func NewWithTLSFiles(endpoint string, files TLSFiles) (*Client, error) {
	c, err := client.NewWithTLSFiles(endpoint, files)
	if err != nil {
		return nil, err
	}
	return &Client{client: c}, nil
}

// RunTLSReload reloads files periodically.
func (c *Client) RunTLSReload(ctx context.Context, interval time.Duration) {
	c.client.RunTLSReload(ctx, interval)
}

// Close disconnects.
func (c *Client) Close() {
	if c == nil {
		return
	}
	c.client.Close()
}

// CheckExecutorServices may return ErrExecutorServicesMissing.
func (c *Client) CheckExecutorServices(ctx context.Context) error {
	return c.client.CheckExecutorServices(ctx)
}

// EnsureTemplate creates a pending reference.
func (c *Client) EnsureTemplate(
	ctx context.Context,
	binding string,
	id string,
	revision string,
	owner Owner,
	operationID string,
	capabilities ...string,
) (EnsureEnvironmentResponse, error) {
	return c.client.EnsureTemplateCapabilities(
		ctx,
		binding,
		id,
		revision,
		owner,
		operationID,
		capabilities,
	)
}

// CommitReference publishes the reference.
func (c *Client) CommitReference(ctx context.Context, req ReferenceRequest) error {
	return c.client.CommitReference(ctx, req)
}

// AbortReference drops the reference.
func (c *Client) AbortReference(ctx context.Context, req ReferenceRequest) error {
	return c.client.AbortReference(ctx, req)
}

// ReleaseReference removes a published reference; retries are safe.
func (c *Client) ReleaseReference(ctx context.Context, req ReferenceRequest) error {
	return c.client.ReleaseReference(ctx, kubernetes.ReferenceReleaseRequest{
		Context: RequestContext{
			Environment: req.Environment,
			Owner:       req.Owner,
			BindingID:   req.BindingID,
		},
	})
}

// Attach reattaches an environment.
func (c *Client) Attach(
	ctx context.Context,
	req AttachEnvironmentRequest,
) (AttachEnvironmentResponse, error) {
	return c.client.Attach(ctx, req)
}

// AcquireRun claims a run.
func (c *Client) AcquireRun(ctx context.Context, req RunClaimRequest) (RunClaim, error) {
	return c.client.AcquireRun(ctx, req)
}

// RenewRun renews a claim.
func (c *Client) RenewRun(ctx context.Context, req RunClaimRequest) (RunClaim, error) {
	return c.client.RenewRun(ctx, req)
}

// ReleaseRun releases a claim.
func (c *Client) ReleaseRun(ctx context.Context, req RunClaimRequest) error {
	return c.client.ReleaseRun(ctx, req)
}

// Workspace is the run's files. A Refusal with CodeUnauthenticated and
// Retryable means a stale claim: RenewRun, then retry reads.
func (c *Client) Workspace(current RequestContextFunc) tool.Workspace {
	return c.client.RunWorkspace(current)
}

// Commands is the run's commands. Stale claims refuse as in Workspace.
func (c *Client) Commands(current RequestContextFunc) tool.CommandRunner {
	return c.client.RunCommands(current)
}

// Refusal returns the provider's refusal of a Workspace or Commands call,
// else nil.
func Refusal(err error) *Error {
	return client.Refusal(err)
}

// AdmissionRefusal explains an EnsureTemplate refusal.
func AdmissionRefusal(err error) (string, bool) {
	return client.AdmissionRefusal(err)
}
