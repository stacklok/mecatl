package ui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/modeldisplay"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
	"github.com/stacklok/mecatl/cmd/mecatui/ui/internal/bounded"
)

// effort.go is the /effort picker — a tiny SELECTING overlay (cursor + enter) for
// the reasoning-effort tier. Enter on a tier applies DIRECTLY via a
// FORK-RESUME: the server forks the session's conversation onto a peer
// session at the new effort, so the transcript SURVIVES — no confirm step (the
// switch is non-destructive, so it is never a teardown warning), no wipe. It is
// much simpler than /models: a FIXED enum, no filter; the only RPC is the fork
// itself. Like /models it renders purely from client state (no proto in ui) and is
// idle-only / esc-dismissable.
//
// # Vocab + the default and auto tokens
//
// The neutral picker enum (in order) is default, auto, low, medium, high, xhigh,
// max. "default" maps to "" (unset) and clears any session/saved effort override
// so operator/alias/slot configuration (models.default, models.slots.plan)
// applies again. "auto" sends the explicit "auto" token, pinning the provider
// default even when an alias or slot configures an effort. effortLabel maps the
// empty (unset) value to "default" for display. The LIVE display reads
// m.resolvedSessionModel.ReasoningEffort (the level the server applies), so the
// picker only ever sends the operator's REQUEST.
//
// # Per-model levels
//
// When the server reports per-model effort levels (Capabilities.ModelEffortLevels),
// the picker offers default and auto plus the levels the session's model accepts,
// and says why when that is fewer than all five (effortChoicesFor). Without the
// feature it offers every tier. When the loaded inventory doesn't know the
// model's levels, opening the picker lists models again (a gateway can list them
// only on demand), and the rows follow the answer.

// effortDefault is the picker label for the unset (server/alias/slot default)
// selection, which maps to "" on the wire and in persisted state.
// effortAuto is the picker label for the provider-default tier, sent as the
// explicit "auto" token.
const (
	effortDefault = "default"
	effortAuto    = modeldisplay.EffortAuto
)

const (
	effortMaxOuterWidth  = 128
	effortRowGutterWidth = 3
	effortWarning        = "this model has no reasoning support — a tier will be ignored"
	effortNoLevels       = "This model has no effort levels"
	effortUnknownLevels  = "This model's effort levels are unknown; the provider may refuse a level"
)

// effortTiers is the neutral reasoning-effort vocabulary in picker order.
// "default" clears the override ("" -> inherit server/alias/slot config), "auto"
// pins the provider default, and the rest are the concrete tiers the server
// understands. FIXED order, locked by a test so the picker layout is stable.
//
// AUTHORITY: the canonical neutral vocabulary lives in composition —
// internal/app/reasoning_effort.go (validReasoningEfforts / NormalizeReasoningEffort).
// This list is the TUI's display copy (the ui imports no engine/internal package); it
// must stay in sync with that set. The server normalises/clamps whatever the picker
// sends, so a drift here degrades gracefully (an unknown token falls back to the
// operator default),
// but keep the two aligned.
var effortTiers = []string{effortDefault, effortAuto, "low", "medium", "high", "xhigh", "max"}

// effortChoices is what the picker offers for the session's model: the tiers, in
// order with auto first, and an optional explanation shown under them.
type effortChoices struct {
	tiers   []string
	note    string
	warning bool // render note as a warning rather than muted text
}

// effortState owns the picker for one open lifetime; session effects stay on Model.
type effortState struct {
	deps          surfaceDeps
	list          bounded.List
	choices       effortChoices
	currentModel  client.ResolvedModel
	inheritedTier string // non-empty when the effective concrete tier comes from server/alias config rather than a session override
	intent        surfaceIntent
	compact       bool   // view cache: refreshed from every Render offer
	offer         [2]int // view cache: last Render geometry, for selection reveal on resize
	hitTargets    map[HitID]effortHit
}

type effortHit struct {
	tier         string
	apply, close bool
}

