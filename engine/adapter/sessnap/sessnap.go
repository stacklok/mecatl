// Package sessnap provides a stable, JSON-friendly serialization ("snapshot")
// of a session.Session that the store adapters (memstore, jsonlstore) share.
//
// The Session aggregate exposes its lifecycle data through exported fields
// (ID, State, Mode, Conversation, Limits, Counters, EnvironmentRef, CreatedAt) and
// through the PendingAsk, PendingAuthorization, and PendingWorkspaceEnrollment
// accessors. Four pieces of its state are unexported and not directly
// addressable from outside the session package:
//
//   - pending *PendingAsk — readable via Session.PendingAsk() (only while
//     StateAwaiting) and restorable via Session.PauseForApproval() (only from
//     StateRunning). The snapshot round-trips it for the awaiting case.
//   - pendingAuthorization *PendingAuthorization — readable through a deep-copy
//     accessor while StateAuthorizing and restored through PauseForAuthorization.
//     Its private DTO preserves effective tool-argument bytes exactly.
//   - pendingWorkspaceEnrollment *PendingWorkspaceEnrollment — safe pre-prompt
//     correlation restored through BeginWorkspaceEnrollment.
//   - stop StopReason — the recorded terminal stop reason. It is captured
//     faithfully via Session.RecordedStopReason() (which performs no limit
//     derivation) and restored via the matching terminal transition
//     Complete/Stop/Cancel/Fail. Capturing the recorded value directly means the
//     snapshot does not have to infer the reason from the conflated
//     Session.StopReason(), so terminal round-trips are exact.
//
// The turn-0 InitialContext and the InstructionSnapshot discovery state are
// read through their detached accessors and restored through
// Session.RestoreInitialContext and Session.ReplaceInstructionSnapshot after
// fail-closed validation.
package sessnap

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/session"
)

