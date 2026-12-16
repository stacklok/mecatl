package ui

import (
	"fmt"
	"strings"
	"testing"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/theme"
	"github.com/stacklok/mecatl/cmd/mecatui/ui/internal/bounded"
)

func TestModelsCardGeometryStableWhileBrowsing(t *testing.T) {
	for _, count := range []int{4, 40} {
		t.Run(fmt.Sprintf("models=%d", count), func(t *testing.T) {
			inventory := modelsMouseInventory(count)
			inventory[count-1].DisplayName = strings.Repeat("wide model 界\t", 12) + "\ncontinuation"
			m := modelsMouseModel(t, inventory)
			s := modelsSurface(t, m)
			for _, size := range [][2]int{{200, 24}, {80, 18}, {80, 10}, {34, 24}, {200, 24}} {
				m = offerCardBody(m, size[0], size[1])
				_ = m.View()
				bounds := m.metrics.outerBounds
				if bounds.x1-bounds.x0 != min(m.width, 128) {
					t.Fatalf("long inventory row did not set capped width: %+v", bounds)
				}
				primary := modelsMouseControl(t, m, true).rect
				selected := s.list.CursorID()
				for _, button := range []tea.MouseButton{tea.MouseWheelDown, tea.MouseWheelUp} {
					for range 80 {
						m = applyAll(m, tea.MouseWheelMsg{Button: button})
						_ = m.View()
						if got := m.metrics.outerBounds; got != bounds {
							t.Fatalf("%dx%d wheel %v resized card: %+v -> %+v", size[0], size[1], button, bounds, got)
						}
						if got := modelsMouseControl(t, m, true).rect; got != primary {
							t.Fatalf("wheel moved primary control: %+v -> %+v", primary, got)
						}
						if s.list.CursorID() != selected {
							t.Fatal("wheel changed selection")
						}
					}
				}
				for _, code := range []rune{tea.KeyEnd, tea.KeyHome, tea.KeyPgDown, tea.KeyPgUp} {
					m = applyAll(m, tea.KeyPressMsg{Code: code})
					_ = m.View()
					if got := m.metrics.outerBounds; got != bounds {
						t.Fatalf("%dx%d key %v resized card: %+v -> %+v", size[0], size[1], code, bounds, got)
					}
				}
			}
			chosen, hasModel := s.chosen()
			m, cmd := clickFrameHit(m, modelsMouseControl(t, m, true), false)
			if cmd == nil || m.modal != nil {
				t.Fatal("footer click after resize did not activate the selected model")
			}
			if !hasModel {
				m = feedCmd(t, m, cmd)
			} else {
				m = feedModelSwitchBusiness(t, m, cmd)
			}
			if m.createModelSelection != (client.ModelSelection{ProviderID: chosen.ProviderID, ModelID: chosen.ID}) {
				t.Fatal("footer click after resize did not commit the selected model")
			}
		})
	}
}

func TestModelsSmallCardUsesContentWidth(t *testing.T) {
	for _, labelWidth := range []int{70, 90} {
		inventory := modelsMouseInventory(4)
		inventory[3].DisplayName = strings.Repeat("x", labelWidth)
		m := modelsMouseModel(t, inventory)
		m = offerCardBody(m, 200, 30)
		_ = m.View()
		want := 4 + len("provider") + 3 + labelWidth + m.deps.Theme.Style("askCard").GetHorizontalFrameSize()
		if bounds := m.metrics.outerBounds; bounds.x1-bounds.x0 != want {
			t.Fatalf("inventory label width %d: card %+v, want width %d", labelWidth, bounds, want)
		}
	}
}

