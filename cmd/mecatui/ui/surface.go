package ui

// surface.go is the ONE file the issue #555 Phase-2 surface interface owns: the
// `surface` interface an overlay implements (Render/HandleKey/HandleMsg/
// HandleWheel/Close) plus the shared `surfaceDeps` collaborator struct and
// the (m *Model).surfaceDeps() builder. Migrating an overlay (soul is the proof)
// touches this file for the interface and its own file for the state/behaviour;
// the Model-side routing (view/update/builtins/selection) is the thin registration
// point. The structural gate (surface_arch_test.go) confines surface/soul
// vocabulary to surface.go + the surface's own file. Dependencies are held on the
// surface state at Open; a surface non-Render method with a deps parameter is
// archived-past design.

import (
	"context"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/cmd/mecatui/theme"
)

// surface is an overlay that owns the conversation region while open: it
// renders a body, consumes keys/wheel/msgs, and holds its teardown. The Model
// holds at most ONE (the modal surface field); nil-vs-set IS the active
// predicate. Implemented by state structs on POINTER receivers strictly so the
// Model can call them on the single instance the interface value holds and
// mutate it in place — no copy-back ceremony. Intent transfer is synchronous in
// the same Tea Update, while returned tea.Cmd work remains asynchronous. A
// surface that returns handled=false must not return meaningful command work.
// GEOMETRY (immediate-mode, the ImGui discipline): geometry flows through
// Render on EVERY frame — there is NO resize event. A surface sizes itself
// from the offered width/height args inline on every call and MUST NOT center
// its own output. Geometry-dependent view state is re-derived at the TOP of
// Render from the fresh args (marked `// view cache:` on the struct), so it
// can never be stale and needs no event. Parents place, surfaces size. Region
// coordinates are frame-relative; the parent maps input through the rendered
// content origin before hit-testing them.
type surface interface {
	// Render is the size QUERY: returns the center-ready body and the regions
	// it built in the SAME layout pass, given the offered geometry. The surface
	// sizes itself from the width/height inline on EVERY call and MUST NOT
	// center its own output. Regions are frame-relative; the parent maps
	// pointer input through its rendered content origin before hit-testing
	// them. nil regions = not clickable.
	Render(width, height int) (body string, regions []ClickableRegion)

	// HandleKey consumes or passes a key press. handled=true means the surface
	// swallowed it (idle input never sees it). Close is driven INSIDE HandleKey
	// (esc self-closes): the returned closed flag tells the Model to tear the
	// surface down.
	HandleKey(msg tea.KeyPressMsg) (cmd tea.Cmd, handled bool, closed bool)

	// HandleMsg consumes or passes asynchronous messages and parent-translated
	// surface hits. The Model routes RPC results, timers, and notices through the
	// open modal before its own generic reducer, so the surface owns its RPC-backed
	// state and can be created dynamically at Open with no pre-declared Model field.
	// The surface consumes (handled), kills (closed), or passes (handled=false); on
	// closed the Model tears the surface down, exactly as the HandleKey closed path.
	HandleMsg(msg tea.Msg) (cmd tea.Cmd, handled bool, closed bool)

	// HandleWheel returns handled=true when the surface handled the event. The
	// parent consumes every wheel event while a modal is open, including an
	// unhandled surface response, so the conversation never receives it.
	HandleWheel(msg tea.MouseWheelMsg) (cmd tea.Cmd, handled bool)

	// Close tears the surface down; teardown is surface-authored. RPC results
	// that arrive after close are dropped at the reducer. A surface with
	// nothing to release implements an empty body.
	Close()
}

// surfaceInputMsg marks asynchronous widget input (including private clipboard
// receipts) that needs the same fresh geometry offer as keys and paste. Ownership
// and stale-input rejection remain with the receiving surface.
type surfaceInputMsg interface {
	isSurfaceInputMsg()
}

// modalPlacement controls how the Model places a modal body. Surfaces that do
// not implement modalPlacementSource use the card default.
type modalPlacement uint8

const (
	modalPlacementCard modalPlacement = iota
	modalPlacementFill
)

// modalPlacementSource is an optional surface capability for modal bodies that
// fill the conversation region instead of appearing in a centered card.
type modalPlacementSource interface {
	modalPlacement() modalPlacement
}

// runCompletionSurface is an opt-in lifetime capability for read-only snapshots.
// It applies only to a normal run result, never session/connection teardown.
type runCompletionSurface interface {
	survivesRunCompletion() bool
}

// modalMaxOuterWidthSource caps a parent-framed card without moving framing or
// centering responsibility into the surface.
type modalMaxOuterWidthSource interface {
	modalMaxOuterWidth() int
}

// modalFrameSource lets a surface select an unframed compact rendering after it
// has measured the current offer. The parent still owns placement.
type modalFrameSource interface {
	modalFrame() bool
}