type effortSelectIntent struct{ effort string }

func (effortSelectIntent) isSurfaceIntent() {}

func (s *effortState) takeSurfaceIntent() surfaceIntent {
	intent := s.intent
	s.intent = nil
	return intent
}

func (s *effortState) titleModelSuffix(avail int) string {
	const sep = " · "
	if avail > 0 {
		budget := avail - ansi.StringWidth(sep)
		if budget < 2 {
			return ""
		}
		if elided := elideResolvedTuple(s.currentModel, budget); elided != "" {
			return sep + elided
		}
		return ""
	}
	if tuple := resolvedTuple(s.currentModel); tuple != "" {
		return sep + tuple
	}
	return ""
}

func (s *effortState) modalMaxOuterWidth() int {
	frame := s.deps.theme.Style("askCard").GetHorizontalFrameSize()
	width := ansi.StringWidth("Reasoning effort" + s.titleModelSuffix(0))
	for _, tier := range s.choices.tiers {
		width = max(width, effortRowGutterWidth+ansi.StringWidth(effortRowText(tier)))
	}
	if s.inheritedTier != "" {
		width = max(width, effortRowGutterWidth+ansi.StringWidth(s.inheritedTier+"  (server/alias)"))
	}
	for _, line := range s.footerLines(effortMaxOuterWidth - frame) {
		width = max(width, ansi.StringWidth(line))
	}
	width = max(width, ansi.StringWidth(s.choices.note))
	return min(effortMaxOuterWidth, width+frame)
}
func (s *effortState) modalFrame() bool { return !s.compact }
func (s *effortState) Close()           { s.intent, s.hitTargets = nil, nil }

func (s *effortState) HandleMsg(msg tea.Msg) (tea.Cmd, bool, bool) {
	hit, ok := msg.(surfaceHitMsg)
	if !ok {
		return nil, false, false
	}
	target, current := s.hitTargets[hit.ID]
	s.hitTargets = nil
	if !current || s.compact {
		return nil, true, false
	}
	if target.close {
		return nil, true, true
	}
	if target.apply {
		if target.tier == s.list.CursorID() {
			s.apply()
		}
	} else {
		s.list.SelectID(target.tier)
	}
	return nil, true, false
}

func (s *effortState) apply() {
	if !s.compact && s.list.Valid() && s.deps.keys.Choose.Enabled() {
		s.intent = effortSelectIntent{effort: effortWireValue(s.list.CursorID())}
	}
}

func (s *effortState) HandleKey(msg tea.KeyPressMsg) (tea.Cmd, bool, bool) {
	if key.Matches(msg, s.deps.keys.Close) {
		return nil, true, true
	}
	if s.compact || !s.list.Valid() {
		return nil, true, false
	}
	if move, ok := boundedNavigationMove(msg, s.deps.keys); ok {
		s.list.Move(move)
	} else if key.Matches(msg, s.deps.keys.Choose) {
		s.apply()
	}
	return nil, true, false
}

func (s *effortState) HandleWheel(msg tea.MouseWheelMsg) (tea.Cmd, bool) {
	if !s.compact && s.list.Valid() {
		if move, ok := boundedWheelMove(msg); ok {
			s.list.Scroll(move)
		}
	}
	return nil, true
}

// effortWireValue converts a picker row ID into the wire/selection effort token:
// "default" maps to "" (unset: inherit server/alias/slot config), while "auto"
// and concrete tiers pass through verbatim.
func effortWireValue(tier string) string {
	if tier == effortDefault {
		return ""
	}
	return tier
}

// pickerEffortLabel maps a picker/selection effort value to its row label: the
// empty (unset) value displays as "default" (inherit server/alias config),
// every other value is itself. Distinct from modeldisplay.EffortLabel, which
// formats a live resolved session (where empty means "auto").
func pickerEffortLabel(value string) string {
	if value == "" {
		return effortDefault
	}
	return value
}