// Snapshot is the on-the-wire form of a session.Session. It is a plain data
// struct with JSON tags so it serializes deterministically regardless of the
// (untagged) layout of the domain types.
type Snapshot struct {
	ID              session.SessionID       `json:"id"`
	State           session.State           `json:"state"`
	Mode            session.PermissionMode  `json:"mode"`
	Limits          session.Limits          `json:"limits"`
	Counters        session.Counters        `json:"counters"`
	ExternalBinding session.ExternalBinding `json:"external_binding,omitempty"`
	CreatedAt       time.Time               `json:"created_at"`
	Incarnation     session.IncarnationID   `json:"incarnation,omitempty"`
	Messages        []messageDTO            `json:"messages"`
	Pending         *session.PendingAsk     `json:"pending,omitempty"`
	// PendingAuthorization is present exactly while StateAuthorizing. Its private
	// DTO base64-encodes tool arguments so JSON normalization cannot change bytes.
	PendingAuthorization *pendingAuthorizationDTO `json:"pending_authorization,omitempty"`
	// PendingWorkspaceEnrollment contains only safe enrollment correlation; no
	// endpoint, credential, callback, or discovered-service state is persisted.
	PendingWorkspaceEnrollment *session.PendingWorkspaceEnrollment `json:"pending_workspace_enrollment,omitempty"`
	StopReason                 session.StopReason                  `json:"stop_reason,omitempty"`
	// Kind and Relationship are the validated session producer taxonomy.
	// A missing kind is legacy data and restores as unknown (fail-closed).
	Kind         session.SessionKind         `json:"kind,omitempty"`
	Relationship session.SessionRelationship `json:"relationship,omitzero"`
	// Profile is the session's opaque tool-surface profile label. omitempty keeps a
	// v1 snapshot with no "profile" key decoding to "" (the default profile) —
	// purely additive, no format-tag bump (the same precedent as ProviderPhase /
	// Parts).
	Profile                   string `json:"profile,omitempty"`
	ExecutionTemplateID       string `json:"execution_template_id,omitempty"`
	ExecutionTemplateRevision string `json:"execution_template_revision,omitempty"`
	// AgentDefinitionName is the session's opaque write-once agent-definition
	// binding label (ADR 0353). omitempty keeps a pre-0353 snapshot with no
	// "agent_definition_name" key decoding to "" (an ordinary session) —
	// additive, no format-tag bump, same round-trip discipline as
	// Profile/ProviderID/ModelID.
	AgentDefinitionName string `json:"agent_definition_name,omitempty"`
	// AgentCreateIntent preserves original explicit-ID retry evidence. Absent
	// legacy evidence remains empty; effective configuration cannot recover it.
	AgentCreateIntent string `json:"agent_create_intent,omitempty"`
	// ProviderID and ModelID are the session's opaque neutral provider+model
	// selector pair. omitempty keeps a v1 snapshot with no key decoding to the empty
	// pair ("server default") — additive, no version bump. Persisting them lets a
	// restarted process re-derive the SAME per-session engine via the factory.
	ProviderID string `json:"provider_id,omitempty"`
	ModelID    string `json:"model_id,omitempty"`
	// ReasoningEffort is the session's opaque neutral reasoning-effort token.
	// omitempty keeps an older snapshot with no key decoding to "" (unset)
	// — additive, no version bump. Persisting it lets a restarted process re-mint the
	// SAME per-session engine (the same-effort adapter) via the factory.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// DebugMCPServers names only the configured server-global MCP servers selected
	// for a debug session. DebugMCPTools is the exact direct-tool ceiling captured
	// at creation; neither field contains URLs, headers, or connection details.
	DebugMCPServers []string `json:"debug_mcp_servers,omitempty"`
	DebugMCPTools   []string `json:"debug_mcp_tools,omitempty"`
	// DebugTargetFingerprint is the non-projectable target-incarnation binding.
	DebugTargetFingerprint string `json:"debug_target_fingerprint,omitempty"`
	// Title is the session's human-readable label seeded from the first genuine
	// user prompt. omitempty keeps a pre-Title snapshot with no "title" key
	// decoding to "" — additive, no format-tag bump (the same precedent as
	// Profile / ProviderID / Parts). Persisting it lets a restarted process show
	// the label without re-deriving it. It is an inert stored label (like
	// Profile), restored by direct assignment, NOT a state transition.
	Title           string                  `json:"title,omitempty"`
	TitleProvenance session.TitleProvenance `json:"title_provenance,omitempty"`
	// TitleRevision is the title-specific durable metadata revision. omitempty
	// preserves the zero value for legacy snapshots.
	TitleRevision uint64 `json:"title_revision,omitempty"`
	// TitleGeneration metadata is distinct from main Usage and conversation.
	TitleGeneration    session.TitleGenerationState `json:"title_generation,omitempty"`
	TitleSourcePrompts []string                     `json:"title_source_prompts,omitempty"`
	TitleAttempts      []session.TitleAttempt       `json:"title_attempts,omitempty"`
	// TokenUsage is the canonical durable usage ledger. The writer always emits it;
	// an omitted empty ledger decodes to the zero value.
	TokenUsage map[session.UsageKind]session.TokenUsage `json:"token_usage"`
	// LatestContextOccupancy is the optional, display-only context-meter numerator
	// from the last completed turn. A missing field remains unknown for legacy snapshots.
	LatestContextOccupancy *session.ContextOccupancy `json:"latest_context_occupancy,omitempty"`
	// RetryDisposition and StreamProgress are the typed terminal facts for a failed
	// model stream. Missing fields decode conservatively to unknown.
	RetryDisposition session.RetryDisposition `json:"retry_disposition,omitempty"`
	StreamProgress   session.StreamProgress   `json:"stream_progress,omitempty"`
	// RetryPending persists the consumed failed-step retry intent across the crash window
	// between preparation and terminal completion. Its metadata remains separate
	// from failed-state metadata because the prepared aggregate is idle/running.
	RetryPending            bool                     `json:"retry_pending,omitempty"`
	RetryPendingDisposition session.RetryDisposition `json:"retry_pending_disposition,omitempty"`
	RetryPendingProgress    session.StreamProgress   `json:"retry_pending_progress,omitempty"`
	// LastError records a StateFailed session's terminal failure CAUSE
	// (session.RecordLastError, the Permanent-analog for the failure detail).
	// omitempty keeps a pre-#332 snapshot with no "last_error" key decoding to ""
	// — purely additive, no format-tag bump (the same precedent as Permanent). It
	// is normalised at stamp time (one line, rune-clamped), mirroring the
	// event-side subagentCausePayload so the snapshot and the subagent.end event
	// carry the same persisted cause.
	LastError string `json:"last_error,omitempty"`
	// RunID is the opaque, host-minted identity of the run this session is
	// currently driving or most recently drove. Persisting it is what
	// makes an awaiting-approval resume continue THE SAME run across a process
	// restart: the resume path reads it back and reuses it instead of minting a
	// new one.
	//
	// omitempty keeps an older snapshot with no "run_id" key decoding to "" —
	// purely additive, no format-tag bump (the Profile/ProviderID/Usage
	// precedent). A legacy session restores with no run id and is stamped on its
	// next run; there is no migration sweep.
	RunID string `json:"run_id,omitempty"`
	// RunOwner is the verified caller that started the run RunID names, recorded with
	// it so a resume after a restart keeps the run's owner. A POINTER for true
	// omitempty, like Owner: a snapshot with no "run_owner" key restores a run
	// with no recorded owner. Purely additive, no format-tag bump.
	RunOwner *session.Principal `json:"run_owner,omitempty"`
	// Owner is the verified caller the session is attributed to. A
	// POINTER for true omitempty: an ownerless session emits no "owner" key, so a
	// pre-ship snapshot decodes to a nil owner and an ownerless snapshot stays
	// byte-identical to a pre-ship one — purely additive, no format-tag bump.
	// Restored via the write-once aggregate method Session.RestoreLabels, NOT a
	// RestoreState parameter (widening that signature would be a Changed/breaking
	// entry under engine/COMPATIBILITY.md; a direct-assignment field is
	// Added/minor).
	Owner *session.Principal `json:"owner,omitempty"`
	// Authority is the plain, derived capability payload. A nil pointer is
	// allowed only for an ordinary legacy record. Agent-bound records require
	// a valid authority and ceiling; present payloads always validate on restore.
	Authority             *session.Authority             `json:"authority,omitempty"`
	ExecutionCapabilities *session.ExecutionCapabilities `json:"execution_capabilities,omitempty"`
	// WorkspaceEnrollmentBrokerKeys is the exact completed broker registration-key
	// ledger. Presence distinguishes known empty provenance from legacy absence.
	WorkspaceEnrollmentBrokerKeys        []string `json:"workspace_enrollment_broker_keys,omitempty"`
	WorkspaceEnrollmentBrokerKeysPresent bool     `json:"workspace_enrollment_broker_keys_present,omitempty"`
	// EnvironmentRef is the sole durable execution-environment identity. It is
	// required and must contain the exact provider revision used for reattachment.
	EnvironmentRef session.EnvironmentRef `json:"environment_ref"`
	// Placement is safe display-only metadata and is never used for reattachment.
	Placement session.PlacementMetadata `json:"placement,omitempty"`
	// InitialContext is the session's assembled turn-0 instruction prefix.
	// Absent in legacy snapshots, which restore unassembled and re-assemble on their next
	// run. Additive, no format-tag bump.
	InitialContext *initialContextDTO `json:"initial_context,omitempty"`
	// InstructionState is the bounded instruction-discovery state, encoded
	// deterministically and without transient Unavailable entries. It is
	// validated fail-closed on restore. Additive, no format-tag bump.
	InstructionState *instructionStateDTO `json:"instruction_state,omitempty"`
}

