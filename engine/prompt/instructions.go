package prompt

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
)

// InstructionManifest identifies one emitted message without retaining its body.
type InstructionManifest struct {
	Kind, Provenance, SourceID    string
	Directory                     session.ExecPath
	File                          session.SourcePath
	Partial, Omitted, HasGuidance bool
	// NoticeKind classifies a row without guidance that reports a notice.
	NoticeKind session.InstructionNoticeKind
}

// ProjectInstructionTagPrefix is the canonical opening-tag prefix of a rendered
// project-instruction block.
const ProjectInstructionTagPrefix = "<project-instructions "

// InstructionKind labels injected instruction manifest rows, both turn-0
// guidance and mid-run nested deliveries.
const InstructionKind = "instruction"

// The InstructionProvenance* constants are the closed vocabulary of
// instruction sources. Consumers treat empty or unrecognized values as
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

// InstructionAssembler resolves the ordered ephemeral turn-0 messages from
// admitted sources. Its output is rendered once per run and never changes
// mid-run.
type InstructionAssembler interface {
	Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error)
}

// ScopedInstructionDiscoverer is implemented by an assembler whose contribution
// grows as the run touches nested target directories. DiscoverScopes returns
// only the scopes and notices newly discovered by this call, for append-only
// delivery.
type ScopedInstructionDiscoverer interface {
	// TargetScoped reports whether later target directories can add guidance.
	TargetScoped() bool
	DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error)
}

// RunInstructionBinder is implemented by an assembler that keeps per-run state;
// BindRun returns the instance one run uses for all of its calls.
type RunInstructionBinder interface {
	BindRun() InstructionAssembler
}

// InstructionAdmitter decides whether persisted instruction metadata still
// belongs to one of the assembler's current sources, returning the current
// SourceID it maps to.
type InstructionAdmitter interface {
	AdmitPersistedInstruction(meta session.InstructionMeta) (remappedSourceID string, keep bool)
}

// AssembleWithManifest nil-safely delegates to the canonical assembler method.
func AssembleWithManifest(ctx context.Context, a InstructionAssembler, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
	if a == nil {
		return nil, nil, nil
	}
	return a.Assemble(ctx, state, maxContentBytes)
}

// HasScopedDiscovery reports whether a currently discovers nested scopes.
func HasScopedDiscovery(a InstructionAssembler) bool {
	d, ok := a.(ScopedInstructionDiscoverer)
	return ok && d.TargetScoped()
}

// BindRun returns the per-run instance of a, or a itself when it keeps no run
// state.
func BindRun(a InstructionAssembler) InstructionAssembler {
	if b, ok := a.(RunInstructionBinder); ok {
		return b.BindRun()
	}
	return a
}

// DiscoverScopesWithManifest nil-safely delegates to a scoped discoverer.
func DiscoverScopesWithManifest(ctx context.Context, a InstructionAssembler, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
	d, ok := a.(ScopedInstructionDiscoverer)
	if !ok || !d.TargetScoped() {
		return nil, nil, nil
	}
	return d.DiscoverScopes(ctx, directories, state, maxContentBytes)
}

// AdmitPersistedInstruction fails closed: persisted instruction metadata is
// kept only while a has scoped discovery and one of its sources claims the
// metadata. The source-less global budget notice is kept whenever scoped
// discovery is active.
func AdmitPersistedInstruction(a InstructionAssembler, meta session.InstructionMeta) (string, bool) {
	if !HasScopedDiscovery(a) {
		return "", false
	}
	if meta.IsNotice() && meta.SourceID == "" {
		return "", true
	}
	if admitter, ok := a.(InstructionAdmitter); ok {
		return admitter.AdmitPersistedInstruction(meta)
	}
	return "", false
}

// RootAssembler reads only the selected source and its trusted source-relative
// subtree.
type RootAssembler struct {
	Source     tool.WorkspaceReader
	SourceID   string
	ExecPrefix session.SourcePath
}

// TargetScoped reports whether the assembler depends on a selected workspace
// target.
func (a RootAssembler) TargetScoped() bool { return a.Source != nil }

