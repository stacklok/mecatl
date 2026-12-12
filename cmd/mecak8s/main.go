// Command mecak8s is the storage-free, Kubernetes-native mecatl agent binary.
// See flags.go for the configuration surface and serve.go for the
// shutdown contract. This file is the thin entry point: parse flags → build the
// diagnostics sink → app.Build → serve → os.Exit.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	kubeclient "github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/placement"
	"github.com/stacklok/mecatl/internal/adapter/mockscript"
	"github.com/stacklok/mecatl/internal/adapter/slogdiag"
	"github.com/stacklok/mecatl/internal/app"
	"github.com/stacklok/mecatl/internal/buildinfo"
	"github.com/stacklok/mecatl/internal/cliconfig"
)

func boundedClose(closeFn func(), timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		closeFn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		slog.Warn("application cleanup timed out; process exit will end remaining cleanup", "timeout", timeout)
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == lineageCommand {
		os.Exit(runLineage(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if buildinfo.IsVersion(os.Args) {
		buildinfo.PrintVersion(os.Stdout, "mecak8s")
		return
	}
	if err := run(); err != nil {
		slog.Error("mecak8s exited with error", "err", err)
		os.Exit(1)
	}
}

// run is the testable entry point: parse flags, install the slog default +
// Diagnostics sink, build the engine/service via app.Build, and serve until a
// signal drives the bounded shutdown. It returns nil on a clean shutdown
// (exit 0) — the honest contract is that in-flight runs are CANCELLED, not
// drained (see serve.go's doc comment).
func run() error {
	cfg, err := parseFlags(os.Args[1:])
	if err != nil {
		return err
	}

	if cfg.mockScript != "" {
		cfg.mockProvider, err = mockscript.Load(cfg.mockScript)
		if err != nil {
			return err
		}
	}

	logger := cliconfig.NewTextLogger(os.Stderr, cfg.logLevel, cfg.logLevelWarning)
	// slog.SetDefault stays for the daemon: this is the DELIBERATE, PERMANENT
	// third-party-slog bridge — a server's operational output belongs on
	// stderr/journald. cmd/ mains are the only layer allowed to call
	// slog.SetDefault; all of internal/ flows through the injected
	// port.Diagnostics (ban-guarded). Mirrors cmd/mecated.
	slog.SetDefault(logger)
	diag := slogdiag.NewFromLogger(logger)
	// Native debug qualification consumes structured diagnostics only. Keep the
	// ordinary daemon/third-party logger unchanged; no new operator flag is needed.
	if cfg.executionEnabled && cfg.logLevel == slog.LevelDebug {
		diag = slogdiag.New(os.Stderr, true, port.LevelDebug)
	}
	cfg.diagnostics = diag
	warnDeprecatedPermissionFlags(diag, cfg)

	ctx, stop := signalCtx()
	defer stop()

	// Observability (issue #343): OPT-IN. With no --otlp-* / --metrics-addr
	// flags this is a no-op (byte-identical default). The flush defer runs BEFORE
	// built.Close() (LIFO), so the OTLP flush completes before the service tears
	// down on the SIGTERM path.
	obs, oerr := buildObservability(ctx, cfg, diag)
	if oerr != nil {
		return fmt.Errorf("telemetry: %w", oerr)
	}

	composition := appConfig(cfg, diag, obs)
	if cfg.executionEnabled {
		client, clientErr := kubeclient.NewWithTLSFiles(cfg.executionEndpoint, kubeclient.TLSFiles{CA: cfg.executionTLSCA, Cert: cfg.executionTLSCert, Key: cfg.executionTLSKey})
		if clientErr != nil {
			flushTelemetry(os.Stderr, obs, cfg.otlpShutdownTimeout)
			return clientErr
		}
		defer client.Close()
		go client.RunTLSReload(ctx, 2*time.Second)
		provider, providerErr := placement.NewTemplateProvider(
			client,
			cfg.executionTemplateID,
			cfg.executionTemplateRevision,
		)
		if providerErr != nil {
			flushTelemetry(os.Stderr, obs, cfg.otlpShutdownTimeout)
			return providerErr
		}
		provider.SetDiagnostics(diag)
		composition.PlacementProvider = provider
		composition.PlacementScope = "remote-execution"
	}
	// Deferred before Close, so SIGHUP stays handled while Close sends the
	// broker's queued records.
	bindAuditReopen, stopAuditReopen := auditReopenOnHangup(cfg)
	defer stopAuditReopen()
	built, err := app.Build(ctx, composition)
	if err != nil {
		flushTelemetry(os.Stderr, obs, cfg.otlpShutdownTimeout)
		return err
	}
	bindAuditReopen(built.ReopenIdentityBrokerAudit)
	defer boundedClose(built.Close, cfg.closeTimeout)
	defer flushTelemetry(os.Stderr, obs, cfg.otlpShutdownTimeout)

	return serve(ctx, cfg, built.Service, obs, servingOf(built))
}

// servingOf returns the parts of built that serving mounts beside the
// Service.
func servingOf(built *app.Built) builtServing {
	return builtServing{
		brokerHandlers:     built.MCPBrokerHandlers,
		brokerCallbackPath: built.MCPBrokerCallbackPath,
		as1:                built.IdentityBrokerHostedAS1,
		audit:              built.APIAudit,
	}
}
