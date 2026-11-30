package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/stacklok/toolhive-core/audit"
	"golang.org/x/time/rate"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/syscaller"
)

// PrincipalValidator verifies a bearer credential and returns the caller it
// vouches for. Validation itself — JWT parse, signature,
// alg, issuer/audience/exp/nbf, JWKS fetch and rotation — is DELEGATED to the
// implementation (toolhive-core/authn); mecatl hand-rolls none of it. This
// narrow interface is the seam: the edge only decides what to do with the
// verdict.
//
// A nil returned principal with a nil error is treated as a rejection: the edge
// never fabricates an anonymous caller (absent identity is a nil principal, and
// that only happens when NO validator is wired at all).
type PrincipalValidator interface {
	Validate(ctx context.Context, bearer string) (*session.Principal, error)
}

// TokenIdentityValidator is an OPTIONAL CAPABILITY of a PrincipalValidator,
// type-asserted as Close is: it verifies bearer as Validate does and also
// returns the verified token's own identity, read from the claims it just
// verified. The edge records that identity for an admitted request, so the
// edge never parses a bearer itself. A validator without it records none.
type TokenIdentityValidator interface {
	ValidateTokenIdentity(ctx context.Context, bearer string) (*session.Principal, apiaudit.TokenIdentity, error)
}

var (
	// ErrInvalidToken is the 401-class verdict: the credential is malformed,
	// unsigned, from the wrong issuer/audience, expired, not yet valid, or
	// otherwise not vouched for. A validator should wrap it.
	ErrInvalidToken = errors.New("invalid bearer token")
	// ErrIdentityUnavailable is the TRANSIENT 503-class verdict: the identity
	// provider (its JWKS endpoint / discovery document) could not be reached, so
	// the token's validity is UNKNOWN. It is deliberately distinct from
	// ErrInvalidToken — an IdP outage must not be reported as an authn failure.
	ErrIdentityUnavailable = errors.New("identity provider unavailable")
	// errRejectedRateLimit means the direct peer exhausted its separate
	// pre-validation budget for rejected bearer credentials.
	errRejectedRateLimit = errors.New("rejected bearer rate limit exceeded")
)

type authenticationRejectionCategorizer interface {
	AuthenticationRejectionCategory() string
}

type authObservationOutcome string

type authObservationCategory string

type authObservationTransport string

type authObservationStatus string

const (
	authOutcomeAccepted    authObservationOutcome = "accepted"
	authOutcomeRejected    authObservationOutcome = "rejected"
	authOutcomeUnavailable authObservationOutcome = "unavailable"

	authCategoryStaticBearer           authObservationCategory = "static_bearer"
	authCategoryValidatedIdentity      authObservationCategory = "validated_identity"
	authCategoryMissingBearer          authObservationCategory = "missing_bearer"
	authCategoryDuplicateAuthorization authObservationCategory = "duplicate_authorization"
	authCategoryWrongAudience          authObservationCategory = "wrong_audience"
	authCategoryWrongIssuer            authObservationCategory = "wrong_issuer"
	authCategoryMalformed              authObservationCategory = "malformed"
	authCategorySignature              authObservationCategory = "signature"
	authCategoryUnknownKID             authObservationCategory = "unknown_kid"
	authCategoryExpired                authObservationCategory = "expired"
	authCategoryNotYetValid            authObservationCategory = "not_yet_valid"
	authCategoryJWKSUnavailable        authObservationCategory = "jwks_unavailable"
	authCategoryJWKSStale              authObservationCategory = "jwks_stale"
	authCategoryInvalidToken           authObservationCategory = "invalid_token"

	authTransportGRPC authObservationTransport = "grpc"
	authTransportHTTP authObservationTransport = "http"

	authStatusGRPCOK              authObservationStatus = "OK"
	authStatusGRPCUnauthenticated authObservationStatus = "Unauthenticated"
	authStatusGRPCUnavailable     authObservationStatus = "Unavailable"
	authStatusHTTPOK              authObservationStatus = "200"
	authStatusHTTPUnauthorized    authObservationStatus = "401"
	authStatusHTTPUnavailable     authObservationStatus = "503"
)

