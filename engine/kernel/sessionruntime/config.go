package sessionruntime

import (
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// Config supplies the typed dependencies for constructing one SessionRuntime.
// It is copied by Create and Load; shared state captured by Session.Now remains
// caller-owned and must support concurrent use across runtimes. A resident hit
// in Load returns the existing runtime without applying a different Config.
type Config struct {
	// Session supplies passive Session policy, writer identity, and optional clock.
	Session session.Config
	// History supplies the explicit resource bounds of the Session's History.
	History history.Policy
}

// Validate checks both policies and the required writer identity without I/O,
// clock sampling, ID allocation, or calling injected code. A nil Session.Now is
// allowed, as in session.Config. Invalid policies propagate their own errors; a
// zero Session.InstanceID returns session.ErrInvalidConfig.
func (c Config) Validate() error {
	if err := c.Session.Policy.Validate(); err != nil {
		return err
	}
	if c.Session.InstanceID == 0 {
		return session.ErrInvalidConfig
	}
	return c.History.Validate()
}
