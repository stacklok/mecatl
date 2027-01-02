// Package ui models_surface.go owns the dynamic picker-local /models surface;
// durable catalog reconciliation and selection effects remain root-owned by Model.
package ui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/modeldisplay"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/renderfmt"
	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
	"github.com/stacklok/mecatl/cmd/mecatui/ui/internal/bounded"
)

// modelsView is the active /models overlay.
type modelsView int

const (
	modelsNone modelsView = iota
	modelsPanel

	// modelsNormalChromeWidth distinguishes wrapped help in narrow offers from
	// ordinary card rendering, which keeps each help line together.
	modelsNormalChromeWidth = 80

	// serverDefaultRowID is the collision-safe list identity for the synthetic
	// "Server default" row at the top of /models (real model rows use
	// aggregateScopedID, which always begins with a numeric length prefix).
	serverDefaultRowID   = "__server_default__"
	serverDefaultRowText = "Server default  (use server/alias config)"
)

// modelsState owns the dynamic /models picker. Durable catalog state remains on Model.
// While open, requestToken belongs to this surface: it accepts only its own list
// response so results from earlier picker instances cannot reach the root reducer.
type modelsState struct {
	view              modelsView
	requestToken      uint64
	catalog           modelCatalog
	resolved          client.ResolvedModel
	provenance        string
	provenanceTuple   string
	provenanceTail    string
	loading           bool
	err               error
	filtered          []client.ModelInfo
	includeDefault    bool
	filter            textinput.Model
	list              *bounded.List
	desiredEffort     string                     // staged wire effort for model rows ("", "auto", "low".."max")
	effortTouched     bool                       // true once the operator explicitly changed effort on a model row
	defaultRowEffort  string                     // staged wire effort on "Server default" (starts "" = full reset)
	defaultRowTouched bool                       // true once the operator explicitly changed effort on "Server default"
	rowBudget         int                        // view cache, refreshed from Render geometry
	hitItems          map[HitID]string           // view cache: collision-safe model ID, replaced by every Render frame
	hitEfforts        map[HitID]modelsEffortHit  // view cache: clickable effort tier pills, replaced by every Render frame
	hitControls       map[HitID]modelsControlHit // view cache: footer action buttons
	deps              surfaceDeps
	intent            surfaceIntent
}

type modelsCatalogIntent struct{ msg client.ModelsMsg }

func (modelsCatalogIntent) isSurfaceIntent() {}

type modelsSelectIntent struct {
	change client.ModelChange
	label  string
}

func (modelsSelectIntent) isSurfaceIntent() {}

type modelsGlobalDefaultIntent struct {
	selection client.ModelSelection
	label     string
}

func (modelsGlobalDefaultIntent) isSurfaceIntent() {}

type modelsControlHit struct {
	selectModel      bool
	selected, filter string
	effort           string
}

type modelsControl struct {
	rect        cellRect
	selectModel bool
}

type modelsEffortHit struct {
	tier             string
	selected, filter string
}

type modelsEffortPill struct {
	rect cellRect
	tier string
}

type modelsEffortPanel struct {
	visible     bool
	tiers       []string
	activeTier  string
	activeWire  string
	caption     string
	warning     bool
	steppedDown bool
}

func (s *modelsState) rowCount() int {
	n := len(s.filtered)
	if s.includeDefault {
		n++
	}
	return n
}

func (s *modelsState) isDefaultChosen() bool {
	return !s.loading && s.err == nil && s.includeDefault && s.listControl().Cursor() == 0
}

func (s *modelsState) selectedIdentity() string {
	if s.isDefaultChosen() {
		return serverDefaultRowID
	}
	if chosen, ok := s.chosen(); ok {
		return modelIdentity(chosen)
	}
	return ""
}

func (s *modelsState) canSelect() bool {
	if !s.deps.keys.Choose.Enabled() {
		return false
	}
	if s.isDefaultChosen() {
		return true
	}
	_, ok := s.chosen()
	return ok
}

func (s *modelsState) clearHits() {
	s.hitItems, s.hitEfforts, s.hitControls = nil, nil, nil
}

const serverDefaultEffortCaption = "clears model and effort overrides (inherits server/alias config)"

func fullEffortPanel() modelsEffortPanel {
	return modelsEffortPanel{
		visible:    true,
		tiers:      effortTiers,
		activeTier: effortDefault,
	}
}

func (s *modelsState) defaultRowEffortPanel() modelsEffortPanel {
	wire := s.defaultRowEffort
	caption := serverDefaultEffortCaption
	switch wire {
	case "":
		if s.catalog.active.ProviderID == "" && s.catalog.active.ModelID == "" &&
			(s.resolved.ReasoningEffort != "" || s.resolved.RequestedReasoningEffort != "") &&
			s.resolved.OverrideReasoningEffort == "" {
			caption = "clears overrides — inherits server/alias (currently " + resolvedEffortLabel(s.resolved) + ")"
		}
	case effortAuto:
		caption = "server default model · pins provider default effort"
	default:
		caption = "server default model · explicit effort override"
	}
	return modelsEffortPanel{
		visible:    true,
		tiers:      effortTiers,
		activeTier: pickerEffortLabel(wire),
		activeWire: wire,
		caption:    caption,
	}
}

