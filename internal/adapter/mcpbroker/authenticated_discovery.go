package mcpbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	toolhiveauth "github.com/stacklok/toolhive/pkg/auth"
	"github.com/stacklok/toolhive/pkg/vmcp"
	"github.com/stacklok/toolhive/pkg/vmcp/aggregator"
	"golang.org/x/oauth2"

	"github.com/stacklok/mecatl/internal/identitybroker"
)

// ErrAuthenticatedDiscovery reports a provider-scoped capability discovery
// failure without exposing a provider key, broker credential, or upstream state.
var ErrAuthenticatedDiscovery = errors.New("mcpbroker: authenticated capability discovery failed")

// AuthenticatedCapabilities is the neutral, copied result of discovering one
// protected backend. It deliberately contains no ToolHive capability value or
// authentication material.
type AuthenticatedCapabilities struct {
	Backend string
	Tools   []ToolDefinition
}

// capabilityQuerier intentionally exposes no aggregate query operation. The
// ToolHive aggregate operation is fail-soft, so catalogue admission proves each
// configured protected backend independently.
type capabilityQuerier interface {
	QueryCapabilities(context.Context, vmcp.Backend) (*aggregator.BackendCapabilities, error)
}

type backendLookup interface {
	Get(context.Context, string) *vmcp.Backend
}

type authenticatedDiscovery struct {
	capabilities capabilityQuerier
	backends     backendLookup
	incoming     func(http.Handler) http.Handler
}

type privateResponseWriter struct {
	header http.Header
	status int
}

func (w *privateResponseWriter) Header() http.Header { return w.header }

func (w *privateResponseWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(body), nil
}

func (w *privateResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

// QueryAuthenticatedCapabilities sends the opaque outer broker credential
// through ToolHive's incoming identity middleware before making one
// backend-scoped capability query. Mecatl never reads ToolHive's token-session
// claim or retrieves an upstream provider credential.
func (p *Process) QueryAuthenticatedCapabilities(ctx context.Context, credential oauth2.TokenSource, backend string) (AuthenticatedCapabilities, error) {
	if p != nil && p.queryAuthenticated != nil {
		return p.queryAuthenticated(ctx, credential, backend)
	}
	if p == nil || p.discovery == nil || credential == nil || backend == "" {
		return AuthenticatedCapabilities{}, ErrAuthenticatedDiscovery
	}
	queryCtx, release, ok := p.discoveryContext(ctx)
	if !ok {
		return AuthenticatedCapabilities{}, ErrAuthenticatedDiscovery
	}
	defer release()

	configured, ok := p.discovery.protectedBackend(queryCtx, backend)
	if !ok {
		return AuthenticatedCapabilities{}, ErrAuthenticatedDiscovery
	}
	brokerToken, err := credential.Token()
	if err != nil || !validBearerToken(brokerToken) || queryCtx.Err() != nil {
		return AuthenticatedCapabilities{}, ErrAuthenticatedDiscovery
	}

	return p.discovery.query(queryCtx, brokerToken.AccessToken, backend, configured)
}

var (
	// errGatewayListingFailed reports a gateway listing for a configured
	// server that failed or listed a tool the catalogue refuses.
	errGatewayListingFailed = fmt.Errorf("%w: the gateway's tool listing for a configured server failed", ErrAuthenticatedDiscovery)
	// errGatewayListedNoTools reports a gateway listing for a configured
	// server that listed no tools.
	errGatewayListedNoTools = fmt.Errorf("%w: the gateway listed no tools for a configured server", ErrAuthenticatedDiscovery)
)

// catalogueCredential is what a catalogue freeze discovers each backend
// with: the MCP broker's own sign-in for in-process discovery, and the
// identity broker's per-listing tokens for a gateway route.
type catalogueCredential struct {
	oauth   oauth2.TokenSource
	listing *gatewayListing
}

// discoverBackend discovers backend's tools for the catalogue: through the
// gateway's listing for a gateway route, in process otherwise.
func (r *Runtime) discoverBackend(ctx context.Context, credential catalogueCredential, backend string) (AuthenticatedCapabilities, error) {
	if r.gateway == nil || !r.gatewayRoutes(backend) {
		if credential.oauth == nil {
			return AuthenticatedCapabilities{}, ErrAuthenticatedDiscovery
		}
		return r.discovery.QueryAuthenticatedCapabilities(ctx, credential.oauth, backend)
	}
	if credential.listing == nil {
		return AuthenticatedCapabilities{}, errGatewayListingFailed
	}
	// The tools listed were sent with this one token, so it is the one
	// scrubbed for.
	listed, token, err := credential.listing.list(ctx, backend)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return AuthenticatedCapabilities{}, ctxErr
		}
		return AuthenticatedCapabilities{}, err
	}
	if len(listed) == 0 {
		return AuthenticatedCapabilities{}, errGatewayListedNoTools
	}
	// A server whose provider the user has not connected lists only the
	// gateway's sign-in tool. It is admitted as the server's one route, under
	// Mecatl's own description, so the rest of the workspace is not held up;
	// beside other tools, which such a server has none of, it fails the
	// listing.
	signIn := slices.ContainsFunc(listed, func(t GatewayTool) bool { return t.SignIn })
	if signIn && len(listed) != 1 {
		return AuthenticatedCapabilities{}, errGatewayListingFailed
	}
	if signIn {
		listed = []GatewayTool{{Name: listed[0].Name, Description: fmt.Sprintf(signInDescription, backend), InputSchema: listed[0].InputSchema}}
	}
	capabilities, err := gatewayCapabilities(backend, listed, token)
	if err != nil {
		return AuthenticatedCapabilities{}, err
	}
	if signIn {
		capabilities.Tools[0].SignIn = true
	}
	return capabilities, nil
}

