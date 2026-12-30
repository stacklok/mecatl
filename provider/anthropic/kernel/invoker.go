package kernel

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

const (
	// APIFlavor is the canonical logical modelrequest.Request.APIFlavor value
	// handled by this adapter. It matches the repository's existing api_flavor
	// identifier for the Anthropic Messages wire protocol.
	//
	// Provisional: revisit naming and multi-provider registration during #2667.
	APIFlavor = "anthropic-messages"

	// Adapter is the owner label stamped into OpaqueProviderData.Adapter for
	// private replay envelopes this adapter produces and accepts.
	Adapter = "anthropic-messages"

	// PrivateKindThinking labels a thinking block envelope: Data is the
	// signature and the item's reasoning parts carry the thinking text.
	PrivateKindThinking = "thinking"
	// PrivateKindRedactedThinking labels a redacted_thinking block envelope:
	// Data is the opaque redacted payload and the item carries no parts.
	PrivateKindRedactedThinking = "redacted_thinking"

	// PrivateVersion is the only private envelope version this adapter emits
	// and accepts.
	PrivateVersion int64 = 1
)

// PromptCacheTTL selects the cache_control ttl stamped on every prompt-cache
// breakpoint. One TTL applies to all breakpoints so Anthropic's TTL-ordering
// rules cannot reject the request.
type PromptCacheTTL string

const (
	// PromptCacheTTLDefault omits ttl so Anthropic's 5m default applies.
	PromptCacheTTLDefault PromptCacheTTL = ""
	// PromptCacheTTL5m sends ttl "5m".
	PromptCacheTTL5m PromptCacheTTL = "5m"
	// PromptCacheTTL1h sends ttl "1h".
	PromptCacheTTL1h PromptCacheTTL = "1h"
)

// PromptCacheConfig configures wire prompt caching enabled by WithPromptCaching.
type PromptCacheConfig struct {
	// TTL is the breakpoint lifetime. Any value other than the PromptCacheTTL
	// constants causes New to return an error.
	TTL PromptCacheTTL
}

// ThinkingPrefixMismatchBehavior selects what Anthropic does when a replayed
// thinking block no longer matches the prefix it was produced under.
type ThinkingPrefixMismatchBehavior string

const (
	// ThinkingPrefixMismatchDefault sends no binding control; Anthropic applies
	// its default behavior.
	ThinkingPrefixMismatchDefault ThinkingPrefixMismatchBehavior = ""
	// ThinkingPrefixMismatchError asks Anthropic to reject mismatched blocks.
	ThinkingPrefixMismatchError ThinkingPrefixMismatchBehavior = "error"
	// ThinkingPrefixMismatchDropBlock asks Anthropic to drop mismatched blocks.
	ThinkingPrefixMismatchDropBlock ThinkingPrefixMismatchBehavior = "drop_block"
)

// Invoker implements modelexec.Invoker over the Anthropic Messages streaming
// SSE wire protocol. Construct it with New; a zero Invoker is not usable.
// Invoker is immutable after New and safe for concurrent Invoke calls because
// all per-invocation state is call-local.
//
// Provisional: isolated kernel-experiment adapter (#3366); revisit constructor
// options, private reasoning replay, and media projection during #2667.
type Invoker struct {
	service sdk.MessageService
	clock   func() time.Time
	policy  wirePolicy
}

// Compile-time check that Invoker satisfies modelexec.Invoker.
var _ modelexec.Invoker = (*Invoker)(nil)

// Option configures an Invoker constructed by New.
type Option func(*config)

// WithAPIKey sets the API key sent in the X-Api-Key header. It is never read
// from the process environment and never copied into Outcome, Progress,
// ObservedEvidence, Explanation, or returned errors.
func WithAPIKey(key string) Option {
	return func(c *config) { c.apiKey = key }
}

// WithBaseURL sets the Anthropic API base URL (the SDK appends "/v1/messages").
// When empty, New defaults explicitly to "https://api.anthropic.com" without
// reading ANTHROPIC_BASE_URL. Only https URLs, and http URLs for loopback
// hosts, are accepted; userinfo, query, and fragment are rejected. An invalid
// URL causes New to return an error.
func WithBaseURL(baseURL string) Option {
	return func(c *config) { c.baseURL = baseURL }
}