func TestModelsTabbedRowsMatchExpandedLayout(t *testing.T) {
	for _, label := range []string{"wide\t界" + strings.Repeat("x", 45), "wide    界" + strings.Repeat("x", 45)} {
		m := modelsMouseModel(t, []client.ModelInfo{{ProviderID: "provider", ID: "model", DisplayName: label}})
		m = offerCardBody(m, 200, 30)
		_ = m.View()
		want := 4 + len("provider") + 3 + len("wide") + 4 + 2 + 45 + m.deps.Theme.Style("askCard").GetHorizontalFrameSize()
		if bounds := m.metrics.outerBounds; bounds.x1-bounds.x0 != want {
			t.Fatalf("tabbed/expanded card %+v, want width %d", bounds, want)
		}
	}
	for _, width := range []int{20, 40, 80} {
		var rendered [2]string
		for i, label := range []string{strings.Repeat("wide\t界", 12), strings.Repeat("wide    界", 12)} {
			m := modelsMouseModel(t, []client.ModelInfo{{ProviderID: "provider", ID: "model", DisplayName: label}})
			rendered[i], _ = modelsSurface(t, m).Render(width, 20)
		}
		if rendered[0] != rendered[1] {
			t.Fatalf("%d-cell tabbed row differs from expanded layout:\n%s\n%s", width, rendered[0], rendered[1])
		}
	}
}

func TestModelsCardHeightStableAfterResizeFromScrolledWindow(t *testing.T) {
	m := modelsMouseModel(t, modelsMouseInventory(4))
	m = offerCardBody(m, 80, 10)
	_ = m.View()
	for range 4 {
		m = applyAll(m, tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	}
	m = offerCardBody(m, 80, 30)
	_ = m.View()
	bounds := m.metrics.outerBounds
	m = applyAll(m, tea.KeyPressMsg{Code: tea.KeyHome})
	_ = m.View()
	if got := m.metrics.outerBounds; got != bounds {
		t.Fatalf("revealing selection after resize changed card dimensions: %+v -> %+v", bounds, got)
	}
}

func TestModelsNavigationThroughUpdate(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("disabled=%t", disabled), func(t *testing.T) {
			m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
			m.keys = applyKeyOverrides(m.keys, map[string][]string{
				"Up": {"u"}, "Down": {"d"}, "ScrollTop": {"x"},
				"Choose": {"x", "q"}, "SetGlobalDefault": {"x", "q"}, "Close": {"q"},
			})
			m.keys.Up.SetEnabled(!disabled)
			m.keys.Down.SetEnabled(!disabled)
			mm, cmd := m.runModels()
			m = feedCmd(t, mm.(Model), cmd)
			s := modelsSurface(t, m)
			active, globalDefault := m.modelCatalog.active, m.modelCatalog.globalDefault
			m.prompt.Rewrite("draft")
			for _, step := range []struct {
				msg    tea.KeyPressMsg
				cursor int
				filter string
				closed bool
			}{
				{tea.KeyPressMsg{Code: tea.KeyDown}, 1, "", false},
				{tea.KeyPressMsg{Code: tea.KeyUp}, 0, "", false},
				{tea.KeyPressMsg{Code: tea.KeyDown}, 1, "", false},
				{navigationTestKey("x"), 0, "", false}, // navigation precedes both actions
				{navigationTestKey("j"), 0, "j", false},
				{navigationTestKey("k"), 0, "jk", false},
				{navigationTestKey("q"), 0, "", false}, // Close clears before either action
				{navigationTestKey("q"), 0, "", true},
			} {
				updated, _ := m.Update(step.msg)
				m = updated.(Model)
				if s.list.Cursor() != step.cursor || s.filter.Value() != step.filter || (m.modal == nil) != step.closed {
					t.Fatalf("%q: cursor=%d filter=%q modal=%T", step.msg.String(), s.list.Cursor(), s.filter.Value(), m.modal)
				}
				if m.prompt.Value() != "draft" || m.phase != phaseIdle || m.modelCatalog.active != active || m.modelCatalog.globalDefault != globalDefault || s.intent != nil {
					t.Fatalf("%q leaked input or triggered a model action", step.msg.String())
				}
			}
		})
	}
}