// surfaceIntent is a sealed, one-shot request from a surface to the Model.
// A surface clears its intent while taking it. After a handled surface event,
// the Model applies the intent immediately and before generic close handling;
// applying it never re-enters the Tea loop.
type surfaceIntent interface {
	isSurfaceIntent()
}

// surfaceIntentSource is implemented by surfaces that need to request a
// Model-owned effect after handling an event.
type surfaceIntentSource interface {
	takeSurfaceIntent() surfaceIntent
}

// surfaceDeps is the SHARED ambient base every surface may reach, built at Open
// by (m *Model).surfaceDeps() and held on the surface state as its deps field.
// They are captured at Open; surface-specific immutable inputs (lifecycle clients,
// epoch mints) live beside deps on the surface state.
type surfaceDeps struct {
	theme theme.Theme
	keys  keyMap              // for key.Matches
	marks helpKeys            // render hints (helpKeyMarkings)
	caps  client.Capabilities // capability-gated copy
	ctx   context.Context     // the parent context for the surface's RPC cmd builders
	hits  hitIDAllocator      // Model-owned frame-scoped opaque hit IDs
}

// surfaceDeps builds the surface's shared ambient base from the live Model. It
// is a POINTER receiver so it can safely seed a surface held through Model's
// value copies; callers take &m at the Open transition.
func (m *Model) surfaceDeps() surfaceDeps {
	return surfaceDeps{
		theme: m.deps.Theme,
		keys:  m.keys,
		marks: m.helpKeyMarkings(),
		caps:  m.caps,
		ctx:   m.deps.Ctx,
		hits:  m.hits,
	}
}

// closeModal tears down the currently open surface and its frame-owned interaction
// state. Lifecycle callers remain responsible for phase, focus, spinner, and status.
func (m *Model) closeModal() {
	if m.modal != nil {
		switch s := m.modal.(type) {
		case *skillsState:
			m.skillsEpoch = max(m.skillsEpoch, s.learnedRequestID, s.externalRequestID)
		case *sessionsState:
			m.sessionsTranscriptRequestToken = max(m.sessionsTranscriptRequestToken, s.transcriptSurfaceRequestToken)
			m.sessionsPageRequestToken = max(m.sessionsPageRequestToken, s.pageRequestToken)
		case *userModelState:
			m.userModelRequestToken = max(m.userModelRequestToken, s.generation)
		case *modelsState:
			m.modelCatalogRequestToken = max(m.modelCatalogRequestToken, s.requestToken)
		}
		m.modal.Close()
		m.modal = nil
	}
	m.hits.clear()
	m.metrics.clear()
}

// setResolvedSessionModel applies server-authoritative model information. A model-ID
// or provider change replaces the complete identity and updates an open plan
// review; a same-model update raises the known context window and refreshes the
// effort and explicit-override fields when the incoming update carries a concrete
// model identity.
func (m *Model) setResolvedSessionModel(resolved client.ResolvedModel) (changed bool) {
	prev := m.resolvedSessionModel
	if resolved.ModelID != "" &&
		(resolved.ModelID != prev.ModelID || (resolved.ProviderID != "" && resolved.ProviderID != prev.ProviderID)) {
		m.resolvedSessionModel = resolved
		changed = true
	} else {
		if resolved.ContextWindow > m.resolvedSessionModel.ContextWindow {
			m.resolvedSessionModel.ContextWindow = resolved.ContextWindow
			changed = true
		}
		if resolved.ModelID != "" &&
			(resolved.ReasoningEffort != prev.ReasoningEffort ||
				resolved.RequestedReasoningEffort != prev.RequestedReasoningEffort ||
				resolved.OverrideProviderID != prev.OverrideProviderID ||
				resolved.OverrideModelID != prev.OverrideModelID ||
				resolved.OverrideReasoningEffort != prev.OverrideReasoningEffort) {
			m.resolvedSessionModel.ReasoningEffort = resolved.ReasoningEffort
			m.resolvedSessionModel.RequestedReasoningEffort = resolved.RequestedReasoningEffort
			m.resolvedSessionModel.OverrideProviderID = resolved.OverrideProviderID
			m.resolvedSessionModel.OverrideModelID = resolved.OverrideModelID
			m.resolvedSessionModel.OverrideReasoningEffort = resolved.OverrideReasoningEffort
			changed = true
		}
	}
	if changed {
		m.syncOpenSurfacesResolvedModel()
	}
	return changed
}

// resolvedModelObserver is an optional surface hook invoked when the active
// session's resolved model changes while the modal is open. Surfaces that also
// depend on Model-owned catalog/provenance state still refresh via their
// catalog-aware helpers below.
type resolvedModelObserver interface {
	onResolvedModelChanged(resolved client.ResolvedModel)
}