// SecurityConfig configures the reusable authentication and rate-limiting
// interceptors/middleware shared by the gRPC and HTTP surfaces. The zero value
// is a valid, fully permissive (dev) configuration: no token is required and no
// rate limit is enforced.
//
// Both knobs compose with the loopback-default + off-loopback warning in the
// composition root (cmd/mecated): an empty AuthToken on a non-loopback bind is a
// loud-but-not-fatal misconfiguration the operator is warned about.
type SecurityConfig struct {
	// AuthToken, when non-empty, requires every RPC/request to present
	// Authorization: Bearer <AuthToken> (gRPC: the "authorization" metadata
	// header). An empty token disables authentication (dev mode).
	AuthToken string
	// RateLimit is the sustained per-client request rate in requests/second. A
	// value <= 0 disables rate limiting entirely. Limiting is applied both
	// per-client (keyed by token or peer IP) and globally.
	RateLimit float64
	// RateBurst is the token-bucket burst size. It defaults to a small multiple
	// of RateLimit when left zero (see newLimiterSet).
	RateBurst int
	// Validator, when non-nil, turns caller identity ON: every request must
	// present a bearer the validator vouches for, and the verified principal is
	// stashed on the handler context (session.WithPrincipal). Nil (the default)
	// leaves the path byte-identical to a mecatl without identity: no
	// validation, no principal, no new failure mode.
	Validator PrincipalValidator
	// HTTP bearer challenges are deliberately generic. The configured resource is
	// a service-wide base identity, while API requests are subordinate paths and
	// the request Host is untrusted; this middleware cannot prove an exact RFC
	// 9728 resource identity for a request.
	// Diagnostics receives sanitized authentication outcome records. Accepted
	// outcomes are emitted once per closed category/transport pair; rejected and
	// unavailable outcomes remain per-request. Nil leaves diagnostics disabled;
	// records never include credentials or validator errors.
	Diagnostics port.Diagnostics
	// Audit, when non-nil, records each request the edge admits or refuses
	// as a mecak8s audit event, and carries the record's AuditID on the
	// handler context for the events recorded while serving it. Nil records
	// nothing.
	Audit *apiaudit.Recorder
}

// authEnabled reports whether a STATIC shared bearer token is configured. It
// says nothing about caller identity — see identityConfigured.
func (c SecurityConfig) authEnabled() bool { return c.AuthToken != "" }

// identityConfigured reports whether caller identity is on, i.e. whether a
// verifier is wired. It is deliberately INDEPENDENT of authEnabled(): a
// shared-token deployment has one credential and zero subjects, and an OIDC
// deployment may have subjects and no static token.
// Neither predicate may gate the other's behaviour.
func (c SecurityConfig) identityConfigured() bool { return c.Validator != nil }

// rateEnabled reports whether rate limiting is configured.
func (c SecurityConfig) rateEnabled() bool { return c.RateLimit > 0 }

// authHeader is the canonical bearer-token header on both surfaces.
const authHeader = "authorization"

// bearerPrefix is the RFC 6750 scheme prefix on the Authorization value.
const bearerPrefix = "Bearer "