func TestModelsFilterNavigationPreservesPagingAndPriority(t *testing.T) {
	models := make([]client.ModelInfo, 40)
	for i := range models {
		models[i] = client.ModelInfo{ProviderID: "provider", ID: fmt.Sprintf("jk-model-%02d", i)}
	}
	m := newModelsModel(t, &fakeModels{models: models}, &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	s := modelsSurface(t, m)
	s.deps.keys = navigationTestKeys()
	s.deps.keys.Up.SetEnabled(false)
	s.deps.keys.Down.SetEnabled(false)
	s.Render(80, 24)
	for _, text := range []string{"j", "k"} {
		s.HandleKey(navigationTestKey(text))
	}
	if s.filter.Value() != "jk" || len(s.filtered) != 40 {
		t.Fatal("j/k did not remain filter input")
	}
	s.HandleKey(tea.KeyPressMsg{Code: tea.KeyDown})
	if s.list.Cursor() != 1 {
		t.Fatal("physical Down lost to disabled/remapped binding")
	}
	s.HandleKey(tea.KeyPressMsg{Code: tea.KeyUp})
	if s.list.Cursor() != 0 {
		t.Fatal("physical Up lost to disabled/remapped binding")
	}
	s.HandleKey(navigationTestKey("n"))
	if s.list.Cursor() <= 1 {
		t.Fatal("Models must retain configurable paging")
	}
	s.HandleKey(navigationTestKey("p"))
	if s.list.Cursor() != 0 {
		t.Fatal("remapped PageUp did not return to first row")
	}
	s.HandleKey(navigationTestKey("b"))
	if s.list.Cursor() != 39 {
		t.Fatal("remapped End did not select final row")
	}
	s.HandleKey(navigationTestKey("t"))
	if s.list.Cursor() != 0 {
		t.Fatal("remapped Top did not select first row")
	}
	s.deps.keys = applyKeyOverrides(s.deps.keys, map[string][]string{"ScrollU": {"z"}, "ScrollD": {"z"}, "Choose": {"z"}, "SetGlobalDefault": {"z"}})
	s.list.SetCursor(20)
	s.HandleKey(navigationTestKey("z"))
	if s.list.Cursor() >= 20 || s.intent != nil {
		t.Fatal("Models PageUp must precede PageDown, Choose and SetGlobalDefault")
	}
	s.deps.keys = applyKeyOverrides(s.deps.keys, map[string][]string{"Close": {"z"}})
	selected := s.list.CursorID()
	if _, _, closed := s.HandleKey(navigationTestKey("z")); closed || s.filter.Value() != "" || s.list.CursorID() != selected {
		t.Fatal("Models Close/filter clear must precede navigation")
	}
}

func TestModelsSurfaceCapturesInputAndLateCatalogDoesNotReopen(t *testing.T) {
	m := newModelsModel(t, sampleModels(), &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)

	m = pressModelsKey(t, m, tea.KeyPressMsg{Code: 'c', Text: "c"})
	if got := modelsSurface(t, m).filter.Value(); got != "c" {
		t.Fatalf("surface filter = %q, want input captured by the modal", got)
	}
	if got := m.prompt.Value(); got != "" {
		t.Fatalf("textarea = %q, want modal input capture", got)
	}

	mm, closeCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = mm.(Model)
	// Filter clearing is synchronous; no command is relevant to this assertion.
	_ = closeCmd
	if m.modal == nil { // first esc clears the non-empty filter
		t.Fatal("first esc should clear the surface filter, not close")
	}
	mm, closeCmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = mm.(Model)
	// Closing synchronously restores focus; closeCmd is only the widget blink.
	_ = closeCmd
	if m.modal != nil {
		t.Fatal("second esc should close the models surface")
	}
	if !m.prompt.Focused() {
		t.Fatal("closing the models surface should refocus the textarea")
	}

	late := client.ModelsMsg{
		RequestToken: m.modelCatalogRequestToken,
		Models:       []client.ModelInfo{{ProviderID: "late", ID: "model"}},
	}
	mm, _ = m.Update(late)
	m = mm.(Model)
	if m.modal != nil {
		t.Fatal("late ModelsMsg reopened the closed surface")
	}
	if len(m.modelCatalog.models) != 1 || m.modelCatalog.models[0].ProviderID != "late" {
		t.Fatalf("root catalog = %+v, want late result", m.modelCatalog.models)
	}
}

func TestModelCapSegmentsDescribeImageInput(t *testing.T) {
	got := modelCapSegments(client.ModelInfo{Image: true})
	if len(got) != 1 || got[0] != "image input" {
		t.Fatalf("image capability segment = %v, want [image input]", got)
	}
}

func TestModelsBoundedItemsExposeCurrentAndDefaultStatusCells(t *testing.T) {
	models := []client.ModelInfo{
		{ProviderID: "p", ID: "neither"},
		{ProviderID: "p", ID: "current"},
		{ProviderID: "p", ID: "default"},
		{ProviderID: "p", ID: "both"},
	}
	catalog := modelCatalog{
		active:        client.ModelSelection{ProviderID: "p", ModelID: "current"},
		globalDefault: client.ModelSelection{ProviderID: "p", ModelID: "default"},
	}
	items := modelsBoundedItems(catalog, models, false)
	catalog.active, catalog.globalDefault = client.ModelSelection{ProviderID: "p", ModelID: "both"}, client.ModelSelection{ProviderID: "p", ModelID: "both"}
	items = append(items, modelsBoundedItems(catalog, models[3:], false)...)
	want := [][2]string{{}, {"●", ""}, {"", "★"}, {}, {"●", "★"}}
	for i := range items {
		if items[i].StatusCells != want[i] {
			t.Errorf("item %d status cells = %q, want %q", i, items[i].StatusCells, want[i])
		}
		if strings.HasPrefix(items[i].Text, "●") || strings.HasPrefix(items[i].Text, "★") {
			t.Errorf("item %d embeds status marker in text: %q", i, items[i].Text)
		}
	}
}

func TestModelsSurfaceRendersCurrentAndDefaultStatusCellsWithSelection(t *testing.T) {
	th := theme.New("aztec", theme.AztecPalette())
	for _, tc := range []struct {
		name             string
		active, default_ client.ModelSelection
		want             string
	}{
		{name: "current", active: client.ModelSelection{ProviderID: "p", ModelID: "model"}, want: "▶●  p · model"},
		{name: "default", default_: client.ModelSelection{ProviderID: "p", ModelID: "model"}, want: "▶ ★ p · model"},
		{name: "both", active: client.ModelSelection{ProviderID: "p", ModelID: "model"}, default_: client.ModelSelection{ProviderID: "p", ModelID: "model"}, want: "▶●★ p · model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := client.ModelInfo{ProviderID: "p", ID: "model"}
			picker := modelsState{
				catalog:  modelCatalog{models: []client.ModelInfo{model}, active: tc.active, globalDefault: tc.default_},
				filtered: []client.ModelInfo{model}, filter: textinput.New(), list: new(bounded.List),
				deps: surfaceDeps{theme: th, keys: defaultKeys(), marks: defaultHelpKeys()},
			}
			out, _ := picker.Render(80, 20)
			if plain := stripANSIstr(out); !strings.Contains(plain, tc.want) {
				t.Fatalf("status cells =\n%s\nwant %q", plain, tc.want)
			}
		})
	}
}

