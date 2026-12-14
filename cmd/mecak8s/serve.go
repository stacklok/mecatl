package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/adapter/telemetry"
	"github.com/stacklok/mecatl/internal/adapter/tlsreload"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/cliconfig"
	brokercontract "github.com/stacklok/mecatl/internal/mcpbroker"
)

// brokerControlVerifiedIdentity reports whether the API verifies the caller,
// rather than merely encrypting the connection. Server TLS authenticates only
// the server; mTLS is caller identity only when every client certificate is
// required and verified against the configured client CA.
func brokerControlVerifiedIdentity(cfg config, tlsCfg *tls.Config) bool {
	return cfg.authToken != "" || cfg.oidc.Enabled() ||
		tlsCfg != nil && tlsCfg.ClientAuth == tls.RequireAndVerifyClientCert
}

// validateBrokerControlOwnership refuses to serve the broker's OAuth control
// surface (authorize/token/callback — necessarily unauthenticated by the OAuth
// dance itself) unless the deployment either verifies caller identity on its
// OWN API surface (so at least the rest of the process is not wide open) or is
// explicitly loopback-only. Mirrors the equivalent guard on the working
// acc/session-vmcp-authorization branch; the broker's HTTPHandlers have no
// caller-identity concept of their own.
func validateBrokerControlOwnership(addr string, verifiedIdentity, ownerlessLoopback bool, handlers brokercontract.HTTPHandlers) error {
	if handlers == nil {
		return nil
	}
	if verifiedIdentity || ownerlessLoopback && cliconfig.IsLoopbackAddr(addr) {
		return nil
	}
	return errors.New("broker controls require verified caller identity unless explicitly single-user loopback")
}

// mountBrokerHandlers registers the broker's fixed HTTP surface on mux. It
// MUST be called AFTER every other route (health/drain/API) is already
// registered: HTTPHandlers.Mount's own route-conflict check
// rejects a broker route that would shadow an already-registered one, which is
// this branch's answer to the reserved-path collision review-P16-FOLLOWUPS.md
// flagged as still needing a real-mux integration proof — calling Mount last
// on the SAME mux the rest of serve() just built IS that proof, not a second
// hand-maintained reserved-path list.
func mountBrokerHandlers(mux *http.ServeMux, addr string, verifiedIdentity, ownerlessLoopback bool, handlers brokercontract.HTTPHandlers, callbackPath string) error {
	if handlers == nil {
		return nil
	}
	if err := validateBrokerControlOwnership(addr, verifiedIdentity, ownerlessLoopback, handlers); err != nil {
		return err
	}
	slog.Warn("vMCP broker mode is single-process/single-replica; a live session lease rejects non-holders without routing")
	return handlers.Mount(mux, callbackPath)
}

// serve wires the built Service over gRPC + HTTP/SSE with k8s-native
// operability: a DYNAMIC /readyz (drain-gated + storage-pinged via the SAME
// store the Service serves traffic through), a drain-only listener (the preStop
// hook target), and a BOUNDED GracefulStop on SIGTERM that cancels in-flight
// runs within the termination grace period.
//
// HONEST SHUTDOWN CONTRACT: new runs are rejected (503 via the
// drain gate) the moment SIGTERM (or the preStop httpGet /drain) fires.
// In-flight runs are CANCELLED, not drained to completion — a multi-minute LLM
// turn cannot survive a rolling update within terminationGracePeriodSeconds:
// 60. The pod is disposable; the session is not — it is Recover-able on the
// successor (issue #51) from the Redis snapshot + durable event log. This is
// the cloud-native disposability property, stated honestly rather than hidden
// behind an unbounded GracefulStop that would wedge a rolling update.
//
// Readiness closes over svc.StorageReady, which pings the SAME store the
// Service serves traffic through (Service.StorageReady type-asserts the store
// for a Pinger). A non-Redis store (the in-memory fallback) has no ping, so
// readiness is drain-gated only.
//
// The anonymous RFC 9728 protected-resource metadata endpoint (when profile is
// non-empty) is mounted in front of the authenticated API, same as mecated —
// it must stay reachable without credentials, and outside the drain listener
// since it is discovery metadata, not a lifecycle operation.
//
// The hosted AS-1's anonymous OAuth routes, when built.as1 is non-nil, are
// mounted after the broker's with the same kind of conflict check.
func normalHTTPMux(svc *server.Service, auth *server.Authenticator, profile server.ProtectedResourceProfile, addr string, authed bool, built builtServing) (http.Handler, error) {
	ready := server.ReadyFunc(func() bool {
		if svc.IsDraining() {
			return false
		}
		pingCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return svc.StorageReady(pingCtx)
	})

	mux := http.NewServeMux()
	server.NewHealthHandler(ready).RegisterHealth(mux)
	mux.Handle("/", server.WithProtectedResourceMetadata(profile, auth.Middleware(server.NewHTTPHandler(svc))))
	// Broker routes are mounted LAST, after every other route above, so
	// HTTPHandlers.Mount's own route-conflict check is checked against the
	// real, fully-populated mux — see mountBrokerHandlers' doc comment.
	if err := mountBrokerHandlers(mux, addr, authed, false, built.brokerHandlers, built.brokerCallbackPath); err != nil {
		return nil, fmt.Errorf("mount MCP broker handlers: %w", err)
	}
	if err := mountAS1(mux, built.as1, profile); err != nil {
		return nil, fmt.Errorf("mount AS-1: %w", err)
	}
	return mux, nil
}

