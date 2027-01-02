// Command mecak8s is the storage-free, Kubernetes-native mecatl agent binary:
// a THIN peer of cmd/mecated that composes the SAME app.Build
// assembly with k8s-native defaults — Redis session store + durable event log,
// coordination.k8s.io Lease session leasing, a dynamic /readyz (drain-gated +
// Redis-pinged), and a bounded GracefulStop that cancels in-flight runs on
// SIGTERM so a rolling update completes within terminationGracePeriodSeconds.
//
// What it does NOT have (stripped from mecated): no `skills promote` / `config`
// / `perf-mcp` subcommands, no ACP (mecated-only), and NO --store-dir (storage-free:
// state lives in Redis and the k8s API server). It shares the SAME provider +
// model-alias/model-slot flag wiring (internal/cliconfig) so the three-mains
// wiring cannot drift. Telemetry (issue #343) is OPT-IN: a loopback
// --metrics-addr mounts the admin mux's /metrics for scrape, and --otlp-* pushes
// traces/metrics to a collector. Both default off — the pre-telemetry posture.
//
// Honest shutdown contract: new runs are rejected (503 via the
// drain gate) the moment SIGTERM (or the preStop httpGet /drain) fires.
// In-flight runs are CANCELLED, not drained to completion — a multi-minute LLM
// turn cannot survive a rolling update within terminationGracePeriodSeconds:
// 60. The pod is disposable; the session is not — it is Recover-able on the
// successor (issue #51) from the Redis snapshot + durable event log.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	oidcauthn "github.com/stacklok/mecatl/authn/oidc"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpauthority"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/cliconfig"
	"github.com/stacklok/mecatl/internal/flaghelp"
	"github.com/stacklok/mecatl/mcp/oauthlogin"
)

// k8s-native listen defaults. A pod binds 0.0.0.0 (not loopback — the
// endpoint controller probes it) and relies on the NetworkPolicy + RBAC for
// isolation, unlike mecated's single-user loopback trust model. Auth is still
// configurable via --auth-token / --tls-* for a non-mesh deployment.
const (
	defaultGRPCAddr  = "0.0.0.0:8080"
	defaultHTTPAddr  = "0.0.0.0:8081"
	defaultDrainAddr = "0.0.0.0:8082"
)

// defaultK8sLeaseNamespace is the conventional namespace for the
// coordination.k8s.io Leases mecak8s holds per session. Overridable via
// --session-lease-k8s-namespace; the RBAC Role must grant leases access there.
const defaultK8sLeaseNamespace = "mecatl"

// drainPropagationDelay is how long the /drain handler blocks before returning
// (the endpoint-controller propagation window): after /readyz flips to
// not-ready the endpoint controller removes the pod from the Service, and only
// then is it safe to start cancelling in-flight runs. The preStop hook returns
// after this window so the kubelet's SIGTERM (which starts the bounded
// GracefulStop) lands after traffic has drained.
const drainPropagationDelay = 3 * time.Second

const (
	defaultDrainTimeout        = 15 * time.Second
	defaultGRPCStopTimeout     = 10 * time.Second
	defaultHTTPShutdownTimeout = 5 * time.Second
	defaultCloseTimeout        = 5 * time.Second
	defaultRedisFollowPoolSize = 32
	defaultRedisMaxFollowers   = 32
)

type positiveDurationValue struct {
	target *time.Duration
}

func (v positiveDurationValue) String() string {
	if v.target == nil {
		return ""
	}
	return v.target.String()
}

func (v positiveDurationValue) Set(raw string) error {
	d, err := time.ParseDuration(raw)
	if err != nil {
		return err
	}
	if d <= 0 {
		return errors.New("duration must be positive")
	}
	*v.target = d
	return nil
}

func positiveDurationFlag(fs *flag.FlagSet, target *time.Duration, name string, value time.Duration, usage string) {
	*target = value
	fs.Var(positiveDurationValue{target: target}, name, usage)
}

// config is the parsed command-line configuration for mecak8s. It is a thin
// subset of mecated's config: the engine-build knobs (provider, model,
// workspace, posture, headless, redis store, k8s lease) plus the serve-time
// knobs (listeners, TLS, auth, drain). It deliberately drops mecated's
// telemetry/metrics/admin surface and its subcommands.
type config struct {
	logLevel        slog.Level
	logLevelWarning string
	// diagnostics is installed by run after the command root builds its operator
	// sink; tests and alternate callers may leave it nil for a silent edge.
	diagnostics port.Diagnostics
	grpcAddr    string
	httpAddr    string
	drainAddr   string
	// listen binds the gRPC, HTTP, and drain listeners; nil is net.Listen.
	// Tests hand serve listeners they bound and keep open, so no other test
	// can take a port between choosing its address and serving it.
	listen                    func(network, address string) (net.Listener, error)
	drainTimeout              time.Duration
	grpcStopTimeout           time.Duration
	httpShutdownTimeout       time.Duration
	closeTimeout              time.Duration
	workspace                 string
	executionEnabled          bool
	executionEndpoint         string
	executionTemplateID       string
	executionTemplateRevision string
	executionAllowedSubjects  string
	executionTLSCA            string
	executionTLSCert          string
	executionTLSKey           string
	model                     string
	defaultProvider           string
	defaultModel              string
	defaultProviderFlagSet    bool
	useOpenAI                 bool
	openAIBearerTokenFile     string

	// executionAllowedPrincipals holds the repeatable --execution-allowed-principal
	// entries; executionOwners is the resolved issuer-and-subject allowlist.
	executionAllowedPrincipals []*session.Principal
	executionOwners            []*session.Principal

	// providerFlags holds shared provider flag bindings; providerCredentials is
	// the once-resolved snapshot projected by appConfig without further I/O.
	providerFlags       *cliconfig.ProviderFlags
	providerCredentials cliconfig.ResolvedCredentials
	// toolhiveLLMFlags holds --toolhive-llm / --toolhive-llm-base-url (issue
	// #262). A k8s pod naturally has no ToolHive config file, so this is
	// inert by default; --toolhive-llm=false is recommended on a shared node.
	toolhiveLLMFlags *cliconfig.ToolhiveLLMFlags
	// modelAliases/modelSlots are the repeatable --model-alias/--model-slot
	// bindings (cliconfig.RegisterModelFlags), threaded onto app.Config.
	modelAliases        *cliconfig.KeyValueList
	modelAliasProviders *cliconfig.KeyValueList
	modelAliasEfforts   *cliconfig.KeyValueList
	modelSlots          *cliconfig.KeyValueList
	// mcpServers holds the repeatable --mcp-server name=URL entries (issue #341,
	// the factory MCP wiring), via the SAME cliconfig.MCPServerList helper as
	// mecated/mecatequi: a per-server bearer rides the MCP_<NAME>_TOKEN env (a
	// scheduler injects a short-lived per-run identity there), token
	// optional. Threaded onto app.Config.MCPServers in appConfig.
	mcpServers   *cliconfig.MCPServerList
	useMock      bool
	mockScript   string
	mockProvider port.LLMProvider
	shell        string
	shellFlagSet bool
	noShell      bool

	// Storage-free state: --redis-url points the session store +
	// durable event log at a Redis managed service. Credentials are read from
	// Secret-mounted files; no credential value is accepted on the command line.
	// Verified TLS comes from either the system trust store (--redis-tls) or a
	// mounted PEM CA bundle (--redis-tls-ca). No client-certificate/mTLS support.
	redisURL            string
	redisUsernameFile   string
	redisPasswordFile   string
	redisTLSCAFile      string
	redisTLS            bool
	redisAllowPlaintext bool
	redisFilesystem     bool
	redisReadLedger     bool
	redisFollowPoolSize int
	redisMaxFollowers   int

	// Remote learning driver: the app validates that it advertises the complete
	// distributed-learning repository capability set before startup proceeds.
	learningStoreURL string
	driverAuthToken  string
	driverTLS        bool
	driverTLSCA      string
	driverTLSCert    string
	driverTLSKey     string

	// Session leasing: a coordination.k8s.io Lease per session in this
	// namespace (the in-cluster multi-replica path). Defaults to "mecatl".
	sessionLeaseK8sNamespace  string
	sessionLeaseTTL           time.Duration
	sessionLeaseRenewInterval time.Duration

	// LLM resilience knobs (see internal/adapter/llmresilience).
	llmMaxAttempts       int
	llmRecoveryBudget    time.Duration
	llmPerAttemptTimeout time.Duration
	llmStreamIdleTimeout time.Duration
	llmBreakerThreshold  int
	llmBreakerCooldown   time.Duration

	// Provider-side prompt caching.
	noPromptCache     bool
	anthropicCacheTTL string

	// maxRunTokens is the loop-level cumulative token ceiling (0 = disabled).
	maxRunTokens int
	// maxTeamTokens is the team-wide cumulative token ceiling (0 = disabled).
	maxTeamTokens int

	// headless: mecak8s is a headless daemon (DEFAULT true, inverted from
	// mecated). A child's unresolved permission ask is auto-denied / routed to
	// the opt-in --subagent-ask-reviewer rather than parked until run-end.
	headless bool

	// Headless ask reviewer (issue #31): OPT-IN one-turn reviewer for a child's
	// otherwise-auto-denied ask. Empty disables it.
	subagentAskReviewer           string
	subagentAskReviewerMaxDenies  int
	subagentAskReviewerPolicyFile string
	subagentAskReviewerPolicy     string

	// Guardrails (issue #27): the checker model + master kill-switch.
	guardrailsModel string
	guardrailsMode  string
	guardrailsOff   bool

	// Subagent model router: kill-switch flag.
	subagentModelRouter    bool
	subagentModelRouterSet bool

	// Subagent global default model (the CLAUDE_CODE_SUBAGENT_MODEL analogue).
	subagentModel string

	// Posture ladder (strict < trusted < auto < yolo). DEFAULT "auto" (the
	// recommended UNATTENDED single-tenant tier — allow-all + child injection-
	// defense ON). postureFlagSet records an explicit --posture so composition
	// lets CLI out-rank the operator-global settings.yaml posture: key.
	posture        string
	postureFlagSet bool
	// permissionMode is the raw --permission-mode token, validated at
	// parse time. Empty (the default) leaves the deprecated --posture default
	// "auto" in force, so an unconfigured pod keeps posture auto with the default
	// session mode and operator YAML can still override it.
	permissionMode        string
	permissionModeFlagSet bool

	// Reasoning-effort tier: operator-tier reasoning-effort default ("" =
	// unset, the provider's own default applies). reasoningEffortFlagSet records an
	// explicit --reasoning-effort so composition lets CLI out-rank the operator-global
	// settings.yaml reasoning-effort: key (mirrors posture).
	reasoningEffort        string
	reasoningEffortFlagSet bool

	// Security: API authentication + transport security (rate limiting is
	// omitted — a pod is fronted by the Service/mesh, not a raw public port).
	authToken string
	tlsCert   string
	tlsKey    string
	clientCA  string
	// oidc carries the caller-identity flags (--oidc-issuer/--oidc-jwks-uri/
	// --oidc-audience), shared verbatim with mecated. Zero value = identity off.
	oidc cliconfig.OIDCConfig

	// Child-session retention/GC over the Redis store (PrunableStore). Defaults
	// mirror mecated so a durable store does not grow without bound.
	childRetention                time.Duration
	childRetentionMaxPerFamily    int
	childGCInterval               time.Duration
	mainRetention                 time.Duration
	mainRetentionMaxTotal         int
	scheduleFireRetention         time.Duration
	scheduleFireRetentionSet      bool
	scheduleFireRetentionMaxTotal int
	retentionCLISet               app.RetentionCLISet
	acknowledgeMainRetention      bool

	// Skills/agents/soul/user-model: the discovery knobs. mecak8s is a daemon
	// over a workspace mount; these default OFF / conventional like mecated.
	skillsDirs         stringList
	skillsConventional bool
	agentsDirs         stringList
	agentsConventional bool
	noSoul             bool
	soulFile           string
	noUserModel        bool
	userModelDir       string

	// Permission config (issue #13): conventional discovery + trust-project.
	permissionConfigs       stringList
	permissionsConventional bool
	trustProject            bool
	importClaudePermissions bool

	// enableParallel / enableTeams: the fan-out / agent-teams toggles.
	enableParallel bool
	enableTeams    bool

	// enableIdentityBroker starts the experimental agent identity broker.
	enableIdentityBroker bool
	// identityBrokerConfig is the identity broker's configuration file,
	// required with enableIdentityBroker.
	identityBrokerConfig string
	// identityBrokerAuditFile is the file the identity broker's audit
	// records go to; empty writes them to standard output.
	identityBrokerAuditFile string
	// identityBrokerAuditFileMaxSize is the audit file's rotation size in
	// MiB; 0 never rotates it.
	identityBrokerAuditFileMaxSize int
	// identityBrokerAuditFileMaxBackups is how many rotated audit files are
	// kept; 0 keeps every one.
	identityBrokerAuditFileMaxBackups int
	// identityBrokerGatewayAuditFile is the embedded gateway's audit file;
	// empty is the audit file's -gateway sibling, or standard output.
	identityBrokerGatewayAuditFile string
	// removedAS1SigningKeyFile reports a use of the removed
	// --identity-broker-as1-signing-key-file, which fails startup.
	removedAS1SigningKeyFile bool
	// as1 hosts AS-1 beside the identity broker when its issuer is set.
	as1 as1Flags
	// as2 makes the embedded gateway's AS-2 trust the hosted AS-1.
	as2 as2Flags
	// identityBrokerSubjectClaim is the IdP claim naming the company
	// identity, explicitly set or not.
	identityBrokerSubjectClaim    string
	identityBrokerSubjectClaimSet bool

	// Scheduled tasks (issue #189): the in-process scheduler.
	// mecak8s is the multi-replica home — the leader-lease (the k8s session-lease
	// backend) elects one ticker. ON by default on a schedule-capable store (the
	// --redis-url backend); noScheduler is the opt-out.
	noScheduler                 bool
	schedulerTickInterval       time.Duration
	schedulerMinInterval        time.Duration
	schedulerMaxConcurrentFires int

	// Headless telemetry (issue #343): OPT-IN. --metrics-addr mounts a
	// SEPARATE loopback /metrics listener (the admin mux — Prometheus scrape,
	// loopback only, fail-closed on a non-loopback bind).
	// --otlp-* push traces/metrics to a collector (opt-in twin for non-scrape
	// deployments). All empty (the default) leaves the pipeline off — byte-identical
	// to the pre-telemetry posture (no /metrics listener, no OTLP).
	metricsAddr         string
	otlpEndpoint        string
	otlpProtocol        string
	otlpInsecure        bool
	otlpMetricsEndpoint string
	otlpMetricsProtocol string
	otlpShutdownTimeout time.Duration

	// productMetrics reports anonymous product-adoption metrics to Stacklok.
	// OPT-OUT: ON by default. See the --product-metrics flag help text.
	productMetrics bool
	// productMetricsSet records whether --product-metrics was explicitly passed,
	// so ResolveProductMetricsEnabled can let CLI out-rank DO_NOT_TRACK/settings.
	productMetricsSet bool
	// productMetricsDryRun logs every would-be product-metrics observation
	// via diag instead of exporting it over OTLP — an audit mode to verify
	// the no-PII claim before trusting --product-metrics for real.
	productMetricsDryRun bool
	installationID       string
}

