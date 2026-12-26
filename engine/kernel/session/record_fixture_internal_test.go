package session

import (
	"runtime"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
)

// maxRejectionAllocBytes bounds fixed codec.Budget and field-error wrapping on rejection.
const maxRejectionAllocBytes = 2048

// allocatedRejectionBytes measures per-call heap bytes (package session runs serially).
func allocatedRejectionBytes(operation func()) uint64 {
	operation()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 64 {
		operation()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / 64
}

// format clones a persistence DTO for test mutation/export fixtures only.
func (r *materializedRecord) format() format.Record {
	if r == nil {
		return format.Record{}
	}
	return r.value.Clone()
}

// identifiedInput pairs a canonical payload with an allocated fixture identity.
type identifiedInput struct {
	ID UserInputID
	UserInput
}

func makeInputRecord(v identifiedInput, limits codec.Limits) (*materializedRecord, error) {
	return newUserInputRecord(v.UserInput, v.ID, limits)
}

// identifiedRequest pairs a canonical payload with an allocated fixture identity.
type identifiedRequest struct {
	ID ModelRequestID
	ModelRequest
}

func makeRequestRecord(v identifiedRequest, limits codec.Limits) (*materializedRecord, error) {
	return newModelRequestRecord(v.ModelRequest, v.ID, limits)
}