// mountAS1 registers the hosted AS-1's routes on mux, which must already hold
// every other route. A route another pattern on mux already serves is a
// conflict, as is one the API behind the "/" fallback owns: its /v1 namespace
// and the protected-resource metadata document.
func mountAS1(mux *http.ServeMux, as1 *app.IdentityBrokerAS1Server, profile server.ProtectedResourceProfile) error {
	if as1 == nil {
		return nil
	}
	metadataPath := ""
	if profile.Resource != "" {
		if u, err := url.Parse(server.WellKnownProtectedResourceURL(profile.Resource)); err == nil {
			metadataPath = u.Path
		}
	}
	conflicts := func(route string) bool {
		if route == "/v1" || strings.HasPrefix(route, "/v1/") || route == metadataPath {
			return true
		}
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace} {
			if _, pattern := mux.Handler(&http.Request{Method: method, URL: &url.URL{Path: route}}); pattern != "" && pattern != "/" {
				return true
			}
		}
		return false
	}
	for _, route := range as1.Routes {
		if conflicts(route) {
			return fmt.Errorf("route %q conflicts with a mecak8s route; choose another --identity-broker-as1-issuer path", route)
		}
	}
	signIn := limitAS1(as1.Handler, rate.NewLimiter(as1SignInRatePerSec, as1SignInBurst))
	token := limitAS1(as1.Handler, rate.NewLimiter(as1TokenRatePerSec, as1TokenBurst))
	for _, route := range as1.Routes {
		if strings.HasSuffix(route, "/oauth/token") {
			mux.Handle(route, token)
		} else {
			mux.Handle(route, signIn)
		}
	}
	return nil
}

// Bounds on AS-1's anonymous routes. /oauth/authorize stores a pending
// authorization before anyone signs in, so request size and rate bound the
// memory an unauthenticated caller can make AS-1 hold. mecak8s does not trust
// forwarded headers, so behind an ingress every user has the same peer
// address: the rates are global, with the browser sign-in routes and the
// token endpoint in separate buckets so a flood of one cannot starve the
// other.
const (
	as1MaxQueryBytes    = 8 << 10
	as1MaxBodyBytes     = 64 << 10
	as1SignInRatePerSec = 50
	as1SignInBurst      = 200
	as1TokenRatePerSec  = 50
	as1TokenBurst       = 200
)

// limitAS1 refuses a request limiter has no room for with 429, refuses an
// oversized query, and caps the request body.
func limitAS1(next http.Handler, limiter *rate.Limiter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow() {
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		if len(r.URL.RawQuery) > as1MaxQueryBytes {
			http.Error(w, "query too long", http.StatusRequestURITooLong)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, as1MaxBodyBytes)
		next.ServeHTTP(w, r)
	})
}

