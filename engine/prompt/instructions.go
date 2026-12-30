package prompt

import (
	"context"
	"errors"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/session"
)

// DefaultProjectInstructionMaxBytes is the project-instruction content budget
// used when a caller passes a non-positive limit.
const DefaultProjectInstructionMaxBytes = 65536

// limitOrDefault returns n, or DefaultProjectInstructionMaxBytes when n is not
// positive.
func limitOrDefault(n int) int {
	if n <= 0 {
		return DefaultProjectInstructionMaxBytes
	}
	return n
}

// RenderedInstruction is one provider-ready instruction message produced by an
// InstructionAssembler or ScopedInstructionDiscoverer. Each assembler owns its
// own fencing and framing; non-notice project-provenance items must be framed
// as <project-instructions ...>...</project-instructions>.
type RenderedInstruction struct {
	Text string
	Meta session.InstructionMeta
}

// HasGuidance reports whether r carries guidance; see
// session.InitialContextFragment.HasGuidance.
func (r RenderedInstruction) HasGuidance() bool {
	return !r.Meta.IsNotice() && !r.Meta.Omitted && r.Text != ""
}

// InitialContextFragment converts r to a persisted turn-0 fragment.
func (r RenderedInstruction) InitialContextFragment() session.InitialContextFragment {
	return session.InitialContextFragment{Text: r.Text, Meta: r.Meta}
}

// Message converts r to a persisted harness-delivered nested instruction
// message, the shape Session.RecordHarnessInstruction records.
func (r RenderedInstruction) Message() session.Message {
	msg := session.NewUserMessage(r.Text)
	msg.UserPromptProvenance = session.UserPromptProvenanceHarness
	meta := r.Meta
	msg.Instruction = &meta
	return msg
}

// ProjectInstructionTagPrefix is the canonical opening-tag prefix of a
// rendered project-instruction block.
const ProjectInstructionTagPrefix = "<project-instructions "

const projectInstructionCloseTag = "</project-instructions>"

var errUnframedProjectInstruction = errors.New("project instruction must be framed as <project-instructions>")

// InstructionKind labels injected instruction components in the request prompt
// manifest, both turn-0 guidance and mid-run nested deliveries.
const InstructionKind = "instruction"

// The InstructionProvenance* constants re-export the session vocabulary of
// instruction sources; see session.InstructionProvenanceProject.
const (
	InstructionProvenanceProject   = session.InstructionProvenanceProject
	InstructionProvenanceSoul      = session.InstructionProvenanceSoul
	InstructionProvenanceMemory    = session.InstructionProvenanceMemory
	InstructionProvenanceRules     = session.InstructionProvenanceRules
	InstructionProvenanceUserModel = session.InstructionProvenanceUserModel
	InstructionProvenanceCustom    = session.InstructionProvenanceCustom
	InstructionProvenanceUnknown   = session.InstructionProvenanceUnknown
)

const (
	unavailableNotice       = "Project instructions: selected guidance unavailable; ordinary tools remain available."
	omittedNoticePrefix     = "Project instructions: further scopes omitted"
	metadataNotice          = omittedNoticePrefix + " (metadata budget exhausted)."
	instructionBudgetNotice = omittedNoticePrefix + " (instruction budget exhausted)."
	contentBudgetNotice     = omittedNoticePrefix + " (content budget exhausted)."
)

// InstructionAssembler resolves the ordered turn-0 instruction messages from
// admitted sources. Each implementation owns its own fencing, content-budget
// enforcement, and discovery-snapshot accounting.
type InstructionAssembler interface {
	AssembleInitial(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error)
}

// InstructionAdmitter decides whether persisted instruction metadata still
// belongs to an active admitted source. For source-keyed metadata
// (meta.SourceID != ""), an empty meta.Provenance asks whether an active source
// owns meta.SourceID regardless of provenance, while a non-empty meta.Provenance
// restricts admission to sources that may emit that provenance tier. Built-in
// source-less assemblers claim their own fragments by provenance and trust tier;
// see AdmitInitialInstruction for the gate.
type InstructionAdmitter interface {
	AdmitsInstruction(meta session.InstructionMeta) bool
}

// ScopedInstructionDiscoverer is implemented by an assembler whose
// contribution grows as the run touches nested target directories.
// DiscoverScopes returns only the scopes and notices newly discovered by this
// call, for append-only delivery.
type ScopedInstructionDiscoverer interface {
	InstructionAdmitter
	// TargetScoped reports whether later target directories can add guidance.
	TargetScoped() bool
	DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error)
}

// RunInstructionBinder is implemented by an assembler that keeps per-run
// state; BindRun returns the instance one run uses for all of its calls.
type RunInstructionBinder interface {
	BindRun() InstructionAssembler
}

// AssembleInitial nil-safely runs a's turn-0 assembly with a positive content
// limit, normalizes returned items (UTF-8, provenance, trust tier) without
// re-framing, and fails closed if any non-notice project-provenance item is not
// framed as <project-instructions ...>...</project-instructions>.
func AssembleInitial(ctx context.Context, a InstructionAssembler, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error) {
	if a == nil {
		return nil, nil
	}
	items, err := a.AssembleInitial(ctx, state, limitOrDefault(maxContentBytes))
	normalized, vErr := normalizeRendered(items)
	if vErr != nil {
		return nil, vErr
	}
	return normalized, err
}