// syncOpenSurfacesResolvedModel propagates an updated resolved session model to
// any open modal surface that displays the active session's model tuple.
func (m *Model) syncOpenSurfacesResolvedModel() {
	if obs, ok := m.modal.(resolvedModelObserver); ok {
		obs.onResolvedModelChanged(m.resolvedSessionModel)
	}
	m.refreshOpenModels()
	m.refreshOpenEffort()
}

func (m *Model) renderModalSurface() string {
	placement := modalPlacementCard
	if source, ok := m.modal.(modalPlacementSource); ok {
		placement = source.modalPlacement()
	}
	top := convTopRow(*m)
	if top < 0 {
		m.hits.clear()
		m.metrics.clear()
	}
	bodyW, bodyH := m.width, m.vp.Height()
	// relayout preserves the viewport at zero terminal height; it is not a modal offer.
	if m.height <= 0 || bodyW <= 0 || bodyH <= 0 {
		m.modal.Render(0, 0)
		m.hits.clear()
		m.metrics.clear()
		return ""
	}
	if placement == modalPlacementFill {
		body, regions := m.modal.Render(bodyW, bodyH)
		if top >= 0 {
			bounds := cellRect{x0: 0, x1: bodyW, y0: top, y1: top + bodyH}
			m.hits.replace(regions)
			*m.metrics = renderedSurfaceMetrics{
				outerBounds: bounds, contentBounds: bounds, contentOrigin: cellPoint{x: 0, y: top},
			}
		}
		return body
	}

	style := m.deps.Theme.Style("askCard")
	outerW := bodyW
	if source, ok := m.modal.(modalMaxOuterWidthSource); ok {
		outerW = min(outerW, source.modalMaxOuterWidth())
	}
	contentW := max(0, outerW-style.GetHorizontalFrameSize())
	contentH := max(0, bodyH-style.GetVerticalFrameSize())
	offerW, offerH := contentW, contentH
	_, responsive := m.modal.(modalFrameSource)
	forceCompact := responsive && (contentW <= 0 || contentH <= 0)
	if forceCompact {
		offerW, offerH = max(1, bodyW), 1
	} else if responsive {
		offerW, offerH = max(1, offerW), max(1, offerH)
	}
	body, regions := m.modal.Render(offerW, offerH)
	framed := true
	if source, ok := m.modal.(modalFrameSource); ok {
		framed = source.modalFrame()
	}
	if forceCompact {
		framed = false
	}
	if !framed {
		body = ansi.Cut(body, 0, bodyW) + "\x1b[0m"
		placed := lipgloss.Place(bodyW, bodyH, lipgloss.Center, lipgloss.Center, body)
		if top >= 0 {
			x, y := centeredCardOrigin(lipgloss.Width(body), lipgloss.Height(body), bodyW, bodyH)
			bounds := cellRect{x0: x, x1: x + lipgloss.Width(body), y0: top + y, y1: top + y + lipgloss.Height(body)}
			m.hits.replace(regions)
			*m.metrics = renderedSurfaceMetrics{outerBounds: bounds, contentBounds: bounds, contentOrigin: cellPoint{x: x, y: top + y}}
		}
		return placed
	}
	card := style.Render(body)
	if _, capped := m.modal.(modalMaxOuterWidthSource); capped {
		card = style.Render(lipgloss.NewStyle().Width(contentW).Render(body))
	}
	if top < 0 {
		return lipgloss.Place(bodyW, bodyH, lipgloss.Center, lipgloss.Center, card)
	}
	cardX, cardY := centeredCardOrigin(lipgloss.Width(card), lipgloss.Height(card), bodyW, bodyH)
	origin := cellPoint{
		x: cardX + style.GetBorderLeftSize() + style.GetPaddingLeft(),
		y: top + cardY + style.GetBorderTopSize() + style.GetPaddingTop(),
	}
	m.hits.replace(regions)
	*m.metrics = renderedSurfaceMetrics{
		outerBounds:   cellRect{x0: cardX, x1: cardX + lipgloss.Width(card), y0: top + cardY, y1: top + cardY + lipgloss.Height(card)},
		contentBounds: cellRect{x0: origin.x, x1: origin.x + contentW, y0: origin.y, y1: origin.y + contentH},
		contentOrigin: origin,
	}
	return lipgloss.Place(bodyW, bodyH, lipgloss.Center, lipgloss.Center, card)
}

// dispatchSurfaceHit converts global mouse coordinates through the current
// parent-owned surface metrics, then routes only a current local region.
func (m Model) dispatchSurfaceHit(x, y int) (tea.Model, tea.Cmd, bool) {
	if m.modal == nil {
		return m, nil, false
	}
	localX, localY := m.metrics.globalToLocal(x, y)
	hit, ok := m.hits.at(localX, localY)
	if !ok {
		return m, nil, false
	}
	mm, cmd, _ := m.dispatchSurfaceMsg(surfaceHitMsg{
		ID: hit.id,
		X:  localX - hit.rect.x0,
		Y:  localY - hit.rect.y0,
	})
	return mm, cmd, true
}