// AdmitPersistedInstruction admits metadata recorded for this source by exact
// SourceID match.
func (a RootAssembler) AdmitPersistedInstruction(meta session.InstructionMeta) (string, bool) {
	if a.Source == nil || a.SourceID == "" {
		return "", false
	}
	if meta.SourceID != "" && meta.SourceID == a.SourceID {
		return a.SourceID, true
	}
	return "", false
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

// Assemble resolves the starting-folder guidance (every scope whose execution
// directory is ".") while retaining the shared discovery snapshot. Nested
// scopes already in state are never rendered here; DiscoverScopes delivers
// them.
func (a RootAssembler) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
	if a.Source == nil {
		return nil, nil, nil
	}
	state, maxContentBytes, err := a.prepare(state, maxContentBytes)
	if err != nil {
		return nil, nil, err
	}
	contentSkipped, err := a.discoverScopes(ctx, []session.ExecPath{"."}, state, maxContentBytes)
	var messages []session.Message
	var rows []InstructionManifest
	for _, scope := range state.Scopes {
		if scope.SourceID != a.SourceID || scopeExecutionDirectory(a.ExecPrefix, scope.Directory) != "." {
			continue
		}
		if msg, row, ok := a.renderScope(scope); ok {
			messages, rows = append(messages, msg), append(rows, row)
		}
	}
	if err != nil {
		return messages, rows, err
	}
	if contentSkipped {
		// Notices are request-local; never retain rejected paths in the snapshot.
		messages = append(messages, session.NewUserMessage(a.contentNotice(state, maxContentBytes)))
		rows = append(rows, InstructionManifest{Kind: InstructionKind, Provenance: InstructionProvenanceProject, SourceID: a.SourceID, NoticeKind: session.InstructionNoticeContentBudget})
	}
	if state.DiscoveryExhausted {
		messages = append(messages, session.NewUserMessage(metadataNotice))
		rows = append(rows, InstructionManifest{Kind: InstructionKind, Provenance: InstructionProvenanceProject, NoticeKind: session.InstructionNoticeMetadataBudget})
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
	prevScopes, prevExhausted := len(state.Scopes), state.DiscoveryExhausted
	contentSkipped, err := a.discoverScopes(ctx, directories, state, maxContentBytes)
	var messages []session.Message
	var rows []InstructionManifest
	for _, scope := range state.Scopes[prevScopes:] {
		execDir := scopeExecutionDirectory(a.ExecPrefix, scope.Directory)
		if scope.SourceID != a.SourceID || execDir == "." {
			continue
		}
		msg, row, ok := a.renderScope(scope)
		if !ok {
			continue
		}
		msg.UserPromptProvenance = session.UserPromptProvenanceHarness
		meta := session.InstructionMeta{SourceID: a.SourceID, Directory: scope.Directory, Scope: execDir, Provenance: InstructionProvenanceProject}
		if scope.Unavailable {
			meta.NoticeKind = session.InstructionNoticeUnavailable
		} else {
			meta.File = session.ExecPath(path.Join(string(execDir), path.Base(string(scope.File))))
			meta.Bytes, meta.Partial, meta.Omitted = len(scope.Text), scope.Partial, scope.Omitted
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
		msg.Instruction = &session.InstructionMeta{SourceID: a.SourceID, NoticeKind: session.InstructionNoticeContentBudget, Provenance: InstructionProvenanceProject}
		messages = append(messages, msg)
		rows = append(rows, InstructionManifest{Kind: InstructionKind, Provenance: InstructionProvenanceProject, SourceID: a.SourceID, NoticeKind: session.InstructionNoticeContentBudget})
	}
	if state.DiscoveryExhausted && !prevExhausted {
		messages = append(messages, globalNotice(metadataNotice, session.InstructionNoticeMetadataBudget, true))
		rows = append(rows, InstructionManifest{Kind: InstructionKind, Provenance: InstructionProvenanceProject, NoticeKind: session.InstructionNoticeMetadataBudget})
	}
	return messages, rows, nil
}

const (
	unavailableNotice       = "Project instructions: selected guidance unavailable; ordinary tools remain available."
	omittedNoticePrefix     = "Project instructions: further scopes omitted"
	metadataNotice          = omittedNoticePrefix + " (metadata budget exhausted)."
	instructionBudgetNotice = omittedNoticePrefix + " (instruction budget exhausted)."
	contentBudgetNotice     = omittedNoticePrefix + " (content budget exhausted)."
)

func (a RootAssembler) contentNotice(state *session.InstructionSnapshot, maxContentBytes int) string {
	if len(a.SourceID)+len("content")+1 > maxContentBytes-state.MetadataBytes() {
		return instructionBudgetNotice
	}
	return contentBudgetNotice
}

// globalNotice builds a source-less notice; persisted marks a mid-run delivery.
func globalNotice(text string, kind session.InstructionNoticeKind, persisted bool) session.Message {
	msg := session.NewUserMessage(text)
	if persisted {
		msg.UserPromptProvenance = session.UserPromptProvenanceHarness
		msg.Instruction = &session.InstructionMeta{NoticeKind: kind}
	}
	return msg
}

func (a RootAssembler) discoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) (bool, error) {
	knownDirs := make(map[session.ExecPath]bool, len(state.Directories))
	for _, dir := range state.Directories {
		knownDirs[dir] = true
	}
	usedContent := 0
	knownScopes := make(map[session.SourcePath]bool, len(state.Scopes))
	for _, scope := range state.Scopes {
		if scope.SourceID == a.SourceID {
			knownScopes[scope.Directory] = true
		}
		usedContent += scope.ContentBytes()
	}
	contentSkipped := false
	for _, target := range directories {
		if !validInstructionDirectory(string(target)) {
			continue
		}
		target = session.ExecPath(path.Clean(string(target)))
		if !knownDirs[target] && !state.DiscoveryExhausted {
			if len(target)+1 > maxContentBytes-state.MetadataBytes() {
				state.DiscoveryExhausted = true
			} else {
				state.Directories = append(state.Directories, target)
				knownDirs[target] = true
			}
		}
		if state.DiscoveryExhausted {
			break
		}
		chainTarget := path.Join(string(a.ExecPrefix), string(target))
		dir, rest := session.SourcePath("."), chainTarget
		for {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if !knownScopes[dir] {
				if usedContent >= maxContentBytes {
					contentSkipped = true
					break
				}
				reserve := len(a.SourceID) + len(dir) + len(path.Join(string(dir), "CLAUDE.md")) + 1
				if reserve > maxContentBytes-state.MetadataBytes() {
					state.DiscoveryExhausted = true
					break
				}
				scope, err := a.readScope(ctx, dir, maxContentBytes-usedContent)
				state.Scopes = append(state.Scopes, scope)
				if err != nil {
					return false, err
				}
				usedContent += scope.ContentBytes()
				knownScopes[dir] = true
			}
			if rest == "." || rest == "" {
				break
			}
			part, remaining, _ := strings.Cut(rest, "/")
			dir = session.SourcePath(path.Join(string(dir), part))
			rest = remaining
		}
		if state.DiscoveryExhausted {
			break
		}
	}
	return contentSkipped, nil
}

func (a RootAssembler) readScope(ctx context.Context, dir session.SourcePath, remaining int) (session.InstructionScope, error) {
	found, file, text, err := readInstructionScope(ctx, a.Source, dir)
	scope := session.InstructionScope{SourceID: a.SourceID, Directory: dir, File: file, Examined: true}
	if err != nil {
		scope.Unavailable = true
		return scope, err
	}
	if !found {
		return scope, nil
	}
	text = strings.ToValidUTF8(text, "")
	if len(text) > remaining {
		scope.Partial = true
		text = text[:remaining]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
		if len(text) == 0 {
			scope.Omitted = true
		}
	}
	scope.Text = text
	scope.Bytes = len(text)
	return scope, nil
}

// renderScope renders one examined scope; ok is false when it has nothing to
// show.
func (a RootAssembler) renderScope(scope session.InstructionScope) (session.Message, InstructionManifest, bool) {
	if !scope.Unavailable && !scope.Omitted && scope.Text == "" {
		return session.Message{}, InstructionManifest{}, false
	}
	if scope.Unavailable {
		return session.NewUserMessage(unavailableNotice), InstructionManifest{Kind: InstructionKind, Provenance: InstructionProvenanceProject, SourceID: a.SourceID, NoticeKind: session.InstructionNoticeUnavailable}, true
	}
	execDir := scopeExecutionDirectory(a.ExecPrefix, scope.Directory)
	text := renderProjectInstructions(path.Join(string(execDir), path.Base(string(scope.File))), string(execDir), scope.Partial, scope.Omitted, scope.Text)
	row := InstructionManifest{Kind: InstructionKind, Provenance: InstructionProvenanceProject, SourceID: a.SourceID, Directory: execDir, File: scope.File, Partial: scope.Partial, Omitted: scope.Omitted, HasGuidance: scope.Text != ""}
	return session.NewUserMessage(text), row, true
}

// renderProjectInstructions frames one instruction file as a standalone
// <project-instructions> block. Attributes are quoted and tag-free, and any
// project-instructions tag inside the body is neutralized so the body can
// neither close the block nor forge a new one.
func renderProjectInstructions(file, scope string, partial, omitted bool, body string) string {
	var b strings.Builder
	b.WriteString(ProjectInstructionTagPrefix)
	b.WriteString("path=" + quoteInstructionAttr(file) + " scope=" + quoteInstructionAttr(scope))
	if partial {
		b.WriteString(` truncated="true"`)
	}
	if omitted {
		b.WriteString(` omitted="true"`)
	}
	b.WriteString(">")
	if body != "" {
		b.WriteString("\n")
		b.WriteString(neutralizeInstructionTags(body))
		if !strings.HasSuffix(body, "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString("</project-instructions>")
	return b.String()
}

var instructionAttrReplacer = strings.NewReplacer("<", `\u003c`, ">", `\u003e`)

// quoteInstructionAttr Go-quotes v (escaping quotes, backslashes, and control
// or format characters) and escapes angle brackets so it cannot open or close
// a tag.
func quoteInstructionAttr(v string) string {
	return instructionAttrReplacer.Replace(strconv.Quote(v))
}

// neutralizeInstructionTags escapes the "<" of every opening or closing
// project-instructions tag in s, wherever it appears. Matching is
// case-insensitive and skips whitespace (every line-break form included) and
// format/control characters between "<", "/", and each letter of the tag name,
// so stripping those characters from the result cannot reassemble a tag. Prose
// mentioning project-instructions without a preceding "<" is untouched.
func neutralizeInstructionTags(s string) string {
	var b strings.Builder
	last := 0
	for i := strings.IndexByte(s, '<'); i >= 0; {
		if isInstructionTagRest(s[i+1:]) {
			b.WriteString(s[last:i])
			b.WriteString("&lt;")
			last = i + 1
		}
		next := strings.IndexByte(s[i+1:], '<')
		if next < 0 {
			break
		}
		i += 1 + next
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func isInstructionTagRest(rest string) bool {
	rest = skipTagIgnorable(rest)
	rest = strings.TrimPrefix(rest, "/")
	for _, want := range "project-instructions" {
		rest = skipTagIgnorable(rest)
		r, size := utf8.DecodeRuneInString(rest)
		if size == 0 || unicode.ToLower(r) != want {
			return false
		}
		rest = rest[size:]
	}
	return true
}

func skipTagIgnorable(s string) string {
	return strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Cc, r)
	})
}

func scopeExecutionDirectory(prefix, directory session.SourcePath) session.ExecPath {
	if prefix == "." {
		return session.ExecPath(directory)
	}
	if strings.HasPrefix(string(directory), string(prefix)+"/") {
		return session.ExecPath(strings.TrimPrefix(string(directory), string(prefix)+"/"))
	}
	return "."
}

func validInstructionDirectory(dir string) bool {
	return dir != "" && dir != ".." && !strings.HasPrefix(dir, "../") && !strings.HasPrefix(dir, "/") && !strings.Contains(dir, "\\") && path.Clean(dir) == dir
}

func manifestFor(messages []session.Message, provenance string) []InstructionManifest {
	rows := make([]InstructionManifest, len(messages))
	for i := range rows {
		rows[i] = InstructionManifest{Kind: InstructionKind, Provenance: provenance, HasGuidance: true}
	}
	return rows
}

// MultiAssembler preserves contributor order while sharing the one snapshot budget.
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

// AdmitPersistedInstruction admits metadata claimed by the first scoped
// contributor.
func (m MultiAssembler) AdmitPersistedInstruction(meta session.InstructionMeta) (string, bool) {
	for _, child := range m.Assemblers {
		if remapped, ok := AdmitPersistedInstruction(child, meta); ok {
			return remapped, true
		}
	}
	return "", false
}

// Assemble combines each contributor's messages and manifests within one
// snapshot budget.
func (m MultiAssembler) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
	return m.combine(state, maxContentBytes, false, func(a InstructionAssembler, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error) {
		return AssembleWithManifest(ctx, a, state, maxContentBytes)
	})
}

// DiscoverScopes combines each contributor's newly discovered scopes within one
// snapshot budget.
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
		noticeRows = []InstructionManifest{{Kind: InstructionKind, Provenance: InstructionProvenanceProject, NoticeKind: session.InstructionNoticeContentBudget}}
	}
	return append(kept, notices...), append(keptRows, noticeRows...), firstErr
}
