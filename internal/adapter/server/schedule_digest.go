package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	identitybroker "github.com/stacklok/mecatl/identitybroker/contract"
)

// A schedule's digest covers the stored fields that decide what its runs do
// (credentials-and-lifecycle.md, "Schedule setup"): its prompt and content,
// mode, whether runs may change things, whether a run carries the previous
// run's conversation, its model, limits, profile, and environment. It covers
// the values the schedule stores, never values a fire fills in, such as the
// deployment's default model or limits, and nothing about when it runs: not
// the trigger, time zone, misfire policy, fire count, singleton, one-shot
// retries, fire timeout, origin, owner, or creation time. Setup records the
// digest with the grant, and a run's open carries the digest of the schedule
// as it stands, so a schedule changed since setup reads as changed_since_setup.
//
// Each version fixes its fields and encoding. A schedule is compared under
// the version it was set up with, so a later version that adds a field or
// changes the encoding never stops a schedule set up before it: add a new
// version beside the old one and keep the old one's encoding unchanged, as
// its golden test pins.

// ScheduleDigestVersion is the digest version a setup records.
const ScheduleDigestVersion = "1"

// scheduleDigestV1 is version 1's encoding: a fixed-order struct marshalled
// to JSON, whose SHA-256 is the digest. Every field is written, empty or not,
// and a nil list encodes as an empty one, so the bytes depend only on the
// stored values.
type scheduleDigestV1 struct {
	Prompt                 string                 `json:"prompt"`
	Parts                  []scheduleDigestPartV1 `json:"parts"`
	Mode                   string                 `json:"mode"`
	Mutating               bool                   `json:"mutating"`
	CarryContext           bool                   `json:"carry_context"`
	ProviderID             string                 `json:"provider_id"`
	ModelID                string                 `json:"model_id"`
	MaxTurns               int                    `json:"max_turns"`
	MaxToolCalls           int                    `json:"max_tool_calls"`
	MaxConsecutiveFailures int                    `json:"max_consecutive_failures"`
	Profile                string                 `json:"profile"`
	EnvironmentKind        string                 `json:"environment_kind"`
	EnvironmentID          string                 `json:"environment_id"`
	EnvironmentRevision    string                 `json:"environment_revision"`
	PlacementScope         string                 `json:"placement_scope"`
}

// scheduleDigestPartV1 is one content part in version 1: every field of
// session.Content, named here so a field added to Content later cannot
// change version 1's bytes.
type scheduleDigestPartV1 struct {
	BlockKind    string   `json:"block_kind"`
	Kind         string   `json:"kind"`
	MIMEType     string   `json:"mime_type"`
	Data         []byte   `json:"data"`
	URL          string   `json:"url"`
	Text         string   `json:"text"`
	Name         string   `json:"name"`
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	Size         int64    `json:"size"`
	Audience     []string `json:"audience"`
	Priority     float64  `json:"priority"`
	LastModified string   `json:"last_modified"`
}

// scheduleDigestEncodingV1 returns version 1's encoding of spec.
func scheduleDigestEncodingV1(spec port.ScheduleSpec) ([]byte, error) {
	parts := make([]scheduleDigestPartV1, 0, len(spec.Parts))
	for _, p := range spec.Parts {
		parts = append(parts, scheduleDigestPartV1{
			BlockKind: string(p.BlockKind), Kind: string(p.Kind), MIMEType: p.MIMEType,
			Data: nonNil(p.Data), URL: p.URL, Text: p.Text, Name: p.Name, Title: p.Title,
			Description: p.Description, Size: p.Size, Audience: nonNil(p.Audience),
			Priority: p.Priority, LastModified: p.LastModified,
		})
	}
	return json.Marshal(scheduleDigestV1{
		Prompt:                 spec.Prompt,
		Parts:                  parts,
		Mode:                   string(spec.Mode),
		Mutating:               spec.Mutating,
		CarryContext:           spec.CarryContext,
		ProviderID:             spec.Selector.ProviderID,
		ModelID:                spec.Selector.ModelID,
		MaxTurns:               spec.Limits.MaxTurns,
		MaxToolCalls:           spec.Limits.MaxToolCalls,
		MaxConsecutiveFailures: spec.Limits.MaxConsecutiveFailures,
		Profile:                spec.Profile,
		EnvironmentKind:        string(spec.EnvironmentRef.Kind),
		EnvironmentID:          spec.EnvironmentRef.ID,
		EnvironmentRevision:    spec.EnvironmentRef.Revision,
		PlacementScope:         spec.PlacementScope,
	})
}

// nonNil returns s, or an empty slice for nil, so nil and empty encode alike.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// scheduleDigest returns the digest of spec, a stored schedule, under
// version. It fails for a version this build does not know.
func scheduleDigest(spec port.ScheduleSpec, version string) (identitybroker.ScheduleDigest, error) {
	var encoded []byte
	var err error
	switch version {
	case "1":
		encoded, err = scheduleDigestEncodingV1(spec)
	default:
		return identitybroker.ScheduleDigest{}, fmt.Errorf("unknown schedule digest version %q", version)
	}
	if err != nil {
		return identitybroker.ScheduleDigest{}, fmt.Errorf("encode schedule digest: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return identitybroker.ScheduleDigest{Version: version, Value: hex.EncodeToString(sum[:])}, nil
}

// scheduleDigestString is d as the opaque string a client carries: the read
// returns it and setup names it back. Clients do not parse it.
func scheduleDigestString(d identitybroker.ScheduleDigest) string {
	return d.Version + ":" + d.Value
}

// ScheduleGrantRef is what the identity broker knows a stored schedule by: the
// ID of its grants and its digest under digestVersion, where "" means the
// current ScheduleDigestVersion. stored is a record as the schedule store holds
// it, its Spec.Name the physical store key, the shape the scheduler hands a
// fire. A schedule read through GetSchedule carries the caller's name instead
// and must not be passed.
func ScheduleGrantRef(stored port.Schedule, digestVersion string) (id string, digest identitybroker.ScheduleDigest, err error) {
	if digestVersion == "" {
		digestVersion = ScheduleDigestVersion
	}
	digest, err = scheduleDigest(stored.Spec, digestVersion)
	if err != nil {
		return "", identitybroker.ScheduleDigest{}, err
	}
	return storedScheduleGrantID(stored), digest, nil
}

// storedScheduleGrantID is the ID of the grants of stored, a record as the
// store holds it (see ScheduleGrantRef). It needs no digest, so it works for a
// schedule whose run-defining fields cannot be encoded, which deleting,
// revoking and the status read must still handle.
func storedScheduleGrantID(stored port.Schedule) string {
	return scheduleGrantID(stored.Spec.Name, stored.Spec.CreatedAt)
}

// scheduleGrantID is the ID the identity broker knows a schedule by: a digest
// of its store key, physicalName, and its creation time. The store key alone
// would not do: the broker marks a deleted schedule ended for good, so a
// schedule created again under the same name needs an ID of its own, and the
// key can hold characters a broker ID cannot.
func scheduleGrantID(physicalName string, createdAt time.Time) string {
	sum := sha256.Sum256([]byte(physicalName + "\x00" + createdAt.UTC().Format(time.RFC3339Nano)))
	return "sch_" + hex.EncodeToString(sum[:16])
}
