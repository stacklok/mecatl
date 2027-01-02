package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/responses"

	"github.com/stacklok/mecatl/kernel/adapter/provider/providerhttp"
	"github.com/stacklok/mecatl/kernel/modelexec"
	"github.com/stacklok/mecatl/kernel/modelrequest"
	modelrequestformat "github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
)

// APIFlavor is the canonical logical modelrequest.Request.APIFlavor value
// handled by this adapter. It matches the repository's existing api_flavor
// identifier for the OpenAI Responses wire protocol.
//
// Provisional: revisit naming and multi-provider registration during #2667.
const APIFlavor = "openai-responses"

const (
	// Adapter is the owner label stamped into OpaqueProviderData.Adapter for
	// private replay envelopes this adapter produces and accepts.
	Adapter = "openai-responses"

	// PrivateKindFunctionCall labels a function_call envelope: Data is the
	// upstream call_id, replayed on the function_call and its
	// function_call_output while it is unique in the request. Otherwise
	// (including a call with no envelope) replay synthesizes a deterministic ID.
	PrivateKindFunctionCall = "function_call"

	// PrivateVersion is the only private envelope version this adapter emits
	// and accepts.
	PrivateVersion int64 = 1
)

// Invoker implements modelexec.Invoker over the OpenAI Responses streaming SSE
// wire protocol. Construct it with New; a zero Invoker is not usable. Invoker
// is safe for concurrent Invoke calls across sessions because all per-invocation
// state is call-local.
//
// Provisional: isolated kernel-experiment adapter (#2896); revisit constructor
// options, private reasoning replay, and media projection during #2667.
type Invoker struct {
	service responses.ResponseService
	clock   func() time.Time
}

// Compile-time checks that Invoker satisfies modelexec.Invoker and
// modelexec.ModelPolicy.
var (
	_ modelexec.Invoker     = (*Invoker)(nil)
	_ modelexec.ModelPolicy = (*Invoker)(nil)
)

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
// reading OPENAI_BASE_URL. An invalid URL causes New to return an error; see
// providerhttp.ValidateBaseURL for the accepted forms. openai-go/v4
// additionally refuses plain http unless the caller passes
// WithRequestOption(option.WithUnsafeAllowHTTP()), so loopback http:// test
// fixtures need both.
func WithBaseURL(baseURL string) Option {
	return func(c *config) { c.baseURL = baseURL }
}

// WithHTTPClient sets the *http.Client used by the SDK. When nil or omitted,
// New installs a default client that refuses redirects so Authorization
// headers are never forwarded; a supplied client is guarded without mutation
// unless it sets its own CheckRedirect (see providerhttp.GuardHTTPClient).
// Callers supplying a custom *http.Client own connection/header timeouts,
// while ctx governs cancellation (avoid short blanket Client.Timeout values on
// long streaming turns).
func WithHTTPClient(client *http.Client) Option {
	return func(c *config) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithMaxResponseBytes caps cumulative raw HTTP response body bytes read per
// invocation. Non-positive values retain the default (64 MiB); see
// providerhttp.CapResponseBody for the tighter HTTP error-body cap.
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
// routing, credentials, or headers. It returns a sanitized error (never
// echoing credentials or raw URLs) if the base URL is invalid.
func New(opts ...Option) (*Invoker, error) {
	c := config{
		baseURL:          defaultBaseURL,
		maxResponseBytes: providerhttp.DefaultMaxResponseBytes,
	}
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	if c.baseURL == "" {
		c.baseURL = defaultBaseURL
	}
	if err := providerhttp.ValidateBaseURL(APIFlavor, c.baseURL); err != nil {
		return nil, err
	}
	httpClient := providerhttp.GuardHTTPClient(c.httpClient)

	reqOpts := make([]option.RequestOption, 0, len(c.extra)+5)
	// Outermost: caps raw response body bytes via http.MaxBytesReader before
	// ssestream or error decoding can consume unbounded upstream traffic.
	reqOpts = append(reqOpts, option.WithMiddleware(responseByteLimitMiddleware(c.maxResponseBytes)))
	reqOpts = append(reqOpts, c.extra...)
	// Applied after caller options; see WithRequestOption for why.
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
		service: responses.NewResponseService(reqOpts...),
		clock:   clock,
	}, nil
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
		meta := providerhttp.DefaultFailureMetadata(session.InvocationFailureLocal)
		return modelexec.Outcome{
			Failure:         localFail,
			FailureMetadata: &meta,
		}, nil
	}

	// Per-request options apply after every service-level option (including
	// WithRequestOption extras), so the session header overrides any static one.
	var reqOpts []option.RequestOption
	if reqID, ok := modelexec.RequestIDFromContext(ctx); ok {
		if sid := reqID.RunID().SessionID().String(); providerhttp.ValidSessionHeaderValue(sid) {
			reqOpts = append(reqOpts, option.WithHeader(providerhttp.SessionHeaderName, sid))
		}
	}

	stream := inv.service.NewStreaming(ctx, params, reqOpts...)
	defer func() { _ = stream.Close() }()

	tr := newStreamTranslator(req.Model())
	// SSE framing relies on openai-go's native keepalive handling (no
	// provider/ssefilter); empty data: frames fail JSON decoding (#3487).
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

// NormalizeBinding implements modelexec.ModelPolicy via NormalizeModelBinding.
func (*Invoker) NormalizeBinding(b session.ModelBinding) (session.ModelBinding, error) {
	return NormalizeModelBinding(b)
}

// ReplayParameters implements modelexec.ModelPolicy. It fails closed when target
// is not an APIFlavor binding. Function-call envelopes this adapter produced
// under exactly target's route, API flavor, and model are selected for
// byte-exact replay; any other observed envelope (another adapter, route, API
// flavor, or model) is omitted explicitly, which lets a Session that previously
// used another provider continue on this one. A same-adapter envelope of an
// unknown Kind or Version under target fails closed.
func (*Invoker) ReplayParameters(target session.ModelBindingView, observed []modelrequestformat.PrivateReplaySelector) (modelrequestformat.ParametersV1, error) {
	if target.APIFlavor() != APIFlavor {
		return modelrequestformat.ParametersV1{}, errors.New("openai-responses replay target API flavor mismatch")
	}
	var p modelrequestformat.ParametersV1
	for _, tuple := range observed {
		if tuple.Adapter != Adapter || tuple.SourceRoute != target.Route() ||
			tuple.SourceAPIFlavor != target.APIFlavor() || tuple.SourceModel != target.Model() {
			p.OmitUnmatchedPrivate = true
			continue
		}
		if tuple.Kind != PrivateKindFunctionCall || tuple.Version != PrivateVersion {
			return modelrequestformat.ParametersV1{}, fmt.Errorf("openai-responses private replay envelope kind %q version %d is unsupported", tuple.Kind, tuple.Version)
		}
		p.PrivateReplay = append(p.PrivateReplay, tuple)
	}
	return p, nil
}

// --- File-private state and helpers ---

const defaultBaseURL = "https://api.openai.com/v1"

type config struct {
	apiKey           string
	baseURL          string
	httpClient       *http.Client
	maxResponseBytes int64
	clock            func() time.Time
	extra            []option.RequestOption
}

func responseByteLimitMiddleware(maxBytes int64) option.Middleware {
	return func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		res, err := next(req)
		if err != nil {
			return res, err
		}
		providerhttp.CapResponseBody(res, maxBytes)
		return res, nil
	}
}
