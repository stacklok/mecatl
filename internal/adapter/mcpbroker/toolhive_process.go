package mcpbroker

import (
	"context"
	"crypto"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stacklok/toolhive/pkg/audit"
	toolhiveauth "github.com/stacklok/toolhive/pkg/auth"
	"github.com/stacklok/toolhive/pkg/auth/upstreamtoken"
	"github.com/stacklok/toolhive/pkg/authserver"
	"github.com/stacklok/toolhive/pkg/authserver/runner"
	"github.com/stacklok/toolhive/pkg/authserver/server/registration"
	"github.com/stacklok/toolhive/pkg/authserver/storage"
	"github.com/stacklok/toolhive/pkg/authserver/storage/redisstore"
	"github.com/stacklok/toolhive/pkg/oauthproto"
	"github.com/stacklok/toolhive/pkg/vmcp"
	"github.com/stacklok/toolhive/pkg/vmcp/aggregator"
	vmcpauth "github.com/stacklok/toolhive/pkg/vmcp/auth"
	"github.com/stacklok/toolhive/pkg/vmcp/auth/factory"
	"github.com/stacklok/toolhive/pkg/vmcp/auth/strategies"
	authtypes "github.com/stacklok/toolhive/pkg/vmcp/auth/types"
	"github.com/stacklok/toolhive/pkg/vmcp/callbinding"
	vmcpclient "github.com/stacklok/toolhive/pkg/vmcp/client"
	vmcpconfig "github.com/stacklok/toolhive/pkg/vmcp/config"
	"github.com/stacklok/toolhive/pkg/vmcp/router"
	vmcpserver "github.com/stacklok/toolhive/pkg/vmcp/server"
	vmcpsession "github.com/stacklok/toolhive/pkg/vmcp/session"
	"golang.org/x/oauth2"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	mcpadapter "github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

const (
	toolHiveBasePath = "/v1/mcp/broker"
	toolHiveMCPPath  = toolHiveBasePath + "/mcp"
	// scopeOpenID is the OpenID Connect scope.
	scopeOpenID = "openid"
)

type ownedResource struct {
	name  string
	close func() error
}

// Process is the single owner of a valid broker Runtime and all bundled
// ToolHive resources. ToolHive values never cross the neutral broker boundary.
type Process struct {
	Runtime  *Runtime
	Handlers HandlerBundle
	// CallbackPath is the mount path of Handlers.Callback; empty when the
	// process has no callback URL.
	CallbackPath string
	// AS2 is the embedded authorization server as the identity broker's AS-2;
	// nil unless ToolHiveConfig.BrokerClient set it up.
	AS2 *AS2
	// Gateway is the embedded gateway; nil unless ToolHiveConfig.GatewayCalls
	// installed it.
	Gateway Gateway

	// auditLogFile is the file the vMCP appends its audit events to; empty
	// when it records none or writes them to standard output.
	auditLogFile       string
	ctx                context.Context
	cancel             context.CancelFunc
	lifecycleMu        sync.Mutex
	closed             bool
	construction       toolHiveConstruction
	discovery          *authenticatedDiscovery
	auth               *runner.EmbeddedAuthServer // nil without protected upstreams
	protectedTarget    *oauthRoute
	queryAuthenticated func(context.Context, oauth2.TokenSource, string) (AuthenticatedCapabilities, error)
	resources          []ownedResource
	closeOnce          sync.Once
	closeErr           error
}

// processPublicationGate is bound once to the exact runtime it owns. It never
// holds a runtime/session lock while waiting for process lifecycle admission.
type processPublicationGate struct {
	process *Process
	runtime *Runtime
}

func (g processPublicationGate) WhileOpen(commit func() error) error {
	p := g.process
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	if p.closed || p.Runtime != g.runtime || (p.ctx != nil && p.ctx.Err() != nil) {
		return ErrAuthenticatedDiscovery
	}
	return commit()
}

func (p *Process) configureRuntime(occupied []string) {
	connectors := make([]configuredConnector, len(p.construction.backends))
	for i, backend := range p.construction.backends {
		_, protected := p.construction.providerByBackend[backend.ID]
		connectors[i] = configuredConnector{id: backend.ID, name: connectorDisplayName(backend.Name), protected: protected}
	}
	p.Runtime.configureEnrollment(enrollmentConfig{
		backends: p.construction.protectedBackends, occupied: occupied,
		connectors: connectors, target: p.protectedTarget,
	}, p, processPublicationGate{process: p, runtime: p.Runtime})
	p.protectedTarget = p.Runtime.enrollment.target
}

type toolHiveProcessOptions struct {
	runtimeOptions                []Option
	brokerHTTPClient              *http.Client
	allowLoopbackUpstreamsForTest bool
	// localAuthStoreForTest wraps an auth store construction creates itself,
	// so tests can observe its Close.
	localAuthStoreForTest func(storage.Storage) storage.Storage
}

// NewToolHiveProcess discovers anonymous upstreams, constructs one ordered
// ToolHive process, and returns only after the Runtime and every owned resource
// are valid. Any partial construction is rolled back in reverse dependency order.
func NewToolHiveProcess(ctx context.Context, config ToolHiveConfig, options ...Option) (*Process, error) {
	return newToolHiveProcess(ctx, config, toolHiveProcessOptions{runtimeOptions: append([]Option(nil), options...)})
}

//nolint:gocyclo // Broker construction is one ordered admission transaction with reverse-order rollback.
func newToolHiveProcess(ctx context.Context, config ToolHiveConfig, options toolHiveProcessOptions) (*Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if client := config.BrokerClient; client != nil {
		if client.ID == "" || client.KeySetFile == "" {
			return nil, fmt.Errorf("%w: broker client needs an ID and a JWK Set file", ErrInvalidCatalogue)
		}
		if err := checkKeySetFile(client.KeySetFile); err != nil {
			return nil, fmt.Errorf("%w: broker client: %w", ErrInvalidCatalogue, err)
		}
	}
	signingKeys, err := config.signingKeyRunConfig()
	if err != nil {
		return nil, err
	}
	diag := config.Diagnostics
	if diag == nil {
		diag = port.NopDiagnostics{}
	}
	diag = diag.With("component", "mcpbroker")
	issuer, err := toolHiveIssuer(config.CallbackURL, hasProtected(config.Profiles))
	if err != nil {
		return nil, err
	}
	construction, err := compileToolHiveConstruction(config.Profiles, issuer)
	if err != nil {
		return nil, err
	}
	if options.allowLoopbackUpstreamsForTest {
		for i := range construction.upstreams {
			if oauth := construction.upstreams[i].OAuth2Config; oauth != nil {
				oauth.AllowPrivateIPs = true
				oauth.InsecureAllowHTTP = true
			}
		}
	}
	// AS-2's trust is checked before anonymous discovery contacts anything.
	as2 := config.BrokerClient != nil && len(construction.upstreams) != 0
	resource := issuer
	var trust *AS1Trust
	if as2 {
		resource = as2Resource(issuer)
		trust = config.AS1Trust
	}
	if trust != nil {
		if err := trust.check(); err != nil {
			return nil, err
		}
		if backend, taken := construction.backendOfProvider(as2CompanyIdPUpstream); taken {
			return nil, fmt.Errorf("%w: upstream %q maps to provider %q, which AS-2's company IdP sign-in uses", ErrInvalidCatalogue, backend, as2CompanyIdPUpstream)
		}
		// The company IdP is AS-2's first upstream: the one that signs users
		// in and that AS-2 resolves ID-JAG users through. The provider
		// upstreams follow it.
		construction.upstreams = append([]authserver.UpstreamRunConfig{as2CompanyIdPRunConfig(trust.CompanyIdP, issuer)}, construction.upstreams...)
	}
	routes, err := discoverAnonymous(ctx, construction.anonymous, config.Occupied)
	if err != nil {
		return nil, err
	}
	protectedTarget, err := newToolHiveProtectedTarget(issuer, resource, config.CallbackURL, len(construction.upstreams) != 0)
	if err != nil {
		return nil, err
	}
	var connectClient *oauthRoute
	// providerConnect is whether AS-2 serves its connect entry point.
	providerConnect := false
	if trust != nil {
		if connectClient, err = newToolHiveConnectClient(issuer, resource); err != nil {
			return nil, err
		}
	}
	staticRoutes, err := compileStaticProtectedRoutes(construction, protectedTarget, routes, config.Occupied)
	if err != nil {
		return nil, err
	}
	// Static protected declarations are visible before enrollment so a first call
	// can initiate the ToolHive-owned bundle authorization. Catalogue freezing
	// filters these oauth routes when it builds the enrolled replacement.
	routes = append(routes, staticRoutes...)
	sortRoutes(routes)
	catalogue := &Catalogue{routes: routes}
	caller := anonymousCaller(construction.anonymous)
	runtimeOptions := append([]Option(nil), options.runtimeOptions...)
	runtimeOptions = append(runtimeOptions,
		withDiagnostics(diag),
		WithAuthorizedCaller(toolHiveProtectedCaller(issuer+"/mcp", options.brokerHTTPClient, diag)),
		WithQueryCaller(toolHiveQueryCaller(construction.anonymous, issuer+"/mcp", options.brokerHTTPClient)),
	)
	if protectedTarget != nil {
		// Every configured protected upstream may lack a static tool
		// declaration (workspace enrollment only), in which case the compiled
		// catalogue has no oauth route at all: force the hardened token client
		// into existence for the Process-owned target regardless.
		runtimeOptions = append(runtimeOptions, withHardenedTokenEndpoint(protectedTarget.tokenEndpoint))
	}
	runtime, err := New(catalogue, caller, runtimeOptions...)
	if err != nil {
		return nil, err
	}
	if options.brokerHTTPClient == nil && runtime.oauth.allowLoopback {
		// The loopback-only OAuth option may also supply the trusted client for
		// the in-process TLS vMCP endpoint. Production callers cannot enable this
		// path because WithOAuthLoopbackForTest requires a test helper.
		client := runtime.oauth.testBrokerHTTPClient
		if client == nil {
			client = runtime.oauth.httpClient
		}
		runtime.authorizedCaller = toolHiveProtectedCaller(issuer+"/mcp", client, diag)
		runtime.queryCaller = toolHiveQueryCaller(construction.anonymous, issuer+"/mcp", client)
	}

	processCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	process := &Process{Runtime: runtime, ctx: processCtx, cancel: cancel, construction: construction, protectedTarget: protectedTarget}
	process.configureRuntime(config.Occupied)
	protectedTarget = process.protectedTarget
	process.resources = append(process.resources, ownedResource{name: "process-context", close: func() error { cancel(); return nil }})
	rollback := func(cause error) (*Process, error) {
		process.rollback()
		return nil, cause
	}

	outgoing := vmcpauth.NewDefaultOutgoingAuthRegistry()
	if err := outgoing.RegisterStrategy(authtypes.StrategyTypeUnauthenticated, strategies.NewUnauthenticatedStrategy()); err != nil {
		return rollback(fmt.Errorf("mcpbroker: register anonymous strategy: %w", err))
	}

	var auth *runner.EmbeddedAuthServer
	var callBinding *callbinding.Binding
	var incoming func(http.Handler) http.Handler
	var authInfo http.Handler
	if len(construction.upstreams) != 0 {
		if protectedTarget == nil {
			return rollback(fmt.Errorf("%w: protected ToolHive target is required", ErrInvalidCatalogue))
		}
		// Shortcut: the embedded authorization server sets no HMAC secret, and no signing key unless config.SigningKeyFile names one, which mecak8s allows only with the identity broker on and an embedded gateway entry, so ToolHive generates them at each start and the authorization codes and refresh tokens, and without the key the tokens, they protect do not survive a restart; removed by #2869 (the HMAC secret, and the signing key with the identity broker off).
		runConfig := &authserver.RunConfig{
			SchemaVersion: "v1", Issuer: issuer, AllowedAudiences: []string{resource}, Upstreams: construction.upstreams,
			SigningKeyConfig: signingKeys,
		}
		if as2 {
			runConfig.InboundGrants, runConfig.TrustedIssuers = as2RunConfig(*config.BrokerClient, issuer, resource, trust)
		}
		client, err := registration.New(registration.Config{
			ID:                      protectedTarget.clientID,
			Secret:                  protectedTarget.clientSecret,
			RedirectURIs:            []string{config.CallbackURL},
			TokenEndpointAuthMethod: oauthproto.TokenEndpointAuthMethodClientSecretBasic,
			GrantTypes:              []string{oauthproto.GrantTypeAuthorizationCode, oauthproto.GrantTypeRefreshToken},
			ResponseTypes:           []string{oauthproto.ResponseTypeCode},
			Scopes:                  []string{scopeOpenID, "offline_access"},
			Audience:                []string{resource},
		})
		if err != nil {
			return rollback(fmt.Errorf("mcpbroker: construct embedded authorization client: %w", err))
		}
		// A restart between a user starting an OAuth authorization and
		// completing it in their browser must not lose the pending-state
		// record. Composition supplies a Redis-backed store whenever the
		// operator already configured Redis for the session store
		// (ToolHiveConfig.AuthStorage); otherwise this falls back to the
		// in-memory default, which does not survive a process restart.
		// ToolHive only borrows the store. Once its constructor is reached the
		// process closes the store, caller-supplied or not: on that
		// constructor's failure, or with the authorization server. Before
		// then only a store created here is closed; a caller-supplied
		// AuthStorage stays the caller's.
		authStore, closeLocalStore := config.AuthStorage, func() {}
		if authStore == nil {
			if config.AuthRedisClient != nil {
				// Closing it closes AuthRedisClient, which composition also
				// closes on failure; go-redis Close is idempotent.
				authStore = redisstore.NewRedisStorageWithClient(
					config.AuthRedisClient,
					toolHiveAuthStoragePrefix,
				)
			} else {
				authStore = storage.NewMemoryStorage()
			}
			if options.localAuthStoreForTest != nil {
				authStore = options.localAuthStoreForTest(authStore)
			}
			closeLocalStore = func() { _ = authStore.Close() }
		}
		if err := authStore.RegisterClient(processCtx, client); err != nil {
			closeLocalStore()
			return rollback(fmt.Errorf("mcpbroker: register embedded authorization client: %w", err))
		}
		if connectClient != nil {
			if err := registerConnectClient(processCtx, authStore, connectClient); err != nil {
				closeLocalStore()
				return rollback(err)
			}
		}
		if signIn := config.TestSeam.signInClient(); as2 && signIn != nil {
			if err := registerSignInClient(processCtx, authStore, signIn.ID, signIn.RedirectURI, resource); err != nil {
				closeLocalStore()
				return rollback(err)
			}
		}
		var authOptions []runner.EmbeddedAuthServerOption
		if as2 {
			// AS-2's gateway tokens are typed at+jwt (RFC 9068), as step (8)
			// requires; the vMCP is the only resource server they reach.
			authOptions = append(authOptions, runner.WithAccessTokenType(as2AccessTokenType))
			registry, err := callEntryRegistry()
			if err != nil {
				closeLocalStore()
				return rollback(err)
			}
			authOptions = append(authOptions, runner.WithAuthorizationDetailsRegistry(registry))
		}
		if trust != nil {
			// With AS-2's trust in AS-1, provider credentials are kept per AS-2
			// user, not per AS-2 login, so the gateway token an ID-JAG is
			// redeemed for, which comes from no login, reads the credentials
			// its user connected. AS-2's Redis prefix (toolHiveAuthStoragePrefix)
			// separates its keys from Mecatl's session store, not from another
			// installation's: the prefix is the same everywhere, so two
			// installations on one Redis database would share provider rows,
			// which are keyed by user and provider. Each installation needs its
			// own Redis database. AS-1 keeps its state in memory.
			// ToolHive refuses storage that is already user-keyed.
			// Shortcut: provider credentials are unencrypted at rest and never deleted, as there is no disconnect, no user deletion, and no clean-up of a removed upstream's rows; removed by #2870 (provider tokens encrypted and deleted) and #2570 (sign-out and user deletion).
			authOptions = append(authOptions, runner.WithUserKeyedUpstreamStorage())
			if config.GatewayCalls != nil {
				// The company IdP is the first leg, and ToolHive keeps every
				// failure on it fatal, so a leg skipped here is always a
				// provider's: a cancelled or failed provider leg ends the
				// sign-in with a code and no credential for that provider.
				// A credential an earlier sign-in stored for a skipped
				// provider is kept even if it can no longer be refreshed.
				// ToolHive's token validator answers 401 for such a
				// credential (pkg/auth/token.go:1887-1890 at v0.71.0) only after
				// loading the user's credentials, which it does only for a
				// token from an interactive sign-in (loadUpstreamTokens,
				// token.go:1670-1694): a gateway token carries the
				// delegated-access marker and no tsid (classifyRoute,
				// token.go:1788), so it loads none. Only with gateway calls
				// is every protected backend a gateway route (checkGateway,
				// and errOAuthRouteOutsideGateway in internal/app), so no
				// interactive token reaches the vMCP: the connect callback
				// redeems no code. Without them, protected calls
				// use the MCP broker's own sign-in at AS-2, whose token a
				// dead kept credential would make unusable for every call,
				// so a failed leg stays fatal there. The inject strategy
				// reads only the called backend's provider, so a dead kept
				// credential fails only that backend's calls, as it would
				// without a skip. ToolHive requires every replica sharing
				// the storage to run with the option before it is enabled;
				// AS-2 runs as one replica with a Recreate rollout.
				authOptions = append(authOptions, runner.WithNonFatalSecondaryLegs())
				// The connect entry point, <issuer>/oauth/connect?provider=,
				// connects one provider for a user AS-2 already knows. The
				// vMCP answers a sign-in tool's call, and a call whose
				// provider credential is missing or dead, with that link
				// (its default connect answerer, from AuthServer); only with
				// gateway calls does a model reach those calls. It never
				// creates a user: one AS-2 has never seen still gets
				// Mecatl's connect link (connectPath).
				// Shortcut: the entry point's link is unbound: whoever signs in through it connects the provider under their own user; removed by #3049 (binding the connect link to the user who asked), after stacklok/toolhive#7411 (AS-2 refuses a sign-in by someone other than the expected user).
				authOptions = append(authOptions, runner.WithConnectEntryPoint())
				providerConnect = true
			}
		}
		// Shortcut: the connect client skips ToolHive's consent page, so whoever opens a forwarded or attacker-started connect link signs in and connects their own accounts, with no action at all when their company IdP session is live, they approved the providers before and the browser does not mark the request as coming from another site; removed by #3049 (Mecatl passes the expected identity, sealed; a sign-in without a valid expected identity is then refused or loses the exemption), after stacklok/toolhive#7411 (AS-2 refuses a sign-in by someone other than the expected user).
		// The exemption preauthorizes whatever registration holds the ID, which is safe only because Mecatl alone writes AS-2's client store: one installation per store, and nothing else registers clients. The enrollment client is never listed.
		if exempt := consentExemptClientIDs(connectClient); len(exempt) != 0 {
			authOptions = append(authOptions, runner.WithConsentExemptClientIDs(exempt))
		}
		auth, err = runner.NewEmbeddedAuthServerWithStorage(processCtx, runConfig, authStore, authOptions...)
		if err != nil {
			_ = authStore.Close()
			return rollback(fmt.Errorf("mcpbroker: create embedded auth server: %w", err))
		}
		process.resources = append(process.resources, ownedResource{name: "authserver", close: func() error {
			return errors.Join(auth.Close(), authStore.Close())
		}})
		process.auth = auth
		reader := upstreamtoken.NewInProcessService(auth.IDPTokenStorage(), auth.UpstreamTokenRefresher())
		// A gateway token, which carries the delegated-access marker, reads
		// its user's credentials through reader; without the trust there is
		// no such token, and the strategy keeps reading the login's.
		//
		// Shortcut: a credential refused because another user owns it is recorded only in ToolHive's log, not in the gateway's audit; removed by #2570 (the gateway audits its credential decisions).
		var injectOptions []strategies.Option
		if trust != nil {
			injectOptions = append(injectOptions, strategies.WithUserCredentialReader(reader))
		}
		if err := outgoing.RegisterStrategy(authtypes.StrategyTypeUpstreamInject, strategies.NewUpstreamInjectStrategy(injectOptions...)); err != nil {
			return rollback(fmt.Errorf("mcpbroker: register protected strategy: %w", err))
		}
		// Shortcut: ToolHive's token validator refuses only an ID-JAG's typ,
		// so the vMCP accepts AS-2-signed tokens with typ JWT or none, not
		// only at+jwt (RFC 9068 section 4); removed once Mecatl pins a
		// ToolHive release with stacklok/toolhive#7345 and turns on its
		// option to require at+jwt from AS-2 here.
		incomingConfig := &vmcpconfig.IncomingAuthConfig{
			Type: "oidc", OIDC: &vmcpconfig.OIDCConfig{Issuer: issuer, Audience: resource, Resource: resource, JWKSURL: issuer + "/.well-known/jwks.json"},
		}
		var incomingOptions []factory.IncomingAuthOption
		if as2 {
			// The token validator and the vMCP share one call binding, so the
			// validator accepts a call's own messages after its token expires.
			if callBinding, err = gatewayCallBinding(issuer, *config.BrokerClient, config.TestSeam.gatewayMaxCallDuration(), incomingConfig); err != nil {
				return rollback(err)
			}
			incomingOptions = append(incomingOptions, factory.WithCallBinding(callBinding))
		}
		incoming, _, authInfo, err = factory.NewIncomingAuthMiddleware(processCtx, incomingConfig,
			"mecatl-broker", nil, reader, auth.KeyProvider(), issuer, incomingOptions...)
		if err != nil {
			return rollback(fmt.Errorf("mcpbroker: create incoming auth: %w", err))
		}
	}

	backendClient, err := vmcpclient.NewHTTPBackendClient(outgoing)
	if err != nil {
		return rollback(fmt.Errorf("mcpbroker: create backend client: %w", err))
	}
	aggregationConfig := toolHiveAggregationConfig()
	resolver, err := aggregator.NewConflictResolver(aggregationConfig)
	if err != nil {
		return rollback(fmt.Errorf("mcpbroker: create conflict resolver: %w", err))
	}
	var aggregatorOptions []aggregator.Option
	if as2 && config.GatewayCalls != nil {
		// A server whose provider the user has not connected lists only its
		// sign-in tool, "<server>.sign_in" under the "{workload}." prefix, so
		// the gateway's listing tells it from a server that failed, and a
		// call to it answers with what the user must connect. ToolHive
		// reserves that name on every server: a backend's own tool named
		// sign_in is not listed or routed.
		aggregatorOptions = append(aggregatorOptions, aggregator.WithSignInTools(toolHiveSignInToolName))
	}
	capabilityAggregator := aggregator.NewDefaultAggregator(backendClient, resolver, aggregationConfig, nil, aggregatorOptions...)
	serverConfig := &vmcpserver.Config{Name: "mecatl-broker", Version: "v1", EndpointPath: toolHiveMCPPath,
		AuthMiddleware: incoming, AuthInfoHandler: authInfo, AuthServer: auth,
		Aggregator: capabilityAggregator, SessionFactory: vmcpsession.NewSessionFactory(outgoing),
		CallBinding: callBinding,
	}
	if as2 && config.Audit != nil {
		serverConfig.AuditConfig = vmcpAuditConfig(*config.Audit)
		serverConfig.AuditSubjectEnricher = gatewayTokenSubjects
		process.auditLogFile = config.Audit.LogFile
	}
	backendRegistry := vmcp.NewImmutableRegistry(construction.backends)
	server, err := vmcpserver.New(processCtx, serverConfig, router.NewSessionRouter(&vmcp.RoutingTable{}), backendClient, backendRegistry, nil)
	if err != nil {
		return rollback(fmt.Errorf("mcpbroker: create vMCP server: %w", err))
	}
	if len(construction.protectedBackends) != 0 {
		process.discovery = &authenticatedDiscovery{
			capabilities: capabilityAggregator,
			backends:     backendRegistry,
			incoming:     incoming,
		}
	}
	process.resources = append(process.resources, ownedResource{name: "vmcp", close: func() error { return server.Stop(context.Background()) }})
	vmcpHandler, err := server.Handler(processCtx)
	if err != nil {
		return rollback(fmt.Errorf("mcpbroker: create vMCP handler: %w", err))
	}
	if as2 && config.GatewayCalls != nil {
		if config.EmbeddedGatewayClient == nil {
			return rollback(fmt.Errorf("%w: gateway calls need an HTTP client for the vMCP", ErrInvalidCatalogue))
		}
		// The vMCP is served at its resource URL, so the embedded gateway's
		// endpoint is that URL too.
		// Shortcut: the embedded gateway's resource is AS-2's resource by construction, so the startup check that they match cannot fail; removed by #2812 (gateway built from a gateway entry with its own vMCP resource).
		endpoint := resource
		client, err := config.EmbeddedGatewayClient(vmcpHandler, endpoint)
		if err != nil {
			return rollback(fmt.Errorf("mcpbroker: create gateway client: %w", err))
		}
		gateway := embeddedGateway{endpoint: endpoint, resource: resource, client: client, listLimits: config.GatewayCalls.ListLimits,
			connectOrigin: issuerOrigin(issuer)}
		runtime.setGateway(gateway, *config.GatewayCalls)
		if err := runtime.checkGateway(); err != nil {
			return rollback(err)
		}
		process.Gateway = gateway
	}
	if incoming != nil {
		// The vMCP endpoint is published only when the OIDC middleware exists to
		// protect it. With zero protected upstreams there is no incoming-auth
		// mechanism at all, so publishing it would be an anonymous
		// tool-execution surface (CWE-306 / OWASP API2:2023).
		process.Handlers.VMCP = vmcpHandler
	}
	if auth != nil {
		embedded := http.StripPrefix(toolHiveBasePath, auth.Handler())
		authorization := embedded
		if connectClient != nil {
			// The consent exemption belongs to the connect client at the
			// authorization endpoint, not to /connect: a web page of another
			// site can send the browser straight there. The browser sets
			// Sec-Fetch-Site, which the Fetch Metadata specification computes
			// over the whole redirect chain; "none" is a link opened from
			// outside a page (the TUI, a terminal, the address bar). A missing header is allowed, so a browser that does not
			// send it, or a proxy that strips Sec-* headers, is unprotected.
			authorization = requireConsentForCrossSite(embedded, connectClient.clientID, func(ctx context.Context, site string) {
				runtime.logAuthorization(ctx, "", diagnosticEventConnect, diagnosticReasonConnectCrossSite, port.LevelInfo, "", "fetch_site", site)
			})
		}
		process.Handlers.Authorization = authorization
		process.Handlers.Token = embedded
		process.Handlers.UpstreamCallback = embedded
		process.Handlers.Discovery = embedded
		process.Handlers.JWKS = embedded
		process.Handlers.ProtectedResource = authInfo
		if providerConnect {
			process.Handlers.ProviderConnect = embedded
		}
		if as2 {
			loaded, err := auth.KeyProvider().PublicKeys(processCtx)
			if err != nil {
				return rollback(fmt.Errorf("mcpbroker: read the embedded authorization server's signing keys: %w", err))
			}
			signingKeys := make([]crypto.PublicKey, len(loaded))
			for i, k := range loaded {
				signingKeys[i] = k.PublicKey
			}
			process.AS2 = newAS2(issuer, resource, embedded, signingKeys)
		}
	}
	if config.CallbackURL != "" {
		callbackHandlers, callbackPath, handlerErr := runtime.Handlers(config.CallbackURL)
		if handlerErr != nil {
			return rollback(handlerErr)
		}
		process.Handlers.Callback = callbackHandlers.Callback
		process.CallbackPath = callbackPath
	}
	if connectClient != nil {
		runtime.enableConnect(issuerOrigin(issuer)+connectPath, connectClient)
		process.Handlers.Connect = runtime.connectHandler()
		process.Handlers.ConnectCallback = runtime.connectCallbackHandler()
	}
	return process, nil
}

// issuerOrigin is the scheme and host of issuer, a URL toolHiveIssuer built.
func issuerOrigin(issuer string) string {
	u, err := url.Parse(issuer)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func discoverAnonymous(ctx context.Context, profiles []ToolHiveProfile, occupied []string) ([]route, error) {
	configs := make([]mcpadapter.ServerConfig, len(profiles))
	for i, profile := range profiles {
		configs[i] = mcpadapter.ServerConfig{Name: profile.Name, URL: profile.URL}
	}
	definitions := make([]ToolDefinition, 0)
	if len(configs) != 0 {
		manager, err := mcpadapter.NewManager(ctx, configs, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("mcpbroker: discover anonymous upstreams: %w", err)
		}
		defer func() { _ = manager.Close() }()
		for _, wrapped := range manager.Tools() {
			spec := wrapped.Spec()
			for _, profile := range profiles {
				if strings.HasPrefix(spec.Name, "mcp__"+profile.Name+"__") {
					definitions = append(definitions, ToolDefinition{Backend: profile.Name, Name: spec.Name, Description: spec.Description, Schema: spec.Schema, ReadOnly: wrapped.ReadOnly()})
					break
				}
			}
		}
	}
	declarations := make([]ToolHiveProfile, len(profiles))
	copy(declarations, profiles)
	backends := make(map[string]ToolHiveProfile, len(declarations))
	for _, profile := range declarations {
		backends[strings.ToLower(profile.Name)] = profile
	}
	seen := make(map[string]struct{}, len(occupied)+len(definitions))
	for _, name := range occupied {
		if name == "" {
			return nil, fmt.Errorf("%w: occupied tool name is empty", ErrInvalidCatalogue)
		}
		seen[name] = struct{}{}
	}
	routes := make([]route, 0, len(definitions))
	for _, definition := range definitions {
		profile, ok := backends[strings.ToLower(definition.Backend)]
		if !ok {
			return nil, fmt.Errorf("%w: discovery references missing upstream %q", ErrInvalidCatalogue, definition.Backend)
		}
		if _, duplicate := seen[definition.Name]; duplicate {
			return nil, fmt.Errorf("%w: model-visible tool name collision %q", ErrInvalidCatalogue, definition.Name)
		}
		seen[definition.Name] = struct{}{}
		routes = append(routes, route{backend: profile.Name, spec: tool.ToolSpec{Name: definition.Name, Description: definition.Description, Schema: append([]byte(nil), definition.Schema...)}, readOnly: definition.ReadOnly})
	}
	sortRoutes(routes)
	return routes, nil
}

func compileStaticProtectedRoutes(construction toolHiveConstruction, protectedTarget *oauthRoute, base []route, occupied []string) ([]route, error) {
	seen := make(map[string]struct{}, len(occupied)+len(base))
	for _, name := range occupied {
		if name == "" {
			return nil, fmt.Errorf("%w: occupied tool name is empty", ErrInvalidCatalogue)
		}
		seen[name] = struct{}{}
	}
	for _, route := range base {
		seen[route.spec.Name] = struct{}{}
	}

	routes := make([]route, 0)
	for _, backend := range construction.backends {
		declaredTools := construction.staticByBackend[backend.ID]
		if len(declaredTools) == 0 {
			continue
		}
		if protectedTarget == nil {
			return nil, fmt.Errorf("%w: static protected tools require the ToolHive authorization target", ErrInvalidCatalogue)
		}
		for _, declared := range declaredTools {
			name := "mcp__" + backend.ID + "__" + declared.Name
			candidate, err := validateAuthenticatedRoute(backend.ID, ToolDefinition{
				Backend: backend.ID, Name: name, Description: declared.Description,
				Schema: append([]byte(nil), declared.Schema...), ReadOnly: declared.ReadOnly,
			}, seen)
			if err != nil {
				return nil, fmt.Errorf("%w: static tool declaration %q", err, name)
			}
			candidate.oauth = protectedTarget
			candidate.broker = true
			seen[name] = struct{}{}
			routes = append(routes, candidate)
		}
	}
	return routes, nil
}

func toolHiveAggregationConfig() *vmcpconfig.AggregationConfig {
	return &vmcpconfig.AggregationConfig{
		ConflictResolution: vmcp.ConflictStrategyPrefix,
		ConflictResolutionConfig: &vmcpconfig.ConflictResolutionConfig{
			PrefixFormat: "{workload}.",
		},
	}
}

// gatewaySignInTool is the name, on its server, of the sign-in tool ToolHive's
// vMCP lists for a server whose provider the user has not connected:
// "<server>.sign_in" under the vMCP's "{workload}." prefix.
//
// It is the identity broker's GatewaySignInTool, which the broker keeps in a
// definition's named tools, so the two cannot drift apart.
const gatewaySignInTool = identitybroker.GatewaySignInTool

// toolHiveSignInToolName is the name the vMCP lists backend's sign-in tool
// under: gatewaySignInTool under the "{workload}." prefix of the backend's
// other tools.
func toolHiveSignInToolName(backend string) string { return backend + "." + gatewaySignInTool }

// signInMark reports whether a list item's _meta marks the vMCP's sign-in
// tool for server, listed as name on it. The vMCP strips its own keys from
// what a backend sends, so only the vMCP sets the mark. A mark that names
// another server, or sits on another tool, fails the listing.
func signInMark(meta map[string]any, server, name string) (bool, error) {
	value, ok := meta[vmcp.SignInMetaKey]
	if !ok {
		return false, nil
	}
	mark, _ := value.(map[string]any)
	if markServer, _ := mark["server"].(string); markServer != server || name != gatewaySignInTool {
		return false, mcpadapter.ErrGatewayList
	}
	return true, nil
}

func toolHiveAdvertisedToolName(backend, modelVisibleName string) (string, error) {
	toolName, ok := strings.CutPrefix(modelVisibleName, "mcp__"+backend+"__")
	if backend == "" || !ok || toolName == "" {
		return "", fmt.Errorf("%w: tool %q does not belong to backend %q", ErrInvalidCatalogue, modelVisibleName, backend)
	}
	return backend + "." + toolName, nil
}

// registerSignInClient registers a test's sign-in client (TestSeam) in store:
// a public client for resource with the authorization code grant, scope
// openid, and redirectURI as its only redirect URI.
func registerSignInClient(ctx context.Context, store storage.Storage, id, redirectURI, resource string) error {
	client, err := registration.New(registration.Config{
		ID: id, RedirectURIs: []string{redirectURI},
		TokenEndpointAuthMethod: oauthproto.TokenEndpointAuthMethodNone,
		GrantTypes:              []string{oauthproto.GrantTypeAuthorizationCode},
		ResponseTypes:           []string{oauthproto.ResponseTypeCode},
		Scopes:                  []string{scopeOpenID},
		Audience:                []string{resource},
	})
	if err == nil {
		err = store.RegisterClient(ctx, client)
	}
	if err != nil {
		return fmt.Errorf("mcpbroker: register the test sign-in client: %w", err)
	}
	return nil
}

// newToolHiveConnectClient is the connect client: a confidential client at
// AS-2, with an ID and secret made at each start, that only the connect
// link uses, for resource, asking for openid only, and returning to the
// connect callback on AS-2's own origin, not to enrollment's callback. Its
// secret is never sent: nothing redeems its codes.
func newToolHiveConnectClient(issuer, resource string) (*oauthRoute, error) {
	clientID, err := opaque(rand.Read)
	if err != nil {
		return nil, fmt.Errorf("%w: create the connect client: %v", ErrInvalidCatalogue, err)
	}
	clientSecret, err := registration.GenerateClientSecret()
	if err != nil {
		return nil, fmt.Errorf("%w: create the connect client secret: %v", ErrInvalidCatalogue, err)
	}
	return &oauthRoute{
		authorizationEndpoint: issuer + "/oauth/authorize",
		tokenEndpoint:         issuer + "/oauth/token",
		callbackURL:           issuerOrigin(issuer) + connectCallbackPath,
		clientID:              clientID,
		clientSecret:          clientSecret,
		scopes:                []string{connectScope},
		resource:              resource,
	}, nil
}

// consentExemptClientIDs is the clients that skip ToolHive's consent page:
// the connect client, when there is one, and no other. A nil connect client
// gives no IDs, never an empty one, which ToolHive refuses at start.
func consentExemptClientIDs(connect *oauthRoute) []string {
	if connect == nil || connect.clientID == "" {
		return nil
	}
	return []string{connect.clientID}
}

// registerConnectClient registers the connect client in store with the
// authorization code grant only.
func registerConnectClient(ctx context.Context, store storage.Storage, connect *oauthRoute) error {
	client, err := registration.New(registration.Config{
		ID: connect.clientID, Secret: connect.clientSecret, RedirectURIs: []string{connect.callbackURL},
		TokenEndpointAuthMethod: oauthproto.TokenEndpointAuthMethodClientSecretBasic,
		GrantTypes:              []string{oauthproto.GrantTypeAuthorizationCode},
		ResponseTypes:           []string{oauthproto.ResponseTypeCode},
		Scopes:                  []string{connectScope},
		Audience:                []string{connect.resource},
	})
	if err == nil {
		err = store.RegisterClient(ctx, client)
	}
	if err != nil {
		return fmt.Errorf("mcpbroker: register the connect client: %w", err)
	}
	return nil
}

func newToolHiveProtectedTarget(issuer, resource, callbackURL string, required bool) (*oauthRoute, error) {
	if !required {
		return nil, nil
	}
	clientID, err := opaque(rand.Read)
	if err != nil {
		return nil, fmt.Errorf("%w: create ToolHive authorization client: %v", ErrInvalidCatalogue, err)
	}
	clientSecret, err := registration.GenerateClientSecret()
	if err != nil {
		return nil, fmt.Errorf("%w: create ToolHive authorization client secret: %v", ErrInvalidCatalogue, err)
	}
	return &oauthRoute{
		authorizationEndpoint: issuer + "/oauth/authorize",
		tokenEndpoint:         issuer + "/oauth/token",
		callbackURL:           callbackURL,
		clientID:              clientID,
		clientSecret:          clientSecret,
		scopes:                []string{scopeOpenID, "offline_access"},
		requestRefresh:        true,
		resource:              resource,
	}, nil
}

func toolHiveProtectedCaller(endpoint string, client *http.Client, diag port.Diagnostics) AuthorizedCaller {
	return func(ctx context.Context, ref SessionRef, backend string, call session.ToolCall, tokens oauth2.TokenSource) (session.ToolResult, error) {
		if endpoint == "" || backend == "" {
			return session.ToolResult{}, fmt.Errorf("%w: protected ToolHive target is not configured", ErrInvalidCatalogue)
		}
		if tokens == nil {
			return session.ToolResult{}, fmt.Errorf("%w: protected upstream token source is required", ErrInvalidCatalogue)
		}
		advertisedName, err := toolHiveAdvertisedToolName(backend, call.Name)
		if err != nil {
			return session.ToolResult{}, err
		}
		wrappedName := "mcp__broker__" + advertisedName
		config := mcpadapter.ServerConfig{Name: "broker", URL: endpoint, TokenSource: tokens, HTTPClient: client}
		diag.Log(ctx, port.LevelDebug, "MCP broker: protected connection starting",
			"session", string(ref.SessionID()), "backend", backend)
		started := time.Now()
		upstream, err := mcpadapter.Connect(ctx, config, nil)
		diag.Log(ctx, port.LevelDebug, "MCP broker: protected connection completed",
			"session", string(ref.SessionID()), "backend", backend, "duration", time.Since(started), "success", err == nil)
		if err != nil {
			return session.ToolResult{}, fmt.Errorf("mcpbroker: connect protected ToolHive target: %w", err)
		}
		defer func() { _ = upstream.Close() }()
		for _, wrapped := range upstream.Tools() {
			if wrapped.Spec().Name != wrappedName {
				continue
			}
			forwarded := call
			forwarded.Name = wrapped.Spec().Name
			diag.Log(ctx, port.LevelDebug, "MCP broker: protected tool execution starting",
				"session", string(ref.SessionID()), "backend", backend)
			started = time.Now()
			result, executeErr := wrapped.Execute(ctx, forwarded, tool.Environment{})
			diag.Log(ctx, port.LevelDebug, "MCP broker: protected tool execution completed",
				"session", string(ref.SessionID()), "backend", backend, "duration", time.Since(started), "success", executeErr == nil)
			return result, executeErr
		}
		return session.ToolResult{}, fmt.Errorf("mcpbroker: protected ToolHive target omitted tool %q", call.Name)
	}
}

func toolHiveQueryCaller(anonymous []ToolHiveProfile, protectedEndpoint string, client *http.Client) QueryCaller {
	servers := make(map[string]mcpadapter.ServerConfig, len(anonymous))
	for _, profile := range anonymous {
		servers[profile.Name] = mcpadapter.ServerConfig{Name: profile.Name, URL: profile.URL}
	}
	return func(ctx context.Context, _ SessionRef, backend string, call session.ToolCall, tokens oauth2.TokenSource, filter string) (session.ToolResult, error) {
		config, anonymousRoute := servers[backend]
		if !anonymousRoute {
			if protectedEndpoint == "" || tokens == nil {
				return session.ToolResult{}, fmt.Errorf("%w: broker query target is not configured", ErrInvalidCatalogue)
			}
			advertisedName, err := toolHiveAdvertisedToolName(backend, call.Name)
			if err != nil {
				return session.ToolResult{}, err
			}
			config = mcpadapter.ServerConfig{Name: "broker", URL: protectedEndpoint, TokenSource: tokens, HTTPClient: client}
			call.Name = "mcp__broker__" + advertisedName
		}
		upstream, err := mcpadapter.Connect(ctx, config, nil)
		if err != nil {
			return session.ToolResult{}, fmt.Errorf("mcpbroker: connect query target: %w", err)
		}
		defer func() { _ = upstream.Close() }()
		return upstream.QueryToolOnce(ctx, call, filter)
	}
}

func anonymousCaller(profiles []ToolHiveProfile) Caller {
	servers := make(map[string]mcpadapter.ServerConfig, len(profiles))
	for _, profile := range profiles {
		servers[profile.Name] = mcpadapter.ServerConfig{Name: profile.Name, URL: profile.URL}
	}
	return func(ctx context.Context, _ SessionRef, backend string, call session.ToolCall) (session.ToolResult, error) {
		config, ok := servers[backend]
		if !ok {
			return session.ToolResult{}, fmt.Errorf("%w: anonymous upstream is not configured", ErrInvalidCatalogue)
		}
		upstream, err := mcpadapter.Connect(ctx, config, nil)
		if err != nil {
			return session.ToolResult{}, fmt.Errorf("mcpbroker: connect anonymous upstream: %w", err)
		}
		defer func() { _ = upstream.Close() }()
		for _, wrapped := range upstream.Tools() {
			if wrapped.Spec().Name == call.Name {
				return wrapped.Execute(ctx, call, tool.Environment{})
			}
		}
		return session.ToolResult{}, fmt.Errorf("mcpbroker: anonymous upstream omitted tool %q", call.Name)
	}
}

func sortRoutes(routes []route) {
	slices.SortFunc(routes, func(a, b route) int { return strings.Compare(a.spec.Name, b.spec.Name) })
}

func toolHiveIssuer(callbackURL string, protected bool) (string, error) {
	if !protected {
		return "http://mecatl.invalid" + toolHiveBasePath, nil
	}
	parsed, err := url.Parse(callbackURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path == "" || parsed.String() != callbackURL {
		return "", fmt.Errorf("%w: protected upstreams require a canonical HTTPS callback URL", ErrInvalidCatalogue)
	}
	return parsed.Scheme + "://" + parsed.Host + toolHiveBasePath, nil
}

func hasProtected(profiles []ToolHiveProfile) bool {
	for _, profile := range profiles {
		if profile.Auth == authOAuth {
			return true
		}
	}
	return false
}

func (p *Process) rollback() {
	p.lifecycleMu.Lock()
	p.closed = true
	p.lifecycleMu.Unlock()
	if p.cancel != nil {
		p.cancel()
	}
	// closeAndDrain blocks (bounded by closeDrainTimeout) until every in-flight
	// attachment operation has actually returned, so closeResources below can
	// never tear down the vMCP/authserver resources those operations still
	// depend on. Runtime.Close alone would not wait for them.
	if p.Runtime != nil {
		_ = p.Runtime.closeAndDrain(closeDrainTimeout)
	}
	_ = p.closeResources()
}

func (p *Process) closeResources() error {
	var result error
	for i := len(p.resources) - 1; i >= 0; i-- {
		result = errors.Join(result, p.resources[i].close())
	}
	return result
}

// WorkspaceEnrollmentRequired reports whether at least one configured
// protected upstream has no trusted static tool declaration, so its complete
// tool catalogue can only be learned by authenticating first and then running
// live authenticated discovery (workspace enrollment). Composition uses this
// to decide whether to advertise the enrollment capability.
func (p *Process) WorkspaceEnrollmentRequired() bool {
	return p != nil && len(p.construction.protectedBackends) > 0
}

// Close first cancels process-owned work, then drains the neutral Runtime
// (waiting for in-flight attachment operations to actually return, bounded by
// closeDrainTimeout), stops vMCP, and closes authserver. It is idempotent.
func (p *Process) Close() error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		p.lifecycleMu.Lock()
		p.closed = true
		cancel := p.cancel
		p.lifecycleMu.Unlock()
		if cancel != nil {
			cancel()
		}
		if p.Runtime != nil {
			p.closeErr = p.Runtime.closeAndDrain(closeDrainTimeout)
		}
		p.closeErr = errors.Join(p.closeErr, p.closeResources())
	})
	return p.closeErr
}