// constantTimeTokenMatch compares got against want in constant time so a
// malformed/short token cannot be distinguished from a wrong one by timing.
func constantTimeTokenMatch(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// bearerFromAuthValue extracts the token from an "Authorization: Bearer <tok>"
// value, returning the token and whether the Bearer scheme was present.
func bearerFromAuthValue(v string) (string, bool) {
	if len(v) < len(bearerPrefix) || !strings.EqualFold(v[:len(bearerPrefix)], bearerPrefix) {
		return "", false
	}
	return v[len(bearerPrefix):], true
}

// --- rate limiting ----------------------------------------------------------

// limiterSet holds a global limiter plus a bounded, idle-evicting map of
// per-client limiters. It is safe for concurrent use.
type limiterSet struct {
	r     rate.Limit
	burst int

	global *rate.Limiter

	mu      sync.Mutex
	clients map[string]*clientLimiter
	// overflow is used only by the rejected-token limiter after clients reaches
	// maxTrackedClients and no idle entry can be evicted. New peers then share a
	// bucket rather than growing the map without bound.
	overflow *clientLimiter
	// idleTTL evicts a client limiter that has not been seen for this long, so
	// memory stays bounded under churning client identities (e.g. peer IPs).
	idleTTL time.Duration
	now     func() time.Time
}

// clientLimiter is a per-client token bucket plus its last-seen stamp.
type clientLimiter struct {
	lim  *rate.Limiter
	seen time.Time
	// validationGate serializes rejected-bearer validation for one direct peer.
	// It is a context-aware gate: a waiting request may leave when its caller
	// cancels, without waiting for an in-flight validator call to finish.
	validationGate chan struct{}
}

// maxTrackedClients caps the per-client map; once exceeded a sweep evicts idle
// entries. It bounds memory even if every request carries a fresh identity.
const maxTrackedClients = 4096

// newLimiterSet builds a limiterSet for the given sustained rate and burst. A
// non-positive burst defaults to max(rps, 1) rounded up so a single client can
// still issue a small burst.
func newLimiterSet(rps float64, burst int) *limiterSet {
	if burst <= 0 {
		burst = int(rps)
		if burst < 1 {
			burst = 1
		}
	}
	return &limiterSet{
		r:       rate.Limit(rps),
		burst:   burst,
		global:  rate.NewLimiter(rate.Limit(rps), burst),
		clients: make(map[string]*clientLimiter),
		idleTTL: 10 * time.Minute,
		now:     time.Now,
	}
}

func newRejectedLimiterSet(rps float64, burst int) *limiterSet {
	s := newLimiterSet(rps, burst)
	s.overflow = newClientLimiter(s.r, s.burst)
	return s
}

func newClientLimiter(r rate.Limit, burst int) *clientLimiter {
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	return &clientLimiter{lim: rate.NewLimiter(r, burst), validationGate: gate}
}

// allow reports whether a request from client key may proceed: it must satisfy
// both the per-client and the global limiter.
func (s *limiterSet) allow(key string) bool {
	cl := s.clientLimiter(key)
	// Check the per-client bucket first, then the global one. Both must permit.
	if !cl.Allow() {
		return false
	}
	return s.global.Allow()
}

// allowValidation runs validate only while key's rejected-token bucket has
// budget. Successful validation and operational errors are not charged; an
// invalid/admissibility rejection consumes one token. A peer is intentionally
// serialized to protect the validator, but waiting requests can leave promptly
// when ctx is canceled or reaches its deadline.
func (s *limiterSet) allowValidation(ctx context.Context, key string, validate func() (*session.Principal, error), charge func(error) bool) (*session.Principal, bool, error) {
	cl := s.clientLimiterEntry(key)
	select {
	case <-cl.validationGate:
		defer func() { cl.validationGate <- struct{}{} }()
	case <-ctx.Done():
		return nil, true, ctx.Err()
	}

	now := s.now()
	if cl.lim.TokensAt(now) < 1 {
		return nil, false, nil
	}
	p, err := validate()
	if charge(err) {
		cl.lim.AllowN(s.now(), 1)
	}
	return p, true, err
}

// clientLimiter returns (creating if needed) the limiter for key, refreshing its
// last-seen stamp and opportunistically evicting idle entries.
func (s *limiterSet) clientLimiter(key string) *rate.Limiter {
	return s.clientLimiterEntry(key).lim
}

func (s *limiterSet) clientLimiterEntry(key string) *clientLimiter {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.clients[key]; ok {
		c.seen = now
		return c
	}
	if len(s.clients) >= maxTrackedClients {
		s.evictIdleLocked(now)
		if len(s.clients) >= maxTrackedClients && s.overflow != nil {
			s.overflow.seen = now
			return s.overflow
		}
	}
	c := newClientLimiter(s.r, s.burst)
	c.seen = now
	s.clients[key] = c
	return c
}

// evictIdleLocked removes clients not seen within idleTTL. The caller holds mu.
func (s *limiterSet) evictIdleLocked(now time.Time) {
	for k, c := range s.clients {
		if now.Sub(c.seen) > s.idleTTL {
			delete(s.clients, k)
		}
	}
}

// --- client identity --------------------------------------------------------

// clientKeyFromToken keys rate limiting by the presented token when auth is on
// (so each credential gets its own bucket), falling back to a fixed key.
func clientKeyFromToken(token string) string {
	if token == "" {
		return "anon"
	}
	return "tok:" + token
}

// clientKeyFromPrincipal keys rate limiting by the VERIFIED (iss, sub) pair, so
// two tokens for the same subject share one bucket — rotating a credential is
// not a limit bypass. Identity is the pair, never sub alone (two issuers collide
// on sub), and the raw token never appears in the key.
func clientKeyFromPrincipal(p *session.Principal) string {
	return "sub:" + p.Issuer + "\x00" + p.Subject
}

// clientKeyFromAddr keys rate limiting by the peer IP (host portion), so a
// single host shares one bucket regardless of source port.
func clientKeyFromAddr(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "" {
		return "ip:unknown"
	}
	return "ip:" + host
}

// --- gRPC interceptors ------------------------------------------------------

// authAcceptedObservations bounds accepted authentication logging to one record
// for every closed category/transport pair. sync.Once makes that boundary safe
// when concurrent requests first use a pair.
type authAcceptedObservations struct {
	staticGRPC   sync.Once
	staticHTTP   sync.Once
	identityGRPC sync.Once
	identityHTTP sync.Once
}

func (o *authAcceptedObservations) once(category authObservationCategory, transport authObservationTransport) *sync.Once {
	switch {
	case category == authCategoryStaticBearer && transport == authTransportGRPC:
		return &o.staticGRPC
	case category == authCategoryStaticBearer && transport == authTransportHTTP:
		return &o.staticHTTP
	case category == authCategoryValidatedIdentity && transport == authTransportGRPC:
		return &o.identityGRPC
	case category == authCategoryValidatedIdentity && transport == authTransportHTTP:
		return &o.identityHTTP
	default:
		// Unknown pairs are deliberately unobserved: accepted authentication is
		// bounded only for the closed category/transport matrix above.
		return nil
	}
}

// Authenticator bundles the configured auth + rate-limit policy and exposes the
// gRPC interceptors and HTTP middleware that enforce it. Construct it once and
// share it across both surfaces.
type Authenticator struct {
	cfg      SecurityConfig
	limiters *limiterSet
	// rejectedLimiters protects the validator from repeated rejected bearers.
	// It is separate from limiters so valid requests consume only their verified
	// principal's post-validation bucket.
	rejectedLimiters *limiterSet
	// accepted is fixed-size (two categories × two transports), so successful
	// authentication observability cannot grow with request volume.
	accepted authAcceptedObservations
	// closeOnce guards the optional validator teardown so a defer plus an
	// explicit shutdown call cannot double-close.
	closeOnce sync.Once
}

// Close releases the edge's own long-lived resources at shutdown. Today that is
// exactly one thing: the configured validator's teardown, when it has one.
//
// Teardown is an OPTIONAL CAPABILITY, type-asserted (the port.HookApprovalLearner
// idiom), never a method on PrincipalValidator — widening that single-method
// interface would break every fake and every test that scripts the seam. A
// validator without a Close needs none.
//
// It exists because the real validator (toolhive-core/authn) owns a BACKGROUND
// JWKS refresh that its Close() stops, and cancelling the root context does NOT
// call Close(). Both server mains defer Authenticator.Close.
//
// Safe to call more than once and on the identity-OFF zero value.
func (a *Authenticator) Close() {
	a.closeOnce.Do(func() {
		if c, ok := a.cfg.Validator.(io.Closer); ok {
			_ = c.Close()
		}
	})
}

// NewAuthenticator builds an Authenticator from cfg. When rate limiting is
// disabled the limiter set is nil and the rate-limit checks are skipped.
func NewAuthenticator(cfg SecurityConfig) *Authenticator {
	a := &Authenticator{cfg: cfg}
	if cfg.rateEnabled() {
		a.limiters = newLimiterSet(cfg.RateLimit, cfg.RateBurst)
		if cfg.identityConfigured() {
			a.rejectedLimiters = newRejectedLimiterSet(cfg.RateLimit, cfg.RateBurst)
		}
	}
	return a
}

// tokenFromMetadata extracts the bearer token from incoming gRPC metadata. gRPC
// permits repeated metadata keys, but authorization is singular: duplicates are
// rejected rather than choosing an attacker-controlled first or last value.
func tokenFromMetadata(ctx context.Context) (token string, present, duplicate bool) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", false, false
	}
	vals := md.Get(authHeader)
	if len(vals) != 1 {
		return "", false, len(vals) > 1
	}
	token, present = bearerFromAuthValue(vals[0])
	return token, present, false
}