// as1Flags are the --identity-broker-as1-* flags.
type as1Flags struct {
	issuer                   string
	tuiClientID              string
	upstreamIssuer           string
	upstreamClientID         string
	upstreamClientSecretFile string
	upstreamCAFile           string
	upstreamAllowPrivate     bool
}

// as2Flags are the --identity-broker-as2-* flags: the embedded gateway's
// authorization server's (AS-2's) trust in the hosted AS-1.
type as2Flags struct {
	upstreamClientID         string
	upstreamClientSecretFile string
	as1CAFile                string
	as1AllowPrivate          bool
}

// stringList is a repeatable string flag.Value, preserving order across
// multiple occurrences (mirrors cmd/mecated's stringList).
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// parseFlags turns argv into a config, resolving env-derived defaults. It
// mirrors cmd/mecated's parseFlags shape (ContinueOnError FlagSet, env keys for
// secrets, an fs.Visit pass for the posture-set bit) but for mecak8s's k8s-
// native surface: --redis-url, --session-lease-k8s-namespace default "mecatl",
// --headless default true, --posture default "auto".
//
//nolint:gocyclo // one parser owns validation for the complete mecak8s flag surface.
func parseFlags(argv []string) (config, error) {
	fs := flag.NewFlagSet("mecak8s", flag.ContinueOnError)
	var cfg config

	logLevelFlags := cliconfig.RegisterLogLevelFlag(fs)

	fs.StringVar(&cfg.grpcAddr, "grpc-addr", defaultGRPCAddr,
		"gRPC listen address. Pods bind 0.0.0.0; configure caller authentication outside a service mesh")
	fs.StringVar(&cfg.httpAddr, "http-addr", defaultHTTPAddr,
		"HTTP/SSE listen address. Health and readiness endpoints do not require authentication")
	fs.StringVar(&cfg.drainAddr, "drain-addr", defaultDrainAddr,
		"Unauthenticated HTTP address for GET /drain, typically used by a kubelet preStop hook")
	positiveDurationFlag(fs, &cfg.drainTimeout, "drain-timeout", defaultDrainTimeout, "Maximum time to cancel, join, and persist runs during shutdown")
	positiveDurationFlag(fs, &cfg.grpcStopTimeout, "grpc-stop-timeout", defaultGRPCStopTimeout, "Maximum time for graceful gRPC shutdown before a hard stop")
	positiveDurationFlag(fs, &cfg.httpShutdownTimeout, "http-shutdown-timeout", defaultHTTPShutdownTimeout, "Maximum time for graceful HTTP and metrics shutdown")
	positiveDurationFlag(fs, &cfg.closeTimeout, "close-timeout", defaultCloseTimeout, "Maximum time for final application cleanup")
	fs.StringVar(&cfg.workspace, "workspace", "", "Shared agent workspace root, such as a mounted PVC. Empty gives every session a shell-less, file-less workspace; clients cannot choose another root")
	fs.BoolVar(&cfg.executionEnabled, "execution-enabled", false, "Use an independently deployed Kubernetes execution provider for default sessions")
	fs.StringVar(&cfg.executionEndpoint, "execution-endpoint", "", "Host:port endpoint of the mTLS gRPC execution provider. Requires --execution-enabled")
	fs.StringVar(&cfg.executionTemplateID, "execution-template-id", "", "Operator-configured default execution template ID")
	fs.StringVar(&cfg.executionTemplateRevision, "execution-template-revision", "", "Exact versioned default execution template revision")
	fs.Func("execution-allowed-principal", "Caller allowed to list and bind execution templates, as `ISSUER|SUBJECT`; both must match the caller's verified owner identity exactly. With --oidc-owner-identity=sub_id, name the issuer and subject in the token's sub_id claim. Repeatable",
		func(raw string) error {
			principal, err := parseExecutionPrincipal(raw)
			if err != nil {
				return err
			}
			if slices.ContainsFunc(cfg.executionAllowedPrincipals, principal.SameIdentity) {
				return fmt.Errorf("duplicate entry %q", raw)
			}
			cfg.executionAllowedPrincipals = append(cfg.executionAllowedPrincipals, principal)
			return nil
		})
	fs.StringVar(&cfg.executionAllowedSubjects, "execution-allowed-subjects", "", "Deprecated: use --execution-allowed-principal. Comma-separated subjects of --oidc-issuer allowed to list and bind execution templates. Refused with --oidc-owner-identity=sub_id")
	fs.StringVar(&cfg.executionTLSCA, "execution-tls-ca", "", "Mounted CA bundle used only by the execution client")
	fs.StringVar(&cfg.executionTLSCert, "execution-tls-cert", "", "Mounted execution-provider mTLS client certificate")
	fs.StringVar(&cfg.executionTLSKey, "execution-tls-key", "", "Mounted execution-provider mTLS client private key")
	fs.StringVar(&cfg.model, "model", "", "Model identifier or alias sent to the provider. Empty uses the provider default")
	fs.StringVar(&cfg.defaultProvider, "default-provider", "", "Deployment-wide default provider ID, such as openai, openrouter, or anthropic. Invalid values prevent startup")
	fs.StringVar(&cfg.defaultModel, "default-model", "", "Deployment-wide default model ID for the default provider. Invalid values prevent startup")
	fs.BoolVar(&cfg.useOpenAI, "openai", false, "Use the OpenAI Responses provider. Reads OPENAI_API_KEY or --openai-bearer-token-file")
	fs.StringVar(&cfg.openAIBearerTokenFile, "openai-bearer-token-file", "", "Path to a rotating OpenAI bearer token. Requires --openai-base-url and excludes OPENAI_API_KEY")
	// Shared provider base-URL flags + credential reads (cliconfig): registers
	// --openai-base-url / --openrouter-base-url / --anthropic-base-url and reads
	// OPENAI/OPENROUTER/ANTHROPIC_API_KEY — the SAME helper mecated/mecatequi
	// use, so mecak8s shares the three-mains wiring.
	cfg.providerFlags = cliconfig.RegisterProviderFlags(fs, cliconfig.ProviderFlagHelp{
		AuthFile: "provider, search, and MCP credentials YAML path (API-key providers and global MCP bearer tokens; Codex OAuth is unsupported)",
	})
	// ToolHive LLM gateway (issue #262): a k8s pod naturally has no ToolHive
	// config file, so this is inert unless an operator mounts one or passes
	// --toolhive-llm-base-url explicitly.
	cfg.toolhiveLLMFlags = cliconfig.RegisterToolhiveLLMFlags(fs, cliconfig.DefaultToolhiveLLMFlagHelp)
	cfg.modelAliases, cfg.modelAliasProviders, cfg.modelAliasEfforts, cfg.modelSlots = cliconfig.RegisterModelFlags(fs, cliconfig.ModelFlagHelp{})
	// Remote MCP servers (issue #341): the shared repeatable name=URL flag +
	// MCP_<NAME>_TOKEN bearer convention, identical to mecated/mecatequi.
	cfg.mcpServers = cliconfig.RegisterMCPServerFlag(fs, "")
	fs.BoolVar(&cfg.useMock, "mock", false, "Use an offline mock provider without network access or an API key")
	fs.StringVar(&cfg.mockScript, "mock-script", "", "Path to an offline JSON mock script. Implies --mock")
	fs.StringVar(&cfg.shell, "shell", "/bin/sh", "Shell for Shell tool commands. An empty value disables the tool")
	fs.BoolVar(
		&cfg.noShell,
		"no-shell",
		false,
		"Disable the Shell tool and refuse sessions that request foreground-command. "+
			"Overrides --shell",
	)

	// Storage-free state: --redis-url is the session store + durable
	// event log. NO --store-dir (mutually exclusive, rejected at Build).
	fs.StringVar(&cfg.redisURL, "redis-url", "", "Redis host:port for the session store and durable event log")
	fs.BoolVar(&cfg.redisFilesystem, "redis-filesystem", false, "Use a principal-scoped, persistent, shell-less Redis workspace. Excludes --workspace")
	fs.BoolVar(&cfg.redisReadLedger, "redis-read-ledger", false, "Store each session's read-before-write ledger in Redis")
	fs.BoolVar(&cfg.redisAllowPlaintext, "redis-allow-plaintext", false, "Allow unauthenticated plaintext Redis for a disposable local or Kind fixture. Production Redis requires CA-verified TLS")
	fs.StringVar(&cfg.redisUsernameFile, "redis-username-file", "", "Path to an optional Redis ACL username in a mounted Secret. Requires a password and verified TLS")
	fs.StringVar(&cfg.redisPasswordFile, "redis-password-file", "", "Path to an optional Redis password in a mounted Secret. Requires verified TLS; do not pass the password as an argument")
	fs.BoolVar(&cfg.redisTLS, "redis-tls", false, "Verify Redis TLS with the system trust store. Use --redis-tls-ca for a private CA")
	fs.StringVar(&cfg.redisTLSCAFile, "redis-tls-ca", "", "Path to a PEM CA bundle in a mounted Secret for Redis TLS verification. Replaces the system trust store; required with ACL credentials unless --redis-tls is set")
	fs.IntVar(&cfg.redisFollowPoolSize, "redis-follow-pool-size", defaultRedisFollowPoolSize, "Maximum Redis connections reserved for blocking event followers")
	fs.IntVar(&cfg.redisMaxFollowers, "redis-max-followers", defaultRedisMaxFollowers, "Maximum event followers admitted by this process")
	fs.StringVar(&cfg.learningStoreURL, "learning-store-url", "", "Host:port of a distributed learning gRPC driver. It must provide attempt, proposal, and skill repositories or startup fails")
	fs.StringVar(&cfg.driverAuthToken, "driver-auth-token", "", "Bearer token for store-driver RPCs. Reads MECATL_DRIVER_AUTH_TOKEN when empty; cleartext remote connections are refused")
	fs.BoolVar(&cfg.driverTLS, "driver-tls", false, "Use TLS for store-driver connections")
	fs.StringVar(&cfg.driverTLSCA, "driver-tls-ca", "", "PEM CA bundle for the store-driver server certificate. Requires --driver-tls; empty uses system roots")
	fs.StringVar(&cfg.driverTLSCert, "driver-tls-cert", "", "PEM client certificate for store-driver mutual TLS. Pair with the matching private-key flag and enable TLS")
	fs.StringVar(&cfg.driverTLSKey, "driver-tls-key", "", "PEM client private key for --driver-tls-cert")

	// Session leasing: coordination.k8s.io Lease per session. DEFAULT "mecatl".
	fs.StringVar(&cfg.sessionLeaseK8sNamespace, "session-lease-k8s-namespace", defaultK8sLeaseNamespace,
		"Kubernetes namespace for session leases. The ServiceAccount needs get, create, update, and delete permissions on coordination.k8s.io leases; empty disables leasing")
	fs.DurationVar(&cfg.sessionLeaseTTL, "session-lease-ttl", 30*time.Second, "Session lease lifetime. Another replica can claim a lease after this period when its holder stops")
	fs.DurationVar(&cfg.sessionLeaseRenewInterval, "session-lease-renew-interval", 0, "Interval for renewing held session leases. Zero uses one third of --session-lease-ttl")

	// Scheduled tasks (issue #189): mecak8s is the multi-replica home.
	fs.BoolVar(&cfg.noScheduler, "no-scheduler", false, "Disable scheduled-task execution. Schedule management APIs remain available; one replica runs the scheduler when leasing is enabled")
	fs.DurationVar(&cfg.schedulerTickInterval, "scheduler-tick-interval", 30*time.Second, "Interval for polling due schedules. Zero uses the default interval; inactive when scheduling is unavailable or disabled")
	fs.DurationVar(&cfg.schedulerMinInterval, "scheduler-min-interval", time.Minute, "Minimum accepted schedule interval. Shorter intervals are rejected; zero disables the limit")
	fs.IntVar(&cfg.schedulerMaxConcurrentFires, "scheduler-max-concurrent-fires", 4, "Maximum admitted scheduled fires, including manual fires and teardown")

	// LLM resilience knobs (mirrors mecated's defaults).
	fs.IntVar(&cfg.llmMaxAttempts, "llm-max-attempts", 60, "maximum attempts for one precommit model step (initial request included)")
	fs.DurationVar(&cfg.llmRecoveryBudget, "llm-recovery-budget", 30*time.Minute, "Maximum time spent recovering a model step before semantic output")
	fs.DurationVar(&cfg.llmPerAttemptTimeout, "llm-per-attempt-timeout", 300*time.Second, "Timeout for connecting to an LLM stream and receiving its first chunk. Does not stop an active stream; zero disables the timeout")
	fs.DurationVar(&cfg.llmStreamIdleTimeout, "llm-stream-idle-timeout", 180*time.Second, "Maximum idle gap between LLM stream chunks. The watchdog bounds each chunk gap; before semantic output a timed-out attempt may recover, while visible stalls are terminal. Zero disables the timeout")
	fs.IntVar(&cfg.llmBreakerThreshold, "llm-breaker-threshold", 5, "Consecutive LLM failures that open the circuit breaker. Zero disables it")
	fs.DurationVar(&cfg.llmBreakerCooldown, "llm-breaker-cooldown", 30*time.Second, "How long the LLM circuit breaker remains open before retrying")
	fs.IntVar(&cfg.maxRunTokens, "max-run-tokens", 0, "Maximum cumulative input and output tokens per agent run. Runs exceeding it end with stop=budget; zero is unlimited")
	fs.IntVar(&cfg.maxTeamTokens, "max-team-tokens", 0, "Maximum cumulative input and output tokens per team run. Zero is unlimited")

	fs.BoolVar(&cfg.noPromptCache, "no-prompt-cache", false, "Disable provider-side prompt caching")
	fs.StringVar(&cfg.anthropicCacheTTL, "anthropic-cache-ttl", "", "Anthropic prompt-cache TTL: 5m or 1h. Empty uses 1h on Anthropic, OpenRouter's Anthropic endpoint and the ToolHive gateway, the API default elsewhere; other values are ignored")

	// Headless: DEFAULT true (mecak8s is a headless daemon — no human approver).
	fs.BoolVar(&cfg.headless, "headless", true, "Run without an interactive permission approver. Child permission requests are denied unless --subagent-ask-reviewer handles them")

	// Headless ask reviewer (issue #31).
	fs.StringVar(&cfg.subagentAskReviewer, "subagent-ask-reviewer", "", "Model ID or alias for reviewing child permission requests in headless mode. Empty leaves the reviewer off, except that the auto and yolo permission modes turn it on by default (ask-reviewer model slot, else the session model); off disables it explicitly")
	fs.IntVar(&cfg.subagentAskReviewerMaxDenies, "subagent-ask-reviewer-max-denies", agent.DefaultAskReviewMaxDenies, "Consecutive non-allow outcomes that disable the reviewer for the run. Values less than or equal to zero use the default")
	fs.StringVar(&cfg.subagentAskReviewerPolicyFile, "subagent-ask-reviewer-policy", "", "Path to a trusted policy rubric for --subagent-ask-reviewer. Replaces the built-in rubric; an unreadable file prevents startup")

	// Guardrails (issue #27).
	fs.StringVar(&cfg.guardrailsModel, "guardrails-model", "", "Model ID or alias for checking outbound arguments and inbound results. A configured model or guardrail model slot enables checks")
	fs.StringVar(&cfg.guardrailsMode, "guardrails", "", "Set to off to disable guardrails regardless of other configuration")

	// Subagent model router: kill-switch.
	fs.BoolVar(&cfg.subagentModelRouter, "subagent-model-router", false, "Disable operator-configured subagent model routing; this flag cannot enable routing")
	fs.StringVar(&cfg.subagentModel, "subagent-model", "", "Default model for child agents without their own model. Empty inherits --model")

	// Posture: DEFAULT "auto" (the recommended UNATTENDED single-tenant tier).
	fs.StringVar(&cfg.permissionMode, "permission-mode", "", permissionModeHelp)
	fs.StringVar(&cfg.posture, "posture", "auto", "DEPRECATED: use --permission-mode. Permission posture: strict prompts for mutations; trusted honors project allow rules; auto allows tools by default and relaxes main shell substitutions while child injection defenses remain enabled; yolo also runs child command substitutions automatically. Deny rules and configured ask rules still apply. auto and yolo require MECATL_SANDBOX when running as root")

	// Reasoning-effort tier: operator-tier only; help text verbatim from mecated.
	fs.StringVar(&cfg.reasoningEffort, "reasoning-effort", "",
		"Default reasoning effort: auto, low, medium, high, xhigh, or max. Empty or auto uses configured or provider defaults; invalid values fall back to them, and a model that doesn't accept the level gets the highest level it lists below it, or none")

	// Security (no rate-limit: a pod is fronted by the Service/mesh).
	fs.StringVar(&cfg.authToken, "auth-token", "", "Bearer token for RPC/API requests. Empty disables static bearer authentication; OIDC or mTLS may still apply. Reads MECATL_AUTH_TOKEN when unset")
	fs.StringVar(&cfg.tlsCert, "tls-cert", "", "PEM server certificate. Enables TLS for gRPC and HTTP with --tls-key")
	fs.StringVar(&cfg.tlsKey, "tls-key", "", "PEM server private key for --tls-cert")
	fs.StringVar(&cfg.clientCA, "client-ca", "", "PEM client CA bundle. Requires and verifies client certificates")
	cliconfig.RegisterOIDCFlags(fs, &cfg.oidc)

	// Child/main retention over the (prunable) Redis store — mirrors mecated.
	fs.DurationVar(&cfg.childRetention, "child-retention", 168*time.Hour, "Retention period for persisted child-session snapshots. Older snapshots are deleted; zero disables age-based cleanup")
	fs.IntVar(&cfg.childRetentionMaxPerFamily, "child-retention-max-per-family", 500, "Maximum persisted child-session snapshots per delegation family. Older snapshots are deleted; zero disables the limit")
	fs.DurationVar(&cfg.childGCInterval, "child-gc-interval", time.Hour, "Interval for session-retention cleanup after the startup sweep. Zero runs only the startup sweep")
	fs.DurationVar(&cfg.mainRetention, "main-retention", 0, "Retention period for persisted main-session snapshots. Older snapshots are deleted; requires --acknowledge-main-retention. Zero disables age-based cleanup")
	fs.IntVar(&cfg.mainRetentionMaxTotal, "main-retention-max-total", 0, "Maximum persisted main-session snapshots. Older snapshots are deleted; requires --acknowledge-main-retention. Zero disables the limit")
	fs.DurationVar(&cfg.scheduleFireRetention, "schedule-fire-retention", 0, "Delete scheduled-run snapshots older than this age; running and awaiting are protected. Zero disables age cleanup; default is 168h.")
	fs.IntVar(&cfg.scheduleFireRetentionMaxTotal, "schedule-fire-retention-max-total", 0, "Keep at most this many scheduled-run snapshots; delete the oldest non-active snapshots above the limit. Zero disables count cleanup")
	fs.BoolVar(&cfg.acknowledgeMainRetention, "acknowledge-main-retention", false, "Acknowledge automatic deletion of main sessions when main retention is configured")

	// Skills / agents / soul / user-model (default OFF / conventional, like mecated).
	fs.Var(&cfg.skillsDirs, "skills-dir", "Directory to search for skills. Repeatable and highest precedence; skill instructions affect model behavior, so use only trusted directories")
	fs.BoolVar(&cfg.skillsConventional, "skills-conventional", false, "Also search conventional skill directories, after --skills-dir")
	fs.Var(&cfg.agentsDirs, "agents-dir", "Directory to search for agent definitions. Repeatable and highest precedence; agent instructions affect model behavior, so use only trusted directories")
	fs.BoolVar(&cfg.agentsConventional, "agents-conventional", true, "Also search conventional agent-definition directories")
	fs.StringVar(&cfg.soulFile, "soul-file", "", "Path to a user persona file. Empty uses the conventional location")
	fs.BoolVar(&cfg.noSoul, "no-soul", false, "Disable the persona fragment")
	fs.BoolVar(&cfg.noUserModel, "no-user-model", false, "Disable the user model")
	fs.StringVar(&cfg.userModelDir, "user-model-dir", "", "Directory for the user model. Empty uses the conventional location")

	// Permission config (issue #13).
	fs.Var(&cfg.permissionConfigs, "permission-config", "Trusted permission YAML file. Repeatable")
	fs.BoolVar(&cfg.permissionsConventional, "permissions-conventional", true, "Discover project and user permission settings for each session")
	fs.BoolVar(&cfg.importClaudePermissions, "import-claude-permissions", false, "Import compatible Claude Code permission settings")
	fs.BoolVar(&cfg.trustProject, "trust-project", false, "Honor a discovered project's allow rules. Deny and ask rules are always honored; raises the posture to at least trusted and combines with --permission-mode")

	// Fan-out / teams toggles.
	fs.BoolVar(&cfg.enableParallel, "enable-parallel", false, "Enable the Parallel tool for isolated child branches")
	fs.BoolVar(&cfg.enableTeams, "enable-teams", false, "Enable the experimental agent-team capability")
	fs.BoolVar(&cfg.enableIdentityBroker, "enable-identity-broker", false, "Start the experimental agent identity broker, which gives each signed-in user's session a broker session. Supports a single replica only, requires no shell in this process (--no-shell, or --shell \"\" with Kubernetes execution, which keeps the remote Shell) and no --workspace, and blocks the tool calls of agent definitions that have hooks")
	fs.StringVar(&cfg.identityBrokerConfig, "identity-broker-config", "", "JSON file the identity broker reads its configuration from: the agent trust domain, the broker audience, and the paths of its keys (the agent issuer key, and with --identity-broker-as1-issuer the broker client key, its public key set, and AS-1's signing key). Required with, and only allowed with, --enable-identity-broker")
	fs.StringVar(&cfg.identityBrokerAuditFile, "identity-broker-audit-file", "", "Absolute path of the file the identity broker's audit records and mecak8s's own API request and session ownership records are appended to, one toolhive-core audit event per line; each broker record is synced to it before the broker acts on it, while the others are not. SIGHUP reopens it at this path, for a tool that rotates it by renaming it. Ship the file to storage this process cannot change. Empty writes them to standard output. Only allowed with --enable-identity-broker")
	fs.IntVar(&cfg.identityBrokerAuditFileMaxSize, "identity-broker-audit-file-max-size", 0, "Size in mebibytes (MiB) past which --identity-broker-audit-file is rotated before the next record: renamed with the rotation time before its extension, and a new file started. 0 never rotates it")
	fs.IntVar(&cfg.identityBrokerAuditFileMaxBackups, "identity-broker-audit-file-max-backups", 0, "Number of rotated audit files to keep, deleting the oldest beyond it after each rotation. 0 keeps every rotated file. Deleting a file deletes its records: set this only when the files are shipped before they are deleted. Requires --identity-broker-audit-file-max-size")
	fs.StringVar(&cfg.identityBrokerGatewayAuditFile, "identity-broker-gateway-audit-file", "", "Absolute path of the file the embedded MCP gateway's audit events are appended to. SIGHUP reopens it at this path, for a tool that rotates it by renaming it; --identity-broker-audit-file-max-size does not rotate it. Empty is the --identity-broker-audit-file path with -gateway before its extension (audit.jsonl gives audit-gateway.jsonl), or standard output when that flag is empty. Only allowed with --enable-identity-broker")
	fs.Func("identity-broker-as1-signing-key-file", "REMOVED: set AS-1's signing key (keys.as1_signing) in the --identity-broker-config file. Any use fails startup", func(string) error {
		cfg.removedAS1SigningKeyFile = true
		return nil
	})
	fs.StringVar(&cfg.as1.issuer, "identity-broker-as1-issuer", "", "HTTPS issuer URL of AS-1, the identity broker's sign-in authorization server, hosted under the URL's path on the HTTP listener. Requires --enable-identity-broker, --oidc-audience, --oidc-resource, and --oidc-owner-identity=sub_id; sets --oidc-issuer, --oidc-client-id, and --oidc-accepted-client-ids when unset, and refuses other values. AS-1 keeps sign-ins and refresh tokens in memory. Empty does not host AS-1")
	fs.StringVar(&cfg.as1.tuiClientID, "identity-broker-as1-tui-client-id", "", "OAuth client ID of mecatui at AS-1, a public client. Required with --identity-broker-as1-issuer")
	fs.StringVar(&cfg.as1.upstreamIssuer, "identity-broker-as1-upstream-issuer", "", "HTTPS issuer URL of the OIDC identity provider users sign in at through AS-1. Required with --identity-broker-as1-issuer")
	fs.StringVar(&cfg.as1.upstreamClientID, "identity-broker-as1-upstream-client-id", "", "AS-1's client ID at the upstream identity provider, registered with the redirect URI ISSUER/oauth/callback. Required with --identity-broker-as1-issuer")
	fs.StringVar(&cfg.as1.upstreamClientSecretFile, "identity-broker-as1-upstream-client-secret-file", "", "File holding AS-1's client secret at the upstream identity provider. Empty makes AS-1 a public client there")
	fs.StringVar(&cfg.as1.upstreamCAFile, "identity-broker-as1-upstream-ca-file", "", "PEM CA bundle AS-1 trusts, beside the system roots, for the upstream identity provider's TLS certificate. Also applies to AS-2's sign-ins at the identity provider when --identity-broker-as2-upstream-client-id is set. Does not admit private addresses; see --identity-broker-as1-upstream-allow-private-addresses")
	fs.BoolVar(&cfg.as1.upstreamAllowPrivate, "identity-broker-as1-upstream-allow-private-addresses", false, "Let AS-1 reach an upstream identity provider at a private or link-local address, such as an in-cluster Service. Applies to every request AS-1 makes to the upstream identity provider (discovery, the endpoints it discovers, and redirects), not just the issuer host. Also applies to AS-2's sign-ins at the identity provider when --identity-broker-as2-upstream-client-id is set. Requires --identity-broker-as1-upstream-ca-file")
	fs.StringVar(&cfg.as2.upstreamClientID, "identity-broker-as2-upstream-client-id", "", "OAuth client ID of the embedded MCP gateway's authorization server (AS-2) at the identity provider of --identity-broker-as1-upstream-issuer, registered with the redirect URI AS2_ISSUER/oauth/callback, where AS2_ISSUER is the as2_issuer of the embedded gateway entry in --identity-broker-config: https://HOST/v1/mcp/broker for the HOST of mcp.broker.callback_url. Makes AS-2 trust AS-1's ID-JAGs and sign users in at the identity provider first, with AS-1's subject claim, upstream CA file, and upstream private-address setting. Required when the embedded gateway entry lists servers; requires --identity-broker-as1-issuer and an embedded gateway entry")
	fs.StringVar(&cfg.as2.upstreamClientSecretFile, "identity-broker-as2-upstream-client-secret-file", "", "File holding AS-2's client secret at the identity provider. Empty makes AS-2 a public client there. Requires --identity-broker-as2-upstream-client-id")
	fs.StringVar(&cfg.as2.as1CAFile, "identity-broker-as2-as1-ca-file", "", "PEM CA bundle AS-2 trusts, beside the system roots, for AS-1's TLS certificate when it fetches AS-1's signing keys from --identity-broker-as1-issuer. Does not admit private addresses; see --identity-broker-as2-as1-allow-private-addresses. Requires --identity-broker-as2-upstream-client-id")
	fs.BoolVar(&cfg.as2.as1AllowPrivate, "identity-broker-as2-as1-allow-private-addresses", false, "Let AS-2 fetch AS-1's signing keys from a private or loopback address, such as an in-cluster Service. Without it, an issuer whose host is a private IP address fails startup, and one whose hostname resolves to a private address fails AS-2's first key fetch, so gateway calls fail. Requires --identity-broker-as2-as1-ca-file")
	fs.StringVar(&cfg.identityBrokerSubjectClaim, "identity-broker-subject-claim", "", "Upstream identity provider ID-token claim that names the company identity, the same for a user in every application: oid for Entra ID, whose sub differs per application, or sub for a provider whose sub does not. Required with, and only allowed with, --identity-broker-as1-issuer")

	// Headless telemetry (issue #343): OPT-IN. --metrics-addr mounts a
	// SEPARATE loopback /metrics listener (the admin mux — Prometheus scrape).
	// --otlp-* push traces/metrics to a collector (the opt-in twin for non-scrape
	// deployments). All empty (default) leaves the pipeline off.
	fs.StringVar(&cfg.metricsAddr, "metrics-addr", "", "Loopback listen address for Prometheus metrics. Empty disables metrics; non-loopback addresses are rejected because output can contain sensitive data")
	fs.StringVar(&cfg.otlpEndpoint, "otlp-endpoint", "", "OTLP trace collector endpoint. Empty disables trace export")
	fs.StringVar(&cfg.otlpProtocol, "otlp-protocol", "grpc", "OTLP transport for traces: grpc or http")
	fs.BoolVar(&cfg.otlpInsecure, "otlp-insecure", false, "Skip TLS for the OTLP collector. For development only")
	fs.StringVar(&cfg.otlpMetricsEndpoint, "otlp-metrics-endpoint", "", "OTLP metrics collector endpoint. Empty disables metrics export")
	fs.StringVar(&cfg.otlpMetricsProtocol, "otlp-metrics-protocol", "grpc", "OTLP transport for metrics: grpc or http")
	fs.DurationVar(&cfg.otlpShutdownTimeout, "otlp-shutdown-timeout", 5*time.Second, "Maximum time to flush telemetry on shutdown. Zero disables the limit")
	fs.StringVar(&cfg.installationID, "telemetry-installation-id", os.Getenv("MECATL_INSTALLATION_ID"), "Stable UUID for the optional mecatl.installation.id OpenTelemetry resource attribute. Empty omits it")

	fs.BoolVar(&cfg.productMetrics, "product-metrics", true,
		"Report anonymous product-adoption metrics to Stacklok. Reports version, OS/architecture, enabled features, and aggregate counts, never prompts, file paths, tool names, or model IDs; disable with --product-metrics=false, MECATL_PRODUCT_METRICS=false, DO_NOT_TRACK=1, or telemetry.productMetrics.enabled=false")
	fs.BoolVar(&cfg.productMetricsDryRun, "product-metrics-dry-run", false,
		"Print product-metrics observations to stderr instead of sending them")

	fs.Usage = func() {
		_, _ = fmt.Fprint(fs.Output(), "Usage: mecak8s [flags]\n\n")
		flaghelp.PrintDefaults(fs.Output(), fs)
		_, _ = fmt.Fprintln(fs.Output(), "\nLineage: mecak8s lineage --help traces a call in audit records to its agents, session, and user.")
		_, _ = fmt.Fprintln(fs.Output(), "\nVersion: mecak8s --version prints the build version and exits.")
	}

	if err := fs.Parse(argv); err != nil {
		return config{}, err
	}

	// Invalid log levels are fail-soft: retain Info and let the root logger
	// report the single warning after it is installed.
	cfg.logLevel, cfg.logLevelWarning = logLevelFlags.Resolve()

	// Post-parse MCP finalize (issue #358): resolve the --mcp-server-insecure-http
	// relaxations against the collected --mcp-server entries and run the deferred
	// token-bearing scheme gate. Deferring it here (instead of inside Set) is what
	// makes the opt-in order-independent on argv.
	if err := cfg.mcpServers.Finalize(); err != nil {
		return config{}, err
	}

	// Record whether --posture / --subagent-model-router were set EXPLICITLY so
	// composition lets CLI out-rank the operator-global settings.yaml keys.
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "posture":
			cfg.postureFlagSet = true
		case "permission-mode":
			cfg.permissionModeFlagSet = true
		case "shell":
			cfg.shellFlagSet = true
		case "reasoning-effort":
			cfg.reasoningEffortFlagSet = true
		case "subagent-model-router":
			cfg.subagentModelRouterSet = true
		case "product-metrics":
			cfg.productMetricsSet = true
		case "identity-broker-subject-claim":
			cfg.identityBrokerSubjectClaimSet = true
		}
		markRetentionCLIFlag(&cfg.retentionCLISet, fl.Name)
		if fl.Name == "schedule-fire-retention" {
			cfg.scheduleFireRetentionSet = true
		}
		if fl.Name == "default-provider" {
			cfg.defaultProviderFlagSet = true
		}
	})
	if err := validatePermissionModeFlags(cfg); err != nil {
		return config{}, err
	}
	resolvedShell, err := cliconfig.ResolveCommandRunnerConfig(cfg.shell, cfg.shellFlagSet, cfg.permissionsConventional, cfg.permissionConfigs)
	if err != nil {
		return config{}, fmt.Errorf("command runner configuration: %w", err)
	}
	cfg.shell = resolvedShell

	// Default the schedule-fire retention to 7d when the operator did not set it
	// explicitly: the scheduler is ON by
	// default on a schedule-capable store, and a durable store accumulates a
	// "sched--" session per fire, so a sane default keeps it bounded. mecak8s is
	// the multi-replica scheduling home, so the default is especially relevant
	// here. An explicit --schedule-fire-retention=0 disables the sweep.
	if !cfg.scheduleFireRetentionSet && cfg.scheduleFireRetention == 0 {
		cfg.scheduleFireRetention = 7 * 24 * time.Hour
	}

	// Read the trusted ask-reviewer policy rubric, if any (an unreadable file
	// fails startup, mirroring mecated).
	if cfg.subagentAskReviewerPolicyFile != "" {
		body, err := os.ReadFile(cfg.subagentAskReviewerPolicyFile)
		if err != nil {
			return config{}, fmt.Errorf("read --subagent-ask-reviewer-policy %q: %w", cfg.subagentAskReviewerPolicyFile, err)
		}
		cfg.subagentAskReviewerPolicy = string(body)
	}

	// --mock-script selects the same offline provider path as --mock; run loads
	// and validates the bounded JSON before app.Build creates any listeners.
	selectMockScript(&cfg)

	// --guardrails=off is the master kill-switch.
	cfg.guardrailsOff = cfg.guardrailsMode == "off"

	// --auth-token may ride MECATL_AUTH_TOKEN (mirrors mecated).
	if cfg.authToken == "" {
		cfg.authToken = os.Getenv("MECATL_AUTH_TOKEN")
	}
	// The store-driver bearer token mirrors the same custody rule.
	if cfg.driverAuthToken == "" {
		cfg.driverAuthToken = os.Getenv("MECATL_DRIVER_AUTH_TOKEN")
	}
	if cfg.defaultProvider == "chatgpt" {
		return config{}, errors.New("mecak8s: chatgpt OAuth is unsupported; use an API-key provider or mecated/mecatui")
	}
	cfg.providerCredentials = cfg.providerFlags.Resolve()
	if cfg.providerCredentials.HasOpenAICodex() {
		return config{}, errors.New("mecak8s: openai-codex OAuth is unsupported; use an API-key provider or mecated/mecatui")
	}

	if cfg.installationID != "" {
		parsed, err := uuid.Parse(cfg.installationID)
		if err != nil || parsed.String() != cfg.installationID {
			return config{}, fmt.Errorf("--telemetry-installation-id must be a canonical UUID, got %q", cfg.installationID)
		}
	}

	// --metrics-addr MUST be loopback: the admin mux serves
	// pprof/expvar/metrics output that can embed prompt text, file paths, and
	// goroutine stacks — secret-shaped. A non-loopback bind is REJECTED at parse
	// time (fail-closed) via the shared cliconfig.IsLoopbackAddr gate, mirroring
	// mecated's --perf-mcp loopback refusal.
	if cfg.metricsAddr != "" && !cliconfig.IsLoopbackAddr(cfg.metricsAddr) {
		return config{}, fmt.Errorf("--metrics-addr %q is not loopback: the admin mux (/metrics, /debug/pprof, /debug/vars) exposes unauthenticated runtime data; bind loopback (e.g. 127.0.0.1:9090) or leave it empty", cfg.metricsAddr)
	}

	// A configured workspace is a server-assigned filesystem root (a mounted PVC),
	// so it must be an absolute, already-clean path — the same rule NewService
	// enforces for the authoritative root. Reject a relative or unclean value here
	// with a flag-level message rather than letting it surface from app.Build.
	if cfg.workspace != "" && (!filepath.IsAbs(cfg.workspace) || filepath.Clean(cfg.workspace) != cfg.workspace) {
		return config{}, fmt.Errorf("--workspace %q must be a clean absolute path (a mounted filesystem root); leave it empty for a file-less deployment", cfg.workspace)
	}
	// Resolve AS-1 first: it fills in the caller identity the execution checks
	// below require.
	if err := resolveAS1Flags(&cfg); err != nil {
		return config{}, err
	}
	if cfg.executionEnabled {
		if cfg.executionEndpoint == "" || cfg.executionTemplateID == "" || cfg.executionTemplateRevision == "" || (cfg.executionAllowedSubjects == "" && len(cfg.executionAllowedPrincipals) == 0) || cfg.executionTLSCA == "" || cfg.executionTLSCert == "" || cfg.executionTLSKey == "" {
			return config{}, errors.New("--execution-enabled requires --execution-endpoint, --execution-template-id, --execution-template-revision, --execution-allowed-principal, --execution-tls-ca, --execution-tls-cert, and --execution-tls-key")
		}
		if !cfg.oidc.Enabled() {
			return config{}, errors.New("--execution-enabled requires OIDC caller ownership enforcement")
		}
		if cfg.executionOwners, err = resolveExecutionOwners(cfg); err != nil {
			return config{}, err
		}
		if cfg.workspace != "" || cfg.redisFilesystem {
			return config{}, errors.New("--execution-enabled conflicts with --workspace and --redis-filesystem")
		}
		if cfg.enableParallel || cfg.enableTeams {
			return config{}, errors.New("remote execution does not support --enable-parallel or --enable-teams")
		}
	}
	// The broker's owner is the company identity AS-1 witnessed in sub_id;
	// without this it would be AS-1's own issuer and pseudonymous subject.
	if cfg.enableIdentityBroker && cfg.oidc.Enabled() && cfg.oidc.OwnerIdentity != oidcauthn.OwnerIdentitySubID {
		return config{}, errors.New("--enable-identity-broker with --oidc-issuer requires --oidc-owner-identity=sub_id")
	}
	if cfg.removedAS1SigningKeyFile {
		return config{}, errors.New("--identity-broker-as1-signing-key-file was removed: set AS-1's signing key (keys.as1_signing) in the --identity-broker-config file")
	}
	if cfg.enableIdentityBroker != (cfg.identityBrokerConfig != "") {
		return config{}, errors.New("--enable-identity-broker and --identity-broker-config require each other")
	}
	if cfg.identityBrokerAuditFile != "" && !cfg.enableIdentityBroker {
		return config{}, errors.New("--identity-broker-audit-file requires --enable-identity-broker")
	}
	if err := checkIdentityBrokerAuditFlags(cfg); err != nil {
		return config{}, err
	}
	// Shortcut: the identity broker's keys are files in this process's filesystem, so it refuses a local workspace; removed by #2807 (the broker runs as its own service).
	// --execution-enabled excludes --workspace, so every mecak8s workspace is
	// on this process's filesystem: app.Build's rule, refused here first.
	if cfg.enableIdentityBroker && cfg.workspace != "" {
		return config{}, errors.New("--enable-identity-broker cannot be used with --workspace: the identity broker cannot run with a workspace on this process's filesystem, as its keys are files there, which sessions' file tools could read; run without --workspace for file-less sessions, or use --redis-filesystem or Kubernetes execution (--execution-enabled) instead")
	}
	if cfg.redisFilesystem && cfg.workspace != "" {
		return config{}, errors.New("--redis-filesystem and --workspace are mutually exclusive")
	}
	if cfg.redisFilesystem && (cfg.enableParallel || cfg.enableTeams) {
		return config{}, errors.New("--redis-filesystem does not support --enable-parallel or --enable-teams filesystem fork/merge workflows")
	}
	if (cfg.redisFilesystem || cfg.redisReadLedger) && cfg.redisURL == "" {
		return config{}, errors.New("--redis-filesystem and --redis-read-ledger require --redis-url")
	}
	if cfg.llmRecoveryBudget < 0 {
		return config{}, errors.New("--llm-recovery-budget must be nonnegative")
	}
	if cfg.llmMaxAttempts <= 0 {
		return config{}, errors.New("--llm-max-attempts must be positive")
	}
	if cfg.redisFollowPoolSize < 1 {
		return config{}, errors.New("--redis-follow-pool-size must be at least 1")
	}
	if cfg.redisMaxFollowers < 1 {
		return config{}, errors.New("--redis-max-followers must be at least 1")
	}
	if cfg.redisMaxFollowers > cfg.redisFollowPoolSize {
		return config{}, errors.New("--redis-max-followers must not exceed --redis-follow-pool-size")
	}

	return cfg, nil
}