// WithHTTPClient sets the *http.Client used by the SDK. When nil or omitted,
// New installs a cloned default transport with a 60s ResponseHeaderTimeout and
// a CheckRedirect policy that refuses all redirects so X-Api-Key is never
// forwarded. When client is non-nil and client.CheckRedirect is nil, New
// shallow-copies *client and installs the same redirect-refusal policy without
// mutating client; an explicit client.CheckRedirect is preserved as supplied.
// Callers supplying a custom *http.Client own connection/header timeouts, while
// ctx governs cancellation (avoid short blanket Client.Timeout values on long
// streaming turns).
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithMaxResponseBytes caps cumulative raw HTTP response body bytes read per
// invocation. Non-positive values retain the default (64 MiB).
func WithMaxResponseBytes(n int64) Option {
	return func(c *config) {
		if n > 0 {
			c.maxResponseBytes = n
		}
	}
}

// WithClock sets the time source used to convert RFC 9110 HTTP-date Retry-After
// headers into relative durations on modelexec.FailureMetadata. When nil or
// omitted, New defaults to time.Now.
func WithClock(clock func() time.Time) Option {
	return func(c *config) {
		if clock != nil {
			c.clock = clock
		}
	}
}

// WithRequestOption appends anthropic-sdk-go request options (for example
// extra static headers). Options are applied before the enforced base URL,
// X-Api-Key, WithMaxRetries(0), HTTP client, and OpenTelemetry opt-out so
// option ordering cannot accidentally override those settings. Caller-supplied
// middleware remains trusted caller code.
func WithRequestOption(opts ...option.RequestOption) Option {
	return func(c *config) { c.extra = append(c.extra, opts...) }
}

// WithPromptCaching enables wire prompt caching with cfg. New enables it by
// default with PromptCacheTTL1h; calling this replaces that default. When
// enabled, one uniform ephemeral cache_control is stamped on the last system
// block, the last tool, and the top-level automatic marker.
func WithPromptCaching(cfg PromptCacheConfig) Option {
	return func(c *config) {
		c.promptCacheEnabled = true
		c.promptCacheTTL = cfg.TTL
	}
}

// WithoutPromptCaching disables all cache_control stamping.
func WithoutPromptCaching() Option {
	return func(c *config) { c.promptCacheEnabled = false }
}

// WithThinkingPrefixMismatch sets the thinking block-binding behavior sent with
// requests whose thinking mode is adaptive or enabled. ThinkingPrefixMismatchDefault
// (the New default) sends nothing. Other modes never send the control because
// Anthropic rejects it when thinking is off. An invalid value causes New to
// return an error.
func WithThinkingPrefixMismatch(behavior ThinkingPrefixMismatchBehavior) Option {
	return func(c *config) { c.prefixMismatch = behavior }
}