// initialContextDTO mirrors session.InitialContext.
type initialContextDTO struct {
	Fragments       []session.InitialContextFragment `json:"fragments,omitempty"`
	ProjectAdmitted bool                             `json:"project_admitted,omitempty"`
	Assembled       bool                             `json:"assembled,omitempty"`
	ReloadPending   bool                             `json:"reload_pending,omitempty"`
}

// instructionStateDTO mirrors session.InstructionSnapshot with its maps as
// sorted slices.
type instructionStateDTO struct {
	VisitedScopes      []session.ExecPath    `json:"visited_scopes,omitempty"`
	Entries            []instructionEntryDTO `json:"entries,omitempty"`
	DiscoveryExhausted bool                  `json:"discovery_exhausted,omitempty"`
	ReplaceWinner      string                `json:"replace_winner,omitempty"`
}

// instructionEntryDTO mirrors one session.InstructionEntry with its key.
// Unavailable is never written; it is decoded only so a tampered entry
// carrying it can be dropped.
type instructionEntryDTO struct {
	session.InstructionKey
	File        session.SourcePath `json:"file,omitempty"`
	Bytes       int                `json:"bytes,omitempty"`
	Partial     bool               `json:"partial,omitempty"`
	Omitted     bool               `json:"omitted,omitempty"`
	Examined    bool               `json:"examined,omitempty"`
	Unavailable bool               `json:"unavailable,omitempty"`
}

// maxPersistedInstructionBytes bounds the restored content-budget total. It is
// far above any legitimate instruction budget and only rejects corrupt or
// tampered sizes before they can overflow budget arithmetic.
const maxPersistedInstructionBytes = 16 << 20

func toInitialContextDTO(ic session.InitialContext) *initialContextDTO {
	if !ic.Assembled && !ic.ProjectAdmitted && len(ic.Fragments) == 0 {
		return nil
	}
	return &initialContextDTO{
		Fragments:       ic.Fragments,
		ProjectAdmitted: ic.ProjectAdmitted,
		Assembled:       ic.Assembled,
		ReloadPending:   ic.Assembled && ic.ReloadPending,
	}
}

// fromInitialContextDTO restores an initial context, normalizing unrecognized
// provenance and trust tiers to their fail-closed unknown values and clearing
// ReloadPending when Assembled is false.
func fromInitialContextDTO(dto *initialContextDTO) session.InitialContext {
	if dto == nil {
		return session.InitialContext{}
	}
	ic := session.InitialContext{
		ProjectAdmitted: dto.ProjectAdmitted,
		Assembled:       dto.Assembled,
		ReloadPending:   dto.Assembled && dto.ReloadPending,
	}
	if len(dto.Fragments) > 0 {
		ic.Fragments = make([]session.InitialContextFragment, len(dto.Fragments))
	}
	for i, f := range dto.Fragments {
		f.Meta.Provenance = session.NormalizeInstructionProvenance(f.Meta.Provenance)
		f.Meta.TrustTier = session.NormalizeInstructionTrustTier(f.Meta.TrustTier)
		ic.Fragments[i] = f
	}
	return ic
}

func toInstructionStateDTO(snap session.InstructionSnapshot) *instructionStateDTO {
	if len(snap.VisitedScopes) == 0 && len(snap.Entries) == 0 && !snap.DiscoveryExhausted && snap.ReplaceWinner == "" {
		return nil
	}
	dto := &instructionStateDTO{DiscoveryExhausted: snap.DiscoveryExhausted, ReplaceWinner: snap.ReplaceWinner}
	if len(snap.VisitedScopes) > 0 {
		dto.VisitedScopes = slices.Sorted(maps.Keys(snap.VisitedScopes))
	}
	for key, entry := range snap.Entries {
		if entry.Unavailable {
			continue
		}
		dto.Entries = append(dto.Entries, instructionEntryDTO{
			InstructionKey: key,
			File:           entry.File,
			Bytes:          entry.Bytes,
			Partial:        entry.Partial,
			Omitted:        entry.Omitted,
			Examined:       entry.Examined,
		})
	}
	if len(dto.Entries) > 1 {
		slices.SortFunc(dto.Entries, func(a, b instructionEntryDTO) int {
			return cmp.Or(
				strings.Compare(a.SourceID, b.SourceID),
				strings.Compare(string(a.Directory), string(b.Directory)),
				strings.Compare(string(a.Scope), string(b.Scope)),
			)
		})
	}
	if len(dto.VisitedScopes) == 0 && len(dto.Entries) == 0 && !dto.DiscoveryExhausted && dto.ReplaceWinner == "" {
		return nil
	}
	return dto
}

