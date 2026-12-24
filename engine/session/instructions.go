package session

import "maps"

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
	// SourceID identifies the active instruction source binding (e.g.
	// "ws" or a "binding:<hash>" digest).
	SourceID string `json:"source_id,omitempty"`
	// Directory is the source-relative directory whose instruction file
	// was examined. Using the directory keeps the key stable if a folder
	// switches between CLAUDE.md and AGENTS.md.
	Directory SourcePath `json:"directory,omitempty"`
	// Scope is the execution-relative directory ("." for starting-folder
	// ancestors, "engine" for a nested folder) to which guidance applies.
	Scope ExecPath `json:"scope,omitempty"`
}

// InstructionMeta records structured metadata for a persisted harness-delivered
// nested project instruction message or mid-run instruction notice.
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
	// Provenance is the instruction's origin, drawn from the closed vocabulary
	// matching the prompt.InstructionProvenance* constants ("project", "rules",
	// "soul", "memory", "user_model", "custom"). Empty or unrecognized values
	// fail closed: consumers treat them as unknown and grant no trust.
	Provenance string `json:"provenance,omitempty"`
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

// InstructionEntry caches the result of examining one source directory for an
// instruction file (AGENTS.md or CLAUDE.md). It holds either the retained text
// read during this process lifetime, or only its accounted Bytes when seeded
// from persisted InstructionMeta after a cold restart. Negative probes (no file
// found) are cached with Examined true and empty File/Text so repeated touches
// do not re-read disk.
type InstructionEntry struct {
	// File is the source-relative path of the instruction file found in the
	// directory (empty when none existed or the read failed).
	File SourcePath
	// Text holds the retained UTF-8 body for turn-0 rendering and
	// same-process reuse; empty after a cold restart seeded from
	// persisted metadata.
	Text string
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
	// policy error.
	Unavailable bool
	// Bytes is the delivered body size counted toward the content budget
	// when Text is not retained (such as after a cold restart).
	Bytes int
}

// ContentBytes reports the entry's content-budget usage: the larger of the
// retained Text length and the recorded Bytes.
func (e InstructionEntry) ContentBytes() int {
	return max(len(e.Text), e.Bytes)
}

// InstructionSnapshot is the live session's ephemeral in-memory cache of
// automatic instruction discovery. It is never written to the session store:
// delivered nested instructions persist as harness user messages carrying
// InstructionMeta in the conversation, from which a cold restart re-seeds
// Entries (negative probes and VisitedScopes reset on reload).
type InstructionSnapshot struct {
	// VisitedScopes records execution-relative directories whose ancestor
	// chains have already been walked during this process lifetime,
	// preventing redundant filesystem probes and target-queue churn.
	VisitedScopes map[ExecPath]struct{}
	// Entries caches each examined instruction directory keyed by its
	// InstructionKey, holding retained turn-0 bodies, negative probes, read
	// failures, and budget-accounted nested deliveries.
	Entries map[InstructionKey]InstructionEntry
	// DiscoveryExhausted is true once metadata-budget accounting has
	// stopped further scope discovery for this session.
	DiscoveryExhausted bool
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

func (s InstructionSnapshot) clone() InstructionSnapshot {
	s.VisitedScopes = maps.Clone(s.VisitedScopes)
	s.Entries = maps.Clone(s.Entries)
	return s
}

// InstructionSnapshot returns a detached view of the live discovery state.
func (s *Session) InstructionSnapshot() InstructionSnapshot { return s.instructionSnapshot.clone() }

// ReplaceInstructionSnapshot replaces live discovery state without aliasing its
// caller.
func (s *Session) ReplaceInstructionSnapshot(snapshot InstructionSnapshot) {
	s.instructionSnapshot = snapshot.clone()
}