func drainHTTPMux(svc *server.Service, wait func(time.Duration)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/drain", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		svc.Drain()
		slog.Info("drain armed via /drain; blocking for endpoint propagation", "delay", drainPropagationDelay)
		wait(drainPropagationDelay)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("draining\n"))
	})
	return mux
}

func listenCoreListeners(cfg config) (net.Listener, net.Listener, net.Listener, error) {
	listen := cfg.listen
	if listen == nil {
		listen = net.Listen
	}
	grpcLis, err := listen("tcp", cfg.grpcAddr)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("listen grpc %q: %w", cfg.grpcAddr, err)
	}
	httpLis, err := listen("tcp", cfg.httpAddr)
	if err != nil {
		_ = grpcLis.Close()
		return nil, nil, nil, fmt.Errorf("listen http %q: %w", cfg.httpAddr, err)
	}
	drainLis, err := listen("tcp", cfg.drainAddr)
	if err != nil {
		_ = httpLis.Close()
		_ = grpcLis.Close()
		return nil, nil, nil, fmt.Errorf("listen drain %q: %w", cfg.drainAddr, err)
	}
	return grpcLis, httpLis, drainLis, nil
}

func startMetricsServer(addr string, obs observability, errCh chan<- error) (*http.Server, net.Addr, error) {
	if addr == "" {
		return nil, nil, nil
	}
	if obs.Registry == nil {
		return nil, nil, fmt.Errorf("metrics-addr %q set but telemetry registry is nil", addr)
	}
	metricsLis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen metrics %q: %w", addr, err)
	}
	metricsSrv := &http.Server{
		Addr:              addr,
		Handler:           telemetry.NewAdminMux(obs.Registry, nil),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		slog.Info("metrics admin listener serving (loopback)", "addr", metricsLis.Addr().String())
		if serveErr := metricsSrv.Serve(metricsLis); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- fmt.Errorf("metrics serve: %w", serveErr)
		}
	}()
	return metricsSrv, metricsLis.Addr(), nil
}

// builtServing is what serve takes from app.Build.
type builtServing struct {
	brokerHandlers     brokercontract.HTTPHandlers
	brokerCallbackPath string
	as1                *app.IdentityBrokerAS1Server
	// audit records each API request; nil records none.
	audit *apiaudit.Recorder
}

func serve(ctx context.Context, cfg config, svc *server.Service, obs observability, built builtServing) error {
	return serveWithDrainWait(ctx, cfg, svc, obs, time.Sleep, built)
}

func serveWithDrainWait(ctx context.Context, cfg config, svc *server.Service, obs observability, drainWait func(time.Duration), built builtServing) error {
	return serveWithHooks(ctx, cfg, svc, obs, drainWait, nil, built)
}