// gatewayCapabilities is listed, the tools the gateway listed for backend
// with token, as the catalogue's neutral definitions, checked as discovered
// capabilities are and scrubbed for token. A listed tool the catalogue
// refuses fails the listing (errGatewayListingFailed).
func gatewayCapabilities(backend string, listed []GatewayTool, token identitybroker.Token) (AuthenticatedCapabilities, error) {
	candidates := make([]vmcp.Tool, len(listed))
	for i, tool := range listed {
		readOnly := tool.ReadOnly
		candidates[i] = vmcp.Tool{BackendID: backend, Name: tool.Name, Description: tool.Description,
			InputSchema: tool.InputSchema, Annotations: &vmcp.ToolAnnotations{ReadOnlyHint: &readOnly}}
	}
	capabilities, err := neutralCapabilities(backend, &aggregator.BackendCapabilities{Tools: candidates}, []string{token.Value()})
	if err != nil {
		return AuthenticatedCapabilities{}, errGatewayListingFailed
	}
	return capabilities, nil
}

// signInDescription is the model-visible description of a server's sign-in
// route, given the server's name. Mecatl writes it, not the gateway: the
// gateway's says to list tools again, which the model cannot do.
// Shortcut: a connected server's tools join the session only when the user refreshes its MCP tools; removed by #3101 (the session lists a newly connected server again without a manual refresh).
const signInDescription = "Connect the user's account for the %s MCP server, whose tools are not available in this session until they do. " +
	"Call it to get the link the user opens to connect. Once they have connected, they refresh the session's MCP tools to make the server's tools available."

func (d *authenticatedDiscovery) query(ctx context.Context, brokerToken, backend string, configured *vmcp.Backend) (AuthenticatedCapabilities, error) {
	var result AuthenticatedCapabilities
	var queryErr error
	terminal := http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		if _, authenticated := toolhiveauth.IdentityFromContext(request.Context()); !authenticated {
			queryErr = ErrAuthenticatedDiscovery
			return
		}
		capabilities, err := d.capabilities.QueryCapabilities(request.Context(), *configured)
		// A backend pending its provider's connection answers with no
		// capabilities; discovery needs them, so it fails as an error would.
		if err != nil || capabilities == nil || capabilities.Pending != nil || capabilities.BackendID != backend || request.Context().Err() != nil {
			queryErr = ErrAuthenticatedDiscovery
			return
		}
		result, queryErr = neutralCapabilities(backend, capabilities, []string{brokerToken})
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mecatl.invalid/private/toolhive-discovery",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		return AuthenticatedCapabilities{}, ErrAuthenticatedDiscovery
	}
	request.Header.Set("Authorization", "Bearer "+brokerToken)
	request.Header.Set("Content-Type", "application/json")
	response := &privateResponseWriter{header: make(http.Header)}
	d.incoming(terminal).ServeHTTP(response, request)
	if queryErr != nil || response.status >= http.StatusBadRequest || result.Backend != backend {
		return AuthenticatedCapabilities{}, ErrAuthenticatedDiscovery
	}
	return result, nil
}