// identify runs the caller-identity step: when a verifier is wired the bearer is
// validated and the verified principal returned; when it is not, it returns
// (nil, nil) — absent identity, never a fabricated caller. A missing bearer,
// a rejected token, a nil-principal verdict and an UNUSABLE principal (see
// admissiblePrincipal) are all ErrInvalidToken; an unreachable IdP surfaces as
// ErrIdentityUnavailable. With OIDC rate limiting enabled, a presented bearer
// first passes the direct-peer rejected-token budget; invalid/admissibility
// rejections consume that separate budget, while successful validation and
// operational validator errors do not.
func (a *Authenticator) identify(ctx context.Context, bearer string, present bool, peerKey string) (*session.Principal, apiaudit.TokenIdentity, error) {
	if !a.cfg.identityConfigured() {
		return nil, apiaudit.TokenIdentity{}, nil
	}
	if !present {
		return nil, apiaudit.TokenIdentity{}, ErrInvalidToken
	}
	// token is the verified token's own identity, when the validator offers
	// it; it is kept only for an admitted principal.
	var token apiaudit.TokenIdentity
	validate := func() (*session.Principal, error) {
		var p *session.Principal
		var err error
		if tv, ok := a.cfg.Validator.(TokenIdentityValidator); ok {
			p, token, err = tv.ValidateTokenIdentity(ctx, bearer)
		} else {
			p, err = a.cfg.Validator.Validate(ctx, bearer)
		}
		if err != nil {
			return nil, err
		}
		if !admissiblePrincipal(p) {
			return nil, ErrInvalidToken
		}
		return p, nil
	}
	var p *session.Principal
	var err error
	if a.rejectedLimiters == nil {
		p, err = validate()
	} else {
		var allowed bool
		p, allowed, err = a.rejectedLimiters.allowValidation(ctx, peerKey, validate, func(err error) bool {
			return errors.Is(err, ErrInvalidToken)
		})
		if !allowed {
			return nil, apiaudit.TokenIdentity{}, errRejectedRateLimit
		}
	}
	if err != nil || p == nil {
		return nil, apiaudit.TokenIdentity{}, err
	}
	return p, token, nil
}

