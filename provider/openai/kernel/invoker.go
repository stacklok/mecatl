package kernel

import (
	"context"
	"net/http"
	"time"

	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/responses"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/modelrequest"
	"github.com/stacklok/mecatl/provider/ssefilter"
)

// API is the canonical logical modelrequest.Request.API value handled by this
// adapter. It matches the repository's existing api_flavor identifier for the
// OpenAI Responses wire protocol.
//
// Provisional: revisit naming and multi-provider registration during #2667.
const API = "openai-responses"

// Invoker implements modelexec.Invoker over the OpenAI Responses streaming SSE
// wire protocol. Construct it with New; a zero Invoker is not usable. Invoker
// is safe for concurrent Invoke calls across sessions because all per-invocation
// state is call-local.
//
// Provisional: isolated kernel-experiment adapter (#2896); revisit constructor
// options, private reasoning replay, and media projection during #2667.
type Invoker struct {
	service       responses.ResponseService
	selectedRoute string
	clock         func() time.Time
}

// Compile-time check that Invoker satisfies modelexec.Invoker.
var _ modelexec.Invoker = (*Invoker)(nil)

// Option configures an Invoker constructed by New.
type Option func(*config)

// WithAPIKey sets the API key sent in HTTP Authorization headers. Credentials
// are never read from the process environment and never copied into Outcome,
// Progress, ObservedEvidence, Explanation, or returned errors.
func WithAPIKey(key string) Option {
	return func(c *config) { c.apiKey = key }
}

// WithBaseURL sets the Responses API base URL (the SDK appends "/responses").
// When empty, New defaults explicitly to "https://api.openai.com/v1" without
// reading OPENAI_BASE_URL.
func WithBaseURL(baseURL string) Option {
	return func(c *config) { c.baseURL = baseURL }
}