func TestModelsSurfaceRefreshPreservesStableCursorAndTopAnchor(t *testing.T) {
	models := make([]client.ModelInfo, 40)
	for i := range models {
		models[i] = client.ModelInfo{ProviderID: "provider", ID: fmt.Sprintf("model-%d", i), DisplayName: fmt.Sprintf("Model %d", i)}
	}
	fm := &fakeModels{models: models}
	m := newModelsModel(t, fm, &fakeStore{}, modelsCaps(), client.ModelSelection{})
	mm, cmd := m.runModels()
	m = feedCmd(t, mm.(Model), cmd)
	m = resize(m, 40, 15)
	s := modelsSurface(t, m)
	_, _ = s.Render(40, 15)

	s.list.SetCursor(6)
	s.list.Scroll(bounded.LineDown)
	beforeTop := s.list.View().Rows[0]
	if s.list.CursorID() != aggregateScopedID("provider", "model-5") || beforeTop.ID == "" {
		t.Fatalf("refresh setup cursor/top = %q/%q", s.list.CursorID(), beforeTop.ID)
	}

	reordered := append([]client.ModelInfo{models[5], models[0], models[1]}, models[2:5]...)
	reordered = append(reordered, models[6:]...)
	// The picker receives the newly reconciled catalog before its next frame. Render
	// owns the geometry/list refresh that must retain the stable selection.
	s.catalog.models, s.filtered = reordered, reordered
	_, _ = s.Render(40, 15)
	s = modelsSurface(t, m)
	if got := s.list.CursorID(); got != aggregateScopedID("provider", "model-5") {
		t.Fatalf("reordered refresh selected %q, want provider/model-5", got)
	}
	if afterTop := s.list.View().Rows[0]; afterTop.ID != beforeTop.ID || afterTop.ItemLine != beforeTop.ItemLine {
		t.Fatalf("reordered refresh top anchor = {%q,%d}, want {%q,%d}", afterTop.ID, afterTop.ItemLine, beforeTop.ID, beforeTop.ItemLine)
	}
}