// fromInstructionStateDTO restores discovery state fail-closed. It drops
// visited scopes and entries with invalid paths, Unavailable entries, and
// root-scope entries when the initial context is not assembled (so the root is
// re-read alongside it). An entry with negative Bytes, or whose Bytes would
// push the running total past maxPersistedInstructionBytes, is dropped and
// marks discovery exhausted.
func fromInstructionStateDTO(dto *instructionStateDTO, initialAssembled bool) session.InstructionSnapshot {
	if dto == nil {
		return session.InstructionSnapshot{}
	}
	snap := session.InstructionSnapshot{DiscoveryExhausted: dto.DiscoveryExhausted, ReplaceWinner: dto.ReplaceWinner}
	for _, scope := range dto.VisitedScopes {
		if !validInstructionPath(string(scope)) {
			continue
		}
		if snap.VisitedScopes == nil {
			snap.VisitedScopes = make(map[session.ExecPath]struct{})
		}
		snap.VisitedScopes[scope] = struct{}{}
	}
	total := 0
	for _, e := range dto.Entries {
		if e.Bytes < 0 {
			snap.DiscoveryExhausted = true
			continue
		}
		if e.Unavailable ||
			!validInstructionPath(string(e.Directory)) || !validInstructionPath(string(e.Scope)) ||
			(e.File != "" && !validInstructionPath(string(e.File))) ||
			(e.Scope == "." && !initialAssembled) {
			continue
		}
		if e.Bytes > maxPersistedInstructionBytes-total {
			snap.DiscoveryExhausted = true
			continue
		}
		total += e.Bytes
		if snap.Entries == nil {
			snap.Entries = make(map[session.InstructionKey]session.InstructionEntry)
		}
		snap.Entries[e.InstructionKey] = session.InstructionEntry{
			File:     e.File,
			Bytes:    e.Bytes,
			Partial:  e.Partial,
			Omitted:  e.Omitted,
			Examined: e.Examined,
		}
	}
	return snap
}

// validInstructionPath reports whether p is a non-empty, clean, relative,
// slash-separated path that does not escape its root.
func validInstructionPath(p string) bool {
	return fs.ValidPath(p) && !strings.ContainsRune(p, 0)
}

// messageDTO mirrors session.Message with JSON tags. session.Message is
// untagged; encoding it directly would still work, but a DTO keeps the wire
// format explicit and stable against future field reordering.
type messageDTO struct {
	Role       session.Role        `json:"role"`
	Text       string              `json:"text,omitempty"`
	ToolCalls  []session.ToolCall  `json:"tool_calls,omitempty"`
	ToolResult *session.ToolResult `json:"tool_result,omitempty"`
	Reasoning  string              `json:"reasoning,omitempty"`
	// ProviderPhase carries the OpenAI Responses opaque phase marker on an assistant
	// message. omitempty keeps a v1 snapshot with no "phase" key decoding to the
	// empty string ("no phase") — purely additive, no version bump. The json tag
	// stays "phase" so the persisted wire format is unchanged across the rename.
	ProviderPhase string `json:"phase,omitempty"`
	// ReasoningItemID carries the OpenAI Responses opaque reasoning-item id on an
	// assistant message (the reasoning item's provider-assigned id, replayed
	// verbatim on subsequent stateless turns). omitempty keeps a v1 snapshot with
	// no "reasoning_item_id" key decoding to the empty string — purely additive, no
	// version bump (the same precedent as ProviderPhase / Parts).
	ReasoningItemID string `json:"reasoning_item_id,omitempty"`
	// Parts carries non-text media on a user message. It is omitempty so a v1
	// snapshot with no "parts" key decodes to nil Parts — a text-only message,
	// exactly correct; the field is purely additive and needs no version bump.
	Parts []contentDTO `json:"parts,omitempty"`
	// UserPromptProvenance is additive; absent legacy snapshots remain unknown.
	UserPromptProvenance session.UserPromptProvenance `json:"user_prompt_provenance,omitempty"`
	// Instruction is additive (no version bump); absent legacy snapshots decode
	// nil.
	Instruction *session.InstructionMeta `json:"instruction,omitempty"`
}

// contentDTO mirrors session.Content with JSON tags. Data []byte marshals as
// base64 automatically. Exactly one of data/url is set on a well-formed part.
type contentDTO struct {
	Kind     session.MediaKind `json:"kind"`
	MIMEType string            `json:"mime_type,omitempty"`
	Data     []byte            `json:"data,omitempty"`
	URL      string            `json:"url,omitempty"`
}

// pendingAuthorizationDTO keeps the private continuation's effective argument
// bytes out of json.RawMessage encoding, which may normalize JSON whitespace.
// []byte uses encoding/json's base64 representation and therefore round-trips
// the exact bytes.
type pendingAuthorizationDTO struct {
	Authorization externalAuthorizationDTO `json:"authorization"`
	Call          authorizationCallDTO     `json:"call"`
	Deferred      []authorizationCallDTO   `json:"deferred,omitempty"`
}

type externalAuthorizationDTO struct {
	ID          string                       `json:"id"`
	DisplayName string                       `json:"display_name,omitempty"`
	Binding     session.AuthorizationBinding `json:"binding"`
	ExpiresAt   time.Time                    `json:"expires_at"`
}

type authorizationCallDTO struct {
	ID     session.ToolCallID `json:"id"`
	Name   string             `json:"name"`
	Args   []byte             `json:"args,omitempty"`
	ItemID string             `json:"item_id,omitempty"`
}

func toPendingAuthorizationDTO(p session.PendingAuthorization) *pendingAuthorizationDTO {
	dto := &pendingAuthorizationDTO{
		Authorization: externalAuthorizationDTO{
			ID:          p.Authorization.ID,
			DisplayName: p.Authorization.DisplayName,
			Binding:     p.Authorization.Binding,
			ExpiresAt:   p.Authorization.ExpiresAt,
		},
		Call: toAuthorizationCallDTO(p.Call),
	}
	dto.Deferred = make([]authorizationCallDTO, len(p.Deferred))
	for i, call := range p.Deferred {
		dto.Deferred[i] = toAuthorizationCallDTO(call)
	}
	return dto
}

