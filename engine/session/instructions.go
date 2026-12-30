package session

import (
	"fmt"
	"maps"
	"slices"
)

// SourcePath is a clean slash-separated relative path in an instruction
// source's own tree (for example ".", "website/engine", or
// "website/engine/AGENTS.md").
type SourcePath string

// ExecPath is a clean slash-separated relative path rooted inside a source's
// ExecPrefix (the execution workspace root). Source ancestors at or above
// ExecPrefix collapse to "." when projected to ExecPath.
type ExecPath string

// InstructionNoticeKind classifies a persisted harness instruction notice so
// consumers never match on its rendered text. The constants below are the
// closed vocabulary; a persisted unknown non-empty value is still a notice
// (InstructionMeta.IsNotice reports true).
type InstructionNoticeKind string

const (
	// InstructionNoticeContentBudget reports scopes omitted by the content
	// budget.
	InstructionNoticeContentBudget InstructionNoticeKind = "content_budget"
	// InstructionNoticeMetadataBudget reports discovery stopped by the metadata
	// budget.
	InstructionNoticeMetadataBudget InstructionNoticeKind = "metadata_budget"
	// InstructionNoticeUnavailable reports guidance that could not be read.
	InstructionNoticeUnavailable InstructionNoticeKind = "unavailable"
	// InstructionNoticeUnmapped reports a child whose workspace cannot map the
	// parent's instruction source.
	InstructionNoticeUnmapped InstructionNoticeKind = "unmapped"
	// InstructionNoticeReplacementIncomplete reports an instruction source
	// replacement that could not deliver all prior guidance.
	InstructionNoticeReplacementIncomplete InstructionNoticeKind = "replacement_incomplete"
	// InstructionNoticeOther is the fallback for a notice whose discoverer did
	// not classify it.
	InstructionNoticeOther InstructionNoticeKind = "other"
)

// InstructionKey uniquely identifies one delivered instruction stanza across
// live discovery caching, compaction carry-forward, and notice deduplication.
//
// Invariant: at most one active delivery per InstructionKey belongs in a
// conversation stream unless a later delivery explicitly updates or replaces
// it, in which case the latest delivery for that key wins.
type InstructionKey struct {
	// SourceID identifies the active instruction source (e.g. "ws",
	// "local:<hash>", or "root:<hash>").
	SourceID string `json:"source_id,omitempty"`
	// Directory is the source-relative directory whose instruction file
	// was examined. Using the directory keeps the key stable if a folder
	// switches between CLAUDE.md and AGENTS.md.
	Directory SourcePath `json:"directory,omitempty"`
	// Scope is the execution-relative directory ("." for starting-folder
	// ancestors, "engine" for a nested folder) to which guidance applies.
	Scope ExecPath `json:"scope,omitempty"`
}

// InstructionMeta records structured metadata for a harness-delivered
// instruction: a persisted turn-0 InitialContext fragment, a nested project
// instruction message, or a mid-run instruction notice.
type InstructionMeta struct {
	InstructionKey
	// File is the execution-relative path of the delivered instruction
	// file (e.g. "engine/AGENTS.md"), empty for notices or unmapped/
	// file-less blocks.
	File ExecPath `json:"file,omitempty"`
	// Bytes is the body byte length counted against the session's
	// project-instruction content budget.
	Bytes   int  `json:"bytes,omitempty"`
	Partial bool `json:"partial,omitempty"`
	Omitted bool `json:"omitted,omitempty"`
	// NoticeKind is non-empty when the message is a notice; see IsNotice.
	NoticeKind InstructionNoticeKind `json:"notice_kind,omitempty"`
	// Provenance is the instruction's origin, drawn from the closed
	// InstructionProvenance* vocabulary. Empty or unrecognized values fail
	// closed: consumers treat them as unknown and grant no trust.
	Provenance string `json:"provenance,omitempty"`
	// TrustTier is the trust decision that admitted the instruction. Empty or
	// unrecognized values fail closed as InstructionTrustTierUnknown.
	TrustTier InstructionTrustTier `json:"trust_tier,omitempty"`
	// DeliveredInRunID records the RunID during which a mid-run nested delivery
	// or resumed-run initial-context re-assembly introduced this content, so
	// resuming that same parked RunID does not treat it as run-start-reviewed
	// guidance.
	DeliveredInRunID string `json:"delivered_in_run_id,omitempty"`
}

// IsNotice reports whether m describes a notice rather than delivered guidance.
func (m InstructionMeta) IsNotice() bool { return m.NoticeKind != "" }