func TestModelsSurfaceDelimiterIDsSurviveRefreshReorder(t *testing.T) {
	first := client.ModelInfo{ProviderID: "a:b", ID: "c", DisplayName: "first"}
	selected := client.ModelInfo{ProviderID: "a", ID: "b:c", DisplayName: "selected"}
	s := &modelsState{
		catalog:  modelCatalog{models: []client.ModelInfo{first, selected}},
		filtered: []client.ModelInfo{first, selected},
		filter:   textinput.New(),
		deps:     surfaceDeps{keys: defaultKeys(), theme: aztec()},
	}
	_, _ = s.Render(40, 15)
	s.list.SetCursor(1)
	want := aggregateScopedID("a", "b:c")
	if got, other := s.list.CursorID(), aggregateScopedID("a:b", "c"); got != want || got == other {
		t.Fatalf("delimiter-bearing setup cursor=%q other=%q want=%q", got, other, want)
	}

	s.catalog.models, s.filtered = []client.ModelInfo{selected, first}, []client.ModelInfo{selected, first}
	_, _ = s.Render(40, 15)
	if got := s.list.CursorID(); got != want || s.list.Cursor() != 0 {
		t.Fatalf("delimiter-bearing refresh cursor=(%d,%q), want (0,%q)", s.list.Cursor(), got, want)
	}
	chosen, ok := s.chosen()
	if !ok || chosen.ProviderID != selected.ProviderID || chosen.ID != selected.ID {
		t.Fatalf("delimiter-bearing refresh chose %+v, want %+v", chosen, selected)
	}
}