func toAuthorizationCallDTO(call session.ToolCall) authorizationCallDTO {
	return authorizationCallDTO{
		ID:     call.ID,
		Name:   call.Name,
		Args:   append([]byte(nil), call.Args...),
		ItemID: call.ItemID,
	}
}

func fromPendingAuthorizationDTO(dto *pendingAuthorizationDTO) *session.PendingAuthorization {
	if dto == nil {
		return nil
	}
	pending := &session.PendingAuthorization{
		Authorization: session.ExternalAuthorization{
			ID:          dto.Authorization.ID,
			DisplayName: dto.Authorization.DisplayName,
			Binding:     dto.Authorization.Binding,
			ExpiresAt:   dto.Authorization.ExpiresAt,
		},
		Call: fromAuthorizationCallDTO(dto.Call),
	}
	pending.Deferred = make([]session.ToolCall, len(dto.Deferred))
	for i, call := range dto.Deferred {
		pending.Deferred[i] = fromAuthorizationCallDTO(call)
	}
	return pending
}

func fromAuthorizationCallDTO(dto authorizationCallDTO) session.ToolCall {
	return session.ToolCall{
		ID:     dto.ID,
		Name:   dto.Name,
		Args:   append([]byte(nil), dto.Args...),
		ItemID: dto.ItemID,
	}
}

// ErrNilSession is returned by Of when given a nil session.
var ErrNilSession = errors.New("sessnap: nil session")

// Of builds a Snapshot from a live Session, reading everything reachable
// through the Session's public surface.
func Of(s *session.Session) (Snapshot, error) {
	if s == nil {
		return Snapshot{}, ErrNilSession
	}
	if err := s.ValidateAuthorizationState(); err != nil {
		return Snapshot{}, fmt.Errorf("sessnap: validate authorization state: %w", err)
	}
	relationship := s.Relationship
	if relationship.BranchIndex != nil {
		branchIndex := *relationship.BranchIndex
		relationship.BranchIndex = &branchIndex
	}
	snap := Snapshot{
		ID:                        s.ID,
		State:                     s.State,
		Mode:                      s.Mode,
		Limits:                    s.Limits,
		Counters:                  s.Counters,
		ExternalBinding:           s.ExternalBinding,
		EnvironmentRef:            s.EnvironmentRef,
		Placement:                 s.Placement,
		Profile:                   s.Profile,
		AgentDefinitionName:       s.AgentDefinitionName,
		AgentCreateIntent:         s.AgentCreateIntent,
		ExecutionTemplateID:       s.ExecutionTemplateID,
		ExecutionTemplateRevision: s.ExecutionTemplateRevision,
		ProviderID:                s.ProviderID,
		ModelID:                   s.ModelID,
		ReasoningEffort:           s.ReasoningEffort,
		DebugMCPServers:           append([]string(nil), s.DebugMCPServers...),
		DebugMCPTools:             append([]string(nil), s.DebugMCPTools...),
		DebugTargetFingerprint:    s.DebugTargetFingerprint,
		Title:                     s.Title,
		TitleProvenance:           s.TitleProvenance,
		TitleRevision:             s.TitleRevision,
		TitleGeneration:           s.TitleGeneration,
		TitleSourcePrompts:        s.TitleSourcePrompts(),
		TitleAttempts:             s.TitleAttempts(),
		TokenUsage:                s.TokenUsageSnapshot(),
		Kind:                      s.Kind,
		Relationship:              relationship,
		CreatedAt:                 s.CreatedAt,
		Incarnation:               s.Incarnation(),
		// Owner is a pointer for true omitempty; Clone so the snapshot cannot
		// alias (and later mutate) the aggregate's own principal.
		Owner: s.Owner.Clone(),
	}
	if s.ExecutionCapabilities != nil {
		facts := *s.ExecutionCapabilities
		snap.ExecutionCapabilities = &facts
	}
	if authority, ok := s.BoundAuthority(); ok {
		snap.Authority = &authority
	}
	if occupancy, ok := s.LatestContextOccupancy(); ok {
		snap.LatestContextOccupancy = &occupancy
	}
	snap.WorkspaceEnrollmentBrokerKeys, snap.WorkspaceEnrollmentBrokerKeysPresent = s.WorkspaceEnrollmentBrokerKeys()
	if s.Conversation != nil {
		snap.Messages = make([]messageDTO, len(s.Conversation.Messages))
		for i, m := range s.Conversation.Messages {
			snap.Messages[i] = toDTO(m)
		}
	}
	if ask, ok := s.PendingAsk(); ok {
		a := ask
		snap.Pending = &a
	}
	if pending, ok := s.PendingAuthorization(); ok {
		snap.PendingAuthorization = toPendingAuthorizationDTO(pending)
	}
	if pending, ok := s.PendingWorkspaceEnrollment(); ok {
		p := pending
		snap.PendingWorkspaceEnrollment = &p
	}
	// Capture the recorded terminal reason faithfully (no limit derivation) so a
	// terminal session round-trips through the matching transition on restore.
	if r, ok := s.RecordedStopReason(); ok {
		snap.StopReason = r
	}
	failure := s.FailureMetadata()
	snap.RetryDisposition, snap.StreamProgress = failure.Disposition, failure.Progress
	pendingRetry, pending := s.FailedStepRetryPending()
	snap.RetryPendingDisposition, snap.RetryPendingProgress, snap.RetryPending = pendingRetry.Disposition, pendingRetry.Progress, pending
	snap.LastError = s.LastError()
	snap.RunID = s.RunID()
	snap.RunOwner = s.RunOwner()
	snap.InitialContext = toInitialContextDTO(s.InitialContext())
	snap.InstructionState = toInstructionStateDTO(s.InstructionSnapshot())
	return snap, nil
}

