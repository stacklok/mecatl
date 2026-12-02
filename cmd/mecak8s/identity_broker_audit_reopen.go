package main

import (
	"log/slog"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
)

// auditReopenOnHangup reopens the identity broker's audit file each time
// the process receives SIGHUP, so a tool that rotates the file by renaming
// it can have the next record start the file at its path. It takes SIGHUP
// from the moment it is called, before the broker is built, until stop, so
// call stop only after the broker has closed: a SIGHUP during startup or
// while closing records is then ignored instead of ending the process.
// bind gives it the function that reopens the file. Without an audit file
// it takes no signal.
func auditReopenOnHangup(cfg config) (bind func(reopen func()), stop func()) {
	if cfg.identityBrokerAuditFile == "" {
		return func(func()) {}, func() {}
	}
	var bound atomic.Pointer[func()]
	stop = onHangup(func() {
		if reopen := bound.Load(); reopen != nil {
			slog.Info("reopening the identity broker audit file on SIGHUP", "path", cfg.identityBrokerAuditFile)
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