// ReopenAuditLogFile reopens the vMCP's audit log file at its path, so the
// next audit event goes to the file there now, as after an external tool
// renamed it. Every event written before the call stays in the renamed
// file, and each event lands whole in one of the two. Every vMCP auditor
// writing to the file follows the reopen. If the file at the path cannot be
// opened, the vMCP keeps writing to the file it had open and the error is
// returned; if it opens but closing the renamed file fails, later events
// already go to the new file and that error is returned. Without an audit
// log file it does nothing, as it does once Close has closed the file.
func (p *Process) ReopenAuditLogFile() error {
	if p == nil || p.auditLogFile == "" {
		return nil
	}
	err := audit.ReopenLogFile(p.auditLogFile)
	if errors.Is(err, audit.ErrLogFileNotOpen) {
		// The vMCP opens its auditors while it is built and closes them only
		// in Close, so the file is open until Close begins.
		p.lifecycleMu.Lock()
		closed := p.closed
		p.lifecycleMu.Unlock()
		if closed {
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("mcpbroker: reopen the vMCP's audit log file: %w", err)
	}
	return nil
}

// vmcpAuditConfig is the vMCP's audit configuration for a: no request or
// response content, and no JSON-RPC error text, which a backend can fill
// with argument values or credentials (audit.md, "Redaction").
//
// Trade-off: ToolHive's one switch both marks a JSON-RPC error inside an
// HTTP 200 as application_error and copies up to 256 bytes of its message
// into the event, so with it off such a call is recorded as a success. The
// call's observed outcome is still recorded on the client side, as mecak8s
// reports it to the broker (#2731), and a call-binding refusal is still
// recorded as denied. Recording the error code without the message needs a
// ToolHive option (stacklok/toolhive#7371).
func vmcpAuditConfig(a ToolHiveAudit) *audit.Config {
	detectErrors := false
	return &audit.Config{
		Enabled: true, Component: toolHiveAuditComponent, LogFile: a.LogFile,
		DetectApplicationErrors: &detectErrors,
	}
}

// Audit subjects gatewayTokenSubjects adds to the vMCP's events: the
// accepted gateway token's jti, and the operation_id of its mcp_tool_call
// entry. The broker names both, so the lineage walk reads the same keys.
const (
	subjectGatewayTokenJTI = identitybroker.SubjectGatewayTokenJTI
	subjectOperationID     = identitybroker.SubjectOperationID
)

// gatewayTokenSubjects is the vMCP's audit subject enricher: it names the
// gateway token the vMCP accepted and the operation the token is bound to,
// so each gateway event joins exactly one broker decision. Both values come
// from the claims of the verified identity (AS-2 signed them; AS-1 signed
// the operation ID in the ID-JAG), never from the request or by parsing the
// bearer, and a jti is a reference, not a credential. No other claim and
// never Identity.Token reaches the event. A missing or malformed value is
// left out: a listing token has no operation ID, a token whose call entry
// the call binding cannot read has none either, and an unauthenticated
// request has no identity. A call the binding refuses at run time (a reused
// token, mismatched arguments) still names its operation.
// It only reads the claims, so it is safe for concurrent use
// (audit.SubjectEnricher).
//
// Shortcut: the vMCP records the gateway token's jti and operation ID only through this subject enricher; removed by #2848 (switch to the fields the vMCP records itself, stacklok/toolhive#6979).
func gatewayTokenSubjects(ctx context.Context) map[string]string {
	identity, ok := toolhiveauth.IdentityFromContext(ctx)
	if !ok || identity == nil {
		return nil
	}
	subjects := map[string]string{}
	if jti, _ := identity.Claims["jti"].(string); jti != "" {
		subjects[subjectGatewayTokenJTI] = jti
	}
	// The operation ID is read the way the vMCP's call binding reads the
	// token's claims, so it is named only for a call entry the binding can
	// read.
	if token, _ := callbinding.FromClaims(identity.Claims, nil); token != nil && token.Entry.OperationID != "" {
		subjects[subjectOperationID] = token.Entry.OperationID
	}
	if len(subjects) == 0 {
		return nil
	}
	return subjects
}