// admissiblePrincipal reports whether a validator's verdict is a principal the
// edge may admit. A non-nil principal is not automatically trustworthy — the
// validator is an injected dependency, so the edge enforces the shape it
// promises rather than trusting it:
//
//   - Identity is the (Issuer, Subject) PAIR; a principal missing either half
//     cannot be attributed to anyone. A wholly empty one is exactly the
//     fabricated-anonymous caller the identity model rejects, arriving through
//     the front door.
//   - GrantType must be inside the closed enum: an out-of-enum value would flow
//     to every downstream consumer as an unrecognised, unhandled case.
//   - Identity components must be free of the reserved owner-key separator
//     (NUL). Owner scope keys are derived as hash(issuer + NUL + subject), so a
//     NUL inside either component makes distinct principals collide on one
//     namespace: ("a", "b\x00c") and ("a\x00b", "c") produce the same key.
//     PrincipalFromClaims already refuses these, but that is the SHIPPED
//     validator's guarantee, not the edge's — cfg.Validator is an injection
//     seam, so the edge re-states the rule rather than inheriting it.
//   - The INTERNAL namespace is off limits to an external caller. A token
//     presenting mecatl:internal as its issuer, or the system grant, is
//     byte-identical to a syscaller-stamped harness goroutine at every consumer
//     — including the isolation track (#368), which will read it to decide.
//     Only internal/syscaller mints those, and it never goes through this edge.
func admissiblePrincipal(p *session.Principal) bool {
	switch {
	case p == nil, p.Issuer == "", p.Subject == "":
		return false
	case !p.GrantType.Valid(), p.GrantType == session.GrantTypeSystem:
		return false
	case p.Issuer == syscaller.Issuer:
		return false
	case !p.IdentityWellFramed():
		return false
	}
	return true
}

// identityStatus maps an identify error onto a gRPC status: context cancellation
// and deadlines retain their native statuses, rejected-token throttling is
// ResourceExhausted, a transient IdP outage is Unavailable (503-class), and
// every other rejection is Unauthenticated.
func identityStatus(err error) error {
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, context.Canceled.Error())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	}
	if errors.Is(err, errRejectedRateLimit) {
		return status.Error(codes.ResourceExhausted, "rate limit exceeded")
	}
	if errors.Is(err, ErrIdentityUnavailable) {
		return status.Error(codes.Unavailable, "identity provider unavailable")
	}
	return bearerRejected()
}

// bearerRejectedReason is the ErrorInfo reason on the authenticator's own
// rejections of a missing or invalid bearer, and on ErrBearerRejected, an
// identity broker session open's refusal of the request's access token. It is
// distinct from the handler-level "unauthenticated" code: both rejections
// happen before the request changed anything, so a client may refresh its
// token and retry (or replay a stream) on this reason and on no other
// Unauthenticated.
const bearerRejectedReason = "bearer_rejected"

// bearerRejected is the Unauthenticated status for a rejected bearer, tagged
// with bearerRejectedReason. If attaching the detail fails, the bare status is
// returned, which a client treats as not retryable.
func bearerRejected() error {
	st := status.New(codes.Unauthenticated, "missing or invalid bearer token")
	tagged, err := st.WithDetails(&errdetails.ErrorInfo{Reason: bearerRejectedReason, Domain: errorDomain})
	if err != nil {
		return st.Err()
	}
	return tagged.Err()
}

// writeBearerRejected writes the REST problem for a rejected bearer: the
// ErrBearerRejected row, so bearer_rejected means the same on both transports
// and for the authenticator and an identity broker refusal alike. The caller
// sets the WWW-Authenticate challenge, which depends on whether a bearer was
// presented.
func writeBearerRejected(w http.ResponseWriter) {
	writeProblem(w, classifyError(ErrBearerRejected), "missing or invalid bearer token")
}

func rejectionCategory(err error) authObservationCategory {
	var categorized authenticationRejectionCategorizer
	if errors.As(err, &categorized) {
		switch category := authObservationCategory(categorized.AuthenticationRejectionCategory()); category {
		case authCategoryWrongAudience, authCategoryWrongIssuer, authCategoryMalformed,
			authCategorySignature, authCategoryUnknownKID, authCategoryExpired,
			authCategoryNotYetValid, authCategoryJWKSUnavailable, authCategoryJWKSStale:
			return category
		}
	}
	return authCategoryInvalidToken
}

func (a *Authenticator) observeAuthentication(ctx context.Context, outcome authObservationOutcome, category authObservationCategory, transport authObservationTransport, statusText authObservationStatus) {
	if a.cfg.Diagnostics == nil {
		return
	}
	level := port.LevelWarn
	if outcome == authOutcomeAccepted {
		once := a.accepted.once(category, transport)
		if once == nil {
			return
		}
		level = port.LevelInfo
		once.Do(func() {
			a.cfg.Diagnostics.Log(ctx, level, "authentication", "outcome", string(outcome), "category", string(category), "transport", string(transport), "status", string(statusText))
		})
		return
	}
	a.cfg.Diagnostics.Log(ctx, level, "authentication", "outcome", string(outcome), "category", string(category), "transport", string(transport), "status", string(statusText))
}

