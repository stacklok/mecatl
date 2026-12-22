package modelresilience

import "errors"

// ErrInvalidConfig reports missing dependencies or invalid resilience bounds.
// Validation errors wrap it with a description of the offending field.
var ErrInvalidConfig = errors.New("invalid model resilience config")
