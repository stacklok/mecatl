package prompt

import (
	"context"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/session"
)

// InstructionManifest identifies one emitted message without retaining its
// body.
type InstructionManifest struct {
	Kind, Provenance, SourceID    string
	Directory                     session.ExecPath
	File                          session.SourcePath
	Partial, Omitted, HasGuidance bool
	// NoticeKind classifies a row without guidance that reports a notice.
	NoticeKind session.InstructionNoticeKind
}

// ProjectInstructionTagPrefix is the canonical opening-tag prefix of a
// rendered project-instruction block.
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

const (
	unavailableNotice       = "Project instructions: selected guidance unavailable; ordinary tools remain available."
	omittedNoticePrefix     = "Project instructions: further scopes omitted"
	metadataNotice          = omittedNoticePrefix + " (metadata budget exhausted)."
	instructionBudgetNotice = omittedNoticePrefix + " (instruction budget exhausted)."
	contentBudgetNotice     = omittedNoticePrefix + " (content budget exhausted)."
)

// InstructionAssembler resolves the ordered ephemeral turn-0 messages from
// admitted sources. Its output is rendered once per run and never changes
// mid-run. Implementations must emit valid UTF-8 and enforce maxContentBytes
// (defaulting when <= 0) across project-instruction content, reporting any
// truncation or omission in InstructionManifest and state.
type InstructionAssembler interface {
	Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error)
}

// ScopedInstructionDiscoverer is implemented by an assembler whose
// contribution grows as the run touches nested target directories.
// DiscoverScopes returns only the scopes and notices newly discovered by this
// call, for append-only delivery. Implementations must emit valid UTF-8 and
// enforce maxContentBytes (defaulting when <= 0) across state and newly
// discovered project-instruction content, reporting truncation or omission in
// InstructionMeta, InstructionManifest, and state.
type ScopedInstructionDiscoverer interface {
	// TargetScoped reports whether later target directories can add guidance.
	TargetScoped() bool
	DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]session.Message, []InstructionManifest, error)
}

// RunInstructionBinder is implemented by an assembler that keeps per-run
// state; BindRun returns the instance one run uses for all of its calls.
type RunInstructionBinder interface {
	BindRun() InstructionAssembler
}

// InstructionAdmitter decides whether persisted instruction metadata still
// belongs to one of the assembler's current sources.
type InstructionAdmitter interface {
	AdmitPersistedInstruction(meta session.InstructionMeta) bool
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
func AdmitPersistedInstruction(a InstructionAssembler, meta session.InstructionMeta) bool {
	if !HasScopedDiscovery(a) {
		return false
	}
	if meta.IsNotice() && meta.SourceID == "" {
		return true
	}
	if admitter, ok := a.(InstructionAdmitter); ok {
		return admitter.AdmitPersistedInstruction(meta)
	}
	return false
}

// globalNotice builds a source-less notice; persisted marks a mid-run
// delivery.
func globalNotice(text string, kind session.InstructionNoticeKind, persisted bool) session.Message {
	msg := session.NewUserMessage(text)
	if persisted {
		msg.UserPromptProvenance = session.UserPromptProvenanceHarness
		msg.Instruction = &session.InstructionMeta{NoticeKind: kind}
	}
	return msg
}

func manifestFor(messages []session.Message, provenance string) []InstructionManifest {
	rows := make([]InstructionManifest, len(messages))
	for i := range rows {
		rows[i] = InstructionManifest{Kind: InstructionKind, Provenance: provenance, HasGuidance: true}
	}
	return rows
}

// renderProjectInstructions frames one instruction block as a standalone
// <project-instructions> element. path="..." is emitted only when file is
// non-empty (mapped to a file inside the execution workspace); scope="..." is
// always emitted. Attributes are quoted and tag-free, and any
// project-instructions tag inside the body is neutralized so the body can
// neither close the block nor forge a new one.
func renderProjectInstructions(file, scope string, partial, omitted bool, body string) string {
	var b strings.Builder
	b.WriteString(ProjectInstructionTagPrefix)
	if file != "" {
		b.WriteString("path=" + quoteInstructionAttr(file) + " ")
	}
	b.WriteString("scope=" + quoteInstructionAttr(scope))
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