// authGRPC verifies the static bearer token (when configured) and the caller
// identity (when a verifier is wired), returning the token presented (empty when
// static auth is off), the verified principal (nil when identity is off), and
// the bearer presented as an access token, which verified the principal when
// it is non-nil. The access token's own type keeps it from being swapped with
// the static token.
func (a *Authenticator) authGRPC(ctx context.Context) (string, *session.Principal, identitybroker.Token, apiaudit.TokenIdentity, error) {
	bearer, present, duplicate := tokenFromMetadata(ctx)
	if duplicate {
		if a.cfg.authEnabled() || a.cfg.identityConfigured() {
			a.observeAuthentication(ctx, authOutcomeRejected, authCategoryDuplicateAuthorization, authTransportGRPC, authStatusGRPCUnauthenticated)
		}
		return "", nil, identitybroker.Token{}, apiaudit.TokenIdentity{}, status.Error(codes.Unauthenticated, "duplicate authorization metadata")
	}
	staticTok := ""
	if a.cfg.authEnabled() {
		if !present || !constantTimeTokenMatch(bearer, a.cfg.AuthToken) {
			category := authCategoryInvalidToken
			if !present {
				category = authCategoryMissingBearer
			}
			a.observeAuthentication(ctx, authOutcomeRejected, category, authTransportGRPC, authStatusGRPCUnauthenticated)
			return "", nil, identitybroker.Token{}, apiaudit.TokenIdentity{}, bearerRejected()
		}
		staticTok = bearer
	}
	peerKey := clientKeyFromAddr("")
	if pr, ok := peer.FromContext(ctx); ok && pr.Addr != nil {
		peerKey = clientKeyFromAddr(pr.Addr.String())
	}
	p, token, err := a.identify(ctx, bearer, present, peerKey)
	if err != nil {
		identityErr := identityStatus(err)
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errRejectedRateLimit) {
			category := rejectionCategory(err)
			if !present {
				category = authCategoryMissingBearer
			}
			if errors.Is(err, ErrIdentityUnavailable) && category == authCategoryInvalidToken {
				category = authCategoryJWKSUnavailable
			}
			outcome := authOutcomeRejected
			statusText := authStatusGRPCUnauthenticated
			if errors.Is(err, ErrIdentityUnavailable) {
				outcome = authOutcomeUnavailable
				statusText = authStatusGRPCUnavailable
			}
			a.observeAuthentication(ctx, outcome, category, authTransportGRPC, statusText)
		}
		return "", nil, identitybroker.Token{}, apiaudit.TokenIdentity{}, identityErr
	}
	if a.cfg.identityConfigured() {
		a.observeAuthentication(ctx, authOutcomeAccepted, authCategoryValidatedIdentity, authTransportGRPC, authStatusGRPCOK)
	} else if a.cfg.authEnabled() {
		a.observeAuthentication(ctx, authOutcomeAccepted, authCategoryStaticBearer, authTransportGRPC, authStatusGRPCOK)
	}
	return staticTok, p, identitybroker.NewToken(bearer), token, nil
}

// admitGRPC authenticates and rate limits a gRPC call to method and records
// the edge's verdict when auditing is on. It returns ctx carrying the
// request's audit record, the verified principal (nil when identity is off),
// and the presented bearer, as authGRPC does.
func (a *Authenticator) admitGRPC(ctx context.Context, method string) (context.Context, *session.Principal, identitybroker.Token, error) {
	tok, p, bearer, token, err := a.authGRPC(ctx)
	if err == nil {
		err = a.rateGRPC(ctx, tok, p)
	}
	if a.cfg.Audit != nil {
		req := apiaudit.Request{Transport: string(authTransportGRPC), Method: method}
		if pr, ok := peer.FromContext(ctx); ok && pr.Addr != nil {
			req.Peer = pr.Addr.String()
		}
		req.Outcome, req.Code = auditVerdict(status.Code(err))
		// authGRPC returns a principal only for a bearer it verified, so a
		// call refused only by the rate limit still names its caller.
		if p != nil {
			req.Owner, req.Token = p, token
		}
		ctx = apiaudit.WithRequest(ctx, a.cfg.Audit.APIRequest(req))
	}
	if err != nil {
		return ctx, nil, identitybroker.Token{}, err
	}
	return ctx, p, bearer, nil
}