// Clone returns a shallow copy of m, or nil when m is nil.
func (m *InstructionMeta) Clone() *InstructionMeta {
	if m == nil {
		return nil
	}
	c := *m
	return &c
}

// The InstructionProvenance* constants are the closed vocabulary of
// instruction origins. Consumers treat empty or unrecognized values as
// InstructionProvenanceUnknown and fail closed.
const (
	InstructionProvenanceProject   = "project"
	InstructionProvenanceSoul      = "soul"
	InstructionProvenanceMemory    = "memory"
	InstructionProvenanceRules     = "rules"
	InstructionProvenanceUserModel = "user_model"
	InstructionProvenanceCustom    = "custom"
	InstructionProvenanceUnknown   = "unknown"
)

// NormalizeInstructionProvenance preserves p when it is empty or a member of
// the InstructionProvenance* vocabulary and returns
// InstructionProvenanceUnknown otherwise. Empty is preserved because it
// already means unknown to every consumer.
func NormalizeInstructionProvenance(p string) string {
	switch p {
	case "", InstructionProvenanceProject, InstructionProvenanceSoul, InstructionProvenanceMemory,
		InstructionProvenanceRules, InstructionProvenanceUserModel, InstructionProvenanceCustom,
		InstructionProvenanceUnknown:
		return p
	}
	return InstructionProvenanceUnknown
}

// InstructionTrustTier records which trust decision admitted an
// instruction, so a later run can revoke it when that decision flips.
type InstructionTrustTier string

const (
	// InstructionTrustTierUnknown is the fail-closed zero value: a run that does
	// not admit project ingestion drops it.
	InstructionTrustTierUnknown InstructionTrustTier = ""
	// InstructionTrustTierUser marks user- or operator-scoped guidance (user
	// rules, user/driver soul, memory index, non-project harness tiers).
	InstructionTrustTierUser InstructionTrustTier = "user"
	// InstructionTrustTierProject marks workspace-authored, trust-gated guidance
	// (AGENTS.md/CLAUDE.md, project-tier rules, project-tier SOUL.md).
	InstructionTrustTierProject InstructionTrustTier = "project"
)

// NormalizeInstructionTrustTier returns t when it is a recognized non-zero tier
// and InstructionTrustTierUnknown otherwise.
func NormalizeInstructionTrustTier(t InstructionTrustTier) InstructionTrustTier {
	switch t {
	case InstructionTrustTierUser, InstructionTrustTierProject:
		return t
	}
	return InstructionTrustTierUnknown
}

// InitialContextFragment is one assembled, provider-ready turn-0 instruction
// message together with its structured metadata, including the trust tier that
// admitted it.
type InitialContextFragment struct {
	Text string          `json:"text"`
	Meta InstructionMeta `json:"meta,omitzero"`
}

// HasGuidance reports whether f carries actual instruction content rather than
// a harness status notice or an empty omitted="true" placeholder.
func (f InitialContextFragment) HasGuidance() bool {
	return !f.Meta.IsNotice() && !f.Meta.Omitted && f.Text != ""
}

// InitialContext is the session's persisted turn-0 instruction prefix. It is
// sent ahead of Conversation.Messages on every request but is never part of
// the conversation itself. Assembled fragments are reused verbatim across runs,
// reopen, and cold restart until revoked or invalidated.
type InitialContext struct {
	Fragments []InitialContextFragment `json:"fragments,omitempty"`
	// ProjectAdmitted records whether project ingestion was admitted when the
	// fragments were assembled.
	ProjectAdmitted bool `json:"project_admitted,omitempty"`
	// Assembled is true once the fragments were assembled without error;
	// false means the next run must (re)assemble them.
	Assembled bool `json:"assembled,omitempty"`
	// ReloadPending marks an assembled prefix for re-assembly at the next fresh
	// run start; see InvalidateInitialContext. False when Assembled is false.
	ReloadPending bool `json:"reload_pending,omitempty"`
}

// Messages returns the fragments as user-role request messages, in order.
// Each message carries UserPromptProvenanceHarness and a non-aliasing copy of
// its fragment's Meta in Instruction, so consumers identify harness-delivered
// turn-0 context by metadata (see IsGenuineUserPrompt) rather than by text.
func (c InitialContext) Messages() []Message {
	if len(c.Fragments) == 0 {
		return nil
	}
	out := make([]Message, len(c.Fragments))
	for i, f := range c.Fragments {
		msg := NewUserMessage(f.Text)
		msg.UserPromptProvenance = UserPromptProvenanceHarness
		meta := f.Meta
		msg.Instruction = &meta
		out[i] = msg
	}
	return out
}