func serveWithHooks(ctx context.Context, cfg config, svc *server.Service, obs observability, drainWait func(time.Duration), metricsListening func(net.Addr), built builtServing) error {
	tlsCfg, tlsLifecycle, err := buildTLSConfig(cfg)
	if err != nil {
		return err
	}
	defer closeTLSLifecycle(tlsLifecycle)
	if cfg.enableIdentityBroker {
		slog.Warn("the identity broker keeps broker sessions in this process; run a single mecak8s replica with --enable-identity-broker")
		if !cfg.oidc.Enabled() {
			slog.Warn("the identity broker opens broker sessions only for signed-in users; without --oidc-issuer no session gets one")
		}
	}

	auth, err := newAuthenticator(ctx, cfg, built.as1, built.audit)
	if err != nil {
		return err
	}
	defer auth.Close()

	// --- gRPC: auth interceptors, standard health service ---
	grpcOpts := []grpc.ServerOption{
		grpc.UnaryInterceptor(auth.UnaryInterceptor()),
		grpc.StreamInterceptor(auth.StreamInterceptor()),
	}
	if tlsCfg != nil {
		grpcOpts = append(grpcOpts, grpc.Creds(credentials.NewTLS(tlsCfg)))
	}
	grpcSrv := grpc.NewServer(grpcOpts...)
	mecatlv1.RegisterHarnessServiceServer(grpcSrv, server.NewHarnessServer(svc))
	mecatlv1.RegisterScheduleServiceServer(grpcSrv, server.NewScheduleServer(svc))
	healthSrv := health.NewServer()
	healthpb.RegisterHealthServer(grpcSrv, healthSrv)
	healthSrv.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthSrv.SetServingStatus("mecatl.v1.HarnessService", healthpb.HealthCheckResponse_SERVING)
	healthSrv.SetServingStatus("mecatl.v1.ScheduleService", healthpb.HealthCheckResponse_SERVING)

	// HTTP/SSE carries health endpoints outside auth and the API inside auth.
	// A bearer token, OIDC, or verified mTLS authenticates callers. Ordinary
	// server TLS only authenticates the server.
	authed := callerAuthenticationConfigured(cfg, tlsCfg)
	normalMux, err := normalHTTPMux(svc, auth, protectedResourceProfile(cfg.oidc), cfg.httpAddr, authed, built)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Addr:              cfg.httpAddr,
		Handler:           normalMux,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         tlsCfg,
	}
	drainSrv := &http.Server{
		Addr:              cfg.drainAddr,
		Handler:           drainHTTPMux(svc, drainWait),
		ReadHeaderTimeout: 10 * time.Second,
	}

	warnIfNonLoopback("grpc-addr", cfg.grpcAddr, authed)
	warnIfNonLoopback("http-addr", cfg.httpAddr, authed)
	warnDrainExposure(cfg.drainAddr)

	grpcLis, httpLis, drainLis, err := listenCoreListeners(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = grpcLis.Close() }()
	defer func() { _ = httpLis.Close() }()
	defer func() { _ = drainLis.Close() }()

	errCh := make(chan error, 4)

	metricsSrv, metricsAddr, err := startMetricsServer(cfg.metricsAddr, obs, errCh)
	if err != nil {
		return err
	}
	if metricsAddr != nil && metricsListening != nil {
		metricsListening(metricsAddr)
	}

	go func() {
		slog.Info("gRPC server listening", "addr", grpcLis.Addr().String())
		if serveErr := grpcSrv.Serve(grpcLis); serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			errCh <- fmt.Errorf("grpc serve: %w", serveErr)
		}
	}()

	go func() {
		slog.Info("HTTP/SSE server listening", "addr", httpLis.Addr().String(), "tls", tlsCfg != nil)
		var serveErr error
		if tlsCfg != nil {
			serveErr = httpSrv.ServeTLS(httpLis, "", "")
		} else {
			serveErr = httpSrv.Serve(httpLis)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- fmt.Errorf("http serve: %w", serveErr)
		}
	}()

	go func() {
		slog.Info("drain server listening", "addr", drainLis.Addr().String())
		if serveErr := drainSrv.Serve(drainLis); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- fmt.Errorf("drain serve: %w", serveErr)
		}
	}()

	select {
	case <-ctx.Done():
		slog.Info("shutdown signal received; draining")
	case err := <-errCh:
		slog.Error("server failed; shutting down", "err", err)
		boundedShutdown(cfg, grpcSrv, httpSrv, drainSrv, metricsSrv, svc)
		return err
	}

	boundedShutdown(cfg, grpcSrv, httpSrv, drainSrv, metricsSrv, svc)
	return nil
}

// protectedResourceProfile projects the already-validated shared OIDC profile
// into the anonymous public endpoint without exposing the rest of the daemon
// configuration.
func protectedResourceProfile(c cliconfig.OIDCConfig) server.ProtectedResourceProfile {
	projection, err := c.ProfileProjection()
	if err != nil || !c.ProtectedResourceEnabled() {
		return server.ProtectedResourceProfile{}
	}
	return projection.ProtectedResourceProfile()
}

