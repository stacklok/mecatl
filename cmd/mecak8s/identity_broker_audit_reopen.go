package main

import (
	"log/slog"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
)

// auditReopenOnHangup reopens the identity broker's audit files, its own
// and the embedded gateway's, each time the process receives SIGHUP, so a
// tool that rotates them by renaming can have the next record start a file
// at each path. It takes SIGHUP from the moment it is called, before the
// broker is built, until stop, so call stop only after the broker has
// closed: a SIGHUP during startup or while closing records is then ignored
// instead of ending the process. bind gives it the function that reopens
// the files. Without either audit file it takes no signal.
func auditReopenOnHangup(cfg config) (bind func(reopen func()), stop func()) {
	if cfg.identityBrokerAuditFile == "" && cfg.identityBrokerGatewayAuditFile == "" {
		return func(func()) {}, func() {}
	}
	var bound atomic.Pointer[func()]
	stop = onHangup(func() {
		if reopen := bound.Load(); reopen != nil {
			slog.Info("reopening the identity broker audit files on SIGHUP", configuredAuditPaths(cfg)...)
			(*reopen)()
		}
	})
	return func(reopen func()) { bound.Store(&reopen) }, stop
}

// onHangup calls handle for each SIGHUP the process receives until stop.
func onHangup(handle func()) (stop func()) {
	hangups := make(chan os.Signal, 1)
	signal.Notify(hangups, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-hangups:
				handle()
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(hangups)
		close(done)
	}
}

// configuredAuditPaths returns the audit file paths set by flag as log
// attributes. An unset gateway path, which defaults to the broker file's
// -gateway sibling, is left out rather than logged empty.
func configuredAuditPaths(cfg config) []any {
	var attrs []any
	if cfg.identityBrokerAuditFile != "" {
		attrs = append(attrs, "path", cfg.identityBrokerAuditFile)
	}
	if cfg.identityBrokerGatewayAuditFile != "" {
		attrs = append(attrs, "gateway_path", cfg.identityBrokerGatewayAuditFile)
	}
	return attrs
}
