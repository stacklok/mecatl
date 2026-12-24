package session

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

// InstructionMeta records structured metadata for a persisted harness-delivered
// nested project instruction message or mid-run instruction notice.
type InstructionMeta struct {
	// SourceID is the active assembler SourceID (e.g. "ws" or a binding hash).
	SourceID string `json:"source_id,omitempty"`
	// Directory is the source-relative directory.
	Directory SourcePath `json:"directory,omitempty"`
	// Scope is the execution-relative scope ("engine", etc.).
	Scope ExecPath `json:"scope,omitempty"`
	// File is the execution-relative file ("engine/AGENTS.md").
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

// InstructionScope is an ephemeral examined source-relative instruction scope.
type InstructionScope struct {
	SourceID         string
	Directory, File  SourcePath
	Text             string
	Partial, Omitted bool
	Examined         bool
	Unavailable      bool
	// Bytes is the delivered body size when Text is not retained (a cold
	// restart seeded from persisted InstructionMeta), so content-budget
	// accounting holds.
	Bytes int
}

// ContentBytes reports the scope's content-budget usage: the larger of the
// retained Text and the recorded Bytes.
func (s InstructionScope) ContentBytes() int {
	return max(len(s.Text), s.Bytes)
}

// InstructionSnapshot holds the live session's automatically discovered
// guidance. It is ephemeral: it is not part of the persisted session snapshot.
// Delivered nested scopes persist instead as harness user messages carrying
// InstructionMeta in the conversation, from which a cold restart re-seeds this
// state.
type InstructionSnapshot struct {
	Directories        []ExecPath
	Scopes             []InstructionScope
	DiscoveryExhausted bool
}

// MetadataBytes reports the snapshot's metadata-budget usage.
func (s InstructionSnapshot) MetadataBytes() int {
	used := 0
	for _, dir := range s.Directories {
		used += len(dir) + 1
	}
	for _, scope := range s.Scopes {
		used += len(scope.SourceID) + len(scope.Directory) + len(scope.File) + 1
	}
	return used
}

func (s InstructionSnapshot) clone() InstructionSnapshot {
	s.Directories = append([]ExecPath(nil), s.Directories...)
	s.Scopes = append([]InstructionScope(nil), s.Scopes...)
	return s
}

// InstructionSnapshot returns a detached view of the live discovery state.
func (s *Session) InstructionSnapshot() InstructionSnapshot { return s.instructionSnapshot.clone() }

// ReplaceInstructionSnapshot replaces live discovery state without aliasing its
// caller.
func (s *Session) ReplaceInstructionSnapshot(snapshot InstructionSnapshot) {
	s.instructionSnapshot = snapshot.clone()
}