func TestModelsStaleHitResolvesIdentityAfterReorderAndFilterRefresh(t *testing.T) {
	first := client.ModelInfo{ProviderID: "provider", ID: "first", DisplayName: "First"}
	second := client.ModelInfo{ProviderID: "provider", ID: "second", DisplayName: "Second"}
	third := client.ModelInfo{ProviderID: "provider", ID: "third", DisplayName: "Third"}
	hits := &hitRegions{}
	s := &modelsState{
		view: modelsPanel, catalog: modelCatalog{models: []client.ModelInfo{first, second, third}},
		filtered: []client.ModelInfo{first, second, third}, filter: textinput.New(),
		deps: surfaceDeps{keys: defaultKeys(), marks: defaultHelpKeys(), theme: aztec(), hits: hits},
	}
	_, _ = s.Render(80, 20)
	var stale HitID
	for hit, identity := range s.hitItems {
		if identity == modelIdentity(first) {
			stale = hit
			break
		}
	}
	if stale == 0 {
		t.Fatal("render produced no hit for the first model")
	}

	// A refresh both filters out the old second row and moves the clicked model.
	// The old numeric index now names third and must not become the click action.
	s.catalog.models = []client.ModelInfo{third, first}
	s.filtered = []client.ModelInfo{third, first}
	_, handled, _ := s.HandleMsg(surfaceHitMsg{ID: stale})
	if !handled || s.list.CursorID() != modelIdentity(first) {
		t.Fatalf("stale click selected (%d,%q), want refreshed first-model identity", s.list.Cursor(), s.list.CursorID())
	}
	_, handled, shouldClose := s.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	intent, ok := s.intent.(modelsSelectIntent)
	if !handled || !shouldClose || !ok || intent.selection.ProviderID != first.ProviderID || intent.selection.ModelID != first.ID {
		t.Fatalf("Enter after stale click intent=%#v handled=%v close=%v, want provider/first", s.intent, handled, shouldClose)
	}
}

func TestModelsWheelCancelsPendingRevealBeforeRender(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reveal func(*modelsState)
	}{
		{"key", func(s *modelsState) { s.moveCursor(bounded.End) }},
		{"click", func(s *modelsState) {
			s.hitItems = map[HitID]string{1: modelIdentity(s.filtered[len(s.filtered)-1])}
			_, _, _ = s.HandleMsg(surfaceHitMsg{ID: 1})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := boundedScenarioModelsState(t, 20)
			_, _ = s.Render(40, 12)
			tc.reveal(s)
			if !s.list.RevealPending() {
				t.Fatal("selection did not request reveal")
			}
			_, _ = s.HandleWheel(tea.MouseWheelMsg{Button: tea.MouseWheelUp})
			want := s.list.Offset()
			if s.list.RevealPending() {
				t.Fatal("wheel did not cancel pending reveal")
			}
			_, _ = s.Render(40, 12)
			if got := s.list.Offset(); got != want {
				t.Fatalf("render reapplied cancelled reveal: offset=%d want=%d", got, want)
			}
		})
	}
}

func TestModelsWheelDirectionsPreserveSelection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		button tea.MouseButton
		delta  int
	}{
		{"up", tea.MouseWheelUp, -1},
		{"down", tea.MouseWheelDown, 1},
		{"left", tea.MouseWheelLeft, 0},
		{"right", tea.MouseWheelRight, 0},
		{"none", tea.MouseNone, 0},
	} {
		for _, pending := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pending=%t", tc.name, pending), func(t *testing.T) {
				s := boundedScenarioModelsState(t, 30)
				_, _ = s.Render(40, 12)
				s.list.SetCursor(10)
				if !pending {
					s.list.Scroll(bounded.Top)
					for range 4 {
						s.list.Scroll(bounded.LineDown)
					}
				}
				selected, offset := s.list.CursorID(), s.list.Offset()
				if offset == 0 || s.list.RevealPending() != pending {
					t.Fatal("setup did not establish interior viewport and requested reveal state")
				}
				cmd, consumed := s.HandleWheel(tea.MouseWheelMsg{Button: tc.button})
				if cmd != nil || !consumed || s.list.CursorID() != selected || s.list.Offset() != offset+tc.delta {
					t.Fatalf("wheel: consumed=%t selection=%q offset=%d, want selection=%q offset=%d", consumed, s.list.CursorID(), s.list.Offset(), selected, offset+tc.delta)
				}
				if s.list.RevealPending() != (pending && tc.delta == 0) {
					t.Fatal("wheel changed pending reveal incorrectly")
				}
				if len(s.hitItems) != 0 || len(s.hitControls) != 0 {
					t.Fatal("wheel retained surface hits")
				}
			})
		}
	}
}