// Restore reconstructs a Session from a Snapshot by driving the session state
// machine through its public constructors and transitions, so all invariants
// hold on the rebuilt aggregate.
func (s Snapshot) Restore() (*session.Session, error) {
	if !s.EnvironmentRef.Valid() {
		return nil, errors.New("sessnap: missing or invalid environment_ref")
	}
	restored := session.New(s.ID, s.Mode, s.EnvironmentRef, s.Limits, s.CreatedAt)
	if err := restored.RestoreSessionMetadata(s.Kind, s.Relationship); err != nil {
		return nil, fmt.Errorf("sessnap: restore session metadata: %w", err)
	}

	// AgentDefinitionName restores BEFORE authority: BindAuthority (reached via
	// restoreAuthority below) rejects a bind that claims this label without a
	// Ceiling (ADR 0353) — it can only see the label if it is set first, exactly
	// as the real create path already sequences it (newCreatedSession stamps the
	// label before setSessionLabels/RestoreLabels ever binds authority).
	restored.AgentDefinitionName = s.AgentDefinitionName
	restored.AgentCreateIntent = s.AgentCreateIntent

	if err := restoreAuthority(restored, s.Authority); err != nil {
		return nil, err
	}
	if err := restored.RestoreWorkspaceEnrollmentBrokerKeys(s.WorkspaceEnrollmentBrokerKeys, s.WorkspaceEnrollmentBrokerKeysPresent); err != nil {
		return nil, fmt.Errorf("sessnap: restore workspace enrollment broker keys: %w", err)
	}

	// Rebuild the conversation history verbatim.
	for _, dto := range s.Messages {
		restored.Conversation.Append(fromDTO(dto))
	}
	initial := fromInitialContextDTO(s.InitialContext)
	restored.RestoreInitialContext(initial)
	restored.ReplaceInstructionSnapshot(fromInstructionStateDTO(s.InstructionState, initial.Assembled))
	// Restore opaque creation labels by direct assignment. Title-specific metadata
	// restores atomically through RestoreTitleMetadata below.
	restored.Profile = s.Profile
	restored.ExecutionTemplateID = s.ExecutionTemplateID
	restored.ExecutionTemplateRevision = s.ExecutionTemplateRevision
	restored.ProviderID = s.ProviderID
	restored.ModelID = s.ModelID
	restored.ReasoningEffort = s.ReasoningEffort
	restored.Placement = s.Placement
	if s.ExecutionCapabilities != nil {
		facts := *s.ExecutionCapabilities
		restored.ExecutionCapabilities = &facts
	}
	restored.DebugMCPServers = append([]string(nil), s.DebugMCPServers...)
	restored.DebugMCPTools = append([]string(nil), s.DebugMCPTools...)
	restored.DebugTargetFingerprint = s.DebugTargetFingerprint
	restored.ExternalBinding = s.ExternalBinding
	// RunID restores by direct assignment, like Profile/Title above: it is an
	// inert stored label, not lifecycle state, so it does not belong in
	// RestoreState's state-machine parameter list. The run's owner is checked
	// as the session owner is.
	if s.RunOwner != nil && !s.RunOwner.IdentityWellFramed() {
		return nil, errors.New("sessnap: invalid run_owner identity")
	}
	restored.BeginRunFor(s.RunID, s.RunOwner)
	restored.RestoreTitleMetadata(s.Title, s.TitleProvenance, s.TitleRevision, s.TitleGeneration, s.TitleSourcePrompts, s.TitleAttempts)
	// The identity labels go through the WRITE-ONCE aggregate method rather than a
	// field poke (Session is an aggregate) and rather than a RestoreState
	// parameter (that widening is Changed/breaking; this stays Added/minor).
	if err := restored.RestoreLabels(s.Owner, session.Authority{}); err != nil {
		return nil, fmt.Errorf("sessnap: restore labels: %w", err)
	}
	if err := restored.RestoreIncarnation(s.Incarnation); err != nil {
		return nil, fmt.Errorf("sessnap: restore incarnation: %w", err)
	}

	pendingAuthorization := fromPendingAuthorizationDTO(s.PendingAuthorization)
	data := RestoreData{
		State:                s.State,
		Stop:                 s.StopReason,
		Pending:              s.Pending,
		PendingAuthorization: pendingAuthorization,
		Counters:             s.Counters,
		TokenUsage:           s.TokenUsage,
		Failure:              session.RetryMetadata{Disposition: s.RetryDisposition, Progress: s.StreamProgress},
		RetryPending:         s.RetryPending,
		Retry:                session.RetryMetadata{Disposition: s.RetryPendingDisposition, Progress: s.RetryPendingProgress},
		LastError:            s.LastError,
	}
	if err := RestoreState(restored, data); err != nil {
		return nil, err
	}
	if s.LatestContextOccupancy != nil {
		restored.RecordLatestContextOccupancy(*s.LatestContextOccupancy)
	}
	if s.PendingWorkspaceEnrollment != nil {
		if err := restored.BeginWorkspaceEnrollment(*s.PendingWorkspaceEnrollment); err != nil {
			return nil, fmt.Errorf("sessnap: restore workspace enrollment: %w", err)
		}
	}
	return restored, nil
}

