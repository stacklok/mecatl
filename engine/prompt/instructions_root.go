package prompt

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"path"
	"strings"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// RootAssembler reads only the selected source and its trusted source-relative
// subtree.
type RootAssembler struct {
	Source     tool.WorkspaceReader
	SourceID   string
	ExecPrefix session.SourcePath
}

type discoveredEntry struct {
	key   session.InstructionKey
	entry session.InstructionEntry
	text  string
}

// TargetScoped reports whether the assembler depends on a selected workspace
// target.
func (a RootAssembler) TargetScoped() bool { return a.Source != nil }

// AdmitPersistedInstruction admits metadata recorded for this source by exact
// SourceID match.
func (a RootAssembler) AdmitPersistedInstruction(meta session.InstructionMeta) bool {
	if a.Source == nil || a.SourceID == "" {
		return false
	}
	return meta.SourceID != "" && meta.SourceID == a.SourceID
}

func (a RootAssembler) prepare(state *session.InstructionSnapshot, maxContentBytes int) (*session.InstructionSnapshot, int, error) {
	if a.SourceID == "" || !validInstructionDirectory(string(a.ExecPrefix)) {
		return nil, 0, fmt.Errorf("invalid instruction source binding")
	}
	maxContentBytes = limitOrDefault(maxContentBytes)
	if state == nil {
		state = &session.InstructionSnapshot{}
	}
	return state, maxContentBytes, nil
}

// Assemble resolves the starting-folder guidance (every ancestor up to
// ExecPrefix, whose execution scope is ".") while retaining the shared
// discovery snapshot. Root entries already in state carry no text, so every
// root scope except a cached negative probe is re-read; a prior metadata
// exhaustion does not block that re-read. Nested scopes already in state are
// never emitted here; DiscoverScopes delivers them.
func (a RootAssembler) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]InstructionItem, error) {
	if a.Source == nil {
		return nil, nil
	}
	state, maxContentBytes, err := a.prepare(state, maxContentBytes)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(state.Entries, func(key session.InstructionKey, entry session.InstructionEntry) bool {
		return key.SourceID == a.SourceID && key.Scope == "." && (entry.File != "" || entry.Unavailable || !entry.Examined)
	})
	wasExhausted := state.DiscoveryExhausted
	state.DiscoveryExhausted = false
	added, contentSkipped, err := a.discoverScopes(ctx, []session.ExecPath{"."}, state, maxContentBytes)
	state.DiscoveryExhausted = state.DiscoveryExhausted || wasExhausted
	var items []InstructionItem
	for _, d := range added {
		if item, ok := a.item(d); ok {
			items = append(items, item)
		}
	}
	if err != nil {
		return items, err
	}
	if contentSkipped {
		items = append(items, a.contentNoticeItem(state, maxContentBytes))
	}
	if state.DiscoveryExhausted {
		items = append(items, metadataNoticeItem())
	}
	return items, nil
}

// DiscoverScopes discovers the ancestor chains of directories and returns only
// the newly examined nested scopes (execution directory other than ".") plus
// newly triggered notices, each carrying InstructionMeta for persistence.
func (a RootAssembler) DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]InstructionItem, error) {
	if a.Source == nil {
		return nil, nil
	}
	state, maxContentBytes, err := a.prepare(state, maxContentBytes)
	if err != nil {
		return nil, err
	}
	prevExhausted := state.DiscoveryExhausted
	added, contentSkipped, err := a.discoverScopes(ctx, directories, state, maxContentBytes)
	var items []InstructionItem
	for _, d := range added {
		if d.key.Scope == "." {
			continue
		}
		if item, ok := a.item(d); ok {
			items = append(items, item)
		}
	}
	if err != nil {
		return items, err
	}
	if contentSkipped {
		items = append(items, a.contentNoticeItem(state, maxContentBytes))
	}
	if state.DiscoveryExhausted && !prevExhausted {
		items = append(items, metadataNoticeItem())
	}
	return items, nil
}

func (a RootAssembler) contentNoticeItem(state *session.InstructionSnapshot, maxContentBytes int) InstructionItem {
	return InstructionItem{
		Provenance: InstructionProvenanceProject,
		Body:       a.contentNotice(state, maxContentBytes),
		Meta: session.InstructionMeta{
			InstructionKey: session.InstructionKey{SourceID: a.SourceID},
			NoticeKind:     session.InstructionNoticeContentBudget,
			Provenance:     InstructionProvenanceProject,
		},
	}
}

// metadataNoticeItem is the source-less metadata-budget notice.
func metadataNoticeItem() InstructionItem {
	return InstructionItem{
		Provenance: InstructionProvenanceProject,
		Body:       metadataNotice,
		Meta:       session.InstructionMeta{NoticeKind: session.InstructionNoticeMetadataBudget},
	}
}

func (a RootAssembler) contentNotice(state *session.InstructionSnapshot, maxContentBytes int) string {
	if len(a.SourceID)+len("content")+1 > maxContentBytes-state.MetadataBytes() {
		return instructionBudgetNotice
	}
	return contentBudgetNotice
}