// New constructs an env-isolated, stateless, single-attempt Invoker. Nil
// options are ignored; ambient ANTHROPIC_* and OTEL_* environment variables
// never affect routing, credentials, headers, or tracing. It returns a
// sanitized error (never echoing credentials or raw URLs) if the base URL,
// prompt-cache TTL, or thinking prefix-mismatch behavior is invalid.
func New(opts ...Option) (*Invoker, error) {
	c := config{
		baseURL:            defaultBaseURL,
		maxResponseBytes:   defaultMaxResponseBytes,
		promptCacheEnabled: true,
		promptCacheTTL:     PromptCacheTTL1h,
	}
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	if c.baseURL == "" {
		c.baseURL = defaultBaseURL
	}
	if err := validateBaseURL(c.baseURL); err != nil {
		return nil, err
	}
	if c.promptCacheEnabled && !validPromptCacheTTL(c.promptCacheTTL) {
		return nil, errors.New("anthropic-messages unsupported prompt cache TTL")
	}
	if !validPrefixMismatch(c.prefixMismatch) {
		return nil, errors.New("anthropic-messages unsupported thinking prefix mismatch behavior")
	}

	var httpClient *http.Client
	if c.httpClient == nil {
		httpClient = defaultHTTPClient()
	} else if c.httpClient.CheckRedirect == nil {
		cloned := *c.httpClient
		cloned.CheckRedirect = refuseRedirects
		httpClient = &cloned
	} else {
		httpClient = c.httpClient
	}

	reqOpts := make([]option.RequestOption, 0, len(c.extra)+8)
	// Caps raw response body bytes via http.MaxBytesReader before error decoding
	// or SSE parsing can consume unbounded upstream traffic.
	reqOpts = append(reqOpts, option.WithMiddleware(responseByteLimitMiddleware(c.maxResponseBytes)))
	reqOpts = append(reqOpts,
		option.WithoutEnvironmentDefaults(),
		option.WithHeader("anthropic-version", anthropicVersion),
	)
	reqOpts = append(reqOpts, c.extra...)
	// Enforce endpoint, credentials, single-attempt semantics, guarded HTTP
	// transport, and the OTel opt-out after generic caller request options.
	reqOpts = append(reqOpts, option.WithBaseURL(c.baseURL))
	if c.apiKey != "" {
		// Explicit header, never option.WithAPIKey, which would send
		// Authorization: Bearer and conflict with gateway transports.
		reqOpts = append(reqOpts, option.WithHeader("X-Api-Key", c.apiKey))
	}
	reqOpts = append(reqOpts,
		option.WithMaxRetries(0),
		option.WithHTTPClient(httpClient),
		option.WithoutOpenTelemetry(),
	)

	clock := c.clock
	if clock == nil {
		clock = time.Now
	}

	// Construct the service directly (bypassing sdk.NewClient and
	// DefaultClientOptions) so ambient ANTHROPIC_* env vars are never read.
	return &Invoker{
		service: sdk.NewMessageService(reqOpts...),
		clock:   clock,
		policy: wirePolicy{
			promptCacheEnabled: c.promptCacheEnabled,
			promptCacheTTL:     c.promptCacheTTL,
			prefixMismatch:     c.prefixMismatch,
		},
	}, nil
}

// Invoke implements modelexec.Invoker: it validates req locally (failing with
// a sanitized InvocationFailureLocal before any network I/O), executes at most
// one streaming Messages API call, emits display-only Progress sequentially
// via emit (if non-nil), and returns a detached canonical Outcome. Usage
// observed before a mid-stream failure is kept on Outcome.Usage. Caller
// cancellation returns ctx.Err() with a zero Outcome.
func (inv *Invoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	if err := ctx.Err(); err != nil {
		return modelexec.Outcome{}, err
	}
	built, localFail := buildParams(req, inv.policy)
	if localFail != nil {
		return localOutcome(localFail), nil
	}

	// Per-request options apply after every service-level option (including
	// WithRequestOption extras), so the session header overrides any static one.
	reqOpts := built.opts
	if reqID, ok := modelexec.RequestIDFromContext(ctx); ok {
		if sid := reqID.RunID().SessionID().String(); validSessionHeaderValue(sid) {
			reqOpts = append(reqOpts, option.WithHeader(sessionIDHeaderName, sid))
		}
	}

	stream := inv.service.NewStreaming(ctx, built.params, reqOpts...)
	defer func() { _ = stream.Close() }()

	tr := newStreamTranslator(req.Model())
	for stream.Next() {
		if err := ctx.Err(); err != nil {
			_ = stream.Close()
			return modelexec.Outcome{}, err
		}
		tr.processEvent(stream.Current(), emit)
		if tr.done || tr.abortFail != nil {
			break
		}
	}
	_ = stream.Close()

	// Caller cancellation / lease loss takes precedence: return ctx.Err()
	// directly with zero Outcome, never wrapping raw URL/transport errors.
	if err := ctx.Err(); err != nil {
		return modelexec.Outcome{}, err
	}
	if tr.abortFail != nil {
		return modelexec.Outcome{Failure: tr.abortFail, FailureMetadata: tr.abortMeta, Usage: tr.usageReport()}, nil
	}
	if tr.done {
		return tr.finish(), nil
	}
	if err := stream.Err(); err != nil {
		fail, meta := classifyStreamError(err, tr.messageID, inv.clock)
		return modelexec.Outcome{Failure: fail, FailureMetadata: meta, Usage: tr.usageReport()}, nil
	}
	return modelexec.Outcome{
		Failure: newObservedFailure(
			session.InvocationFailureTransport,
			"anthropic-messages stream ended without message_stop",
			tr.messageID,
		),
		FailureMetadata: &modelexec.FailureMetadata{
			RetryDisposition:  modelexec.RetryDispositionRetryable,
			ProviderUnhealthy: true,
			TransportKind:     modelexec.TransportFailureUnexpectedEOF,
		},
		Usage: tr.usageReport(),
	}, nil
}

