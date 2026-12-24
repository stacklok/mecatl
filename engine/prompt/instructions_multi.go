package prompt

import (
	"context"

	"github.com/stacklok/mecatl/engine/session"
)

// MultiAssembler preserves contributor order while sharing the one snapshot
// budget.
type MultiAssembler struct{ Assemblers []InstructionAssembler }

// NewMultiAssembler combines assemblers while preserving contributor order.
func NewMultiAssembler(assemblers ...InstructionAssembler) MultiAssembler {
	return MultiAssembler{Assemblers: assemblers}
}

// TargetScoped reports whether any contributor discovers nested scopes.
func (m MultiAssembler) TargetScoped() bool {
	for _, child := range m.Assemblers {
		if HasScopedDiscovery(child) {
			return true
		}
	}
	return false
}

// BindRun binds every contributor for one run.
func (m MultiAssembler) BindRun() InstructionAssembler {
	bound := make([]InstructionAssembler, len(m.Assemblers))
	for i, child := range m.Assemblers {
		bound[i] = BindRun(child)
	}
	return MultiAssembler{Assemblers: bound}
}

// AdmitPersistedInstruction admits metadata claimed by any scoped contributor.
func (m MultiAssembler) AdmitPersistedInstruction(meta session.InstructionMeta) bool {
	for _, child := range m.Assemblers {
		if AdmitPersistedInstruction(child, meta) {
			return true
		}
	}
	return false
}

// Assemble combines each contributor's messages and manifests within one
// snapshot budget.
func (m MultiAssembler) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
	return m.combine(state, maxContentBytes, false, func(a InstructionAssembler, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
		return AssembleWithManifest(ctx, a, state, maxContentBytes)
	})
}

// DiscoverScopes combines each contributor's newly discovered scopes within
// one snapshot budget.
func (m MultiAssembler) DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
	return m.combine(state, maxContentBytes, true, func(a InstructionAssembler, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
		return DiscoverScopesWithManifest(ctx, a, directories, state, maxContentBytes)
	})
}

// combine runs each contributor and collapses their omission notices: one per
// source, or a single global notice when the shared budget cannot name them
// all.
func (m MultiAssembler) combine(state *session.InstructionSnapshot, maxContentBytes int, persisted bool, run func(InstructionAssembler, *session.InstructionSnapshot, int) ([]session.Message, []InstructionManifest, error)) ([]session.Message, []InstructionManifest, error) {
	if state == nil {
		state = &session.InstructionSnapshot{}
	}
	if maxContentBytes <= 0 {
		maxContentBytes = 65536
	}
	var messages []session.Message
	var rows []InstructionManifest
	var firstErr error
	for _, a := range m.Assemblers {
		child, manifest, err := run(a, state, maxContentBytes)
		messages = append(messages, child...)
		rows = append(rows, manifest...)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	remaining := maxContentBytes - state.MetadataBytes()
	var kept []session.Message
	var keptRows []InstructionManifest
	var notices []session.Message
	var noticeRows []InstructionManifest
	seen := make(map[string]bool)
	global := false
	for i, row := range rows {
		if row.HasGuidance || (row.NoticeKind != session.InstructionNoticeContentBudget && row.NoticeKind != session.InstructionNoticeMetadataBudget) {
			kept, keptRows = append(kept, messages[i]), append(keptRows, row)
			continue
		}
		if row.SourceID == "" {
			global = true
			continue
		}
		key := row.SourceID + "\x00" + string(row.NoticeKind)
		if seen[key] {
			continue
		}
		seen[key] = true
		remaining -= len(row.SourceID) + len("content") + 1
		notices, noticeRows = append(notices, messages[i]), append(noticeRows, row)
	}
	if global || remaining < 0 {
		notices = []session.Message{globalNotice(instructionBudgetNotice, session.InstructionNoticeContentBudget, persisted)}
		noticeRows = []InstructionManifest{{
			Kind:       InstructionKind,
			Provenance: InstructionProvenanceProject,
			NoticeKind: session.InstructionNoticeContentBudget,
		}}
	}
	return append(kept, notices...), append(keptRows, noticeRows...), firstErr
}
