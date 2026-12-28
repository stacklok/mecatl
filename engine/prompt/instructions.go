package prompt

import (
	"context"
	"math"
	"path"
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

// InstructionItem is one unfinalized item returned by an InstructionAssembler
// or ScopedInstructionDiscoverer. For project-provenance non-notice items, Body
// is raw unframed UTF-8 content; for notices and non-project items, Body is the
// contributor's rendered text under its own fence/cap.
type InstructionItem struct {
	TrustTier   session.InstructionTrustTier
	Body        string
	HasGuidance bool
	// Meta carries the item's key (SourceID, Directory, Scope), its
	// execution-relative File, Bytes, Partial, Omitted, NoticeKind, and its
	// single canonical Provenance.
	Meta session.InstructionMeta
}

// RenderedInstruction is one finalized, provider-ready instruction message
// produced by Assemble or DiscoverScopes. Meta.Provenance is its single
// provenance field.
type RenderedInstruction struct {
	Text        string
	TrustTier   session.InstructionTrustTier
	HasGuidance bool
	Meta        session.InstructionMeta
}

// InitialContextFragment converts r to a persisted turn-0 fragment.
func (r RenderedInstruction) InitialContextFragment() session.InitialContextFragment {
	return session.InitialContextFragment{
		Text:        r.Text,
		TrustTier:   r.TrustTier,
		HasGuidance: r.HasGuidance,
		Meta:        r.Meta,
	}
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

// InstructionAssembler resolves the ordered turn-0 instruction items from
// admitted sources. Project-provenance items carry raw unframed bodies; the
// finalizing Assemble frames them, enforces the project content budget, and
// syncs state, so implementations should bound reads by maxContentBytes but
// never render <project-instructions> themselves. The finalizer owns the
// Bytes, Partial, and Omitted accounting of every delivered key in state;
// assemblers write only probe state (Examined, File, Unavailable, visited
// scopes, and negative probes).
type InstructionAssembler interface {
	Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]InstructionItem, error)
}

// InstructionAdmitter decides whether persisted instruction metadata still
// belongs to an active admitted source. An empty meta.Provenance asks whether
// an active source owns meta.SourceID regardless of provenance; a non-empty
// meta.Provenance restricts admission to sources that may emit that provenance
// tier (project vs non-project).
type InstructionAdmitter interface {
	AdmitsInstruction(meta session.InstructionMeta) bool
}

// ScopedInstructionDiscoverer is implemented by an assembler whose
// contribution grows as the run touches nested target directories.
// DiscoverScopes returns only the scopes and notices newly discovered by this
// call, for append-only delivery, under the same item contract as
// InstructionAssembler.
type ScopedInstructionDiscoverer interface {
	InstructionAdmitter
	// TargetScoped reports whether later target directories can add guidance.
	TargetScoped() bool
	DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]InstructionItem, error)
}

// RunInstructionBinder is implemented by an assembler that keeps per-run
// state; BindRun returns the instance one run uses for all of its calls.
type RunInstructionBinder interface {
	BindRun() InstructionAssembler
}

// AssembleItems nil-safely delegates to a's raw Assemble without finalizing.
// Combinators use it; the engine boundary calls Assemble instead.
func AssembleItems(ctx context.Context, a InstructionAssembler, state *session.InstructionSnapshot, maxContentBytes int) ([]InstructionItem, error) {
	if a == nil {
		return nil, nil
	}
	return a.Assemble(ctx, state, limitOrDefault(maxContentBytes))
}

// DiscoverScopeItems nil-safely delegates to a's raw DiscoverScopes without
// finalizing; it is empty unless a currently has scoped discovery.
// Combinators use it; the engine boundary calls DiscoverScopes instead.
func DiscoverScopeItems(ctx context.Context, a InstructionAssembler, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]InstructionItem, error) {
	d, ok := a.(ScopedInstructionDiscoverer)
	if !ok || !d.TargetScoped() {
		return nil, nil
	}
	return d.DiscoverScopes(ctx, directories, state, limitOrDefault(maxContentBytes))
}

// Assemble runs a's turn-0 assembly and finalizes its items: project bodies
// are capped to the content budget, UTF-8 normalized, tag-neutralized, framed
// as <project-instructions>, and synced into state. Items returned alongside
// an error are finalized too. Call it once per assembly at the engine
// boundary; combinators use AssembleItems.
func Assemble(ctx context.Context, a InstructionAssembler, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error) {
	if a == nil {
		return nil, nil
	}
	limit := limitOrDefault(maxContentBytes)
	prior := priorContent(state)
	items, err := a.Assemble(ctx, state, limit)
	return finalizeInstructions(state, limit, prior, items, false), err
}

// DiscoverScopes runs a's nested discovery when a currently has scoped
// discovery and finalizes its items as Assemble does. On error it unmarks
// directories as visited so a later run retries them. Call it once per
// discovery at the engine boundary; combinators use DiscoverScopeItems.
func DiscoverScopes(ctx context.Context, a InstructionAssembler, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]RenderedInstruction, error) {
	d, ok := a.(ScopedInstructionDiscoverer)
	if !ok || !d.TargetScoped() {
		return nil, nil
	}
	limit := limitOrDefault(maxContentBytes)
	prior := priorContent(state)
	items, err := d.DiscoverScopes(ctx, directories, state, limit)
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
	return finalizeInstructions(state, limit, prior, items, true), err
}

// priorContent snapshots each state entry's content-budget usage before an
// assembler runs, so the finalizer neither double-counts a re-emitted key nor
// keeps counting an entry the assembler dropped.
func priorContent(state *session.InstructionSnapshot) map[session.InstructionKey]int {
	if state == nil || len(state.Entries) == 0 {
		return nil
	}
	prior := make(map[session.InstructionKey]int, len(state.Entries))
	for key, entry := range state.Entries {
		prior[key] = entry.ContentBytes()
	}
	return prior
}