func TestModelsSurfaceConsumesWheelBeforeViewport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		button tea.MouseButton
		delta  int
	}{
		{"up", tea.MouseWheelUp, -1},
		{"down", tea.MouseWheelDown, 1},
		{"left", tea.MouseWheelLeft, 0},
		{"right", tea.MouseWheelRight, 0},
		{"none", tea.MouseNone, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := offerCardBody(modelsMouseModel(t, modelsMouseInventory(30)), 60, 12)
			s := modelsSurface(t, m)
			_ = m.View()
			for range 4 {
				s.list.Scroll(bounded.LineDown)
			}
			_ = m.View()
			if len(m.hits.frame) == 0 || s.list.Offset() == 0 {
				t.Fatal("setup did not publish a browsed frame")
			}
			selected, offset := s.list.CursorID(), s.list.Offset()
			m.conv.addUser("scrollable source")
			m.conv.startAssistant()
			m.conv.appendAssistant(strings.Repeat("underlying conversation\n\n", 100))
			m.refreshView()
			m.vp.SetYOffset(5)
			m.conversationView.observe(m.vp)
			if m.vp.YOffset() != 5 || m.vp.AtBottom() {
				t.Fatal("transcript fixture must be away from both scroll edges")
			}
			updated, cmd := m.Update(tea.MouseWheelMsg{Button: tc.button})
			m = updated.(Model)
			if cmd != nil || m.modal != s || m.vp.YOffset() != 5 {
				t.Fatalf("modal wheel: cmd=%t modal=%t parentOffset=%d, want same modal and parent offset 5", cmd != nil, m.modal == s, m.vp.YOffset())
			}
			if s.list.CursorID() != selected || s.list.Offset() != offset+tc.delta {
				t.Fatalf("routed wheel: selection=%q offset=%d, want selection=%q offset=%d", s.list.CursorID(), s.list.Offset(), selected, offset+tc.delta)
			}
			if len(m.hits.frame) != 0 || len(s.hitItems) != 0 || len(s.hitControls) != 0 {
				t.Fatal("routed wheel retained current-frame hits")
			}
		})
	}
}

func TestModelsSwitchDisclosureIsOneWarningLine(t *testing.T) {
	th := theme.New("aztec", theme.AztecPalette())
	picker := modelsState{filter: textinput.New(), deps: surfaceDeps{theme: th, keys: defaultKeys(), marks: defaultHelpKeys()}}
	got, _ := picker.Render(100, 30)

	if strings.Count(modelSwitchDisclosure, "\n") != 0 {
		t.Fatalf("disclosure must be one line, got %q", modelSwitchDisclosure)
	}
	if strings.Count(stripANSIstr(got), modelSwitchDisclosure) != 1 {
		t.Fatalf("rendered disclosure count = %d, want 1:\n%s", strings.Count(stripANSIstr(got), modelSwitchDisclosure), got)
	}
	if !strings.Contains(got, th.Style("warning").Render(modelSwitchDisclosure)) {
		t.Fatalf("disclosure must use warning style:\n%s", got)
	}
}