func (a RootAssembler) discoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]discoveredEntry, bool, error) {
	usedContent := 0
	for _, entry := range state.Entries {
		usedContent += entry.ContentBytes()
	}
	var added []discoveredEntry
	contentSkipped := false
	for _, target := range directories {
		if !validInstructionDirectory(string(target)) {
			continue
		}
		target = session.ExecPath(path.Clean(string(target)))
		if _, visited := state.VisitedScopes[target]; !visited && !state.DiscoveryExhausted {
			if len(target)+1 > maxContentBytes-state.MetadataBytes() {
				state.DiscoveryExhausted = true
			} else {
				if state.VisitedScopes == nil {
					state.VisitedScopes = make(map[session.ExecPath]struct{})
				}
				state.VisitedScopes[target] = struct{}{}
			}
		}
		if state.DiscoveryExhausted {
			break
		}
		chainTarget := session.SourcePath(path.Join(string(a.ExecPrefix), string(target)))
		for dir := range ancestorChain(chainTarget) {
			if err := ctx.Err(); err != nil {
				return added, false, err
			}
			execDir, _ := scopeExecutionDirectory(a.ExecPrefix, dir)
			key := session.InstructionKey{SourceID: a.SourceID, Directory: dir, Scope: execDir}
			if _, seen := state.Entries[key]; seen {
				continue
			}
			if usedContent >= maxContentBytes {
				contentSkipped = true
				break
			}
			reserve := len(a.SourceID) + len(dir) + len(path.Join(string(dir), "CLAUDE.md")) + 1
			if reserve > maxContentBytes-state.MetadataBytes() {
				state.DiscoveryExhausted = true
				break
			}
			entry, text, err := a.readScope(ctx, dir, maxContentBytes-usedContent)
			if state.Entries == nil {
				state.Entries = make(map[session.InstructionKey]session.InstructionEntry)
			}
			state.Entries[key] = entry
			added = append(added, discoveredEntry{key: key, entry: entry, text: text})
			if err != nil {
				return added, false, err
			}
			usedContent += entry.ContentBytes()
		}
		if state.DiscoveryExhausted {
			break
		}
	}
	return added, contentSkipped, nil
}

// readScope reads one directory's instruction file, bounding the returned
// text to remaining bytes; the entry records its accounting but not the text.
func (a RootAssembler) readScope(ctx context.Context, dir session.SourcePath, remaining int) (session.InstructionEntry, string, error) {
	found, file, text, err := readInstructionScope(ctx, a.Source, dir)
	entry := session.InstructionEntry{File: file, Examined: true}
	if err != nil {
		entry.Unavailable = true
		return entry, "", err
	}
	if !found {
		return entry, "", nil
	}
	text = strings.ToValidUTF8(text, "")
	if len(text) > remaining {
		entry.Partial = true
		text = truncateUTF8(text, remaining)
		entry.Omitted = text == ""
	}
	entry.Bytes = len(text)
	return entry, text, nil
}

// item converts one examined entry to an unframed project item; ok is false
// when it has nothing to show.
func (a RootAssembler) item(d discoveredEntry) (InstructionItem, bool) {
	meta := session.InstructionMeta{InstructionKey: d.key, Provenance: InstructionProvenanceProject}
	if d.entry.Unavailable {
		meta.NoticeKind = session.InstructionNoticeUnavailable
		return InstructionItem{Provenance: InstructionProvenanceProject, Body: unavailableNotice, Meta: meta}, true
	}
	if !d.entry.Omitted && d.text == "" {
		return InstructionItem{}, false
	}
	if _, mapped := scopeExecutionDirectory(a.ExecPrefix, d.key.Directory); mapped && d.entry.File != "" {
		meta.File = session.ExecPath(path.Join(string(d.key.Scope), path.Base(string(d.entry.File))))
	}
	meta.Bytes, meta.Partial, meta.Omitted = len(d.text), d.entry.Partial, d.entry.Omitted
	return InstructionItem{
		Provenance:  InstructionProvenanceProject,
		TrustTier:   session.InstructionTrustTierProject,
		Body:        d.text,
		HasGuidance: d.text != "",
		Meta:        meta,
	}, true
}

// scopeExecutionDirectory projects a source-relative directory into the
// execution workspace rooted at prefix. mapped is true only when directory
// lies at or below prefix (visible to the agent's file tools); ancestors
// strictly above prefix collapse to "." with mapped false.
func scopeExecutionDirectory(prefix, directory session.SourcePath) (session.ExecPath, bool) {
	if prefix == "." {
		return session.ExecPath(directory), true
	}
	if directory == prefix {
		return ".", true
	}
	if strings.HasPrefix(string(directory), string(prefix)+"/") {
		return session.ExecPath(strings.TrimPrefix(string(directory), string(prefix)+"/")), true
	}
	return ".", false
}

// ancestorChain yields every clean directory from "." down to target in
// outer-to-inner order without preallocating unexamined segments.
func ancestorChain(target session.SourcePath) iter.Seq[session.SourcePath] {
	return func(yield func(session.SourcePath) bool) {
		dir, rest := session.SourcePath("."), string(target)
		for {
			if !yield(dir) {
				return
			}
			if rest == "." || rest == "" {
				return
			}
			part, remaining, _ := strings.Cut(rest, "/")
			dir = session.SourcePath(path.Join(string(dir), part))
			rest = remaining
		}
	}
}

func validInstructionDirectory(dir string) bool {
	return dir != "" && dir != ".." && !strings.HasPrefix(dir, "../") && !strings.HasPrefix(dir, "/") && !strings.Contains(dir, "\\") && path.Clean(dir) == dir
}
