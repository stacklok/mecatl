package sessiongate

import "errors"

var (
	// ErrInvalid reports a nil or zero receiver, an invalid handle, Session, or
	// Config, a nil callback or context, or a reloaded Session whose identity
	// differs from the gate's.
	ErrInvalid = errors.New("invalid session gate argument")
	// ErrBusy reports that authoring, reloading, or an in-flight commit attempt
	// currently occupies the gate's serialized slot, or (for Reload) that an
	// active execution admission or retained uncertain batch prevents reload.
	ErrBusy = errors.New("session gate busy")
	// ErrPendingCommit reports that a frozen batch with unknown acceptance is
	// retained and must be resolved by an explicit Retry first.
	ErrPendingCommit = errors.New("session gate has a pending uncertain commit")
	// ErrNoPendingCommit reports that Retry found no retained uncertain batch to
	// resubmit.
	ErrNoPendingCommit = errors.New("session gate has no pending commit")
	// ErrNotReloadRequired reports a Reload while the gate does not require one.
	ErrNotReloadRequired = errors.New("session gate does not require reload")
	// ErrUnresolvedWork reports that Shutdown's drain context ended while
	// admitted execution, authoring, reloading, or a commit attempt was still
	// running. The gate has signaled cancellation but claims nothing about
	// whether that work, or its external effects, has stopped.
	ErrUnresolvedWork = errors.New("session gate shut down with unresolved work")
)