// resolveAS1Flags checks the hosted AS-1 flags and, with AS-1 on, points
// caller identity at it: mecak8s validates the access tokens AS-1 issues, for
// the TUI client, with the --oidc-audience AS-1 issues them for. AS-1's own
// configuration is checked again when app.Build constructs it.
//
//nolint:gocyclo // the startup refusals are one explicit list.
func resolveAS1Flags(cfg *config) error {
	as1, oidc := cfg.as1, &cfg.oidc
	if as1.issuer == "" {
		if as1 != (as1Flags{}) || cfg.as2 != (as2Flags{}) || cfg.identityBrokerSubjectClaimSet {
			return errors.New("--identity-broker-as1-*, --identity-broker-as2-*, and --identity-broker-subject-claim require --identity-broker-as1-issuer")
		}
		return nil
	}
	switch {
	case !cfg.enableIdentityBroker:
		return errors.New("--identity-broker-as1-issuer requires --enable-identity-broker")
	case as1.tuiClientID == "" || as1.upstreamIssuer == "" || as1.upstreamClientID == "":
		return errors.New("--identity-broker-as1-issuer requires --identity-broker-as1-tui-client-id, --identity-broker-as1-upstream-issuer, and --identity-broker-as1-upstream-client-id")
	case cfg.identityBrokerSubjectClaim == "":
		return errors.New("--identity-broker-as1-issuer requires --identity-broker-subject-claim: oid for Entra ID, whose sub differs per application, or sub for an identity provider whose sub is the same across applications")
	case !strings.HasPrefix(as1.issuer, "https://") || !validIssuerIdentifier(as1.issuer):
		return errors.New("--identity-broker-as1-issuer must be an https URL with a host and no credentials, query, or fragment")
	case !strings.HasPrefix(as1.upstreamIssuer, "https://") || !validIssuerIdentifier(as1.upstreamIssuer):
		return errors.New("--identity-broker-as1-upstream-issuer must be an https URL with a host and no credentials, query, or fragment")
	case as1.upstreamAllowPrivate && as1.upstreamCAFile == "":
		return errors.New("--identity-broker-as1-upstream-allow-private-addresses requires --identity-broker-as1-upstream-ca-file")
	case cfg.as2.as1AllowPrivate && cfg.as2.as1CAFile == "":
		return errors.New("--identity-broker-as2-as1-allow-private-addresses requires --identity-broker-as2-as1-ca-file")
	case cfg.as2 != (as2Flags{}) && cfg.as2.upstreamClientID == "":
		return errors.New("--identity-broker-as2-* require --identity-broker-as2-upstream-client-id")
	case oidc.Audience == "":
		return errors.New("--identity-broker-as1-issuer requires --oidc-audience, the Mecatl API audience AS-1 issues access tokens for")
	case !as1AudienceURI(oidc.Audience):
		return errors.New("--oidc-audience must be an absolute http or https URL with a host and no fragment when --identity-broker-as1-issuer is set: AS-1 refuses any other audience")
	case oidc.Resource == "":
		return errors.New("--identity-broker-as1-issuer requires --oidc-resource: mecatui finds AS-1 through the protected-resource metadata")
	case oidc.AllowPrivateHTTPSIssuer:
		return errors.New("--oidc-allow-private-https-issuer cannot be used with --identity-broker-as1-issuer: mecak8s reaches the AS-1 it hosts without the network")
	case oidc.JWKSURI != "":
		return errors.New("--oidc-jwks-uri cannot be used with --identity-broker-as1-issuer: AS-1's discovery document supplies its keys")
	case oidc.Issuer != "" && oidc.Issuer != as1.issuer:
		return errors.New("--oidc-issuer must be unset or equal --identity-broker-as1-issuer")
	case oidc.ClientID != "" && oidc.ClientID != as1.tuiClientID:
		return errors.New("--oidc-client-id must be unset or equal --identity-broker-as1-tui-client-id")
	case len(oidc.AcceptedClientIDs) != 0 && !slices.Contains(oidc.AcceptedClientIDs, as1.tuiClientID):
		return errors.New("--oidc-accepted-client-ids must include --identity-broker-as1-tui-client-id")
	}
	// mecatui requests an advertised scope list exactly, and AS-1 converts at
	// session open only an access token issued with offline_access. A parse
	// error is left to the OIDC profile check.
	if scopes, err := cliconfig.ParseOIDCScopes(oidc.ScopesCSV); err == nil && len(scopes) != 0 && !slices.Contains(scopes, "offline_access") {
		return errors.New("--oidc-scopes must include offline_access when --identity-broker-as1-issuer is set: mecatui requests the listed scopes exactly, and AS-1 converts at session open only an access token issued with offline_access")
	}
	oidc.Issuer, oidc.ClientID = as1.issuer, as1.tuiClientID
	if len(oidc.AcceptedClientIDs) == 0 {
		oidc.AcceptedClientIDs = []string{as1.tuiClientID}
	}
	return nil
}