// newAuthenticator constructs the caller-identity boundary with the server-root
// context so its JWKS refresh survives individual requests. A broken OIDC setup
// is fatal: the pod must not silently serve unauthenticated traffic.
//
// A non-nil as1 is the hosted AS-1, whose discovery document and keys the
// validator fetches in process: listeners are not serving yet. Without it a
// hosted issuer is fetched over the network, which fails startup closed.
func newAuthenticator(ctx context.Context, cfg config, as1 *app.IdentityBrokerAS1Server, audit *apiaudit.Recorder) (*server.Authenticator, error) {
	// Log before construction so an insecure test-only relaxation is visible even
	// when validator construction then fails.
	warnInsecureIssuer(cfg.oidc)
	if err := cliconfig.ValidateOIDCAuthToken(cfg.oidc, cfg.authToken); err != nil {
		return nil, err
	}
	oidc := cfg.oidc
	if as1 != nil {
		oidc.HTTPClient = as1.HTTPClient
	}
	validator, err := cliconfig.OIDCValidator(ctx, oidc)
	if err != nil {
		return nil, err
	}
	sec := server.SecurityConfig{
		AuthToken:   cfg.authToken,
		Validator:   validator,
		Diagnostics: cfg.diagnostics,
		// No rate limiting on a pod: it is fronted by the Service/mesh, not a
		// raw public port. RateBurst 0 leaves the authenticator's rate limiter
		// disabled.
	}
	if audit != nil {
		// A nil *Recorder must not become a non-nil interface.
		sec.Audit = audit
	}
	return server.NewAuthenticator(sec), nil
}

// boundedShutdown runs the SIGTERM shutdown sequence:
//  1. arm admission drain and cancel/join Service runs within the shutdown bound;
//     joined runs get a terminal persistence attempt before lease release.
//  2. on Service-drain timeout, retain unsettled leases for process-death/TTL takeover.
//  3. grpcSrv.GracefulStop() in a goroutine, bounded by --grpc-stop-timeout.
//  4. on timeout: grpcSrv.Stop() (hard) — in-flight runs cancelled,
//     Recover-able on the successor (issue #51).
//  5. httpSrv + drainSrv shutdown, bounded by --http-shutdown-timeout.
//
// built.Close() (→ Service.Close()) is the CALLER's deferred responsibility.
// GracefulDrain has already released settled ownership; retained invalid lease
// handles are removed without an explicit backend Release, leaving TTL takeover.
// The ctx that reached serve is already cancelled by the signal handler, so
// boundedShutdown uses fresh background contexts.
func boundedShutdown(cfg config, grpcSrv *grpc.Server, httpSrv *http.Server, drainSrv *http.Server, metricsSrv *http.Server, svc *server.Service) {
	drainCtx, drainCancel := context.WithTimeout(context.Background(), cfg.drainTimeout)
	drainErr := svc.GracefulDrain(drainCtx)
	drainCancel()
	slog.Info("draining: active runs", "count", svc.ActiveRuns())
	if drainErr != nil {
		slog.Warn("service drain timed out; retaining unsettled leases for TTL takeover", "timeout", cfg.drainTimeout, "err", drainErr)
	}

	stopped := make(chan struct{})
	go func() {
		grpcSrv.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
		slog.Info("gRPC server stopped gracefully")
	case <-time.After(cfg.grpcStopTimeout):
		slog.Warn("graceful stop timed out; hard-stopping gRPC (in-flight runs cancelled, Recover-able on successor)", "timeout", cfg.grpcStopTimeout)
		grpcSrv.Stop()
		<-stopped
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.httpShutdownTimeout)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		slog.Warn("http graceful shutdown", "err", err)
	}
	if err := drainSrv.Shutdown(shutdownCtx); err != nil {
		slog.Warn("drain graceful shutdown", "err", err)
	}
	// The loopback metrics listener stops alongside the API listener; a metrics
	// scrape failure during shutdown is non-fatal, so its error is logged only.
	if metricsSrv != nil {
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			slog.Warn("metrics graceful shutdown", "err", err)
		}
	}
}

func closeTLSLifecycle(reloader *tlsreload.Reloader) {
	if reloader != nil {
		_ = reloader.Close()
	}
}

