// Command mecatl-execution-provider runs the authenticated Kubernetes execution provider.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	executionv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/execution/v1"
	"github.com/stacklok/mecatl/engine/adapter/wallclock"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/k8slease"
	protocol "github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
	"github.com/stacklok/mecatl/internal/adapter/slogdiag"
)

func main() {
	if err := run(); err != nil {
		slog.Error("execution provider stopped", "error", err)
		os.Exit(1)
	}
}
func run() error { //nolint:gocyclo // Startup validation and owned-resource shutdown stay in one composition root.
	var addr, healthAddr, namespace, templatesConfigMap, manifestConfigMap, keyDirectory string
	var executorServiceAccount string
	var executorClientDirectory, executorClientURI string
	var executorCASecret, executorCAKey, executorTrustConfigMap, executorImage string
	var reloadInterval, recheckInterval time.Duration
	executorKeepalive := protocol.DefaultExecutorKeepalive()
	var maxConcurrentStreams, maxConcurrentRPCs, maxConcurrentRPCsPerClient int
	flag.StringVar(&addr, "listen", ":8443", "gRPC listen address")
	flag.StringVar(&namespace, "namespace", "", "managed Kubernetes namespace")
	flag.StringVar(&executorServiceAccount, "executor-service-account", "", "chart-owned RBAC-free executor ServiceAccount name")
	flag.StringVar(&templatesConfigMap, "templates-configmap", "",
		"watched ConfigMap holding templates.yaml and the retained lifetime.json history")
	flag.StringVar(&healthAddr, "health-listen", ":8081", "operational HTTP health listen address; empty disables")
	flag.StringVar(&manifestConfigMap, "security-manifest-configmap", "",
		"ConfigMap holding the versioned client authorization policy manifest")
	flag.StringVar(&keyDirectory, "tls-directory", "/etc/mecatl-execution/security", "projected server TLS and client CA directory")
	flag.DurationVar(&reloadInterval, "security-reload-interval", 2*time.Second, "security material reload interval")
	flag.DurationVar(&recheckInterval, "policy-recheck-interval",
		provider.DefaultPolicyRecheckInterval,
		"how often each forwarded executor call is reauthorized, from 1s to 1m")
	flag.IntVar(&maxConcurrentStreams, "max-concurrent-streams", 64, "maximum concurrent HTTP/2 streams per connection")
	flag.IntVar(&maxConcurrentRPCs, "max-concurrent-rpcs", 128, "maximum active provider RPCs")
	flag.IntVar(&maxConcurrentRPCsPerClient, "max-concurrent-rpcs-per-client", 32, "maximum active provider RPCs per authorized client")
	flag.StringVar(&executorClientDirectory, "executor-client-tls-directory",
		"/etc/mecatl-execution/executor-client",
		"projected platform client certificate presented to executors")
	flag.StringVar(&executorClientURI, "executor-client-uri", "",
		"URI SAN of the client certificate presented to executors")
	flag.StringVar(&executorCASecret, "executor-ca-secret", "",
		"Secret holding the CA bundle executors use to verify the provider")
	flag.StringVar(&executorCAKey, "executor-ca-key", "ca.crt",
		"key of the executor CA bundle in --executor-ca-secret")
	flag.StringVar(&executorTrustConfigMap, "executor-trust-configmap", "",
		"chart-owned ConfigMap holding the provider URI executors accept")
	flag.StringVar(&executorImage, "executor-image", "",
		"digest-pinned image mounted read-only at /.mecatl in executor Pods")
	flag.DurationVar(
		&executorKeepalive.Interval,
		executorKeepaliveIntervalFlag,
		executorKeepalive.Interval,
		"idle time before the provider and an executor ping each other",
	)
	flag.DurationVar(
		&executorKeepalive.Timeout,
		executorKeepaliveTimeoutFlag,
		executorKeepalive.Timeout,
		"wait for a ping reply before an executor connection is closed and its calls cancelled",
	)
	flag.Parse()
	if err := executorKeepalive.Validate(); err != nil {
		return fmt.Errorf(
			"--%s, --%s: %w",
			executorKeepaliveIntervalFlag,
			executorKeepaliveTimeoutFlag,
			err,
		)
	}
	if len(validation.IsDNS1123Label(executorServiceAccount)) != 0 || executorServiceAccount == "default" {
		return errors.New("--executor-service-account must name the chart-created dedicated executor ServiceAccount, not default")
	}
	if executorClientURI == "" || executorCASecret == "" || executorTrustConfigMap == "" {
		return errors.New("--executor-client-uri, --executor-ca-secret, " +
			"and --executor-trust-configmap are required")
	}
	if err := provider.ValidateExecutorImage(executorImage); err != nil {
		return fmt.Errorf("--executor-image: %w", err)
	}
	if namespace == "" || manifestConfigMap == "" || templatesConfigMap == "" ||
		reloadInterval <= 0 || reloadInterval > time.Minute ||
		maxConcurrentStreams < 1 || maxConcurrentStreams > 1024 ||
		maxConcurrentRPCs < 1 || maxConcurrentRPCs > 4096 ||
		maxConcurrentRPCsPerClient < 1 || maxConcurrentRPCsPerClient > maxConcurrentRPCs {
		return errors.New("required identity, security reload interval, or RPC concurrency bounds are invalid")
	}
	if recheckInterval < time.Second || recheckInterval > time.Minute {
		return errors.New("--policy-recheck-interval must be between 1s and 1m")
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("build in-cluster Kubernetes config: %w", err)
	}
	// client-go's default of 5 QPS would throttle admission and policy rechecks.
	cfg.QPS, cfg.Burst = 50, 100
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	diagnostics := slogdiag.New(os.Stderr, true, port.LevelInfo)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	catalog, err := provider.WatchTemplateConfigMap(
		ctx,
		kube,
		namespace,
		templatesConfigMap,
		diagnostics,
	)
	if err != nil {
		return err
	}
	templates := catalog.Profiles().
		WithExecutorServiceAccount(executorServiceAccount).
		WithExecutorTrust(provider.ExecutorTrust{
			CASecret:        executorCASecret,
			CAKey:           executorCAKey,
			ClientConfigMap: executorTrustConfigMap,
		}).
		WithExecutorKeepalive(executorKeepalive).
		WithExecutorImage(executorImage)
	security := provider.NewSecurityManager(keyDirectory, namespace, manifestConfigMap, kube).
		WithDiagnostics(diagnostics)
	if err := security.Reload(context.Background()); err != nil {
		return fmt.Errorf("load security material: %w", err)
	}
	dialer := provider.NewExecutorDialer(
		kube,
		namespace,
		executorClientDirectory,
		executorClientURI,
	).WithKeepalive(executorKeepalive)
	if err := dialer.CheckClientCertificate(); err != nil {
		return fmt.Errorf("load executor client certificate: %w", err)
	}
	store := provider.NewStore(dyn, namespace, templates).
		WithKubeClient(kube).
		WithSecurityManager(security)
	identity, err := leaderIdentity()
	if err != nil {
		return err
	}
	leaderLease := k8slease.New(
		kube,
		namespace,
		provider.DefaultLeaderLeaseDuration,
		wallclock.Clock{},
	)
	reconciler := provider.NewReconciler(dyn, kube, namespace, templates).
		WithDiagnostics(diagnostics).
		WithLeaderElection(leaderLease, identity)
	handler := provider.NewHandler(provider.HandlerConfig{
		Security:              security,
		Ready:                 func() bool { return reconciler.Ready() && security.Ready() },
		Diagnostics:           diagnostics,
		PolicyRecheckInterval: recheckInterval,
	}, store)
	go security.Run(ctx, reloadInterval)
	if err := reconciler.Initialize(ctx); err != nil {
		return fmt.Errorf("initialize controller: %w", err)
	}
	catalog.OnChange(reconciler.CatalogChanged)
	reconciler.CatalogChanged(ctx)
	controllerErr := make(chan error, 1)
	go func() { controllerErr <- reconciler.Run(ctx) }()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	limiter, err := provider.NewRPCLimiter(security, maxConcurrentRPCs, maxConcurrentRPCsPerClient)
	if err != nil {
		return err
	}
	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(security.TLSConfig())),
		grpc.ChainUnaryInterceptor(limiter.UnaryInterceptor),
		grpc.ChainStreamInterceptor(limiter.StreamInterceptor),
		grpc.MaxRecvMsgSize(protocol.MaxMessageBytes),
		grpc.MaxSendMsgSize(protocol.MaxMessageBytes),
		grpc.MaxConcurrentStreams(uint32(maxConcurrentStreams)), //nolint:gosec // validated to 1..1024 above.
		grpc.KeepaliveParams(serverKeepalive()),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 30 * time.Second, PermitWithoutStream: false}),
	)
	executionv1.RegisterExecutionProviderServiceServer(server, handler)
	provider.RegisterExecutorServices(server, handler, dialer.Connect)
	var healthServer *http.Server
	if healthAddr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
			if !reconciler.Ready() {
				http.Error(w, "not ready: "+reconciler.ReadinessReason(), http.StatusServiceUnavailable)
				return
			}
			readyCtx, stop := context.WithTimeout(r.Context(), 2*time.Second)
			defer stop()
			if !security.CheckReady(readyCtx) {
				http.Error(
					w,
					"not ready: security-manifest-or-expiry",
					http.StatusServiceUnavailable,
				)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
		healthServer = &http.Server{Addr: healthAddr, Handler: mux, ReadHeaderTimeout: 2 * time.Second, IdleTimeout: 30 * time.Second}
		go func() {
			if err := healthServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				cancel()
			}
		}()
	}
	defer func() {
		if healthServer != nil {
			shutdown, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			_ = healthServer.Shutdown(shutdown)
		}
	}()
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(ln) }()
	select {
	case err := <-controllerErr:
		cancel()
		server.GracefulStop()
		if err != nil {
			return fmt.Errorf("controller: %w", err)
		}
		return nil
	case err := <-serveErr:
		cancel()
		if err != nil {
			return err
		}
		return nil
	case <-ctx.Done():
		done := make(chan struct{})
		go func() { server.GracefulStop(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			server.Stop()
		}
		select {
		case <-controllerErr:
		case <-time.After(5 * time.Second):
		}
		return nil
	}
}

// leaderIdentity is unique per process, so a restarted container never inherits a tenure.
func leaderIdentity() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("leader identity: %w", err)
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", fmt.Errorf("leader identity: %w", err)
	}
	return host + "-" + hex.EncodeToString(suffix), nil
}

const (
	executorKeepaliveIntervalFlag = "executor-" + protocol.KeepaliveIntervalFlag
	executorKeepaliveTimeoutFlag  = "executor-" + protocol.KeepaliveTimeoutFlag
)

func serverKeepalive() keepalive.ServerParameters {
	return keepalive.ServerParameters{
		MaxConnectionAge: 30 * time.Minute,
		// A command started just before the age limit may still run to its template maximum.
		MaxConnectionAgeGrace: provider.MaxCommandDuration + 2*time.Minute,
		Time:                  2 * time.Minute,
		Timeout:               20 * time.Second,
	}
}