func (s *modelsState) modelEffortCaption(chosen client.ModelInfo, choices effortChoices, effective string, steppedDown bool) (string, bool) {
	switch {
	case steppedDown:
		if choices.note == effortNoLevels {
			return effortNoLevels + "; requests use the provider default", true
		}
		sent := "the provider default"
		if effective != "" && effective != effortAuto {
			sent = pickerEffortLabel(effective)
		}
		return "This model doesn't accept " + terminaltext.SanitizeSingleLine(s.desiredEffort) + "; requests use " + sent, true
	case choices.note != "":
		return choices.note, choices.warning
	case effective == "":
		if s.catalog.active.Matches(chosen) &&
			s.resolved.ProviderID == chosen.ProviderID && s.resolved.ModelID == chosen.ID &&
			(s.resolved.ReasoningEffort != "" || s.resolved.RequestedReasoningEffort != "") &&
			s.resolved.OverrideReasoningEffort == "" &&
			!s.effortTouched && s.desiredEffort == "" {
			return "inherits server/alias config (currently " + resolvedEffortLabel(s.resolved) + ")", false
		}
		return "inherits server/alias config", false
	case effective == effortAuto:
		return "pins provider default effort", false
	default:
		return "explicit effort override", false
	}
}

func (s *modelsState) effortPanel() modelsEffortPanel {
	if s.loading || s.err != nil || s.rowCount() == 0 {
		return modelsEffortPanel{}
	}
	if s.isDefaultChosen() {
		return s.defaultRowEffortPanel()
	}
	chosen, ok := s.chosen()
	if !ok {
		return modelsEffortPanel{}
	}
	choices := effortChoicesForModel(s.deps.caps, chosen, true, "", "")
	effective, steppedDown := stepDownEffortForTiers(choices.tiers, s.desiredEffort)
	caption, warning := s.modelEffortCaption(chosen, choices, effective, steppedDown)
	return modelsEffortPanel{
		visible:     true,
		tiers:       choices.tiers,
		activeTier:  pickerEffortLabel(effective),
		activeWire:  effective,
		caption:     caption,
		warning:     warning,
		steppedDown: steppedDown,
	}
}

func (s *modelsState) cycleEffort(delta int) {
	panel := s.effortPanel()
	if !panel.visible || len(panel.tiers) == 0 {
		return
	}
	idx := slices.Index(panel.tiers, panel.activeTier)
	if idx < 0 {
		idx = 0
	}
	s.setEffortTier(panel.tiers[(idx+delta+len(panel.tiers))%len(panel.tiers)])
}

func (s *modelsState) setEffortTier(tier string) {
	panel := s.effortPanel()
	if !panel.visible || !slices.Contains(panel.tiers, tier) {
		return
	}
	wire := effortWireValue(tier)
	if s.isDefaultChosen() {
		s.defaultRowEffort = wire
		s.defaultRowTouched = true
	} else {
		s.desiredEffort = wire
		s.effortTouched = true
	}
}

func (s *modelsState) selectModel() bool {
	if s.rowBudget == 0 || !s.canSelect() || s.intent != nil {
		return false
	}
	panel := s.effortPanel()
	if s.isDefaultChosen() {
		s.intent = modelsSelectIntent{
			change: client.ModelChange{ResetModel: true, ReasoningEffort: new(panel.activeWire)},
			label:  serverDefaultLabel,
		}
		return true
	}
	chosen, _ := s.chosen()
	change := client.ModelChange{ProviderID: chosen.ProviderID, ModelID: chosen.ID}
	if s.effortTouched {
		change.ReasoningEffort = new(panel.activeWire)
	}
	s.intent = modelsSelectIntent{
		change: change,
		label:  modeldisplay.QualifiedID(chosen.ProviderID, chosen.ID),
	}
	return true
}

func (s *modelsState) closeOrClear() bool {
	if !s.deps.keys.Close.Enabled() {
		return false
	}
	if s.rowBudget > 0 && s.filter.Value() != "" {
		s.filter.SetValue("")
		s.syncFilter()
		return false
	}
	return true
}

func (s *modelsState) footerControls(width int) ([]string, []modelsControl) {
	back := footerCloseLabel
	if s.filter.Value() != "" {
		back = "Clear filter"
	}
	primary := "Use model"
	if s.isDefaultChosen() {
		if s.defaultRowEffort == "" {
			primary = "Reset"
		} else {
			primary = "Use default"
		}
	}
	lines, rendered := renderFooterControls(s.deps.theme, width, []footerControlSpec{
		{hint: s.deps.marks.choose, label: primary, enabled: s.canSelect()},
		{hint: s.deps.marks.closeOnly, label: back, enabled: s.deps.keys.Close.Enabled()},
	})
	controls := make([]modelsControl, len(rendered))
	for i, control := range rendered {
		controls[i] = modelsControl{rect: control.rect, selectModel: control.index == 0}
	}
	return lines, controls
}