// currentEffortOverride returns the session's authoritative explicit reasoning-
// effort override ("" for unset/default, "auto", or a concrete tier), preferring
// server-reported overrides under session_model_reset and ignoring stale
// workspace picks on adopted sessions.
func (m Model) currentEffortOverride() string {
	if overrides, ok := m.serverReportedOverrides(); ok {
		return overrides.ReasoningEffort
	}
	if !m.sessionSelectionAdopted {
		return m.createModelSelection.ReasoningEffort
	}
	return ""
}

// pickerInitialEffort returns the effort wire value to seed in /models so the
// preview and step-down match what an untouched model switch will preserve. On
// servers advertising session_model_reset it uses currentEffortOverride; on
// older servers without session_model_reset it delegates directly to
// preservedEffortForModelSwitch so preview and commit never disagree.
func (m Model) pickerInitialEffort() string {
	if m.caps.SessionModelReset {
		return m.currentEffortOverride()
	}
	return m.preservedEffortForModelSwitch(m.resolvedSessionModel, false)
}

// currentEffortTier returns the picker row ID to mark as current: the server's
// effective concrete tier when non-empty, "auto" when explicitly pinned to
// provider default (from the server's OverrideReasoningEffort when advertised,
// falling back to m.createModelSelection on older servers), and "default"
// otherwise.
func (m Model) currentEffortTier() string {
	if m.resolvedSessionModel.ReasoningEffort != "" {
		return pickerEffortLabel(m.resolvedSessionModel.ReasoningEffort)
	}
	if m.currentEffortOverride() == effortAuto {
		return effortAuto
	}
	return effortDefault
}

// openEffort opens the picker, positioning the cursor on the CURRENT effective effort
// (resolved by the server, m.resolvedSessionModel.ReasoningEffort) so the current tier is
// pre-selected. Only callable while idle and when model selection is available (the
// effort is a per-session server setting that only matters with a selectable model);
// returns the model unchanged otherwise. Unlike /models it lists models only when
// the loaded inventory doesn't know the session's model's effort levels.
func (m Model) openEffort() (tea.Model, tea.Cmd) {
	if m.phase != phaseIdle || !m.caps.ModelSelection {
		return m, nil
	}
	s := &effortState{deps: (&m).surfaceDeps(), compact: true}
	m.fillEffortChoices(s)
	m.modal = s
	m.prompt.Blur()
	if m.caps.ModelEffortLevels && m.deps.Models != nil {
		if info, found := m.currentModelInfo(); !found || !info.EffortLevelsKnown {
			m.modelCatalogRequestToken++
			return m, client.ListModelsCmd(m.deps.Ctx, m.deps.Models, m.modelCatalogRequestToken)
		}
	}
	return m, nil
}

// refreshOpenEffort refills an open picker's rows after the model inventory
// changes.
func (m Model) refreshOpenEffort() {
	if s, ok := m.modal.(*effortState); ok {
		m.fillEffortChoices(s)
	}
}

// fillEffortChoices sets the picker's rows to what the session's model accepts,
// keeping the cursor on its tier when that is still offered and otherwise placing
// it on the current effort.
func (m Model) fillEffortChoices(s *effortState) {
	cursor := s.list.CursorID()
	s.currentModel = m.resolvedSessionModel
	s.choices = m.effortChoicesFor()
	current := m.currentEffortTier()
	s.inheritedTier = ""
	effortInherited := !m.sessionSelectionAdopted && m.createModelSelection.ReasoningEffort == ""
	if overrides, ok := m.serverReportedOverrides(); ok {
		effortInherited = overrides.ReasoningEffort == ""
	}
	if effortInherited && m.resolvedSessionModel.ReasoningEffort != "" {
		s.inheritedTier = current
	}
	items := make([]bounded.ListItem, len(s.choices.tiers))
	for i, tier := range s.choices.tiers {
		text := effortRowText(tier)
		if tier == s.inheritedTier && tier != effortDefault && tier != effortAuto {
			text = tier + "  (server/alias)"
		}
		items[i] = bounded.ListItem{ID: tier, Text: text}
		if tier == current {
			items[i].StatusCells[0] = "●"
		}
	}
	s.list.SetItems(items)
	if cursor != "" && s.list.SelectID(cursor) {
		return
	}
	s.list.SetCursor(effortCursorFor(s.choices.tiers, current))
}