// auditVerdict maps the edge's status for a request onto its audit outcome
// and fixed code: admitted, refused (a rejected bearer or a rate limit), or
// not checked (the identity provider was unavailable, or the caller ended
// the request first).
func auditVerdict(c codes.Code) (outcome, code string) {
	switch c {
	case codes.OK:
		return audit.OutcomeSuccess, ""
	case codes.ResourceExhausted:
		return audit.OutcomeDenied, "rate_limited"
	case codes.Unavailable:
		return audit.OutcomeError, "identity_unavailable"
	case codes.Canceled:
		return audit.OutcomeError, "canceled"
	case codes.DeadlineExceeded:
		return audit.OutcomeError, "deadline_exceeded"
	default:
		return audit.OutcomeDenied, bearerRejectedReason
	}
}

// withVerifiedCaller attaches the verified principal and the access token that
// verified it, for the identity broker's session open. The caller must call the
// returned function when the request returns, which empties the token.
func withVerifiedCaller(ctx context.Context, p *session.Principal, token identitybroker.Token) (context.Context, func()) {
	ctx = session.WithPrincipal(ctx, p)
	if p == nil {
		return ctx, func() {}
	}
	return withRequestAccessToken(ctx, token)
}

// rateGRPC enforces the rate limit for a gRPC call keyed by the verified
// (iss, sub) when identity is on, else by token (when static auth is on) or by
// peer IP. It returns codes.ResourceExhausted when over the limit.
func (a *Authenticator) rateGRPC(ctx context.Context, token string, p *session.Principal) error {
	if a.limiters == nil {
		return nil
	}
	var key string
	switch {
	case p != nil:
		key = clientKeyFromPrincipal(p)
	case a.cfg.authEnabled():
		key = clientKeyFromToken(token)
	default:
		key = clientKeyFromToken(token)
		if pr, ok := peer.FromContext(ctx); ok && pr.Addr != nil {
			key = clientKeyFromAddr(pr.Addr.String())
		}
	}
	if !a.limiters.allow(key) {
		return status.Error(codes.ResourceExhausted, "rate limit exceeded")
	}
	return nil
}

// UnaryInterceptor returns a grpc.UnaryServerInterceptor enforcing auth then
// rate limiting before the handler runs. The verified principal (if any) rides
// the handler context.
func (a *Authenticator) UnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		ctx, p, bearer, err := a.admitGRPC(ctx, info.FullMethod)
		if err != nil {
			return nil, err
		}
		ctx, done := withVerifiedCaller(ctx, p, bearer)
		defer done()
		return handler(ctx, req)
	}
}

// StreamInterceptor returns a grpc.StreamServerInterceptor enforcing auth then
// rate limiting before the stream handler runs. The rate check is applied once,
// at stream establishment.
func (a *Authenticator) StreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		ctx, p, bearer, err := a.admitGRPC(ss.Context(), info.FullMethod)
		if err != nil {
			return err
		}
		if p == nil {
			if apiaudit.RequestRecord(ctx) == "" {
				return handler(srv, ss)
			}
			return handler(srv, principalStream{ServerStream: ss, ctx: ctx, dropToken: func() {}})
		}
		ctx, done := withVerifiedCaller(ctx, p, bearer)
		defer done()
		return handler(srv, principalStream{ServerStream: ss, ctx: ctx, dropToken: done})
	}
}

// principalStream overrides a ServerStream's Context so the stream handler sees
// the verified principal and, when auditing is on, the request's audit record.
// Without either, the interceptor hands the handler the ORIGINAL stream,
// unchanged; without a principal, dropToken does nothing.
//
// The stream's access token is dropped when its first response is sent. An
// identity broker open that presents the token can be refused, and a refusal
// is a retryable 401 only before the stream has answered: a client cannot
// replay a stream that already produced output. So once the stream answers,
// later opens in it, such as a resume or a steer promotion, carry no token.
type principalStream struct {
	grpc.ServerStream
	ctx       context.Context
	dropToken func()
}

// SendMsg drops the stream's access token, then sends m.
func (s principalStream) SendMsg(m any) error {
	s.dropToken()
	return s.ServerStream.SendMsg(m)
}

func (s principalStream) Context() context.Context { return s.ctx }

// --- HTTP middleware --------------------------------------------------------