func (s *modelsState) modalMaxOuterWidth() int {
	frame := s.deps.theme.Style("askCard").GetHorizontalFrameSize()
	prefix, suffix := modelsFixedLines(*s)
	width := 0
	for _, line := range append(prefix, suffix...) {
		width = max(width, ansi.StringWidth(terminaltext.ExpandTabs(line, terminaltext.DefaultTabWidth)))
	}
	if len(s.catalog.models) > 0 || !s.catalog.active.IsZero() || !s.catalog.globalDefault.IsZero() {
		width = max(width, 4+ansi.StringWidth(serverDefaultRowText))
		// Reserve width for the full Effort bar + longest static caption so moving
		// between rows never resizes the card horizontally.
		if fullEffortLines, _ := s.renderEffortControls(fullEffortPanel(), 0); len(fullEffortLines) > 0 {
			width = max(width, ansi.StringWidth(fullEffortLines[0]))
		}
		width = max(width, ansi.StringWidth(serverDefaultEffortCaption))
		if s.deps.caps.ModelEffortLevels && s.desiredEffort != "" {
			width = max(width, ansi.StringWidth(effortNoLevels+"; requests use the provider default"))
		}
		if s.deps.caps.ModelEffortLevels && slices.ContainsFunc(s.catalog.models, func(mi client.ModelInfo) bool { return !mi.EffortLevelsKnown }) {
			width = max(width, ansi.StringWidth(effortUnknownLevels))
		}
	}
	for _, model := range s.catalog.models {
		text := modelRowText(s.catalog.active, s.catalog.globalDefault, s.catalog.configProvenanceProviderIDs, model)
		for _, line := range strings.Split(text, "\n") {
			width = max(width, 4+ansi.StringWidth(line))
		}
	}
	return min(128, width+frame)
}

func (s *modelsState) Render(width, height int) (string, []ClickableRegion) {
	s.clearHits()
	list := s.listControl()
	if width <= 0 || height <= 0 {
		s.rowBudget = 0
		return "", nil
	}
	prefix, suffix, controls, effortPills := modelsFrameLines(*s, s.provenance, width, height)
	s.rowBudget = max(0, height-len(prefix)-len(suffix))
	if s.rowBudget == 0 || ((s.canSelect() || s.deps.keys.Close.Enabled()) && len(controls) == 0) {
		s.rowBudget = 0
		if !s.deps.keys.Close.Enabled() {
			return boundedDisplayLine(s.deps.theme.Style("muted").Render("terminal too small"), width), nil
		}
		return renderSkillsCompact(s.deps.theme, s.deps.marks, width), nil
	}
	s.syncList(width, s.rowBudget)
	// Measure without moving the live browsing anchor; short lists stay content-sized.
	measurement := *list
	bodyRows := len(measurement.View().Rows)
	view := list.ViewWithIndicators(bodyRows, list.RevealPending())
	s.hitItems = make(map[HitID]string)

	return s.renderRows(width, len(prefix)+bodyRows+len(suffix), prefix, suffix, controls, effortPills, view)
}

func (s *modelsState) renderRows(width, height int, prefix, suffix []string, controls []modelsControl, effortPills []modelsEffortPill, view bounded.ListView) (string, []ClickableRegion) {
	lines := make([]string, 0, height)
	appendChrome := func(line string) {
		if len(lines) < max(0, height) {
			lines = append(lines, boundedDisplayLine(line, width))
		}
	}
	appendRow := func(line string) {
		if len(lines) < max(0, height) {
			lines = append(lines, boundedDisplayLine(line, width))
		}
	}
	for _, line := range prefix {
		appendChrome(line)
	}
	regions := make([]ClickableRegion, 0, len(view.Rows))
	if view.Above > 0 {
		appendChrome(s.deps.theme.Style("muted").Render(fmt.Sprintf("↑ %d items", view.Above)))
	}
	for _, row := range view.Rows {
		presentation := presentListRow(row, s.deps.theme.Style("spinner"), s.deps.theme.Style("muted"))
		y := len(lines)
		appendRow(presentation.Style.Render(presentation.Text))
		if y < len(lines) && s.deps.hits != nil {
			id := s.deps.hits.allocate()
			x1 := min(max(0, width), lipgloss.Width(lines[y]))
			if x1 > 0 {
				regions = append(regions, ClickableRegion{rect: cellRect{x0: 0, x1: x1, y0: y, y1: y + 1}, hit: id})
				s.hitItems[id] = row.ID
			}
		}
	}
	if view.Below > 0 {
		appendChrome(s.deps.theme.Style("muted").Render(fmt.Sprintf("↓ %d items", view.Below)))
	}
	for len(lines) < height-len(suffix) {
		lines = append(lines, "")
	}
	suffixOriginY := len(lines)
	selectedID := s.selectedIdentity()
	filterVal := s.filter.Value()
	effortWire := s.effortPanel().activeWire
	s.hitEfforts = make(map[HitID]modelsEffortHit, len(effortPills))
	for _, pill := range effortPills {
		if s.deps.hits == nil {
			break
		}
		rect := pill.rect
		rect.y0 += suffixOriginY
		rect.y1 += suffixOriginY
		if rect.x1 > width || rect.y1 > height {
			continue
		}
		id := s.deps.hits.allocate()
		s.hitEfforts[id] = modelsEffortHit{tier: pill.tier, selected: selectedID, filter: filterVal}
		regions = append(regions, ClickableRegion{rect: rect, hit: id})
	}
	s.hitControls = make(map[HitID]modelsControlHit)
	for _, control := range controls {
		if s.deps.hits == nil {
			break
		}
		rect := control.rect
		rect.y0 += suffixOriginY
		rect.y1 += suffixOriginY
		id := s.deps.hits.allocate()
		s.hitControls[id] = modelsControlHit{selectModel: control.selectModel, selected: selectedID, filter: filterVal, effort: effortWire}
		regions = append(regions, ClickableRegion{rect: rect, hit: id})
	}
	for _, line := range suffix {
		appendChrome(line)
	}
	return strings.Join(lines, "\n"), regions
}