// as1AudienceURI reports whether audience is one AS-1 accepts: ToolHive
// requires an absolute http or https URI with a host and no fragment.
func as1AudienceURI(audience string) bool {
	u, err := url.Parse(audience)
	return err == nil && u.IsAbs() && u.Host != "" && u.Fragment == "" && (u.Scheme == "http" || u.Scheme == "https")
}

// identityBrokerAS1Config is AS-1's composition configuration, or nil when
// AS-1 is not hosted.
func identityBrokerAS1Config(cfg config) *app.IdentityBrokerAS1Config {
	if cfg.as1.issuer == "" {
		return nil
	}
	as1 := &app.IdentityBrokerAS1Config{
		Issuer: cfg.as1.issuer, Audience: cfg.oidc.Audience,
		PublicClients:  []app.IdentityBrokerAS1PublicClient{{ID: cfg.as1.tuiClientID, RedirectURIs: []string{oauthlogin.ExactRedirectURL}}},
		UpstreamIssuer: cfg.as1.upstreamIssuer, UpstreamClientID: cfg.as1.upstreamClientID,
		UpstreamClientSecretFile: cfg.as1.upstreamClientSecretFile, SubjectClaim: cfg.identityBrokerSubjectClaim,
		UpstreamCAFile: cfg.as1.upstreamCAFile, UpstreamAllowPrivateAddresses: cfg.as1.upstreamAllowPrivate,
	}
	if cfg.as2 != (as2Flags{}) {
		as1.AS2 = &app.IdentityBrokerAS2Client{
			UpstreamClientID: cfg.as2.upstreamClientID, UpstreamClientSecretFile: cfg.as2.upstreamClientSecretFile,
			AS1CAFile: cfg.as2.as1CAFile, AS1AllowPrivateAddresses: cfg.as2.as1AllowPrivate,
		}
	}
	return as1
}