// DiscoverScopes nil-safely runs a's nested discovery when a currently has
// scoped discovery, normalizes returned items without re-framing, and fails
// closed on unframed non-notice project-provenance items. On error it unmarks
// directories as visited so a later run retries them.
func DiscoverScopes(ctx context.Context, a InstructionAssembler, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error) {
	d, ok := a.(ScopedInstructionDiscoverer)
	if !ok || !d.TargetScoped() {
		return nil, nil
	}
	items, err := d.DiscoverScopes(ctx, directories, state, limitOrDefault(maxContentBytes))
	normalized, vErr := normalizeRendered(items)
	if vErr != nil {
		err = vErr
		normalized = nil
	}
	if err != nil && state != nil {
		// Unavailable entries are transient and never persisted; a target left
		// visited would never be re-walked, so a later run could not retry it.
		for _, dir := range directories {
			delete(state.VisitedScopes, dir)
			if clean := session.ExecPath(path.Clean(string(dir))); clean != dir {
				delete(state.VisitedScopes, clean)
			}
		}
	}
	return normalized, err
}

// normalizeRendered enforces valid UTF-8, canonical provenance, canonical trust
// tiers, and <project-instructions> framing on non-notice project items without
// altering their framing or mutating the caller's slice. A notice without a
// tier is harness-authored and defaults to the user tier.
func normalizeRendered(items []RenderedInstruction) ([]RenderedInstruction, error) {
	var out []RenderedInstruction
	for i, item := range items {
		text := strings.ToValidUTF8(item.Text, "")
		prov := session.NormalizeInstructionProvenance(item.Meta.Provenance)
		if !item.Meta.IsNotice() && prov == InstructionProvenanceProject &&
			(!strings.HasPrefix(text, ProjectInstructionTagPrefix) || !strings.HasSuffix(text, projectInstructionCloseTag)) {
			return nil, errUnframedProjectInstruction
		}
		tier := session.NormalizeInstructionTrustTier(item.Meta.TrustTier)
		if item.Meta.IsNotice() && tier == session.InstructionTrustTierUnknown {
			tier = session.InstructionTrustTierUser
		}
		if text == item.Text && prov == item.Meta.Provenance && tier == item.Meta.TrustTier {
			continue
		}
		if out == nil {
			out = slices.Clone(items)
		}
		out[i].Text = text
		out[i].Meta.Provenance = prov
		out[i].Meta.TrustTier = tier
	}
	if out != nil {
		return out, nil
	}
	return items, nil
}

// addBytes adds two non-negative byte counts, saturating at math.MaxInt.
func addBytes(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// truncateUTF8 returns the longest valid UTF-8 prefix of s of at most n bytes.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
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

// AdmitInstructionSource is the scope-neutral source check combinators
// delegate to: it asks an InstructionAdmitter whether one of its current
// sources claims meta, regardless of TargetScoped or meta.Scope. Assemblers
// that are not admitters claim nothing.
func AdmitInstructionSource(a InstructionAssembler, meta session.InstructionMeta) bool {
	d, ok := a.(InstructionAdmitter)
	return ok && d.AdmitsInstruction(meta)
}

// AdmitNestedInstruction is the top-level gate for persisted nested
// instruction messages in the conversation. It fails closed: metadata is kept
// only while a has scoped discovery and one of its sources claims it. The
// source-less global notice is kept whenever scoped discovery is active.
func AdmitNestedInstruction(a InstructionAssembler, meta session.InstructionMeta) bool {
	d, ok := a.(ScopedInstructionDiscoverer)
	if !ok || !d.TargetScoped() {
		return false
	}
	if meta.IsNotice() && meta.SourceID == "" {
		return true
	}
	if meta.SourceID == "" {
		return false
	}
	return d.AdmitsInstruction(meta)
}

// claimsSourceLess reports whether meta describes a source-less turn-0 fragment
// with the given provenance and trust tier.
func claimsSourceLess(meta session.InstructionMeta, provenance string, tier session.InstructionTrustTier) bool {
	return meta.SourceID == "" && meta.Scope == "" && meta.Provenance == provenance && meta.TrustTier == tier
}

// isUnclaimedSourceLessProvenance reports whether provenance is custom or
// unknown, the only source-less provenances kept unclaimed by an
// InstructionAdmitter. All other provenances fail closed and must be claimed.
func isUnclaimedSourceLessProvenance(provenance string) bool {
	switch provenance {
	case "", InstructionProvenanceCustom, InstructionProvenanceUnknown:
		return true
	}
	return false
}

// AdmitInitialInstruction is the top-level gate for persisted turn-0
// fragments. Source-less notices are kept whenever a exists. For an
// InstructionAdmitter (scoped or not), sourced metadata and every provenance
// other than custom/unknown must be claimed by a current source, while custom
// or unknown source-less fragments are kept. A non-admitter has no sources, so
// only source-less fragments are kept.
func AdmitInitialInstruction(a InstructionAssembler, meta session.InstructionMeta) bool {
	if a == nil {
		return false
	}
	if meta.IsNotice() && meta.SourceID == "" {
		return true
	}
	if _, ok := a.(InstructionAdmitter); !ok {
		return meta.SourceID == ""
	}
	if meta.SourceID == "" && isUnclaimedSourceLessProvenance(meta.Provenance) {
		return true
	}
	return AdmitInstructionSource(a, meta)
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
	b.WriteString(projectInstructionCloseTag)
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