// effortCursorFor returns the index of the tier whose label matches the current
// effort value, or 0 (default) when none matches (an unknown/unset effort lands
// on default, the safe default).
func effortCursorFor(tiers []string, current string) int {
	want := pickerEffortLabel(current)
	for i, tier := range tiers {
		if tier == want {
			return i
		}
	}
	return 0
}

// effortChoicesFor decides what the picker offers for the session's model. With
// per-model levels it offers auto plus the levels the model accepts: a model known
// to take none offers auto alone and says so, a model whose levels are unknown
// offers every tier and says the provider may refuse one, and a requested level
// the model doesn't accept is named with the level sent in its place. Without the
// feature, or before the model is in the inventory, it offers every tier without
// a claim.
func (m Model) effortChoicesFor() effortChoices {
	info, found := m.currentModelInfo()
	return effortChoicesForModel(m.caps, info, found, m.resolvedSessionModel.RequestedReasoningEffort, m.resolvedSessionModel.ReasoningEffort)
}

// effortChoicesForModel decides which effort tiers are offered for a single
// catalog model (used by both /effort and /models). When ModelEffortLevels is
// advertised and the model's levels are known, it offers default and auto plus
// the levels the model accepts; a model known to accept no levels returns only
// [default, auto] with note=effortNoLevels and warning=true.
func effortChoicesForModel(caps client.Capabilities, info client.ModelInfo, found bool, requested, applied string) effortChoices {
	if !caps.ModelEffortLevels {
		choices := effortChoices{tiers: effortTiers}
		if found && !info.Reasoning {
			choices.note, choices.warning = effortWarning, true
		}
		return choices
	}
	switch {
	case !found:
		return effortChoices{tiers: effortTiers}
	case !info.EffortLevelsKnown:
		return effortChoices{tiers: effortTiers, note: effortUnknownLevels}
	}
	choices := effortChoices{tiers: []string{effortDefault, effortAuto}}
	for _, tier := range effortTiers[2:] {
		if slices.Contains(info.EffortLevels, tier) {
			choices.tiers = append(choices.tiers, tier)
		}
	}
	switch {
	case len(choices.tiers) == 2:
		choices.note, choices.warning = effortNoLevels, true
	case requested != "" && requested != effortAuto && !slices.Contains(choices.tiers, requested):
		// The server sends the highest level the model lists below the request, or
		// none; the echo says which.
		sent := "the provider default"
		if applied != "" && applied != effortAuto {
			sent = terminaltext.SanitizeSingleLine(applied)
		}
		choices.note = "This model doesn't accept " + terminaltext.SanitizeSingleLine(requested) + "; requests use " + sent
		choices.warning = true
	}
	return choices
}

// stepDownEffortForTiers resolves a desired wire effort ("", "auto", or a
// concrete tier) against a model's selectable picker tiers. If the desired
// concrete tier is not accepted by the model, it steps down to the highest
// accepted tier below it in vocabulary order (matching the server's step-down
// rule), or "" (default) when none below is accepted.
func stepDownEffortForTiers(tiers []string, desired string) (effective string, steppedDown bool) {
	if desired == "" {
		return "", false
	}
	if slices.Contains(tiers, desired) {
		return desired, false
	}
	wantIdx := slices.Index(effortTiers[2:], desired)
	if wantIdx < 0 {
		return "", true
	}
	for i := wantIdx - 1; i >= 0; i-- {
		cand := effortTiers[2+i]
		if slices.Contains(tiers, cand) {
			return cand, true
		}
	}
	return "", true
}