// addBytes adds two non-negative byte counts, saturating at math.MaxInt.
func addBytes(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// finalizeInstructions is the single place project-instruction items are
// budgeted and framed. nested selects the scope default for a scope-less
// project item: its Directory when set, otherwise ".".
func finalizeInstructions(state *session.InstructionSnapshot, limit int, prior map[session.InstructionKey]int, items []InstructionItem, nested bool) []RenderedInstruction {
	used := 0
	counted := make(map[session.InstructionKey]int, len(prior))
	for key, n := range prior {
		if _, kept := state.Entries[key]; kept {
			counted[key] = n
			used = addBytes(used, n)
		}
	}
	out := make([]RenderedInstruction, 0, len(items))
	overflowed, budgetNoticed := false, false
	for _, item := range items {
		if item.Meta.IsNotice() {
			budgetNoticed = budgetNoticed || item.Meta.NoticeKind == session.InstructionNoticeContentBudget
			out = append(out, finalizeOther(item, true))
			continue
		}
		if item.Meta.Provenance != InstructionProvenanceProject {
			out = append(out, finalizeOther(item, false))
			continue
		}
		meta := item.Meta
		if meta.Scope == "" {
			meta.Scope = "."
			if nested && meta.Directory != "" {
				meta.Scope = session.ExecPath(meta.Directory)
			}
		}
		key := meta.InstructionKey
		if n, ok := counted[key]; ok && meta.SourceID != "" && used != math.MaxInt {
			used -= n
		}
		body := strings.ToValidUTF8(item.Body, "")
		if meta.Omitted {
			body = ""
		}
		remaining := max(0, limit-used)
		if len(body) > remaining {
			body = truncateUTF8(body, remaining)
			meta.Partial, overflowed = true, true
			meta.Omitted = body == ""
		}
		if body == "" && !meta.Omitted {
			continue
		}
		meta.Bytes = len(body)
		meta.Provenance = InstructionProvenanceProject
		used = addBytes(used, len(body))
		if meta.SourceID != "" {
			counted[key] = len(body)
			syncInstructionEntry(state, meta)
		}
		out = append(out, RenderedInstruction{
			Text:        renderProjectInstructions(string(meta.File), string(meta.Scope), meta.Partial, meta.Omitted, body),
			TrustTier:   session.InstructionTrustTierProject,
			HasGuidance: body != "",
			Meta:        meta,
		})
	}
	if overflowed && !budgetNoticed {
		out = append(out, RenderedInstruction{
			Text:      contentBudgetNotice,
			TrustTier: session.InstructionTrustTierUser,
			Meta:      session.InstructionMeta{NoticeKind: session.InstructionNoticeContentBudget, Provenance: InstructionProvenanceProject},
		})
	}
	return out
}

// finalizeOther passes a notice or non-project item through under its own
// fence and cap, normalizing UTF-8, provenance, and trust tier. A notice
// without a tier is harness-authored and defaults to the user tier.
func finalizeOther(item InstructionItem, notice bool) RenderedInstruction {
	meta := item.Meta
	meta.Provenance = session.NormalizeInstructionProvenance(meta.Provenance)
	tier := session.NormalizeInstructionTrustTier(item.TrustTier)
	hasGuidance := item.HasGuidance
	if notice {
		hasGuidance = false
		if tier == session.InstructionTrustTierUnknown {
			tier = session.InstructionTrustTierUser
		}
	}
	return RenderedInstruction{
		Text:        strings.ToValidUTF8(item.Body, ""),
		TrustTier:   tier,
		HasGuidance: hasGuidance,
		Meta:        meta,
	}
}

// syncInstructionEntry records meta's finalized accounting in state so
// state.Entries[key].Bytes always equals the delivered meta.Bytes.
func syncInstructionEntry(state *session.InstructionSnapshot, meta session.InstructionMeta) {
	if state == nil {
		return
	}
	if state.Entries == nil {
		state.Entries = make(map[session.InstructionKey]session.InstructionEntry)
	}
	entry := state.Entries[meta.InstructionKey]
	if entry.File == "" && meta.File != "" {
		entry.File = session.SourcePath(meta.File)
		if meta.Directory != "" {
			entry.File = session.SourcePath(path.Join(string(meta.Directory), path.Base(string(meta.File))))
		}
	}
	entry.Bytes, entry.Partial, entry.Omitted, entry.Examined = meta.Bytes, meta.Partial, meta.Omitted, true
	state.Entries[meta.InstructionKey] = entry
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

// AdmitPersistedInstruction is the top-level gate for persisted nested
// instruction messages in the conversation. It fails closed: metadata is kept
// only while a has scoped discovery and one of its sources claims it. The
// source-less global notice is kept whenever scoped discovery is active.
func AdmitPersistedInstruction(a InstructionAssembler, meta session.InstructionMeta) bool {
	d, ok := a.(ScopedInstructionDiscoverer)
	if !ok || !d.TargetScoped() {
		return false
	}
	if meta.IsNotice() && meta.SourceID == "" {
		return true
	}
	return d.AdmitsInstruction(meta)
}

// AdmitInitialInstruction is the top-level gate for persisted turn-0
// fragments. Source-less notices are kept whenever a exists. For an
// InstructionAdmitter (scoped or not), source-keyed metadata must be claimed
// by a current source and source-less project guidance is rejected; other
// source-less fragments (rules, soul, memory) are kept. A non-admitter has no
// sources, so only source-less fragments are kept.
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
	if meta.SourceID == "" {
		return meta.Provenance != InstructionProvenanceProject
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
