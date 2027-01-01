package prompt

import (
	"context"
	"fmt"
	"iter"
	"path"
	"strings"
	"unicode/utf8"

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
	if maxContentBytes <= 0 {
		maxContentBytes = 65536
	}
	if state == nil {
		state = &session.InstructionSnapshot{}
	}
	return state, maxContentBytes, nil
}

// Assemble resolves the starting-folder guidance (every ancestor up to
// ExecPrefix, whose execution scope is ".") while retaining the shared
// discovery snapshot. Nested scopes already in state are never rendered here;
// DiscoverScopes delivers them.
func (a RootAssembler) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
	if a.Source == nil {
		return nil, nil, nil
	}
	state, maxContentBytes, err := a.prepare(state, maxContentBytes)
	if err != nil {
		return nil, nil, err
	}
	_, contentSkipped, err := a.discoverScopes(ctx, []session.ExecPath{"."}, state, maxContentBytes)
	var messages []session.Message
	var rows []InstructionManifest
	for dir := range ancestorChain(a.ExecPrefix) {
		key := session.InstructionKey{SourceID: a.SourceID, Directory: dir, Scope: "."}
		entry, ok := state.Entries[key]
		if !ok {
			continue
		}
		if msg, row, ok := a.renderScope(key, entry); ok {
			messages, rows = append(messages, msg), append(rows, row)
		}
	}
	if err != nil {
		return messages, rows, err
	}
	if contentSkipped {
		// Notices are request-local; never retain rejected paths in the
		// snapshot.
		messages = append(messages, session.NewUserMessage(a.contentNotice(state, maxContentBytes)))
		rows = append(rows, InstructionManifest{
			Kind:       InstructionKind,
			Provenance: InstructionProvenanceProject,
			SourceID:   a.SourceID,
			NoticeKind: session.InstructionNoticeContentBudget,
		})
	}
	if state.DiscoveryExhausted {
		messages = append(messages, session.NewUserMessage(metadataNotice))
		rows = append(rows, InstructionManifest{
			Kind:       InstructionKind,
			Provenance: InstructionProvenanceProject,
			NoticeKind: session.InstructionNoticeMetadataBudget,
		})
	}
	return messages, rows, nil
}

// DiscoverScopes discovers the ancestor chains of directories and returns only
// the newly examined nested scopes (execution directory other than ".") plus
// newly triggered notices, each stamped with harness provenance and
// InstructionMeta for persistence.
func (a RootAssembler) DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
	if a.Source == nil {
		return nil, nil, nil
	}
	state, maxContentBytes, err := a.prepare(state, maxContentBytes)
	if err != nil {
		return nil, nil, err
	}
	prevExhausted := state.DiscoveryExhausted
	added, contentSkipped, err := a.discoverScopes(ctx, directories, state, maxContentBytes)
	var messages []session.Message
	var rows []InstructionManifest
	for _, item := range added {
		if item.key.Scope == "." {
			continue
		}
		msg, row, ok := a.renderScope(item.key, item.entry)
		if !ok {
			continue
		}
		msg.UserPromptProvenance = session.UserPromptProvenanceHarness
		meta := session.InstructionMeta{
			InstructionKey: item.key,
			Provenance:     InstructionProvenanceProject,
		}
		if item.entry.Unavailable {
			meta.NoticeKind = session.InstructionNoticeUnavailable
		} else {
			if _, mapped := scopeExecutionDirectory(a.ExecPrefix, item.key.Directory); mapped && item.entry.File != "" {
				meta.File = session.ExecPath(path.Join(string(item.key.Scope), path.Base(string(item.entry.File))))
			}
			meta.Bytes, meta.Partial, meta.Omitted = len(item.entry.Text), item.entry.Partial, item.entry.Omitted
		}
		msg.Instruction = &meta
		messages, rows = append(messages, msg), append(rows, row)
	}
	if err != nil {
		return messages, rows, err
	}
	if contentSkipped {
		msg := session.NewUserMessage(a.contentNotice(state, maxContentBytes))
		msg.UserPromptProvenance = session.UserPromptProvenanceHarness
		msg.Instruction = &session.InstructionMeta{
			InstructionKey: session.InstructionKey{SourceID: a.SourceID},
			NoticeKind:     session.InstructionNoticeContentBudget,
			Provenance:     InstructionProvenanceProject,
		}
		messages = append(messages, msg)
		rows = append(rows, InstructionManifest{
			Kind:       InstructionKind,
			Provenance: InstructionProvenanceProject,
			SourceID:   a.SourceID,
			NoticeKind: session.InstructionNoticeContentBudget,
		})
	}
	if state.DiscoveryExhausted && !prevExhausted {
		messages = append(messages, globalNotice(metadataNotice, session.InstructionNoticeMetadataBudget, true))
		rows = append(rows, InstructionManifest{
			Kind:       InstructionKind,
			Provenance: InstructionProvenanceProject,
			NoticeKind: session.InstructionNoticeMetadataBudget,
		})
	}
	return messages, rows, nil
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
			entry, err := a.readScope(ctx, dir, maxContentBytes-usedContent)
			if state.Entries == nil {
				state.Entries = make(map[session.InstructionKey]session.InstructionEntry)
			}
			state.Entries[key] = entry
			added = append(added, discoveredEntry{key: key, entry: entry})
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

func (a RootAssembler) readScope(ctx context.Context, dir session.SourcePath, remaining int) (session.InstructionEntry, error) {
	found, file, text, err := readInstructionScope(ctx, a.Source, dir)
	entry := session.InstructionEntry{File: file, Examined: true}
	if err != nil {
		entry.Unavailable = true
		return entry, err
	}
	if !found {
		return entry, nil
	}
	text = strings.ToValidUTF8(text, "")
	if len(text) > remaining {
		entry.Partial = true
		text = text[:remaining]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
		if len(text) == 0 {
			entry.Omitted = true
		}
	}
	entry.Text = text
	entry.Bytes = len(text)
	return entry, nil
}

// renderScope renders one examined entry; ok is false when it has nothing to
// show.
func (a RootAssembler) renderScope(key session.InstructionKey, entry session.InstructionEntry) (session.Message, InstructionManifest, bool) {
	if !entry.Unavailable && !entry.Omitted && entry.Text == "" {
		return session.Message{}, InstructionManifest{}, false
	}
	if entry.Unavailable {
		return session.NewUserMessage(unavailableNotice), InstructionManifest{
			Kind:       InstructionKind,
			Provenance: InstructionProvenanceProject,
			SourceID:   a.SourceID,
			NoticeKind: session.InstructionNoticeUnavailable,
		}, true
	}
	execDir, mapped := scopeExecutionDirectory(a.ExecPrefix, key.Directory)
	file := ""
	if mapped && entry.File != "" {
		file = path.Join(string(execDir), path.Base(string(entry.File)))
	}
	text := renderProjectInstructions(file, string(execDir), entry.Partial, entry.Omitted, entry.Text)
	row := InstructionManifest{
		Kind:        InstructionKind,
		Provenance:  InstructionProvenanceProject,
		SourceID:    a.SourceID,
		Directory:   execDir,
		File:        entry.File,
		Partial:     entry.Partial,
		Omitted:     entry.Omitted,
		HasGuidance: entry.Text != "",
	}
	return session.NewUserMessage(text), row, true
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