// --- File-private state and helpers ---

const (
	defaultBaseURL   = "https://api.anthropic.com"
	anthropicVersion = "2023-06-01"
	// defaultMaxResponseBytes bounds cumulative raw SSE wire bytes per invocation
	// (64 MiB), covering max-length turns while still bounding untrusted upstream
	// traffic before commit-time payload limits run.
	defaultMaxResponseBytes      = int64(64 << 20)
	defaultResponseHeaderTimeout = 60 * time.Second
)

type config struct {
	apiKey             string
	baseURL            string
	httpClient         *http.Client
	maxResponseBytes   int64
	clock              func() time.Time
	extra              []option.RequestOption
	promptCacheEnabled bool
	promptCacheTTL     PromptCacheTTL
	prefixMismatch     ThinkingPrefixMismatchBehavior
}

// sessionIDHeaderName carries the Session identity as a non-authoritative
// routing/correlation hint. It mirrors contracts/sessionaffinity; this module
// cannot import contracts, so validSessionHeaderValue mirrors ValidValue.
const sessionIDHeaderName = "X-Mecatl-Session-ID"

// validSessionHeaderValue mirrors contracts/sessionaffinity.ValidValue: 1..256
// printable ASCII bytes with no leading or trailing space.
func validSessionHeaderValue(value string) bool {
	if value == "" || len(value) > 256 || value[0] == ' ' || value[len(value)-1] == ' ' {
		return false
	}
	for i := range len(value) {
		if value[i] < ' ' || value[i] > '~' {
			return false
		}
	}
	return true
}

func localOutcome(fail *session.InvocationFailure) modelexec.Outcome {
	return modelexec.Outcome{
		Failure:         fail,
		FailureMetadata: localFailureMetadata(),
	}
}

// validateBaseURL accepts https for any host and http only for loopback hosts,
// so X-Api-Key is never sent in cleartext off-host. Errors never echo the URL,
// which may carry credentials.
func validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("anthropic-messages base URL is invalid")
	}
	host := u.Hostname()
	switch {
	case host == "":
		return errors.New("anthropic-messages base URL requires a host")
	case u.User != nil:
		return errors.New("anthropic-messages base URL must not contain credentials")
	case u.RawQuery != "" || u.ForceQuery:
		return errors.New("anthropic-messages base URL must not contain a query")
	case u.Fragment != "" || u.RawFragment != "":
		return errors.New("anthropic-messages base URL must not contain a fragment")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(host) {
			return nil
		}
		return errors.New("anthropic-messages base URL must use https for non-loopback hosts")
	default:
		return errors.New("anthropic-messages base URL scheme must be https")
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

func validPromptCacheTTL(ttl PromptCacheTTL) bool {
	switch ttl {
	case PromptCacheTTLDefault, PromptCacheTTL5m, PromptCacheTTL1h:
		return true
	default:
		return false
	}
}

func validPrefixMismatch(b ThinkingPrefixMismatchBehavior) bool {
	switch b {
	case ThinkingPrefixMismatchDefault, ThinkingPrefixMismatchError, ThinkingPrefixMismatchDropBlock:
		return true
	default:
		return false
	}
}

func refuseRedirects(*http.Request, []*http.Request) error {
	return errRedirectRefused
}

func defaultHTTPClient() *http.Client {
	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.ResponseHeaderTimeout = defaultResponseHeaderTimeout
	return &http.Client{
		Transport:     transport,
		CheckRedirect: refuseRedirects,
	}
}

const maxErrorResponseBytes = int64(1 << 20)

func responseByteLimitMiddleware(maxBytes int64) option.Middleware {
	return func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		res, err := next(req)
		if err != nil || res == nil || res.Body == nil {
			return res, err
		}
		limit := maxBytes
		if res.StatusCode >= http.StatusBadRequest {
			limit = min(limit, maxErrorResponseBytes)
		}
		res.Body = http.MaxBytesReader(nil, res.Body, limit)
		return res, nil
	}
}