func restoreAuthority(s *session.Session, authority *session.Authority) error {
	if authority == nil && s.AgentDefinitionName == "" {
		return nil // Pre-feature ordinary record: deliberately unbound.
	}
	if err := ValidatePersistedAuthority(authority); err != nil {
		return fmt.Errorf("sessnap: restore authority: %w", err)
	}
	if err := s.BindAuthority(*authority); err != nil {
		return fmt.Errorf("sessnap: restore authority: %w", err)
	}
	return nil
}

// ValidatePersistedAuthority rejects an authority claim that cannot represent a
// usable derived capability set. Callers must distinguish a nil authority
// pointer caused by a genuinely absent legacy field before calling it.
func ValidatePersistedAuthority(authority *session.Authority) error {
	if authority == nil {
		return errors.New("missing authority claim")
	}
	set := authority.CapabilitySet
	if len(set.Tools) == 0 && set.RemainingDelegationDepth == 0 && !set.FileSystem && !set.DirectWrite {
		return errors.New("missing or empty capability set")
	}
	if !authority.Valid() {
		return errors.New("invalid authority payload")
	}
	return nil
}

// RestoreData is the adapter-owned complete lifecycle state used to rehydrate a
// freshly constructed session without positional compatibility parameters.
type RestoreData struct {
	State                session.State
	Stop                 session.StopReason
	Pending              *session.PendingAsk
	PendingAuthorization *session.PendingAuthorization
	Counters             session.Counters
	TokenUsage           map[session.UsageKind]session.TokenUsage
	Failure              session.RetryMetadata
	RetryPending         bool
	Retry                session.RetryMetadata
	LastError            string
}

// RestoreState drives a fresh idle Session to the supplied current state.
//
//nolint:gocyclo // The switch mirrors the complete session lifecycle state machine.
func RestoreState(s *session.Session, data RestoreData) error {
	if err := validateRestorePendingState(s, data.State, data.Pending, data.PendingAuthorization); err != nil {
		return err
	}
	s.Counters = data.Counters
	s.RestoreTokenUsage(data.TokenUsage)

	switch data.State {
	case session.StateIdle:
	case session.StateRunning:
		if err := beginTurnPreservingCounters(s, data.Counters); err != nil {
			return err
		}
	case session.StateAwaiting:
		if err := beginTurnPreservingCounters(s, data.Counters); err != nil {
			return err
		}
		if err := s.PauseForApproval(*data.Pending); err != nil {
			return fmt.Errorf("sessnap: restore awaiting: %w", err)
		}
	case session.StateAuthorizing:
		if err := beginTurnPreservingCounters(s, data.Counters); err != nil {
			return err
		}
		if err := s.PauseForAuthorization(*data.PendingAuthorization); err != nil {
			return fmt.Errorf("sessnap: restore authorizing: %w", err)
		}
	case session.StateCompleted:
		if data.Stop == session.StopNone || data.Stop == session.StopEndTurn {
			if err := s.Complete(); err != nil {
				return fmt.Errorf("sessnap: restore completed: %w", err)
			}
		} else if err := s.Stop(data.Stop); err != nil {
			return fmt.Errorf("sessnap: restore completed: %w", err)
		}
	case session.StateCancelled:
		if err := s.Cancel(); err != nil {
			return fmt.Errorf("sessnap: restore cancelled: %w", err)
		}
	case session.StateFailed:
		if err := s.Fail(); err != nil {
			return fmt.Errorf("sessnap: restore failed: %w", err)
		}
		if err := s.RecordFailureMetadata(data.Failure); err != nil {
			return fmt.Errorf("sessnap: restore failure metadata: %w", err)
		}
		if data.LastError != "" {
			if err := s.RecordLastError(data.LastError); err != nil {
				return fmt.Errorf("sessnap: record last error: %w", err)
			}
		}
	default:
		return fmt.Errorf("sessnap: unknown state %q", data.State)
	}
	if data.RetryPending {
		if err := s.RestoreFailedStepRetryPending(data.Retry); err != nil {
			return fmt.Errorf("sessnap: restore failed-step retry intent: %w", err)
		}
	}
	return nil
}

func validateRestorePendingState(s *session.Session, state session.State, pending *session.PendingAsk, pendingAuthorization *session.PendingAuthorization) error {
	switch state {
	case session.StateAwaiting:
		if pending == nil || pendingAuthorization != nil {
			return fmt.Errorf("sessnap: awaiting state/pending mismatch")
		}
	case session.StateAuthorizing:
		if pending != nil || pendingAuthorization == nil {
			return fmt.Errorf("sessnap: authorizing state/pending mismatch")
		}
		// Validate against the exact restored history without mutating s.
		probe := session.New(s.ID, s.Mode, s.EnvironmentRef, s.Limits, s.CreatedAt)
		probe.Conversation = s.Conversation
		if err := probe.BeginTurn(); err != nil {
			return fmt.Errorf("sessnap: validate authorizing: %w", err)
		}
		if err := probe.PauseForAuthorization(*pendingAuthorization); err != nil {
			return fmt.Errorf("sessnap: authorizing state/pending mismatch: %w", err)
		}
	default:
		if pending != nil || pendingAuthorization != nil {
			return fmt.Errorf("sessnap: pending value outside matching state")
		}
	}
	return nil
}

// beginTurnPreservingCounters enters StateRunning without letting BeginTurn's
// turn increment clobber the restored counters.
func beginTurnPreservingCounters(s *session.Session, want session.Counters) error {
	if err := s.BeginTurn(); err != nil {
		return fmt.Errorf("sessnap: restore running: %w", err)
	}
	s.Counters = want
	return nil
}

// Marshal encodes the snapshot of s as a single JSON line (no trailing newline).
func Marshal(s *session.Session) ([]byte, error) {
	snap, err := Of(s)
	if err != nil {
		return nil, err
	}
	return json.Marshal(snap)
}

