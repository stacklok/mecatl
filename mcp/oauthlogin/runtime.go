// Package oauthlogin provides an opt-in, host-side OAuth loopback login runtime.
package oauthlogin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	stdpath "path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	callbackPrefix       = "/oauth/callback/"
	callbackBytes        = 32
	maxCallbackPathBytes = 256
	minCallbackPort      = 1024
	maxCallbackPort      = 65535
	shutdownTimeout      = time.Second

	// fixedCallbackPath is the well-known, pre-registerable callback path shared by
	// ExactRedirectURL (fixed path + fixed port) and Options.PinCallbackPath (fixed
	// path + ephemeral port) — see PinCallbackPath's doc comment for why a target's
	// own capabilities decide which of the two a caller should use.
	fixedCallbackPath = "/oauth/callback"

	// exactRedirectAddress is the fixed bind address AND Host-header match for
	// ExactRedirectURL — kept as ONE constant so a future port change can't desync
	// the address fixedRedirect binds/matches from the literal ExactRedirectURL
	// serves, which would only surface via TestFixedRedirectValidationIsStrict.
	exactRedirectAddress = "127.0.0.1:18473"

	// ExactRedirectURL is the fixed callback URI used by remote mecatui login.
	// It is deliberately IPv4-literal and must not be changed to localhost or
	// a wildcard address.
	ExactRedirectURL = "http://" + exactRedirectAddress + fixedCallbackPath

	// ToolHiveCompatibleRedirectURL is the fixed callback URI used by native
	// LLM login so an existing ToolHive-compatible client registration works.
	ToolHiveCompatibleRedirectURL = "http://localhost:8666/callback"
)

var (
	// ErrAuthorizationFailed reports a redacted failure of the authorization interaction.
	ErrAuthorizationFailed = errors.New("OAuth authorization failed")
	// ErrCallbackAttempts reports exhaustion of the callback request budget.
	ErrCallbackAttempts = errors.New("OAuth callback request limit exceeded")
)

// CallbackBindReason is the closed, safe reason a callback listener could not bind.
type CallbackBindReason uint8

const (
	// CallbackBindUnavailable reports a bind failure with no safely actionable detail.
	CallbackBindUnavailable CallbackBindReason = iota
	// CallbackBindAddressInUse reports that another process owns the callback address.
	CallbackBindAddressInUse
)

// CallbackBindError reports a callback listener bind failure without retaining the
// operating-system error, address, or other nested network data.
type CallbackBindError struct{ Reason CallbackBindReason }

func (e *CallbackBindError) Error() string {
	if e != nil && e.Reason == CallbackBindAddressInUse {
		return "OAuth callback listener address is already in use"
	}
	return "OAuth callback listener is unavailable"
}

// Is keeps callback bind failures in the authorization-failure category.
func (*CallbackBindError) Is(target error) bool { return target == ErrAuthorizationFailed }

// BrowserLauncher opens an authorization URL according to host policy.
type BrowserLauncher interface {
	Open(context.Context, string) error
}

