package resourcegroup

import "errors"

var (
	// ErrInvalidConfig reports missing dependencies or invalid manager bounds.
	ErrInvalidConfig = errors.New("invalid resource group manager config")
	// ErrInvalid reports a nil or zero receiver, zero identity, nil callback, or a
	// malformed dependency result such as a mismatched backend or nil resource.
	ErrInvalid = errors.New("invalid resource group argument")
	// ErrGroupShuttingDown reports that the Group no longer admits resources or
	// that the Manager is still tearing down the requested group.
	ErrGroupShuttingDown = errors.New("resource group is shutting down")
	// ErrManagerClosed reports that Manager.Shutdown has started.
	ErrManagerClosed = errors.New("resource group manager is closed")
	// ErrResourceExists reports that Create found a resident or constructing
	// resource with the same ID.
	ErrResourceExists = errors.New("resource already exists in group")
	// ErrResourceTypeMismatch reports that a resident or constructed resource does
	// not have the type requested by Load or Create.
	ErrResourceTypeMismatch = errors.New("resource type mismatch")
	// ErrLeaseLost reports that the Group lost its lease through supersession,
	// release, or local expiry and was torn down involuntarily.
	ErrLeaseLost = errors.New("resource group lease lost")
)