func (s *modelsState) setGlobalDefaultIntent() {
	if s.isDefaultChosen() {
		if s.defaultRowTouched && s.defaultRowEffort != "" {
			sel := client.ModelSelection{ReasoningEffort: s.defaultRowEffort}
			if s.catalog.globalDefault != sel {
				s.intent = modelsGlobalDefaultIntent{
					selection: sel,
					label:     formatLabelWithEffort(serverDefaultLabel, s.defaultRowEffort),
				}
				return
			}
		}
		s.intent = modelsGlobalDefaultIntent{}
		return
	}
	chosen, ok := s.chosen()
	if !ok {
		return
	}
	effort := ""
	if s.effortTouched {
		effort = s.effortPanel().activeWire
	}
	sel := client.ModelSelection{ProviderID: chosen.ProviderID, ModelID: chosen.ID, ReasoningEffort: effort}
	if !s.catalog.globalDefault.IsZero() && s.catalog.globalDefault.Matches(chosen) &&
		(s.catalog.globalDefault == sel || !s.effortTouched) {
		s.intent = modelsGlobalDefaultIntent{}
		return
	}
	s.intent = modelsGlobalDefaultIntent{selection: sel, label: formatLabelWithEffort(modeldisplay.QualifiedID(chosen.ProviderID, chosen.ID), pickerEffortLabel(effort))}
}

func (s *modelsState) handleEffortKey(msg tea.KeyPressMsg) bool {
	switch {
	case key.Matches(msg, s.deps.keys.NextTab):
		s.cycleEffort(1)
	case msg.Code == tea.KeyTab && msg.Mod == tea.ModShift:
		s.cycleEffort(-1)
	case msg.Code == tea.KeyRight && msg.Mod == 0 && s.filter.Value() == "":
		s.cycleEffort(1)
	case msg.Code == tea.KeyLeft && msg.Mod == 0 && s.filter.Value() == "":
		s.cycleEffort(-1)
	default:
		return false
	}
	return true
}

func (s *modelsState) HandleKey(msg tea.KeyPressMsg) (tea.Cmd, bool, bool) {
	s.clearHits()
	move, navigation := boundedFilterNavigationMove(msg, s.deps.keys)
	switch {
	case key.Matches(msg, s.deps.keys.Close):
		return nil, true, s.closeOrClear()
	case s.rowBudget == 0:
		return nil, true, false
	case navigation:
		s.moveCursor(move)
	case key.Matches(msg, s.deps.keys.SetGlobalDefault):
		s.setGlobalDefaultIntent()
	case key.Matches(msg, s.deps.keys.Choose):
		return nil, true, s.selectModel()
	case s.handleEffortKey(msg):
	default:
		var cmd tea.Cmd
		s.filter, cmd = s.filter.Update(msg)
		s.syncFilter()
		return cmd, true, false
	}
	return nil, true, false
}

func (s *modelsState) HandleMsg(msg tea.Msg) (tea.Cmd, bool, bool) {
	if hit, ok := msg.(surfaceHitMsg); ok {
		if s.view == modelsNone {
			return nil, false, false
		}
		if target, current := s.hitEfforts[hit.ID]; current {
			s.clearHits()
			if s.rowBudget == 0 || target.selected != s.selectedIdentity() || target.filter != s.filter.Value() {
				return nil, true, false
			}
			s.setEffortTier(target.tier)
			return nil, true, false
		}
		if target, current := s.hitControls[hit.ID]; current {
			s.clearHits()
			if s.rowBudget == 0 || target.selected != s.selectedIdentity() || target.filter != s.filter.Value() || target.effort != s.effortPanel().activeWire {
				return nil, true, false
			}
			if target.selectModel {
				return nil, true, s.selectModel()
			}
			return nil, true, s.closeOrClear()
		}
		identity, current := s.hitItems[hit.ID]
		s.clearHits()
		if !current || s.rowBudget == 0 || s.loading || s.err != nil {
			return nil, true, false
		}
		list := s.listControl()
		list.SetItems(modelsBoundedItems(s.catalog, s.filtered, s.includeDefault))
		list.SelectID(identity)
		return nil, true, false
	}
	result, ok := msg.(client.ModelsMsg)
	if !ok {
		return nil, false, false
	}
	// The open picker owns every catalog response. Its current request alone may
	// update the picker or hand a durable catalog intent back to Model; a result
	// from another picker instance must not fall through to root handling.
	if result.RequestToken != s.requestToken {
		return nil, true, false
	}
	s.clearHits()
	s.loading, s.err = false, result.Err
	if result.Err != nil {
		s.catalog.statuses, s.catalog.configProvenanceProviderIDs = nil, nil
	} else {
		s.catalog.models, s.catalog.statuses = result.Models, result.Statuses
		s.catalog.configProvenanceProviderIDs = configProvenanceProviderSet(result.Statuses)
		s.syncFilter()
	}
	s.intent = modelsCatalogIntent{result}
	return nil, true, false
}

