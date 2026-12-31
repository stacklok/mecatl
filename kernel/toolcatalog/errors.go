package toolcatalog

import "errors"

var (
	// ErrInvalid reports an invalid configuration, session ID, or concurrency
	// class, nil or zero receiver, nil context, input scoped to another session,
	// nil adapter, invalid adapter ID, or invalid tool definition.
	ErrInvalid = errors.New("invalid tool catalog input or state")

	// ErrDuplicateAdapter reports registering an Adapter whose ID is already
	// registered with the Catalog.
	ErrDuplicateAdapter = errors.New("duplicate tool adapter ID")

	// ErrUnknownAdapter reports updating or unregistering an adapter ID that is
	// not currently registered with the Catalog.
	ErrUnknownAdapter = errors.New("unknown tool adapter ID")

	// ErrDuplicateTool reports a duplicate tool name within a single
	// Register/Update call or a tool name already owned by another adapter.
	ErrDuplicateTool = errors.New("duplicate tool name")

	// ErrPrepareFailed is the opaque error returned by Catalog.Prepare when an
	// adapter or PrepareInterceptor fails while ctx is still live, hiding raw
	// adapter error text from callers and subscribers. Once ctx has ended,
	// ctx.Err() is returned instead.
	ErrPrepareFailed = errors.New("tool preparation failed")

	// ErrExecuteFailed is the Catalog.Execute counterpart of ErrPrepareFailed
	// for adapter or ExecuteInterceptor failures; it also prevents adapters from
	// forging toolexec.ErrWorkAbandoned.
	ErrExecuteFailed = errors.New("tool execution failed")
)