func selectMockScript(cfg *config) {
	if cfg.mockScript != "" {
		cfg.useMock = true
	}
}

// parseExecutionPrincipal reads one ISSUER|SUBJECT allowlist entry. It splits
// at the first "|", which an issuer URL cannot contain, so a subject may.
func parseExecutionPrincipal(raw string) (*session.Principal, error) {
	issuer, subject, ok := strings.Cut(raw, "|")
	if !ok {
		return nil, errors.New("want ISSUER|SUBJECT")
	}
	for _, part := range []string{issuer, subject} {
		if part == "" || strings.TrimSpace(part) != part || strings.ContainsFunc(part, unicode.IsControl) {
			return nil, errors.New("issuer and subject must be nonempty, unpadded, and free of control characters")
		}
	}
	if !validIssuerIdentifier(issuer) {
		return nil, fmt.Errorf("issuer %q must be an https:// or http:// URL with a host and no credentials, spaces, query, or fragment", issuer)
	}
	return &session.Principal{Issuer: issuer, Subject: subject}, nil
}

// validIssuerIdentifier reports whether issuer has an issuer-identifier URL
// form. mecak8s never contacts it, so plain HTTP is accepted (a local IdP
// stand-in); the entry is matched byte-exactly, never normalized.
func validIssuerIdentifier(issuer string) bool {
	if (!strings.HasPrefix(issuer, "https://") && !strings.HasPrefix(issuer, "http://")) || strings.ContainsAny(issuer, "?# ") {
		return false
	}
	u, err := url.Parse(issuer)
	return err == nil && u.User == nil && u.Hostname() != ""
}