func (s *modelsState) HandleWheel(msg tea.MouseWheelMsg) (tea.Cmd, bool) {
	s.clearHits()
	if s.rowBudget == 0 {
		return nil, true
	}
	if move, ok := boundedWheelMove(msg); ok {
		s.listControl().Scroll(move)
	}
	return nil, true
}
func (s *modelsState) Close() {
	s.view = modelsNone
	s.clearHits()
}
func (s *modelsState) takeSurfaceIntent() surfaceIntent {
	intent := s.intent
	s.intent = nil
	return intent
}
func (s *modelsState) listControl() *bounded.List {
	if s.list == nil {
		s.list = new(bounded.List)
	}
	return s.list
}

func (s *modelsState) syncFilter() {
	s.clearHits()
	s.filtered = filterModels(s.catalog.models, s.filter.Value())
	hasAnyOverride := !s.catalog.active.IsZero() || !s.catalog.globalDefault.IsZero()
	s.includeDefault = (len(s.catalog.models) > 0 || hasAnyOverride) && serverDefaultMatchesFilter(s.filter.Value())
	list := s.listControl()
	list.SetItems(modelsBoundedItems(s.catalog, s.filtered, s.includeDefault))
	if s.rowCount() > 0 && list.CursorID() == "" {
		list.SetCursor(0)
	}
}

func (s *modelsState) syncList(width, height int) {
	list := s.listControl()
	hadCursor := list.CursorID() != ""
	list.SetGeometry(width, height, 3, bounded.Wrap)
	list.SetItems(modelsBoundedItems(s.catalog, s.filtered, s.includeDefault))
	if !hadCursor {
		list.SetCursor(0)
	}
}

func (s *modelsState) moveCursor(move bounded.Move) {
	list := s.listControl()
	if list.Valid() {
		list.Move(move)
		return
	}
	count := s.rowCount()
	cursor, delta := list.Cursor(), max(1, list.Height())
	switch move {
	case bounded.LineUp:
		cursor = clampBounded(cursor-1, count)
	case bounded.LineDown:
		cursor = clampBounded(cursor+1, count)
	case bounded.PageUp:
		cursor = clampBounded(cursor-delta, count)
	case bounded.PageDown:
		cursor = clampBounded(cursor+delta, count)
	case bounded.Top:
		cursor = 0
	case bounded.End:
		cursor = clampBounded(count-1, count)
	}
	list.SetCursor(cursor)
}

func modelIdentity(model client.ModelInfo) string {
	return aggregateScopedID(model.ProviderID, model.ID)
}

func serverDefaultMatchesFilter(q string) bool {
	if q == "" {
		return true
	}
	return strings.Contains(strings.ToLower(serverDefaultRowText), strings.ToLower(q))
}

func modelsBoundedItems(catalog modelCatalog, models []client.ModelInfo, includeDefault bool) []bounded.ListItem {
	extra := 0
	if includeDefault {
		extra = 1
	}
	items := make([]bounded.ListItem, 0, len(models)+extra)
	if includeDefault {
		cells := [2]string{}
		if catalog.active.ProviderID == "" && catalog.active.ModelID == "" {
			cells[0] = "●"
		}
		if !catalog.globalDefault.IsZero() && catalog.globalDefault.ProviderID == "" && catalog.globalDefault.ModelID == "" {
			cells[1] = "★"
		}
		items = append(items, bounded.ListItem{
			ID:          serverDefaultRowID,
			Text:        serverDefaultRowText,
			StatusCells: cells,
		})
	}
	for _, model := range models {
		items = append(items, bounded.ListItem{
			ID:          modelIdentity(model),
			Text:        modelRowText(catalog.active, catalog.globalDefault, catalog.configProvenanceProviderIDs, model),
			StatusCells: modelStatusCells(catalog.active, catalog.globalDefault, model),
		})
	}
	return items
}

func (s *modelsState) renderEffortControls(panel modelsEffortPanel, width int) ([]string, []modelsEffortPill) {
	th := s.deps.theme
	const prefixText = "Effort: "
	prefix := th.Style("muted").Render(prefixText)
	lines := []string{prefix}
	x := ansi.StringWidth(prefixText)
	pills := make([]modelsEffortPill, 0, len(panel.tiers))
	for i, tier := range panel.tiers {
		label := tier
		style := th.Style("muted")
		if tier == panel.activeTier {
			label = "[" + tier + "]"
			style = th.Style("spinner").Bold(true)
		}
		w := ansi.StringWidth(label)
		sep := 0
		if i > 0 {
			sep = 1
		}
		y := len(lines) - 1
		if width > 0 && x+sep+w > width {
			lines = append(lines, "  ")
			y = len(lines) - 1
			x = 2
		} else if sep > 0 {
			lines[y] += " "
			x++
		}
		lines[y] += style.Render(label)
		pills = append(pills, modelsEffortPill{
			rect: cellRect{x0: x, x1: x + w, y0: y, y1: y + 1},
			tier: tier,
		})
		x += w
	}
	return lines, pills
}