// EqualContent reports whether c and other carry the same fragments by Text,
// Meta.Provenance, and Meta.TrustTier: the fields that shape the request prefix or
// its admission.
func (c InitialContext) EqualContent(other InitialContext) bool {
	return slices.EqualFunc(c.Fragments, other.Fragments, func(a, b InitialContextFragment) bool {
		return a.Text == b.Text && a.Meta.Provenance == b.Meta.Provenance && a.Meta.TrustTier == b.Meta.TrustTier
	})
}

// Clone returns a copy of c that shares no mutable state with it.
func (c InitialContext) Clone() InitialContext {
	c.Fragments = slices.Clone(c.Fragments)
	return c
}

// InstructionEntry records the result of examining one source directory for an
// instruction file (AGENTS.md or CLAUDE.md): its accounted Bytes, never its
// text (turn-0 bodies live in InitialContext, nested ones in the conversation).
// Negative probes (no file found) are cached with Examined true and empty File
// so repeated touches do not re-read disk.
type InstructionEntry struct {
	// File is the source-relative path of the instruction file found in the
	// directory (empty when none existed or the read failed).
	File SourcePath
	// Partial is true when the file body was truncated to fit the content
	// budget.
	Partial bool
	// Omitted is true when zero bytes of a present file fit in the
	// remaining content budget.
	Omitted bool
	// Examined is true once the source directory has been probed,
	// including negative probes that found no instruction file.
	Examined bool
	// Unavailable is true when reading the directory failed with an I/O or
	// policy error. It is transient: never persisted, so it is retried.
	Unavailable bool
	// Bytes is the delivered body size counted toward the content budget.
	Bytes int
}

// ContentBytes reports the entry's content-budget usage, clamping an invalid
// negative Bytes to zero.
func (e InstructionEntry) ContentBytes() int {
	return max(0, e.Bytes)
}

// InstructionSnapshot is the session's bounded instruction-discovery state.
// It is persisted with the session (without Unavailable entries) so examined
// scopes, negative probes, budget accounting, and the replace-mode winner
// survive reopen and cold restart.
type InstructionSnapshot struct {
	// VisitedScopes records execution-relative directories whose ancestor
	// chains have already been walked, preventing redundant filesystem
	// probes and target-queue churn.
	VisitedScopes map[ExecPath]struct{}
	// Entries records each examined instruction directory keyed by its
	// InstructionKey: budget-accounted turn-0 and nested deliveries,
	// negative probes, and transient read failures.
	Entries map[InstructionKey]InstructionEntry
	// DiscoveryExhausted is true once metadata-budget accounting has
	// stopped further scope discovery for this session.
	DiscoveryExhausted bool
	// ReplaceWinner is the session-sticky SourceID selected by
	// replace-mode instruction-source policy; empty until one is chosen.
	ReplaceWinner string
}

// MetadataBytes reports the snapshot's metadata-budget usage.
func (s InstructionSnapshot) MetadataBytes() int {
	used := 0
	for dir := range s.VisitedScopes {
		used += len(dir) + 1
	}
	for key, entry := range s.Entries {
		used += len(key.SourceID) + len(key.Directory) + len(entry.File) + 1
	}
	return used
}

// Clone returns a copy of s that shares no mutable state with it.
func (s InstructionSnapshot) Clone() InstructionSnapshot {
	s.VisitedScopes = maps.Clone(s.VisitedScopes)
	s.Entries = maps.Clone(s.Entries)
	return s
}

// Prune removes entries whose source is rejected by keepInitialSource (for
// Scope ".") or keepNestedSource (for nested scopes) or whose SourceID is
// empty, clears ReplaceWinner when rejected by keepInitialSource, and resets
// VisitedScopes to root when any nested entry is dropped. A nil predicate
// rejects everything it judges. changed reports whether s was modified.
func (s *InstructionSnapshot) Prune(keepInitialSource, keepNestedSource func(sourceID string) bool) (changed, nestedDropped bool) {
	for key := range s.Entries {
		var keep func(string) bool
		if key.Scope == "." {
			keep = keepInitialSource
		} else {
			keep = keepNestedSource
		}
		if key.SourceID != "" && keep != nil && keep(key.SourceID) {
			continue
		}
		delete(s.Entries, key)
		changed = true
		nestedDropped = nestedDropped || key.Scope != "."
	}
	if s.ReplaceWinner != "" && (keepInitialSource == nil || !keepInitialSource(s.ReplaceWinner)) {
		s.ReplaceWinner = ""
		changed = true
	}
	if nestedDropped {
		resetNestedVisitedScopes(s)
	}
	return changed, nestedDropped
}

