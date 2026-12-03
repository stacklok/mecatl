package placement

import (
	"context"
	"sync"
	"time"

	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	kubeclient "github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
	execclient "github.com/stacklok/mecatl/internal/executor/client"
)

const authorityResolveRequestTimeout = 10 * time.Second

type runContext struct {
	mu         sync.Mutex
	context    kubernetes.RequestContext
	expiresAt  time.Time
	renewClaim func(context.Context) error
}

func (g *runContext) current(_ context.Context) (kubernetes.RequestContext, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.context.ClaimID == "" || !time.Now().Before(g.expiresAt) {
		return kubernetes.RequestContext{}, &kubernetes.Error{Code: kubernetes.CodeUnauthenticated, Message: "run lease unavailable", Retryable: true}
	}
	return g.context, nil
}

func (g *runContext) refresh(ctx context.Context) (kubernetes.RequestContext, error) {
	g.mu.Lock()
	before := g.expiresAt
	if g.context.ClaimID == "" || !time.Now().Before(before) {
		g.mu.Unlock()
		return kubernetes.RequestContext{}, &kubernetes.Error{Code: kubernetes.CodeUnauthenticated, Message: "active run lease expired; retry the run", Retryable: true}
	}
	renew := g.renewClaim
	g.mu.Unlock()
	g.mu.Lock()
	if g.expiresAt.After(before) && time.Now().Before(g.expiresAt) {
		out := g.context
		g.mu.Unlock()
		return out, nil
	}
	g.mu.Unlock()
	if renew == nil {
		return kubernetes.RequestContext{}, &kubernetes.Error{Code: kubernetes.CodeUnauthenticated, Message: "active run lease cannot be renewed", Retryable: true}
	}
	if err := renew(ctx); err != nil {
		return kubernetes.RequestContext{}, err
	}
	return g.current(ctx)
}

func (g *runContext) expiry() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.expiresAt
}

func (g *runContext) replace(claim kubernetes.RunClaim) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.context.RunID, g.context.ClaimID, g.context.Epoch, g.context.GrantGeneration = claim.RunID, claim.ClaimID, claim.Epoch, claim.GrantGeneration
	g.expiresAt = claim.ExpiresAt
}

func staleRunClaim(err error) bool {
	refusal := kubeclient.Refusal(err)
	return refusal != nil && refusal.Code == kubernetes.CodeUnauthenticated && refusal.Retryable
}

// runWorkspace renews the run claim and retries a read-only call once when
// the provider refuses the claim as stale. Calls may run concurrently.
type runWorkspace struct {
	*execclient.Workspace
	credentials *runContext
}

var (
	_ tool.Workspace                 = (*runWorkspace)(nil)
	_ tool.WorkspaceNamespace        = (*runWorkspace)(nil)
	_ tool.AuthorityResourceResolver = (*runWorkspace)(nil)
)

func retryRead[T any](ctx context.Context, w *runWorkspace, call func() (T, error)) (T, error) {
	out, err := call()
	if !staleRunClaim(err) {
		return out, err
	}
	if _, refreshErr := w.credentials.refresh(ctx); refreshErr != nil {
		var zero T
		return zero, refreshErr
	}
	return call()
}

func (w *runWorkspace) Read(ctx context.Context, path string) ([]byte, error) {
	return retryRead(ctx, w, func() ([]byte, error) { return w.Workspace.Read(ctx, path) })
}

func (w *runWorkspace) ReadVersion(
	ctx context.Context,
	path string,
) ([]byte, tool.FileVersion, error) {
	type read struct {
		data    []byte
		version tool.FileVersion
	}
	out, err := retryRead(ctx, w, func() (read, error) {
		data, version, err := w.Workspace.ReadVersion(ctx, path)
		return read{data, version}, err
	})
	return out.data, out.version, err
}

func (w *runWorkspace) Stat(ctx context.Context, path string) (tool.FileInfo, error) {
	return retryRead(ctx, w, func() (tool.FileInfo, error) { return w.Workspace.Stat(ctx, path) })
}

func (w *runWorkspace) ReadDir(ctx context.Context, path string) ([]tool.FileInfo, error) {
	return retryRead(ctx, w, func() ([]tool.FileInfo, error) {
		return w.Workspace.ReadDir(ctx, path)
	})
}

func (w *runWorkspace) Glob(ctx context.Context, pattern string) ([]string, error) {
	return retryRead(ctx, w, func() ([]string, error) { return w.Workspace.Glob(ctx, pattern) })
}

func (w *runWorkspace) Grep(
	ctx context.Context,
	pattern string,
	pathGlob string,
) ([]tool.GrepMatch, error) {
	return retryRead(ctx, w, func() ([]tool.GrepMatch, error) {
		return w.Workspace.Grep(ctx, pattern, pathGlob)
	})
}

func (w *runWorkspace) AuthorityResourcePath(path string) (target, workspace string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), authorityResolveRequestTimeout)
	defer cancel()
	out, err := retryRead(ctx, w, func() ([2]string, error) {
		target, workspace, err := w.Workspace.AuthorityResourcePath(path)
		return [2]string{target, workspace}, err
	})
	return out[0], out[1], err
}