// Options configures a Runtime.
type Options struct {
	NoBrowser bool

	// URLWriter receives the OAuth authorization URL and operator prompt when
	// NoBrowser is true. Required when NoBrowser is true (New rejects nil); unused
	// when NoBrowser is false.
	URLWriter io.Writer

	Launcher BrowserLauncher

	// RedirectURL enables an explicitly configured callback with a FIXED PORT as
	// well as a fixed path. Only the package's fixed redirect constants
	// (ExactRedirectURL, ToolHiveCompatibleRedirectURL) are accepted. Use this only
	// for a target that requires an exact redirect_uri string match (a
	// general-purpose OIDC or ToolHive-compatible target with no obligation to
	// implement RFC 8252 loopback dynamic-port matching) — it reintroduces local
	// port-squatting exposure that PinCallbackPath does not (see its doc comment).
	// Mutually exclusive with PinCallbackPath, CallbackPath, and CallbackPort.
	// Empty preserves the random-path default.
	RedirectURL string

	// PinCallbackPath fixes the callback's PATH to the same well-known value
	// ExactRedirectURL uses, while still binding an EPHEMERAL port unless
	// CallbackPort is also set. Use this for a target whose authorization server
	// implements RFC 8252 §7.3 loopback dynamic-port matching — the AS accepts any
	// port for a registered loopback redirect_uri as long as the path matches —
	// which lets a client register one fixed redirect_uri while every login still
	// gets its own unpredictable port, preserving the squatting resistance a fixed
	// port gives up. Mutually exclusive with RedirectURL and CallbackPath: New
	// rejects the combination rather than silently picking one. A per-call explicit
	// callback path (AuthorizeWithCallbackPath, used for DCR's own registration-
	// bound path) always takes priority over this option, since that path — not
	// this well-known one — is what a DCR client actually registered; see
	// resolveCallbackMode's case order.
	PinCallbackPath bool

	// CallbackPath fixes an exact custom loopback callback path (for example
	// "/auth/callback"). New accepts only a clean absolute path of at most 256
	// bytes: not "/", printable ASCII (0x21..0x7E) without '?', '#', '%', '\', or
	// "..", and canonical under url.Parse. Mutually exclusive with RedirectURL and
	// PinCallbackPath. Like those, it is a public route, so ambient probes do not
	// consume the attempt budget (see resolveCallbackMode). Incompatible with
	// AuthorizeWithCallbackPath.
	CallbackPath string

	// CallbackPort binds Authorize to an explicit IPv4 loopback port (1024..65535)
	// instead of an ephemeral one (0); New rejects any other value. Use this only
	// when an operator must forward a known port (such as ssh -L
	// <port>:127.0.0.1:<port>); a fixed port gives up the squatting resistance of
	// RFC 8252 ephemeral ports. Mutually exclusive with RedirectURL; combines with
	// CallbackPath, PinCallbackPath, or the default random path. Incompatible with
	// AuthorizeWithCallbackPath.
	CallbackPort int
}

// Result is the validated loopback authorization response.
type Result struct {
	Code  string
	State string
	Iss   string

	// ClientID is the optional client_id callback parameter, or "" when omitted. It
	// is front-channel data bound only by state, not signed by the authorization
	// server: callers must validate it and not persist it as a durable client
	// identity until the token exchange or ID-token check verifies it.
	ClientID string
}

// AuthorizeFunc performs the controller-owned OAuth operation. It may call present once.
type AuthorizeFunc func(ctx context.Context, redirectURL string, present func(context.Context, string) (Result, error)) error

type listenFunc func(context.Context, string, string) (net.Listener, error)

// Runtime serializes complete loopback authorization interactions.
type Runtime struct {
	gate     chan struct{}
	opts     Options
	launcher BrowserLauncher
	listen   listenFunc
	random   io.Reader
}

// New constructs an opt-in loopback runtime.
func New(opts Options) (*Runtime, error) {
	if err := validateOptions(opts); err != nil {
		return nil, err
	}
	launcher := opts.Launcher
	if launcher == nil {
		launcher = systemBrowserLauncher{}
	}
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	return &Runtime{
		gate:     gate,
		opts:     opts,
		launcher: launcher,
		listen:   (&net.ListenConfig{}).Listen,
		random:   rand.Reader,
	}, nil
}

func validateOptions(opts Options) error {
	if opts.NoBrowser && opts.URLWriter == nil {
		return errors.New("no-browser OAuth login requires a URL writer")
	}
	if opts.RedirectURL != "" {
		if _, ok := fixedRedirect(opts.RedirectURL); !ok {
			return errors.New("OAuth redirect URL is invalid")
		}
		if opts.PinCallbackPath {
			return errors.New("OAuth redirect URL and pinned callback path are mutually exclusive")
		}
		if opts.CallbackPath != "" {
			return errors.New("OAuth redirect URL and callback path are mutually exclusive")
		}
		if opts.CallbackPort != 0 {
			return errors.New("OAuth redirect URL and callback port are mutually exclusive")
		}
	}
	if opts.PinCallbackPath && opts.CallbackPath != "" {
		return errors.New("OAuth pinned callback path and callback path are mutually exclusive")
	}
	if opts.CallbackPath != "" && !validCustomCallbackPath(opts.CallbackPath) {
		return errors.New("OAuth callback path is invalid")
	}
	if opts.CallbackPort != 0 && (opts.CallbackPort < minCallbackPort || opts.CallbackPort > maxCallbackPort) {
		return errors.New("OAuth callback port is invalid")
	}
	return nil
}