// InstructionSnapshot returns a detached view of the live discovery state.
func (s *Session) InstructionSnapshot() InstructionSnapshot { return s.instructionSnapshot.Clone() }

// ReplaceInstructionSnapshot replaces live discovery state without aliasing its
// caller.
func (s *Session) ReplaceInstructionSnapshot(snapshot InstructionSnapshot) {
	s.instructionSnapshot = snapshot.Clone()
}

// InitialContext returns a detached copy of the session's turn-0 prefix.
func (s *Session) InitialContext() InitialContext { return s.initialContext.Clone() }

// RestoreInitialContext installs a persisted turn-0 prefix verbatim. It is the
// restore seam for snapshot adapters and enforces no lifecycle guard and no
// reasoning invalidation: the restored conversation was recorded against it.
func (s *Session) RestoreInitialContext(ic InitialContext) {
	ic = ic.Clone()
	if !ic.Assembled {
		ic.ReloadPending = false
	}
	s.initialContext = ic
}

// ReplaceInitialContext installs a newly assembled turn-0 prefix. It owns the
// reasoning invariant: when the conversation is non-empty and the new prefix
// differs in content (EqualContent), Reasoning and ReasoningItemID are cleared
// on completed prior turns, since provider reasoning blobs are bound to the
// prefix they were produced under. While the session is continuing an active
// turn (running, awaiting approval, or retrying a failed step), reasoning on a
// trailing open tool-use turn is preserved because providers require it to
// continue that loop; in idle state all reasoning is cleared. ProviderPhase and
// ToolCall.ItemID are always preserved. It is legal from idle, running, and
// awaiting, and rejected from terminal and authorizing states and while a
// workspace enrollment is pending.
func (s *Session) ReplaceInitialContext(ic InitialContext) error {
	if err := s.rejectWhileWorkspaceEnrollmentPending("ReplaceInitialContext"); err != nil {
		return err
	}
	if s.State.IsTerminal() || s.State == StateAuthorizing {
		return fmt.Errorf("%w: ReplaceInitialContext from %q", ErrIllegalTransition, s.State)
	}
	if len(s.Conversation.Messages) > 0 && !s.initialContext.EqualContent(ic) {
		s.Conversation.Messages = s.clearCompletedTurnReasoning(s.Conversation.Messages)
	}
	ic = ic.Clone()
	if !ic.Assembled {
		ic.ReloadPending = false
	}
	s.initialContext = ic
	return nil
}

// inActiveTurn reports whether the session is continuing an in-progress turn.
func (s *Session) inActiveTurn() bool {
	return s.State == StateRunning || s.State == StateAwaiting || s.retryPending
}

// clearCompletedTurnReasoning clears reasoning on completed turns while keeping
// a trailing open tool-use turn's reasoning during an active turn. It never
// mutates messages in place, returning a detached copy when any index is cleared.
func (s *Session) clearCompletedTurnReasoning(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}
	limit := len(messages)
	if s.inActiveTurn() {
		limit = openToolLoopStart(messages)
	}
	if limit == 0 {
		return messages
	}
	return clearReasoningRange(messages, 0, limit)
}

// InvalidateInitialContext marks the turn-0 prefix for re-assembly. From idle
// and terminal states (manual compaction), it clears Assembled and ReloadPending
// and drops root-scope (Scope ".") discovery entries so the very next entry
// re-reads starting guidance. From StateRunning (mid-run automatic compaction),
// it sets ReloadPending while keeping Assembled and root discovery entries
// intact, so the active run, fork:true children, and parked-run continuations
// keep the live prefix and budget accounting verbatim until the next fresh run.
// Fragments are always retained so the next ReplaceInitialContext decides
// reasoning invalidation; nested entries and ReplaceWinner are preserved. It is
// rejected from awaiting and authorizing and while a workspace enrollment is
// pending.
func (s *Session) InvalidateInitialContext() error {
	if err := s.rejectWhileWorkspaceEnrollmentPending("InvalidateInitialContext"); err != nil {
		return err
	}
	if s.State == StateAwaiting || s.State == StateAuthorizing {
		return fmt.Errorf("%w: InvalidateInitialContext from %q", ErrIllegalTransition, s.State)
	}
	if s.State == StateRunning {
		if s.initialContext.Assembled {
			s.initialContext.ReloadPending = true
		}
		return nil
	}
	s.initialContext.Assembled = false
	s.initialContext.ReloadPending = false
	maps.DeleteFunc(s.instructionSnapshot.Entries, func(key InstructionKey, _ InstructionEntry) bool {
		return key.Scope == "."
	})
	return nil
}