// resolveExecutionOwners returns the issuer-and-subject execution allowlist. A
// subject-only entry names a subject of --oidc-issuer, the only issuer a caller
// can have unless --oidc-owner-identity takes it from the token's sub_id claim.
func resolveExecutionOwners(cfg config) ([]*session.Principal, error) {
	if cfg.executionAllowedSubjects == "" {
		return cfg.executionAllowedPrincipals, nil
	}
	if len(cfg.executionAllowedPrincipals) != 0 {
		return nil, errors.New("--execution-allowed-subjects and --execution-allowed-principal are mutually exclusive")
	}
	if cfg.oidc.OwnerIdentity != "" {
		return nil, fmt.Errorf("--execution-allowed-subjects matches subjects of --oidc-issuer, but --oidc-owner-identity=%s takes each owner's issuer from the token; use --execution-allowed-principal=ISSUER|SUBJECT", cfg.oidc.OwnerIdentity)
	}
	var owners []*session.Principal
	for _, subject := range strings.Split(cfg.executionAllowedSubjects, ",") {
		if subject == "" || strings.TrimSpace(subject) != subject {
			return nil, errors.New("--execution-allowed-subjects requires nonempty, unpadded OIDC subjects")
		}
		owners = append(owners, &session.Principal{Issuer: cfg.oidc.Issuer, Subject: subject})
	}
	return owners, nil
}