// buildTLSConfig assembles the *tls.Config for the gRPC + HTTP servers from the
// TLS flags. It returns nil (plaintext) when neither --tls-cert nor --tls-key
// is set. The returned lifecycle owns the projected-volume watcher and must be
// closed after both servers stop. Client CA material deliberately remains static.
func buildTLSConfig(cfg config) (*tls.Config, *tlsreload.Reloader, error) {
	if cfg.tlsCert == "" && cfg.tlsKey == "" {
		if cfg.clientCA != "" {
			return nil, nil, errors.New("--client-ca requires --tls-cert/--tls-key (mTLS needs server TLS)")
		}
		return nil, nil, nil
	}
	if cfg.tlsCert == "" || cfg.tlsKey == "" {
		return nil, nil, errors.New("--tls-cert and --tls-key must be supplied together")
	}
	reloader, err := tlsreload.New(cfg.tlsCert, cfg.tlsKey, cfg.diagnostics)
	if err != nil {
		return nil, nil, err
	}
	tlsCfg := &tls.Config{GetCertificate: reloader.GetCertificate, MinVersion: tls.VersionTLS12}
	if cfg.clientCA != "" {
		caPEM, err := tlsreload.ReadCredentialFile(cfg.clientCA)
		if err != nil {
			_ = reloader.Close()
			return nil, nil, errors.New("--client-ca load failed")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			_ = reloader.Close()
			return nil, nil, errors.New("--client-ca: no valid certificates in CA bundle")
		}
		tlsCfg.ClientCAs = pool
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return tlsCfg, reloader, nil
}

func callerAuthenticationConfigured(cfg config, tlsCfg *tls.Config) bool {
	return cfg.authToken != "" || cfg.oidc.Enabled() || (tlsCfg != nil && tlsCfg.ClientAuth == tls.RequireAndVerifyClientCert)
}

// warnIfNonLoopback logs the API trust assumption for the given bind address.
// A k8s pod intentionally binds 0.0.0.0 (the endpoint controller probes it); a
// non-loopback bind WITH caller authentication (bearer, OIDC, or mTLS) is logged
// at info, and a non-loopback bind without it is logged as a prominent WARNING:
// ordinary TLS authenticates the server, not the caller. It never hard-fails:
// a trusted NetworkPolicy or mesh may deliberately be the shared authority
// boundary. Mirrors cmd/mecated's warnIfNonLoopback.
func warnIfNonLoopback(flagName, addr string, callerAuthenticated bool) {
	if cliconfig.IsLoopbackAddr(addr) {
		slog.Info("API bound to loopback", "flag", flagName, "addr", addr, "caller_authenticated", callerAuthenticated)
		return
	}
	if callerAuthenticated {
		slog.Info("API bound to a non-loopback address WITH caller authentication (bearer, OIDC, or mTLS)", "flag", flagName, "addr", addr)
		return
	}
	slog.Warn("API bound to a NON-loopback address with NO caller authentication: it exposes UNAUTHENTICATED command/file execution to every network caller — configure --auth-token, OIDC, or --client-ca, or deliberately enforce shared authority at a trusted private-network/mesh boundary; TLS alone is not caller authentication", "flag", flagName, "addr", addr)
}

// warnDrainExposure logs the drain-listener trust assumption. Unlike
// warnIfNonLoopback's other two callers, --drain-addr has NO authentication
// option at all (kubelet's preStop httpGet calls it directly with
// no credentials) — so the warning wording never suggests --auth-token/
// --tls-cert, and a non-loopback bind is ALWAYS worth a WARNING, not merely
// an info line, regardless of the deployment's auth posture elsewhere.
func warnDrainExposure(addr string) {
	if cliconfig.IsLoopbackAddr(addr) {
		slog.Info("drain listener bound to loopback", "flag", "drain-addr", "addr", addr)
		return
	}
	slog.Warn("drain listener bound to a NON-loopback address: it is ALWAYS unauthenticated (kubelet preStop carries no credentials) — do not expose it beyond the Pod without a NetworkPolicy/mesh restricting access to it", "flag", "drain-addr", "addr", addr)
}

// signalCtx returns a context cancelled on SIGINT/SIGTERM. It is the serve-time
// signal boundary (mecak8s reacts to SIGTERM by draining + bounded-stopping).
func signalCtx() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

// warnInsecureIssuer logs the SSRF-relaxation warning when the operator enabled
// it, and is silent otherwise. It is a function rather than an inline branch so
// the caller does not grow another decision point (gocyclo), and so both server
// mains surface the warning identically.
func warnInsecureIssuer(c cliconfig.OIDCConfig) {
	if w := c.InsecureIssuerWarning(); w != "" {
		slog.Warn(w)
	}
}