// Middleware wraps next with bearer-auth and rate-limit enforcement. The health
// endpoints (/healthz, /readyz) MUST be mounted outside this middleware so they
// remain reachable without credentials and are never rate limited.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record := func(c codes.Code, p *session.Principal, token apiaudit.TokenIdentity) string {
			return a.recordHTTP(r, c, p, token)
		}
		bearer, present := bearerFromAuthValue(r.Header.Get("Authorization"))
		token := ""
		if a.cfg.authEnabled() {
			if !present || !constantTimeTokenMatch(bearer, a.cfg.AuthToken) {
				record(codes.Unauthenticated, nil, apiaudit.TokenIdentity{})
				category := authCategoryInvalidToken
				if !present {
					category = authCategoryMissingBearer
				}
				a.observeAuthentication(r.Context(), authOutcomeRejected, category, authTransportHTTP, authStatusHTTPUnauthorized)
				w.Header().Set("WWW-Authenticate", protectedResourceChallenge(present))
				writeBearerRejected(w)
				return
			}
			token = bearer
		}
		principal, tokenIdentity, err := a.identify(r.Context(), bearer, present, clientKeyFromAddr(r.RemoteAddr))
		if err != nil {
			record(status.Code(identityStatus(err)), nil, apiaudit.TokenIdentity{})
			if errors.Is(err, context.Canceled) {
				// HTTP has no standard cancellation status. Use 408 without an auth
				// challenge: this is the caller ending its request, not bad credentials.
				writeError(w, http.StatusRequestTimeout, "request canceled")
				return
			}
			if errors.Is(err, context.DeadlineExceeded) {
				writeError(w, http.StatusRequestTimeout, "request deadline exceeded")
				return
			}
			if errors.Is(err, errRejectedRateLimit) {
				writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
				return
			}
			if errors.Is(err, ErrIdentityUnavailable) {
				// A transient IdP outage: the token's validity is UNKNOWN, so
				// this is a 503 with no auth challenge — never a 401.
				category := rejectionCategory(err)
				if category == authCategoryInvalidToken {
					category = authCategoryJWKSUnavailable
				}
				a.observeAuthentication(r.Context(), authOutcomeUnavailable, category, authTransportHTTP, authStatusHTTPUnavailable)
				writeError(w, http.StatusServiceUnavailable, "identity provider unavailable")
				return
			}
			category := rejectionCategory(err)
			if !present {
				category = authCategoryMissingBearer
			}
			a.observeAuthentication(r.Context(), authOutcomeRejected, category, authTransportHTTP, authStatusHTTPUnauthorized)
			w.Header().Set("WWW-Authenticate", protectedResourceChallenge(present))
			writeBearerRejected(w)
			return
		}
		if a.cfg.identityConfigured() {
			a.observeAuthentication(r.Context(), authOutcomeAccepted, authCategoryValidatedIdentity, authTransportHTTP, authStatusHTTPOK)
		} else if a.cfg.authEnabled() {
			a.observeAuthentication(r.Context(), authOutcomeAccepted, authCategoryStaticBearer, authTransportHTTP, authStatusHTTPOK)
		}
		if a.limiters != nil {
			var key string
			switch {
			case principal != nil:
				key = clientKeyFromPrincipal(principal)
			case a.cfg.authEnabled():
				key = clientKeyFromToken(token)
			default:
				key = clientKeyFromAddr(r.RemoteAddr)
			}
			if !a.limiters.allow(key) {
				record(codes.ResourceExhausted, principal, tokenIdentity)
				writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
				return
			}
		}
		if id := record(codes.OK, principal, tokenIdentity); id != "" {
			r = r.WithContext(apiaudit.WithRequest(r.Context(), id))
		}
		if principal != nil {
			ctx, done := withVerifiedCaller(r.Context(), principal, identitybroker.NewToken(bearer))
			defer done()
			r = r.WithContext(ctx)
			w = tokenDroppingWriter{ResponseWriter: w, dropToken: done}
		}
		next.ServeHTTP(w, r)
	})
}

// recordHTTP records the edge's verdict c on r when auditing is on, naming
// p and its verified token when the request was admitted with one, and
// returns the record's AuditID.
func (a *Authenticator) recordHTTP(r *http.Request, c codes.Code, p *session.Principal, token apiaudit.TokenIdentity) string {
	if a.cfg.Audit == nil {
		return ""
	}
	req := apiaudit.Request{Transport: string(authTransportHTTP), Method: r.Method, Path: r.URL.Path, Peer: r.RemoteAddr}
	req.Outcome, req.Code = auditVerdict(c)
	if p != nil {
		req.Owner, req.Token = p, token
	}
	return a.cfg.Audit.APIRequest(req)
}

// tokenDroppingWriter drops the request's access token once the response
// starts, as principalStream does for a gRPC stream: an identity broker open
// refused after the client received any of the response, such as an SSE
// event, could not be retried as if nothing happened.
type tokenDroppingWriter struct {
	http.ResponseWriter
	dropToken func()
}

func (w tokenDroppingWriter) WriteHeader(code int) {
	w.dropToken()
	w.ResponseWriter.WriteHeader(code)
}

func (w tokenDroppingWriter) Write(b []byte) (int, error) {
	w.dropToken()
	return w.ResponseWriter.Write(b)
}

// Flush keeps SSE streaming working through the wrapper.
func (w tokenDroppingWriter) Flush() {
	w.dropToken()
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w tokenDroppingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