// currentModelInfo finds the session's effective model in the loaded inventory.
func (m Model) currentModelInfo() (client.ModelInfo, bool) {
	id, pid := m.resolvedSessionModel.ModelID, m.resolvedSessionModel.ProviderID
	if id == "" {
		return client.ModelInfo{}, false
	}
	for _, mi := range m.modelCatalog.models {
		if mi.ID == id && mi.ProviderID == pid {
			return mi, true
		}
	}
	return client.ModelInfo{}, false
}

// effortSelection builds the ModelSelection for a switch that changes ONLY the
// reasoning effort. With no explicit client model pick (a server-default
// session) ProviderID and ModelID stay empty, so the server's resolved default
// is not pinned into persisted state, which would suppress models.default alias
// effort on future launches, and clearing effort back to "" returns a zero
// selection. With an explicit pick it keeps that pick, unless the session runs on
// another provider (a resumed session can): then it names the session's own
// model, because a provider mismatch would fork instead of switching in place and
// save a model the session is not running.
func (m Model) effortSelection(effort string) client.ModelSelection {
	sel := client.ModelSelection{ReasoningEffort: effort}
	if overrides, ok := m.serverReportedOverrides(); ok {
		sel.ProviderID = overrides.ProviderID
		sel.ModelID = overrides.ModelID
		return sel
	}
	if m.createModelSelection.ProviderID == "" && m.createModelSelection.ModelID == "" {
		return sel
	}
	sel.ProviderID = m.createModelSelection.ProviderID
	sel.ModelID = m.createModelSelection.ModelID
	if r := m.resolvedSessionModel; r.ProviderID != "" && r.ModelID != "" && r.ProviderID != sel.ProviderID {
		sel.ProviderID = r.ProviderID
		sel.ModelID = r.ModelID
	}
	return sel
}

type effortControl struct {
	rect  cellRect
	close bool
}

func (s *effortState) footerControls(width int) ([]string, []effortControl) {
	lines, rendered := renderFooterControls(s.deps.theme, width, []footerControlSpec{
		{hint: s.deps.marks.choose, label: "Apply", enabled: s.deps.keys.Choose.Enabled()},
		{hint: s.deps.marks.closeOnly, label: footerCloseLabel, enabled: s.deps.keys.Close.Enabled()},
	})
	controls := make([]effortControl, len(rendered))
	for i, control := range rendered {
		controls[i] = effortControl{rect: control.rect, close: control.index == 1}
	}
	return lines, controls
}

func (s *effortState) footerLines(width int) []string {
	th, hk := s.deps.theme, s.deps.marks
	var navigation []string
	for i, pair := range []struct {
		up, down      key.Binding
		marks, action string
	}{
		{s.deps.keys.Up, s.deps.keys.Down, hk.navUp + "/" + hk.navDown, "move"},
		{s.deps.keys.ScrollU, s.deps.keys.ScrollD, hk.scroll, "page"},
		{s.deps.keys.ScrollTop, s.deps.keys.ScrollBottom, hk.jump, "first/last"},
	} {
		marks := pair.marks
		if !pair.up.Enabled() && !pair.down.Enabled() {
			continue
		}
		if !pair.up.Enabled() {
			marks = firstKey(pair.down, "")
			if i == 2 {
				pair.action = "last"
			}
		}
		if !pair.down.Enabled() {
			marks = firstKey(pair.up, "")
			if i == 2 {
				pair.action = "first"
			}
		}
		navigation = append(navigation, marks+" "+pair.action)
	}
	footer, _ := s.footerControls(width)
	if len(navigation) > 0 {
		footer = append(footer, skillsTextLines(th.Style("muted"), strings.Join(navigation, " · "), width)...)
	}
	return append(footer, skillsTextLines(th.Style("muted"), "● current  ·  default = server/alias  ·  auto = provider default", width)...)
}