// mecak8sServerImplementation is the stable family reported to authenticated clients.
const mecak8sServerImplementation = "mecak8s"

// appConfig maps the CLI config onto the shared app.Config build contract,
// threading a Diagnostics sink into the engine/composition. It is a thin subset
// of mecated's appConfig: the engine-build knobs mecak8s carries, with the
// k8s-native defaults (RedisURL, SessionLeaseK8sNamespace, Headless, auto
// posture) threaded through. Sink / ToolCallRecorder / MetricsRoleScoper come
// from the observability handles (issue #343): nil when telemetry is off (the
// byte-identical no-metrics posture), non-nil when --otlp-* is set.
func appConfig(cfg config, diag port.Diagnostics, obs observability) app.Config {
	// An empty configured root binds the deployment's no-FS placement; a
	// non-empty root binds the operator-mounted filesystem.
	mcpAuthorityDefault := mcpauthority.Broker
	if len(cfg.mcpServers.Servers()) != 0 {
		// The legacy --mcp-server surface is global-only.
		mcpAuthorityDefault = mcpauthority.Global
	}
	ownerAllowed := func(p *session.Principal) bool {
		return cfg.executionEnabled && cfg.oidc.Enabled() && p != nil && p.Issuer != "" && p.Subject != "" &&
			(p.GrantType == session.GrantTypeUser || p.GrantType == session.GrantTypeClientCredentials) &&
			slices.ContainsFunc(cfg.executionOwners, p.SameIdentity)
	}
	credentialSource := cliconfig.NewCredentialSource(cfg.providerFlags, cfg.providerCredentials)
	mcpLoader := cliconfig.NewMCPProfileResolver(cfg.mcpServers, os.LookupEnv, credentialSource)
	mcpLoader.SetDiagnostics(diag)
	out := app.Config{
		ExecutionTemplateAllowed: func(p *session.Principal, _, _ string) bool {
			return ownerAllowed(p)
		},
		ExecutionOwnerAllowed:  ownerAllowed,
		RemoteExecution:        cfg.executionEnabled,
		Workspace:              cfg.workspace,
		Model:                  cfg.model,
		DefaultProvider:        cfg.defaultProvider,
		DefaultModel:           cfg.defaultModel,
		DefaultProviderFlagSet: cfg.defaultProviderFlagSet,
		UseOpenAI:              cfg.useOpenAI,
		OpenAIBearerTokenFile:  cfg.openAIBearerTokenFile,
		UseMock:                cfg.useMock,
		MockProvider:           cfg.mockProvider,
		Shell:                  cfg.shell,
		NoShell:                cfg.noShell || cfg.redisFilesystem,
		RedisURL:               cfg.redisURL,
		RedisFilesystem:        cfg.redisFilesystem,
		RedisReadLedger:        cfg.redisReadLedger,
		RedisUsernameFile:      cfg.redisUsernameFile,
		RedisPasswordFile:      cfg.redisPasswordFile,
		RedisTLSCAFile:         cfg.redisTLSCAFile,
		RedisTLS:               cfg.redisTLS,
		RedisAllowPlaintext:    cfg.redisAllowPlaintext,
		RedisFollowPoolSize:    cfg.redisFollowPoolSize,
		RedisMaxFollowers:      cfg.redisMaxFollowers,
		LearningStoreURL:       cfg.learningStoreURL,
		DriverAuthToken:        cfg.driverAuthToken,
		DriverTLS:              cfg.driverTLS,
		DriverTLSCA:            cfg.driverTLSCA,
		DriverTLSCert:          cfg.driverTLSCert,
		DriverTLSKey:           cfg.driverTLSKey,
		// OwnershipEnforced mirrors cmd/mecated's wiring: the OIDC verifier being
		// enabled IS the caller-isolation on-switch. Without this line
		// mecak8s attributes ownership correctly but never enforces it — every
		// caller-owned application boundary silently falls back to its
		// ownerless-compatibility path, and the Helm chart's oidc.enabled
		// isolation claim does not hold for this binary.
		OwnershipEnforced:             cfg.oidc.Enabled(),
		SessionLeaseK8sNamespace:      cfg.sessionLeaseK8sNamespace,
		SessionLeaseTTL:               cfg.sessionLeaseTTL,
		SessionLeaseRenewInterval:     cfg.sessionLeaseRenewInterval,
		SchedulerEnabled:              !cfg.noScheduler,
		SchedulerTickInterval:         cfg.schedulerTickInterval,
		SchedulerMinInterval:          cfg.schedulerMinInterval,
		SchedulerMaxConcurrentFires:   cfg.schedulerMaxConcurrentFires,
		LLMMaxAttempts:                cfg.llmMaxAttempts,
		LLMRecoveryBudget:             cfg.llmRecoveryBudget,
		LLMPerAttemptTimeout:          cfg.llmPerAttemptTimeout,
		LLMStreamIdleTimeout:          cfg.llmStreamIdleTimeout,
		LLMBreakerThreshold:           cfg.llmBreakerThreshold,
		LLMBreakerCooldown:            cfg.llmBreakerCooldown,
		MaxRunTokens:                  cfg.maxRunTokens,
		MaxTeamTokens:                 cfg.maxTeamTokens,
		PromptCacheDisabled:           cfg.noPromptCache,
		AnthropicCacheTTL:             cfg.anthropicCacheTTL,
		ChildRetention:                cfg.childRetention,
		ChildRetentionMaxPerFamily:    cfg.childRetentionMaxPerFamily,
		ChildGCInterval:               cfg.childGCInterval,
		MainRetention:                 cfg.mainRetention,
		MainRetentionMaxTotal:         cfg.mainRetentionMaxTotal,
		ScheduleFireRetention:         cfg.scheduleFireRetention,
		ScheduleFireRetentionMaxTotal: cfg.scheduleFireRetentionMaxTotal,
		RetentionCLISet:               cfg.retentionCLISet,
		AcknowledgeMainRetention:      cfg.acknowledgeMainRetention,
		SkillsDirs:                    cfg.skillsDirs,
		SkillsConventional:            cfg.skillsConventional,
		AgentsDirs:                    cfg.agentsDirs,
		AgentsConventional:            cfg.agentsConventional,
		SubagentModel:                 cfg.subagentModel,
		SubagentAskReviewerModel:      cfg.subagentAskReviewer,
		SubagentAskReviewerMaxDenies:  cfg.subagentAskReviewerMaxDenies,
		SubagentAskReviewerPolicy:     cfg.subagentAskReviewerPolicy,
		RouterDisabled:                cfg.subagentModelRouterSet && !cfg.subagentModelRouter,
		GuardrailsModel:               cfg.guardrailsModel,
		GuardrailsDisabled:            cfg.guardrailsOff,
		ModelAliases:                  cliconfig.ScalarModelAliases(cfg.modelAliases, cfg.modelAliasProviders, cfg.modelAliasEfforts),
		ModelAliasTargets:             cliconfig.ModelAliasTargets(cfg.modelAliases, cfg.modelAliasProviders, cfg.modelAliasEfforts),
		ModelSlots:                    cfg.modelSlots.AsMap(),
		// Remote MCP servers (issue #341): the static name=URL entries (with any
		// MCP_<NAME>_TOKEN bearer already resolved into Headers at parse time).
		MCPServers:       cfg.mcpServers.Servers(),
		MCPProfileLoader: mcpLoader,
		// MCPAuthorityLoader/MCPAuthorityDefault/MCPBrokerSupported route operator
		// mcp: config through the mode-aware canonical authority resolver (global
		// vs broker) instead of MCPProfileLoader.Load's global-mode-only path.
		// mecak8s defaults configured MCP profiles to session-scoped broker
		// authority; the Helm chart explicitly selects global mode for an empty
		// server list so zero-MCP deployments do not start broker resources.
		MCPAuthorityLoader:       mcpLoader,
		MCPAuthorityDefault:      mcpAuthorityDefault,
		MCPBrokerSupported:       true,
		ProviderCredentialLoader: cliconfig.NewProviderCredentialResolver(credentialSource, cfg.providerCredentials),
		ProviderOverrides:        cfg.providerFlags.EndpointOverrides(),
		EnableParallel:           cfg.enableParallel,
		EnableTeams:              cfg.enableTeams,
		IdentityBroker:           cfg.enableIdentityBroker,
		IdentityBrokerConfigFile: cfg.identityBrokerConfig,
		IdentityBrokerAuditFile:  cfg.identityBrokerAuditFile,
		// MiB to bytes; checkIdentityBrokerAuditFlags bounds the size.
		IdentityBrokerAuditFileMaxBytes:   int64(cfg.identityBrokerAuditFileMaxSize) << 20,
		IdentityBrokerAuditFileMaxBackups: cfg.identityBrokerAuditFileMaxBackups,
		IdentityBrokerGatewayAuditFile:    cfg.identityBrokerGatewayAuditFile,
		IdentityBrokerHostedAS1:           identityBrokerAS1Config(cfg),
		SoulPath:                          cfg.soulFile,
		NoSoul:                            cfg.noSoul,
		UserModelDir:                      cfg.userModelDir,
		NoUserModel:                       cfg.noUserModel,
		PermissionsConventional:           cfg.permissionsConventional,
		ImportClaudePermissions:           cfg.importClaudePermissions,
		TrustProject:                      cfg.trustProject,
		PermissionConfigs:                 cfg.permissionConfigs,
		Posture:                           app.ParsePosture(cfg.posture),
		PostureFlagSet:                    cfg.postureFlagSet,
		// Permission mode: an explicit token out-ranks the deprecated
		// --posture (default auto) in app.Build's foldPermissionMode.
		PermissionMode:        cfg.permissionMode,
		PermissionModeFlagSet: cfg.permissionModeFlagSet,
		// Reasoning-effort tier: operator-tier only; reasoningEffortFlagSet
		// lets CLI out-rank the operator-global settings.yaml reasoning-effort: key
		// (folded by foldOperatorReasoningEffort in app.Build, like posture).
		ReasoningEffort:        cfg.reasoningEffort,
		ReasoningEffortFlagSet: cfg.reasoningEffortFlagSet,
		Privileged:             privilegedProcess(),
		// Headless is explicit deployment identity; mecak8s defaults true, so
		// posture never raises workspace trust.
		Headless: cfg.headless,
		// Interactive = !headless: the deliberate headless default. A child's
		// unresolved ask is auto-denied / routed to the opt-in ask-reviewer.
		Interactive: !cfg.headless,
		Diagnostics: diag,
		// Observability (issue #343): OPT-IN. With no --otlp-* flags the
		// handles are zero-valued (nil) — the byte-identical no-metrics posture.
		// The opt-out product-metrics Sink/ToolCallRecorder are folded in
		// alongside (nil-guarded fan-out): both nil reproduces the
		// byte-identical no-telemetry posture exactly.
		Sink:                             productMetricsSink(obs),
		ToolCallRecorder:                 productMetricsRecorder(obs),
		MetricsRoleScoper:                obs.MetricsRoleScoper,
		SessionLoadFailureMetricsEmitter: obs.SessionLoadFailureMetricsEmitter,
	}
	// Project only the supported API-key credentials and parsed base URLs from
	// the once-resolved snapshot. An OPENAI_API_KEY implies the real provider.
	keys := cfg.providerCredentials
	cfg.providerFlags.ApplyResolvedAPIKeys(&out, keys)
	if keys.OpenAI != "" {
		out.UseOpenAI = true
	}
	if keys.AuthFileWarning != "" {
		slog.Warn(keys.AuthFileWarning)
	}
	cfg.toolhiveLLMFlags.Apply(&out)
	out.ServerImplementation = mecak8sServerImplementation
	return out
}

// privilegedProcess reports the cmd-computed "root WITHOUT a declared sandbox"
// predicate (euid 0 && MECATL_SANDBOX/IS_SANDBOX unset), threaded into the
// posture root-refusal (the cmd owns the os/env reads; internal/app takes the
// bool). A k8s pod should run non-root (PSS restricted) OR set MECATL_SANDBOX=1
// when running as root — auto/yolo are refused as bare root. It mirrors
// cmd/mecated's privilegedProcess.
func privilegedProcess() bool {
	return os.Geteuid() == 0 && !sandboxDeclared()
}

func sandboxDeclared() bool {
	return os.Getenv("MECATL_SANDBOX") == "1" || os.Getenv("IS_SANDBOX") == "1"
}