func modelsFixedLines(picker modelsState) (prefix, suffix []string) {
	prefix, suffix, _, _ = modelsFrameLines(picker, picker.provenance, modelsNormalChromeWidth, -1)
	return prefix, suffix
}

func appendModelsEffortSection(picker modelsState, prefix, suffix []string, width, height, buttonLines int) ([]string, []modelsEffortPill) {
	panel := picker.effortPanel()
	if !panel.visible {
		return suffix, nil
	}
	effortLines, rawPills := picker.renderEffortControls(panel, width)
	// Pad narrow-width effort strips to the full-vocabulary wrapped line count so
	// card height and footer button coordinates stay stable when moving between
	// rows with different effort-tier counts or non-configurable models.
	if height >= 0 && width > 0 {
		fullLines, _ := picker.renderEffortControls(fullEffortPanel(), width)
		for len(effortLines) < len(fullLines) {
			effortLines = append(effortLines, "")
		}
	}
	if height >= 0 && height-len(prefix)-len(suffix)-len(effortLines)-buttonLines < 3 {
		return suffix, nil
	}
	originY := len(suffix)
	for i := range rawPills {
		rawPills[i].rect.y0 += originY
		rawPills[i].rect.y1 += originY
	}
	suffix = append(suffix, effortLines...)
	if panel.caption != "" && (height < 0 || height-len(prefix)-len(suffix)-1-buttonLines >= 3) {
		style := picker.deps.theme.Style("muted")
		if panel.warning {
			style = picker.deps.theme.Style("warning")
		}
		caption := style.Render(terminaltext.SanitizeSingleLine(panel.caption))
		if height >= 0 {
			caption = boundedDisplayLine(caption, width)
		}
		suffix = append(suffix, caption)
	}
	return suffix, rawPills
}

func modelsFrameLines(picker modelsState, prov string, width, height int) (prefix, suffix []string, controls []modelsControl, effortPills []modelsEffortPill) {
	prefix = modelsPrefix(picker, prov, width, height >= 0)
	if picker.err == nil {
		statuses := renderProviderStatusLines(picker.catalog.statuses, len(picker.catalog.models) == 0)
		if !picker.loading && len(picker.catalog.models) > 0 && picker.rowCount() > 0 && len(statuses) > 0 {
			// Keep provider remediation visually separate from selectable model rows.
			suffix = append(suffix, "")
		}
		for _, status := range statuses {
			suffix = append(suffix, picker.deps.theme.Style("errorText").Render(terminaltext.SanitizeSingleLine(status)))
		}
	}
	suffix = append(suffix, "")
	buttons, controls := picker.footerControls(width)
	suffix, effortPills = appendModelsEffortSection(picker, prefix, suffix, width, height, len(buttons))
	for i := range controls {
		controls[i].rect.y0 += len(suffix)
		controls[i].rect.y1 += len(suffix)
	}
	suffix = append(suffix, buttons...)
	hasRows := !picker.loading && picker.err == nil && picker.rowCount() > 0
	navigation := "type to filter · ↑/↓/" + picker.deps.marks.scrollUp + " move"
	if hasRows && picker.deps.keys.SetGlobalDefault.Enabled() {
		navigation += " · " + picker.deps.marks.setGlobalDefault + " set/clear global default"
	}
	legend := "● current  ★ global default · reason = reasoning"
	if hasRows {
		if picker.deps.keys.NextTab.Enabled() {
			legend += " · " + cmp.Or(picker.deps.marks.nextTab, "tab") + "/←→ effort"
		} else {
			legend += " · ←→ effort"
		}
	}
	help := []string{
		navigation,
		legend,
	}
	if anyUncachedModel(picker.catalog.models) {
		help = append(help, "no-cache = no prompt-cache breakpoint sent; costly for Claude models")
	}
	for _, line := range help {
		lines := []string{picker.deps.theme.Style("muted").Render(line)}
		if width < modelsNormalChromeWidth {
			lines = skillsTextLines(picker.deps.theme.Style("muted"), line, width)
		}
		if height < 0 || height-len(prefix)-len(suffix)-len(lines) >= 3 {
			suffix = append(suffix, lines...)
		}
	}
	return prefix, suffix, controls, effortPills
}