// WithHTTPClient sets the *http.Client used by the SDK. When nil or omitted,
// New installs a cloned default transport with a 60s ResponseHeaderTimeout and
// a CheckRedirect policy that refuses all redirects so Authorization headers
// are never forwarded. Callers supplying a custom *http.Client own redirect
// refusal and connection/header timeouts, while ctx governs cancellation (avoid
// short blanket Client.Timeout values on long streaming turns).
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithSelectedRoute sets the optional configured logical route label copied
// onto UsageBucket.SelectedRoute. Empty omits SelectedRoute.
func WithSelectedRoute(route string) Option {
	return func(c *config) { c.selectedRoute = route }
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

// WithRequestOption appends openai-go request options (for example
// option.WithUnsafeAllowHTTP in loopback test fixtures). Options are applied
// before WithBaseURL, WithAPIKey, WithMaxRetries(0), and WithHTTPClient so they
// cannot redirect credentials, re-enable SDK retries, or bypass a guarded client.
func WithRequestOption(opts ...option.RequestOption) Option {
	return func(c *config) { c.extra = append(c.extra, opts...) }
}

// New constructs an env-isolated, stateless, single-attempt Invoker. Nil
// options are ignored; ambient OPENAI_* environment variables never affect
// routing, credentials, or headers.
func New(opts ...Option) *Invoker {
	c := config{
		baseURL:          defaultBaseURL,
		maxResponseBytes: defaultMaxResponseBytes,
	}
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	if c.baseURL == "" {
		c.baseURL = defaultBaseURL
	}
	httpClient := c.httpClient
	if httpClient == nil {
		httpClient = defaultHTTPClient()
	}

	reqOpts := make([]option.RequestOption, 0, len(c.extra)+6)
	// First: outermost SSE keepalive filter strips data-less keepalive frames
	// before ssestream JSON decoding.
	reqOpts = append(reqOpts, option.WithMiddleware(ssefilter.NewKeepaliveFilter()))
	// Second (inner): caps raw response body bytes via http.MaxBytesReader before
	// ssefilter or error decoding can consume unbounded upstream traffic.
	reqOpts = append(reqOpts, option.WithMiddleware(responseByteLimitMiddleware(c.maxResponseBytes)))
	reqOpts = append(reqOpts, c.extra...)
	// Enforce configured endpoint, credentials, single-attempt semantics, and
	// guarded HTTP transport after generic caller request options.
	reqOpts = append(reqOpts, option.WithBaseURL(c.baseURL))
	if c.apiKey != "" {
		reqOpts = append(reqOpts, option.WithAPIKey(c.apiKey))
	}
	reqOpts = append(reqOpts, option.WithMaxRetries(0))
	reqOpts = append(reqOpts, option.WithHTTPClient(httpClient))

	clock := c.clock
	if clock == nil {
		clock = time.Now
	}

	// Construct the service directly (bypassing openai.NewClient and
	// DefaultClientOptions) so ambient OPENAI_* env vars are never read.
	return &Invoker{
		service:       responses.NewResponseService(reqOpts...),
		selectedRoute: c.selectedRoute,
		clock:         clock,
	}
}

// Invoke implements modelexec.Invoker: it validates req locally, executes at
// most one streaming Responses API call, emits display-only Progress
// sequentially via emit (if non-nil), and returns a detached canonical Outcome
// or ctx.Err() on caller cancellation.
func (inv *Invoker) Invoke(ctx context.Context, req modelrequest.Request, emit func(modelexec.Progress)) (modelexec.Outcome, error) {
	if err := ctx.Err(); err != nil {
		return modelexec.Outcome{}, err
	}

	params, localFail := buildParams(req)
	if localFail != nil {
		return modelexec.Outcome{
			Failure:         localFail,
			FailureMetadata: localFailureMetadata(),
		}, nil
	}

	// Per-request options apply after every service-level option (including
	// WithRequestOption extras), so the session header overrides any static one.
	var reqOpts []option.RequestOption
	if reqID, ok := modelexec.RequestIDFromContext(ctx); ok {
		if sid := reqID.RunID().SessionID().String(); validSessionHeaderValue(sid) {
			reqOpts = append(reqOpts, option.WithHeader(sessionIDHeaderName, sid))
		}
	}

	stream := inv.service.NewStreaming(ctx, params, reqOpts...)
	defer func() { _ = stream.Close() }()

	tr := newStreamTranslator(req.Model(), inv.selectedRoute)
	for stream.Next() {
		if err := ctx.Err(); err != nil {
			_ = stream.Close()
			return modelexec.Outcome{}, err
		}
		tr.processEvent(stream.Current(), emit)
		if tr.done {
			break
		}
	}
	_ = stream.Close()

	// Caller cancellation / lease loss takes highest precedence: return ctx.Err()
	// directly with zero Outcome, never wrapping raw URL/transport errors.
	if err := ctx.Err(); err != nil {
		return modelexec.Outcome{}, err
	}
	if tr.done {
		return tr.finish(), nil
	}
	if err := stream.Err(); err != nil {
		fail, meta := classifyStreamError(err, tr.responseID, inv.clock)
		return modelexec.Outcome{
			Failure:         fail,
			FailureMetadata: meta,
		}, nil
	}
	return tr.finish(), nil
}

// --- File-private state and helpers ---

const (
	defaultBaseURL = "https://api.openai.com/v1"
	// defaultMaxResponseBytes bounds cumulative raw SSE wire bytes per invocation
	// (64 MiB). Per-token Responses SSE delta frames carry ~200-300 bytes of JSON
	// envelope each and terminal done/completed events repeat the full output, so
	// 64 MiB comfortably covers max-length (128k+ output token) turns while still
	// bounding untrusted upstream traffic before commit-time payload limits run.
	defaultMaxResponseBytes      = int64(64 << 20)
	defaultResponseHeaderTimeout = 60 * time.Second
)

type config struct {
	apiKey           string
	baseURL          string
	httpClient       *http.Client
	selectedRoute    string
	maxResponseBytes int64
	clock            func() time.Time
	extra            []option.RequestOption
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

func defaultHTTPClient() *http.Client {
	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.ResponseHeaderTimeout = defaultResponseHeaderTimeout
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errRedirectRefused
		},
	}
}

func responseByteLimitMiddleware(maxBytes int64) option.Middleware {
	return func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		res, err := next(req)
		if err != nil || res == nil || res.Body == nil {
			return res, err
		}
		res.Body = http.MaxBytesReader(nil, res.Body, maxBytes)
		return res, nil
	}
}