// Authorize runs one loopback authorization interaction. Calls on the same Runtime are serialized.
func (r *Runtime) Authorize(ctx context.Context, expectedIssuer string, authorize AuthorizeFunc) error {
	return r.authorize(ctx, expectedIssuer, "", authorize)
}

// AuthorizeWithCallbackPath runs one loopback authorization interaction using a
// registration-bound random callback path and a fresh ephemeral IPv4 port. It
// fails closed on a Runtime configured with RedirectURL, CallbackPath, or
// CallbackPort, so registration-bound DCR logins stay ephemeral; a shared DCR
// Runtime that needs an explicit port must use a separate Runtime.
func (r *Runtime) AuthorizeWithCallbackPath(ctx context.Context, expectedIssuer, callbackPath string, authorize AuthorizeFunc) error {
	if r == nil || r.opts.RedirectURL != "" || r.opts.CallbackPath != "" || r.opts.CallbackPort != 0 || !validCallbackPath(callbackPath) {
		return errors.New("OAuth callback path is invalid")
	}
	return r.authorize(ctx, expectedIssuer, callbackPath, authorize)
}

func (r *Runtime) authorize(ctx context.Context, expectedIssuer, callbackPath string, authorize AuthorizeFunc) error {
	if ctx == nil {
		return errors.New("OAuth authorization requires a context")
	}
	if authorize == nil {
		return errors.New("OAuth authorization function is required")
	}
	issuer, err := canonicalIssuer(expectedIssuer)
	if err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.gate:
	}
	defer func() { r.gate <- struct{}{} }()

	if err := ctx.Err(); err != nil {
		return err
	}
	mode, err := resolveCallbackMode(r.opts, callbackPath, r.random)
	if err != nil {
		return err
	}
	path, address, callbackHost, redirectURL, attemptPolicy := mode.path, mode.address, mode.callbackHost, mode.redirectURL, mode.attemptPolicy
	ln, err := r.listen(ctx, "tcp4", address)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		bindReason := CallbackBindUnavailable
		if errors.Is(err, syscall.EADDRINUSE) {
			bindReason = CallbackBindAddressInUse
		}
		return &CallbackBindError{Reason: bindReason}
	}

	host := ln.Addr().String()
	if callbackHost != "" {
		host = callbackHost
	}
	if redirectURL == "" {
		redirectURL = "http://" + host + path
	}
	flow := newCallbackFlow(path, host, issuer, attemptPolicy)
	limited := newLimitedListener(ln, maxConcurrentConnections)
	server := &http.Server{
		Handler:           flow,
		ReadHeaderTimeout: 2 * time.Second,
		WriteTimeout:      2 * time.Second,
		IdleTimeout:       2 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	serveDone := make(chan error, 1)
	go func() {
		err := server.Serve(limited)
		if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
			err = nil
		}
		if err != nil {
			flow.complete(callbackOutcome{err: errors.New("OAuth callback server failed")})
		}
		serveDone <- err
	}()

	present := r.presenter(flow)

	opCtx, cancel := context.WithCancel(ctx)
	authorizeErr := authorize(opCtx, redirectURL, present)
	cancel()
	flow.complete(callbackOutcome{err: ErrAuthorizationFailed})
	cleanupErr := stopServer(server, ln, serveDone)
	if authorizeErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return flow.annotate(ctxErr)
		}
		return safeAuthorizeError(authorizeErr)
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	return nil
}