func (s *effortState) titleLines(width int) []string {
	const heading = "Reasoning effort"
	th := s.deps.theme
	if suffix := s.titleModelSuffix(width - ansi.StringWidth(heading)); suffix != "" {
		return []string{th.Style("askTitle").Render(heading) + th.Style("muted").Render(suffix)}
	}
	return skillsTextLines(th.Style("askTitle"), heading, width)
}

func (s *effortState) Render(width, height int) (string, []ClickableRegion) {
	offer := [2]int{width, height}
	reveal := offer != s.offer || s.list.RevealPending()
	s.offer = offer
	s.compact = true
	s.hitTargets = nil
	if width <= 0 || height <= 0 {
		s.list.SetGeometry(0, 0, 2, bounded.Clip)
		return "", nil
	}
	th, hk := s.deps.theme, s.deps.marks
	title := s.titleLines(width)
	footer := s.footerLines(width)
	controlsText, controls := s.footerControls(width)
	var warning []string
	if s.choices.note != "" {
		style := th.Style("muted")
		if s.choices.warning {
			style = th.Style("warning")
		}
		warning = skillsTextLines(style, s.choices.note, width)
	}
	rows := height - len(title) - len(warning) - len(footer)
	if rows < 1 {
		footer = controlsText
		rows = height - len(title) - len(warning) - len(footer)
	}
	s.list.SetGeometry(width, rows, 2, bounded.Clip)
	if !s.list.Valid() || ((s.deps.keys.Choose.Enabled() || s.deps.keys.Close.Enabled()) && len(controls) == 0) {
		return renderSkillsCompact(th, hk, width), nil
	}
	s.compact = false
	s.hitTargets = make(map[HitID]effortHit)
	var regions []ClickableRegion
	addHit := func(rect cellRect, target effortHit) {
		if s.deps.hits != nil {
			id := s.deps.hits.allocate()
			s.hitTargets[id] = target
			regions = append(regions, ClickableRegion{rect: rect, hit: id})
		}
	}
	view := s.list.ViewWithIndicators(rows, reveal)
	result := title
	if rows == 1 && (view.Above > 0 || view.Below > 0) {
		// Capacity-one overflow has no reserved indicator rows. Reuse the header.
		result[len(result)-1] = ansi.Cut(th.Style("askTitle").Render(fmt.Sprintf("↑ %d ↓ %d more · Reasoning effort", view.Above, view.Below)), 0, width)
	} else if view.Above > 0 {
		result = append(result, ansi.Cut(th.Style("muted").Render(fmt.Sprintf("↑ %d more", view.Above)), 0, width))
	}
	for _, row := range view.Rows {
		p := presentListRow(row, th.Style("spinner"), th.Style("muted"))
		text := ansi.Cut(p.Style.Render(p.Text), 0, width)
		addHit(cellRect{x0: 0, x1: ansi.StringWidth(text), y0: len(result), y1: len(result) + 1}, effortHit{tier: row.ID})
		result = append(result, text)
	}
	if rows > 1 && view.Below > 0 {
		result = append(result, ansi.Cut(th.Style("muted").Render(fmt.Sprintf("↓ %d more", view.Below)), 0, width))
	}
	result = append(result, warning...)
	for _, control := range controls {
		rect := control.rect
		rect.y0 += len(result)
		rect.y1 += len(result)
		addHit(rect, effortHit{tier: s.list.CursorID(), apply: !control.close, close: control.close})
	}
	result = append(result, footer...)
	return strings.Join(result, "\n"), regions
}

// effortRowText is the per-tier row label: the tier name plus a short hint for
// the sentinels so "default" and "auto" are self-explanatory in the list.
// ASCII-safe, layout-stable.
func effortRowText(tier string) string {
	switch tier {
	case effortDefault:
		return effortDefault + "  (inherit server/alias)"
	case effortAuto:
		return effortAuto + "     (pin provider default)"
	default:
		return tier
	}
}