func TestModelsProviderStatusesUseErrorStyleAndSeparateModelRows(t *testing.T) {
	th := theme.New("aztec", theme.AztecPalette())
	model := client.ModelInfo{ProviderID: "openai", ID: "gpt-5", DisplayName: "GPT-5"}
	status := client.ProviderStatus{ProviderID: "toolhive", State: "unreachable"}
	picker := modelsState{
		catalog:  modelCatalog{models: []client.ModelInfo{model}, statuses: []client.ProviderStatus{status}},
		filtered: []client.ModelInfo{model},
		filter:   textinput.New(),
	}
	picker.deps = surfaceDeps{theme: th, keys: defaultKeys(), marks: defaultHelpKeys()}
	statusLine := providerStatusLine(status)
	got, _ := picker.Render(100, 30)

	if !strings.Contains(got, th.Style("errorText").Render(statusLine)) {
		t.Fatalf("provider status must use the error style:\n%s", got)
	}
	if strings.Contains(got, th.Style("muted").Render(statusLine)) {
		t.Fatalf("provider status must not use the muted style:\n%s", got)
	}
	plain := stripANSIstr(got)
	if !strings.Contains(plain, "openai · GPT-5") || !strings.Contains(plain, statusLine) {
		t.Fatalf("provider status and model rows must both render through the real surface:\n%s", plain)
	}

	withoutStatus := picker
	withoutStatus.catalog.statuses = nil
	withPrefix, withSuffix := modelsFixedLines(picker)
	withoutPrefix, withoutSuffix := modelsFixedLines(withoutStatus)
	if got, want := len(withPrefix)+len(withSuffix), len(withoutPrefix)+len(withoutSuffix)+2; got != want {
		t.Fatalf("actual chrome rows with status and separator = %d, want %d", got, want)
	}
	if len(withSuffix) < 2 || withSuffix[0] != "" || !strings.Contains(stripANSIstr(withSuffix[1]), statusLine) {
		t.Fatalf("provider status suffix does not begin with separator then status: %q", withSuffix)
	}
	picker.deps = surfaceDeps{keys: defaultKeys(), theme: th}
	prefix, suffix := modelsFixedLines(picker)
	_, _ = picker.Render(100, len(prefix)+len(suffix)+4)
	if picker.rowBudget != 4 {
		t.Fatalf("page budget = %d, want 4 after status separation", picker.rowBudget)
	}
}

func TestModelsSurfaceRenderOwnsCurrentPageBudget(t *testing.T) {
	models := make([]client.ModelInfo, 10)
	for i := range models {
		models[i] = client.ModelInfo{ProviderID: "p", ID: itoa3(i)}
	}
	s := &modelsState{
		view:     modelsPanel,
		catalog:  modelCatalog{models: models},
		filtered: models,
		deps:     surfaceDeps{keys: defaultKeys(), theme: theme.New("aztec", theme.AztecPalette())},
	}
	prefix, suffix := modelsFixedLines(*s)
	_, _ = s.Render(100, len(prefix)+len(suffix)+4)
	if s.rowBudget != 4 {
		t.Fatalf("page budget = %d, want Render-derived 4", s.rowBudget)
	}
	s.HandleKey(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if s.list.Cursor() != 3 {
		t.Fatalf("cursor after pgdown = %d, want first item after the effective 3-row window", s.list.Cursor())
	}
}

func TestModelsNoCacheLegendConsumesFixedChromeBudget(t *testing.T) {
	cached := client.ModelInfo{ProviderID: "anthropic", ID: "claude-opus", PromptCached: true}
	picker := modelsState{
		catalog:  modelCatalog{models: []client.ModelInfo{cached}},
		filtered: []client.ModelInfo{cached},
		filter:   textinput.New(),
		deps:     surfaceDeps{keys: defaultKeys(), marks: defaultHelpKeys(), theme: aztec()},
	}
	prefix, cachedSuffix := modelsFixedLines(picker)

	uncached := cached
	uncached.PromptCached = false
	picker.catalog.models, picker.filtered = []client.ModelInfo{uncached}, []client.ModelInfo{uncached}
	_, uncachedSuffix := modelsFixedLines(picker)
	if got, want := len(uncachedSuffix), len(cachedSuffix)+1; got != want {
		t.Fatalf("uncached fixed chrome rows = %d, want %d", got, want)
	}

	const cachedListBudget = 4
	out, _ := picker.Render(100, len(prefix)+len(cachedSuffix)+cachedListBudget)
	if picker.rowBudget != cachedListBudget-1 {
		t.Fatalf("uncached page budget = %d, want %d after legend chrome", picker.rowBudget, cachedListBudget-1)
	}
	if !strings.Contains(stripANSIstr(out), "no-cache = no prompt-cache breakpoint sent") {
		t.Fatalf("uncached fixed legend did not render:\n%s", stripANSIstr(out))
	}
}