func modelsPrefix(picker modelsState, prov string, width int, constrainWidth bool) (prefix []string) {
	title := "Models"
	if len(picker.filtered) > 0 {
		title += "  (" + strconv.Itoa(len(picker.filtered)) + ")"
	}
	prefix = append(prefix, picker.deps.theme.Style("askTitle").Render(title))
	if prov != "" {
		line := fitModelsProvenanceLine(picker, prov, width, constrainWidth)
		prefix = append(prefix, picker.deps.theme.Style("muted").Render(line))
	}
	prefix = append(prefix, picker.filter.View(), picker.deps.theme.Style("warning").Render(modelSwitchDisclosure), "")
	if picker.loading {
		return append(prefix, picker.deps.theme.Style("muted").Render("loading…"))
	}
	if picker.err != nil {
		return append(prefix,
			picker.deps.theme.Style("errorText").Render("✗ list models: "+terminaltext.SanitizeSingleLine(picker.err.Error())),
			picker.deps.theme.Style("muted").Render(modelsErrorHint),
		)
	}
	if len(picker.catalog.models) == 0 {
		// Shown even when the Server default row is offered: the row alone would
		// hide why the saved pick's model is missing (unreachable provider, disabled
		// selection).
		for _, line := range strings.Split(terminaltext.Sanitize(modelsEmptyCopy(picker.deps.caps, picker.catalog.statuses)), "\n") {
			prefix = append(prefix, picker.deps.theme.Style("muted").Render(line))
		}
		return prefix
	}
	if len(picker.filtered) == 0 && !picker.includeDefault {
		prefix = append(prefix, picker.deps.theme.Style("muted").Render("no models match "+strconv.Quote(picker.filter.Value())))
	}
	return prefix
}

func boundedDisplayLine(line string, width int) string {
	if width <= 0 {
		return ""
	}
	line, _, _ = strings.Cut(line, "\n")
	return ansi.Truncate(line, width, "")
}

// fitModelsProvenanceLine keeps the /models "current:" provenance line within
// width on narrow terminals by eliding the provider/model prefix first so the
// "(effort)" suffix stays intact instead of being chopped mid-token.
func fitModelsProvenanceLine(picker modelsState, prov string, width int, constrainWidth bool) string {
	clean := terminaltext.SanitizeSingleLine(prov)
	if !constrainWidth || width <= 0 || ansi.StringWidth(clean) <= width {
		return clean
	}
	const prefix = "current: "
	if picker.provenanceTuple != "" && prov == prefix+picker.provenanceTuple+picker.provenanceTail {
		tail := terminaltext.SanitizeSingleLine(picker.provenanceTail)
		if tupleBudget := width - ansi.StringWidth(prefix) - ansi.StringWidth(tail); tupleBudget >= resolvedMinTupleWidth(picker.resolved) {
			return prefix + elideResolvedTuple(picker.resolved, tupleBudget) + tail
		}
		if tupleBudget := width - ansi.StringWidth(prefix); tupleBudget >= 2 {
			return prefix + elideResolvedTuple(picker.resolved, tupleBudget)
		}
	}
	return ansi.Truncate(clean, width, "…")
}
func (s *modelsState) chosen() (client.ModelInfo, bool) {
	cursor := s.listControl().Cursor()
	if s.loading || s.err != nil {
		return client.ModelInfo{}, false
	}
	if s.includeDefault {
		cursor--
	}
	if cursor < 0 || cursor >= len(s.filtered) {
		return client.ModelInfo{}, false
	}
	return s.filtered[cursor], true
}

func filterModels(models []client.ModelInfo, q string) []client.ModelInfo {
	if q == "" {
		return models
	}
	lq := strings.ToLower(q)
	out := make([]client.ModelInfo, 0, len(models))
	for _, mi := range models {
		if strings.Contains(strings.ToLower(mi.ProviderID), lq) || strings.Contains(strings.ToLower(mi.ID), lq) || strings.Contains(strings.ToLower(mi.DisplayName), lq) {
			out = append(out, mi)
		}
	}
	return out
}

const modelSwitchDisclosure = "Switching models is expensive as it clears caches."

const modelsDisabledNote = "Model selection is not available on this server.\nConfigure a provider on the server, then reconnect."
const modelsErrorHint = "the model service may be unavailable — check mecated is running (log: $XDG_STATE_HOME/mecatl/mecatui.log)"
const modelsGatewayEmptyNote = "your gateway credential lists no models — ask your platform admin or re-run `thv llm setup`"

const (
	providerStatusUnreachable  = "unreachable"
	providerStatusUnauthorized = "unauthorized"
	providerStatusEmpty        = "empty"
)

func isToolHiveGateway(providerID string) bool {
	return providerID == "toolhive" || providerID == "toolhive-anthropic"
}

func modelsEmptyCopy(caps client.Capabilities, statuses []client.ProviderStatus) string {
	if s, ok := promotedStatus(statuses); ok {
		if s.State == providerStatusEmpty && isToolHiveGateway(s.ProviderID) {
			return modelsGatewayEmptyNote
		}
		return providerStatusLine(s)
	}
	if !caps.ModelSelection {
		return modelsDisabledNote
	}
	return "No selectable models advertised."
}
func promotedStatus(statuses []client.ProviderStatus) (client.ProviderStatus, bool) {
	for _, s := range statuses {
		if s.State != "" && s.State != "ok" {
			return s, true
		}
	}
	return client.ProviderStatus{}, false
}