// discoveryContext admits a discovery request only while the process is live.
// The returned context retains the caller's cancellation semantics and is also
// cancelled when the process closes. context.AfterFunc avoids a forwarding
// goroutine per request.
func (p *Process) discoveryContext(ctx context.Context) (context.Context, func(), bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.lifecycleMu.Lock()
	if p.closed || ctx.Err() != nil {
		p.lifecycleMu.Unlock()
		return nil, nil, false
	}
	processCtx := p.ctx
	if processCtx == nil {
		processCtx = context.Background()
	}
	if processCtx.Err() != nil {
		p.lifecycleMu.Unlock()
		return nil, nil, false
	}
	p.lifecycleMu.Unlock()

	combined, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(processCtx, func() { cancel(context.Cause(processCtx)) })
	if combined.Err() != nil {
		stop()
		cancel(nil)
		return nil, nil, false
	}
	return combined, func() {
		stop()
		cancel(nil)
	}, true
}

func (d *authenticatedDiscovery) protectedBackend(ctx context.Context, backend string) (*vmcp.Backend, bool) {
	if d == nil || d.capabilities == nil || d.backends == nil || d.incoming == nil {
		return nil, false
	}
	configured := d.backends.Get(ctx, backend)
	if configured == nil || configured.AuthConfig == nil || configured.AuthConfig.UpstreamInject == nil || configured.AuthConfig.UpstreamInject.ProviderName == "" {
		return nil, false
	}
	return configured, true
}

func neutralCapabilities(backend string, capabilities *aggregator.BackendCapabilities, private []string) (AuthenticatedCapabilities, error) {
	seen := make(map[string]struct{}, len(capabilities.Tools))
	result := AuthenticatedCapabilities{Backend: backend, Tools: make([]ToolDefinition, 0, len(capabilities.Tools))}
	for _, candidate := range capabilities.Tools {
		definition, err := neutralToolDefinition(backend, candidate, private)
		if err != nil {
			return AuthenticatedCapabilities{}, err
		}
		if _, duplicate := seen[candidate.Name]; duplicate {
			return AuthenticatedCapabilities{}, ErrAuthenticatedDiscovery
		}
		seen[candidate.Name] = struct{}{}
		result.Tools = append(result.Tools, definition)
	}
	return result, nil
}

func neutralToolDefinition(backend string, candidate vmcp.Tool, private []string) (ToolDefinition, error) {
	if candidate.BackendID != backend || containsPrivateCapabilityMaterial(candidate, private) || !validDiscoveredToolName(candidate.Name) || !utf8.ValidString(candidate.Description) || len(candidate.Description) > 64<<10 {
		return ToolDefinition{}, ErrAuthenticatedDiscovery
	}
	schema, err := json.Marshal(candidate.InputSchema)
	if err != nil || len(schema) > 1<<20 || !json.Valid(schema) || containsPrivateString(string(schema), private) {
		return ToolDefinition{}, ErrAuthenticatedDiscovery
	}
	var schemaObject map[string]any
	if json.Unmarshal(schema, &schemaObject) != nil || schemaObject == nil {
		return ToolDefinition{}, ErrAuthenticatedDiscovery
	}
	readOnly := candidate.Annotations != nil && candidate.Annotations.ReadOnlyHint != nil && *candidate.Annotations.ReadOnlyHint
	return ToolDefinition{Backend: backend, Name: "mcp__" + backend + "__" + candidate.Name,
		Description: candidate.Description, Schema: append(json.RawMessage(nil), schema...), ReadOnly: readOnly}, nil
}

func validDiscoveredToolName(name string) bool {
	if name == "" {
		return false
	}
	for _, char := range name {
		valid := char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' || char == '-' || char == '.'
		if !valid {
			return false
		}
	}
	return true
}

func containsPrivateCapabilityMaterial(candidate vmcp.Tool, private []string) bool {
	return containsPrivateString(candidate.Name, private) || containsPrivateString(candidate.Description, private) || containsPrivateValue(candidate.InputSchema, private)
}

func containsPrivateValue(value any, private []string) bool {
	switch typed := value.(type) {
	case string:
		return containsPrivateString(typed, private)
	case []any:
		for _, item := range typed {
			if containsPrivateValue(item, private) {
				return true
			}
		}
	case map[string]any:
		for key, item := range typed {
			if containsPrivateString(key, private) || containsPrivateValue(item, private) {
				return true
			}
		}
	}
	return false
}

func containsPrivateString(value string, private []string) bool {
	for _, item := range private {
		if item != "" && strings.Contains(value, item) {
			return true
		}
	}
	return false
}
