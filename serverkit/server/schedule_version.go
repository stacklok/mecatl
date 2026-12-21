package server

import (
	"crypto/sha256"
	"encoding/hex"

	"google.golang.org/protobuf/proto"

	"github.com/stacklok/mecatl/engine/port"
)

// scheduleVersion names spec as a caller reads it: the SHA-256 of its wire
// projection, so it changes whenever any field a caller sees changes, and
// stays the same across reads of an unchanged spec. spec carries the name
// the caller uses, not the physical store key. It is computed, never stored,
// so it needs no store change; the setup record is not part of the
// projection, so setting a schedule up or revoking its grant does not change
// it.
//
// Deterministic marshalling is stable within one build. Replicas running
// different builds may disagree on it, which refuses an update that could
// have gone through, never one that should not.
func scheduleVersion(spec port.ScheduleSpec) string {
	wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(scheduleSpecToProto(spec))
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(wire)
	return "1:" + hex.EncodeToString(sum[:])
}