var customProviderStatusCopy = map[string]string{
	providerStatusUnreachable:  "model service not reachable — check provider configuration",
	providerStatusUnauthorized: "model service rejected access — check provider access configuration",
	providerStatusEmpty:        "no selectable models",
}
var toolhiveStatusCopy = map[string]string{providerStatusUnreachable: "gateway not reachable", providerStatusUnauthorized: "gateway rejected the credential", providerStatusEmpty: "credential lists no models"}
var chatGPTStatusCopy = map[string]string{
	providerStatusUnreachable:  "ChatGPT service not reachable",
	providerStatusUnauthorized: "ChatGPT authentication required",
	providerStatusEmpty:        "ChatGPT account lists no selectable models",
}
var openAICodexStatusCopy = map[string]string{providerStatusUnreachable: "ChatGPT Codex service not reachable", providerStatusUnauthorized: "manual token rejected", providerStatusEmpty: "account lists no selectable models"}

func providerStatusLine(s client.ProviderStatus) string {
	copyByState := customProviderStatusCopy
	switch {
	case isToolHiveGateway(s.ProviderID):
		copyByState = toolhiveStatusCopy
	case s.ProviderID == "openai-codex":
		copyByState = openAICodexStatusCopy
	case s.ProviderID == "chatgpt":
		copyByState = chatGPTStatusCopy
	}
	clause := copyByState[s.State]
	if clause == "" {
		clause = s.State
	}
	line := s.ProviderID + ": " + clause
	if s.Hint != "" {
		line += " — " + s.Hint
	}
	return line
}
func renderProviderStatusLines(statuses []client.ProviderStatus, inventoryEmpty bool) []string {
	promoted, hasPromoted := promotedStatus(statuses)
	var lines []string
	for _, s := range statuses {
		if s.State == "" || s.State == "ok" || inventoryEmpty && hasPromoted && s == promoted {
			continue
		}
		lines = append(lines, providerStatusLine(s))
	}
	return lines
}

func modelStatusCells(active, globalDefault client.ModelSelection, mi client.ModelInfo) [2]string {
	cells := [2]string{}
	if active.Matches(mi) {
		cells[0] = "●"
	}
	if !globalDefault.IsZero() && globalDefault.Matches(mi) {
		cells[1] = "★"
	}
	return cells
}

func modelRowText(_ client.ModelSelection, _ client.ModelSelection, configProvenanceProviderIDs map[string]bool, mi client.ModelInfo) string {
	segs := modelCapSegments(mi)
	if configProvenanceProviderIDs != nil && configProvenanceProviderIDs[mi.ProviderID] {
		segs = append([]string{"org"}, segs...)
	}
	line := terminaltext.Sanitize(mi.ProviderID) + " · " + terminaltext.Sanitize(modelLabel(mi))
	if len(segs) > 0 {
		line += "  " + strings.Join(segs, " ")
	}
	return terminaltext.ExpandTabs(line, terminaltext.DefaultTabWidth)
}
func modelLabel(mi client.ModelInfo) string {
	if mi.DisplayName != "" {
		return mi.DisplayName
	}
	return mi.ID
}
func modelCapSegments(mi client.ModelInfo) []string {
	var segs []string
	if mi.Image {
		segs = append(segs, "image input")
	}
	if mi.Reasoning {
		segs = append(segs, "reason")
	}
	if mi.ContextLimit > 0 {
		segs = append(segs, renderfmt.HumanizeTokens(mi.ContextLimit))
	}
	// Mark a row mecatl sends no cache breakpoint for. The row stays
	// SELECTABLE; marking rather than hiding is deliberate.
	//
	// Since decision 1 arms the breakpoint on every Responses endpoint, the only
	// way to see PromptCached=false is a server started with --no-prompt-cache.
	// That is worth surfacing HERE rather than leaving to the build-once posture
	// line: a connect-mode mecatui never passed that flag (it is embedded-server
	// only) and the posture line goes to the log file, not the screen, so this
	// marker is the sole in-screen signal that every Claude turn is re-paying
	// full input.
	//
	// Scoped to Anthropic-family ids because that is where PromptCached=false is
	// DECISIVE: Anthropic caches only on an explicit ask, so no breakpoint means
	// no cache. For every other vendor false merely means mecatl sends no hint,
	// and an implicit-caching upstream (OpenAI, Gemini, DeepSeek, Grok) may well
	// cache anyway, so marking those would be a false alarm.
	if !mi.PromptCached && modelLooksAnthropic(mi.ID) {
		segs = append(segs, "no-cache")
	}
	return segs
}

// anyUncachedModel reports whether any row in the catalog would carry the
// no-cache marker, gating its legend line. It must apply the SAME
// predicate modelCapSegments does, or the legend and the markers disagree.
func anyUncachedModel(models []client.ModelInfo) bool {
	for _, mi := range models {
		if !mi.PromptCached && modelLooksAnthropic(mi.ID) {
			return true
		}
	}
	return false
}

// modelLooksAnthropic is a DISPLAY-ONLY test for an Anthropic-family model id,
// in either the namespaced ("anthropic/claude-...") or bare ("claude-...")
// form. It decides whether to render a warning glyph, never what the harness
// sends, so a renderer-local heuristic is the right altitude — capability and
// cache truth stay composition-computed and arrive on ModelInfo.
func modelLooksAnthropic(id string) bool {
	m := strings.ToLower(strings.TrimSpace(id))
	return strings.HasPrefix(m, "anthropic/") || strings.HasPrefix(m, "claude")
}