func (r *Runtime) presenter(flow *callbackFlow) func(context.Context, string) (Result, error) {
	var mu sync.Mutex
	presented := false
	return func(ctx context.Context, authorizationURL string) (Result, error) {
		mu.Lock()
		if presented {
			mu.Unlock()
			return Result{}, errors.New("OAuth authorization URL was already presented")
		}
		presented = true
		mu.Unlock()

		state, err := validateAuthorizationURL(authorizationURL)
		if err != nil {
			return Result{}, err
		}
		if !flow.setExpectedState(state) {
			return Result{}, errors.New("OAuth authorization URL was already presented")
		}
		if r.opts.NoBrowser {
			if _, err := fmt.Fprintf(r.opts.URLWriter, "Open this OAuth authorization URL in a browser; the callback must reach this machine:\n%s\n", authorizationURL); err != nil {
				return Result{}, errors.New("write OAuth authorization URL: failed")
			}
		} else if err := r.launcher.Open(ctx, authorizationURL); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Result{}, ctxErr
			}
			return Result{}, newBrowserLaunchError()
		}

		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case outcome := <-flow.result:
			return outcome.result, outcome.err
		}
	}
}

func safeAuthorizeError(err error) error {
	var rejected *CallbackRejectedError
	var provider *AuthorizationErrorResponse
	switch {
	case errors.As(err, &rejected):
		return rejected.Sanitized()
	case errors.As(err, &provider):
		return provider.Sanitized()
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, ErrBrowserLaunch):
		return newBrowserLaunchError()
	case errors.Is(err, ErrCallbackAttempts):
		return ErrCallbackAttempts
	default:
		return ErrAuthorizationFailed
	}
}