// Unmarshal decodes a JSON snapshot line and restores it into a Session.
func Unmarshal(line []byte) (*session.Session, error) {
	var wire struct {
		Authority json.RawMessage `json:"authority"`
	}
	if err := json.Unmarshal(line, &wire); err != nil {
		return nil, fmt.Errorf("sessnap: decode snapshot: %w", err)
	}
	if err := validateAuthorityWireClaim(wire.Authority); err != nil {
		return nil, fmt.Errorf("sessnap: decode authority: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(line, &fields); err != nil {
		return nil, fmt.Errorf("sessnap: decode snapshot: %w", err)
	}
	if err := validateWorkspaceEnrollmentBrokerKeysWire(fields); err != nil {
		return nil, fmt.Errorf("sessnap: decode workspace enrollment broker keys: %w", err)
	}

	var snap Snapshot
	if err := json.Unmarshal(line, &snap); err != nil {
		return nil, fmt.Errorf("sessnap: decode snapshot: %w", err)
	}
	return snap.Restore()
}

func validWorkspaceEnrollmentKeyEscapes(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		if i+1 >= len(raw) {
			return false
		}
		if raw[i+1] != 'u' {
			i++
			continue
		}
		if i+6 > len(raw) {
			return false
		}
		code, ok := jsonEscapeCode(raw[i+2 : i+6])
		if !ok {
			return false
		}
		i += 5
		if code < 0xd800 || code > 0xdfff {
			continue
		}
		if code >= 0xdc00 || i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
			return false
		}
		low, ok := jsonEscapeCode(raw[i+3 : i+7])
		if !ok || low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}

func jsonEscapeCode(raw []byte) (rune, bool) {
	code, err := strconv.ParseUint(string(raw), 16, 16)
	if err != nil {
		return 0, false
	}
	return rune(code), true
}

func validateWorkspaceEnrollmentBrokerKeysWire(fields map[string]json.RawMessage) error {
	keysRaw, keysSupplied := fields["workspace_enrollment_broker_keys"]
	presentRaw, presentSupplied := fields["workspace_enrollment_broker_keys_present"]
	present := false
	if presentSupplied {
		if bytes.Equal(bytes.TrimSpace(presentRaw), []byte("null")) {
			return errors.New("null presence")
		}
		if err := json.Unmarshal(presentRaw, &present); err != nil {
			return errors.New("presence must be a boolean")
		}
	}
	var keys []string
	if keysSupplied && !bytes.Equal(bytes.TrimSpace(keysRaw), []byte("null")) {
		if !utf8.Valid(keysRaw) || !validWorkspaceEnrollmentKeyEscapes(keysRaw) {
			return errors.New("keys contain invalid UTF-8")
		}
		if err := json.Unmarshal(keysRaw, &keys); err != nil {
			return errors.New("keys must be an array of strings")
		}
	}
	if (!present && len(keys) != 0) || !session.ValidWorkspaceEnrollmentToolNames(keys) {
		return errors.New("invalid broker-key ledger")
	}
	return nil
}

func validateAuthorityWireClaim(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil // Genuine legacy record: no authority field.
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return errors.New("null authority claim")
	}
	var claim map[string]json.RawMessage
	if err := json.Unmarshal(raw, &claim); err != nil {
		return err
	}
	set, ok := claim["capability_set"]
	if !ok || bytes.Equal(bytes.TrimSpace(set), []byte("null")) || bytes.Equal(bytes.TrimSpace(set), []byte("{}")) {
		return errors.New("missing or empty capability set")
	}
	return nil
}

func toDTO(m session.Message) messageDTO {
	return messageDTO{
		Role:                 m.Role,
		Text:                 m.Text,
		ToolCalls:            m.ToolCalls,
		ToolResult:           m.ToolResult,
		Reasoning:            m.Reasoning,
		ProviderPhase:        m.ProviderPhase,
		ReasoningItemID:      m.ReasoningItemID,
		Parts:                contentToDTO(m.Parts),
		UserPromptProvenance: m.UserPromptProvenance,
		Instruction:          m.Instruction.Clone(),
	}
}

func fromDTO(dto messageDTO) session.Message {
	instruction := dto.Instruction.Clone()
	if instruction != nil {
		instruction.Provenance = session.NormalizeInstructionProvenance(instruction.Provenance)
		instruction.TrustTier = session.NormalizeInstructionTrustTier(instruction.TrustTier)
	}
	return session.Message{
		Role:                 dto.Role,
		Text:                 dto.Text,
		ToolCalls:            dto.ToolCalls,
		ToolResult:           dto.ToolResult,
		Reasoning:            dto.Reasoning,
		ProviderPhase:        dto.ProviderPhase,
		ReasoningItemID:      dto.ReasoningItemID,
		Parts:                contentFromDTO(dto.Parts),
		UserPromptProvenance: dto.UserPromptProvenance,
		Instruction:          instruction,
	}
}

func contentToDTO(parts []session.Content) []contentDTO {
	if len(parts) == 0 {
		return nil
	}
	out := make([]contentDTO, len(parts))
	for i, p := range parts {
		out[i] = contentDTO{Kind: p.Kind, MIMEType: p.MIMEType, Data: p.Data, URL: p.URL}
	}
	return out
}

func contentFromDTO(parts []contentDTO) []session.Content {
	if len(parts) == 0 {
		return nil
	}
	out := make([]session.Content, len(parts))
	for i, p := range parts {
		out[i] = session.Content{Kind: p.Kind, MIMEType: p.MIMEType, Data: p.Data, URL: p.URL}
	}
	return out
}
