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

// AdmitsInstruction admits metadata claimed by any contributor's sources,
// scope-neutrally.
func (m MultiAssembler) AdmitsInstruction(meta session.InstructionMeta) bool {
	for _, child := range m.Assemblers {
		if AdmitInstructionSource(child, meta) {
			return true
		}
	}
	return false
}

// AssembleInitial combines each contributor's turn-0 instructions within one
// snapshot budget.
func (m MultiAssembler) AssembleInitial(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error) {
	return m.combine(state, maxContentBytes, func(a InstructionAssembler, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error) {
		return AssembleInitial(ctx, a, state, maxContentBytes)
	})
}

// DiscoverScopes combines each contributor's newly discovered scopes within
// one snapshot budget.
func (m MultiAssembler) DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error) {
	return m.combine(state, maxContentBytes, func(a InstructionAssembler, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error) {
		return DiscoverScopes(ctx, a, directories, state, maxContentBytes)
	})
}

// combine runs each contributor and collapses their omission notices: one per
// source, or a single global notice when the shared budget cannot name them
// all.
func (m MultiAssembler) combine(state *session.InstructionSnapshot, maxContentBytes int, run func(InstructionAssembler, *session.InstructionSnapshot, int) ([]RenderedInstruction, error)) ([]RenderedInstruction, error) {
	if state == nil {
		state = &session.InstructionSnapshot{}
	}
	maxContentBytes = limitOrDefault(maxContentBytes)
	var items []RenderedInstruction
	var firstErr error
	for _, a := range m.Assemblers {
		child, err := run(a, state, maxContentBytes)
		items = append(items, child...)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	remaining := maxContentBytes - state.MetadataBytes()
	var kept, notices []RenderedInstruction
	seen := make(map[string]bool)
	global := false
	for _, item := range items {
		kind := item.Meta.NoticeKind
		if kind != session.InstructionNoticeContentBudget && kind != session.InstructionNoticeMetadataBudget {
			kept = append(kept, item)
			continue
		}
		if item.Meta.SourceID == "" {
			global = true
			continue
		}
		key := item.Meta.SourceID + "\x00" + string(kind)
		if seen[key] {
			continue
		}
		seen[key] = true
		remaining -= len(item.Meta.SourceID) + len("content") + 1
		notices = append(notices, item)
	}
	if global || remaining < 0 {
		notices = []RenderedInstruction{{
			Text:      instructionBudgetNotice,
			TrustTier: session.InstructionTrustTierUser,
			Meta:      session.InstructionMeta{NoticeKind: session.InstructionNoticeContentBudget, Provenance: InstructionProvenanceProject},
		}}
	}
	return append(kept, notices...), firstErr
}