func randomCallbackPath(reader io.Reader) (string, error) {
	var raw [callbackBytes]byte
	if _, err := io.ReadFull(reader, raw[:]); err != nil {
		return "", err
	}
	return callbackPrefix + base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

type fixedRedirectConfig struct {
	address string
	host    string
	path    string
}

func fixedRedirect(raw string) (fixedRedirectConfig, bool) {
	switch raw {
	case ExactRedirectURL:
		return fixedRedirectConfig{address: exactRedirectAddress, host: exactRedirectAddress, path: fixedCallbackPath}, true
	case ToolHiveCompatibleRedirectURL:
		return fixedRedirectConfig{address: "localhost:8666", host: "localhost:8666", path: "/callback"}, true
	default:
		return fixedRedirectConfig{}, false
	}
}

func validCallbackPath(path string) bool {
	if !strings.HasPrefix(path, callbackPrefix) {
		return false
	}
	encoded := strings.TrimPrefix(path, callbackPrefix)
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	return err == nil && len(raw) == callbackBytes && base64.RawURLEncoding.EncodeToString(raw) == encoded
}

func validCustomCallbackPath(p string) bool {
	if p == "" || len(p) > maxCallbackPathBytes || p[0] != '/' || p == "/" {
		return false
	}
	if stdpath.Clean(p) != p || strings.Contains(p, "..") || strings.ContainsAny(p, "?#%\\") {
		return false
	}
	for i := range len(p) {
		if p[i] < 0x21 || p[i] > 0x7E {
			return false
		}
	}
	return roundTripsCanonicalPath(p)
}

func roundTripsCanonicalPath(p string) bool {
	u, err := url.Parse("http://127.0.0.1:1" + p)
	return err == nil &&
		u.Scheme == "http" &&
		u.Host == "127.0.0.1:1" &&
		u.Path == p &&
		u.EscapedPath() == p &&
		u.RawPath == "" &&
		u.RawQuery == "" &&
		u.Fragment == ""
}

func loopbackAddress(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

// callbackMode bundles the callback path, bind address, Host-header match, any
// pre-computed redirect URL, and attempt policy resolveCallbackMode picks for one
// authorize call. A struct, rather than resolveCallbackMode returning its five
// fields positionally, so a future reorder or an added field fails to compile at
// the call site instead of silently binding the wrong value (all but attemptPolicy
// are plain strings).
type callbackMode struct {
	path          string
	address       string
	callbackHost  string
	redirectURL   string
	attemptPolicy callbackAttemptPolicy
}

// resolveCallbackMode picks the callback path, bind address, Host-header match, any
// pre-computed redirect URL, and attempt policy for one authorize call. Extracted
// purely to keep authorize's branch count under the gocyclo limit. Priority order
// matters: a fixed Options.RedirectURL (exact port+path match, for a target with no
// RFC 8252 loopback support) wins first; an explicit per-call callbackPath (from
// AuthorizeWithCallbackPath — DCR's own registration-bound path) wins second, ahead
// of PinCallbackPath, because that path — not the well-known PinCallbackPath one —
// is what a DCR client actually registered with the authorization server;
// Options.CallbackPath (custom pre-configured path) and PinCallbackPath (fixed
// well-known path) come next; a fresh random path is the default when none of the
// above apply. The default bind address comes from Options.CallbackPort (ephemeral
// 127.0.0.1:0 when 0, or explicit 127.0.0.1:<port> when non-zero).
//
// Attempt policy is independent of that priority: Options.RedirectURL,
// Options.CallbackPath, and PinCallbackPath are genuinely PUBLIC, pre-configured
// routes (attemptFixedRoute — ambient probes never exhaust the attempt budget,
// since a real client can keep retrying a public path indefinitely). callbackPath
// and the random default are both unguessable, capability-bearing paths — a
// callbackPath is durable and reused across logins rather than single-use, which
// makes it a MORE valuable target for a local co-resident process that manages to
// observe it once, not less — so both keep the bounded attemptMatchingRoute
// lockout callback.go's ServeHTTP applies to state-secret probing.
func resolveCallbackMode(opts Options, callbackPath string, random io.Reader) (callbackMode, error) {
	mode := callbackMode{address: loopbackAddress(opts.CallbackPort), attemptPolicy: attemptMatchingRoute}
	switch {
	case opts.RedirectURL != "":
		fixed, _ := fixedRedirect(opts.RedirectURL)
		mode.path = fixed.path
		mode.address = fixed.address
		mode.callbackHost = fixed.host
		mode.redirectURL = opts.RedirectURL
		mode.attemptPolicy = attemptFixedRoute
	case callbackPath != "":
		mode.path = callbackPath
	case opts.CallbackPath != "":
		mode.path = opts.CallbackPath
		mode.attemptPolicy = attemptFixedRoute
	case opts.PinCallbackPath:
		mode.path = fixedCallbackPath
		mode.attemptPolicy = attemptFixedRoute
	default:
		path, err := randomCallbackPath(random)
		if err != nil {
			return callbackMode{}, errors.New("generate OAuth callback path: failed")
		}
		mode.path = path
	}
	return mode, nil
}

func canonicalIssuer(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("expected OAuth issuer is invalid")
	}
	if u.String() != raw {
		return "", errors.New("expected OAuth issuer is not canonical")
	}
	return raw, nil
}

func validateAuthorizationURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("OAuth authorization URL is invalid")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query["state"]) != 1 || query.Get("state") == "" || len(query.Get("state")) > maxQueryValueBytes {
		return "", errors.New("OAuth authorization URL has invalid state")
	}
	return query.Get("state"), nil
}

func stopServer(server *http.Server, listener net.Listener, serveDone <-chan error) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	shutdownErr := server.Shutdown(cleanupCtx)
	_ = listener.Close()
	if shutdownErr != nil {
		_ = server.Close()
	}

	var serveErr error
	select {
	case serveErr = <-serveDone:
	case <-cleanupCtx.Done():
		_ = server.Close()
		serveErr = <-serveDone
	}
	if shutdownErr != nil && !errors.Is(shutdownErr, context.DeadlineExceeded) {
		return errors.New("shutdown OAuth callback server: failed")
	}
	if serveErr != nil {
		return errors.New("OAuth callback server failed")
	}
	return nil
}
