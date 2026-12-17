// Package modeldisplay provides canonical, terminal-safe formatting and
// width-aware truncation for provider/model/effort display tuples across
// mecatui surfaces (status line, welcome banner, session details/list, plan
// review, /models, /effort, and status receipts).
package modeldisplay

import (
	"cmp"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
)

const (
	// EffortAuto is the unambiguous display token when no concrete effort tier is
	// sent (auto / unset — the provider default applies).
	EffortAuto = "auto"
	// stepDownArrow joins requested and applied effort tiers when a model does
	// not accept the requested level (e.g. "xhigh→high" or "xhigh→auto").
	stepDownArrow = "→"

	// minModelCells is the fewest cells the provider/model part may be elided to
	// (one character plus the ellipsis) while the "(effort)" suffix stays intact.
	minModelCells = 2
)

// QualifiedID formats the canonical provider/model identity. Slashes inside
// model IDs (for example "anthropic/claude-sonnet-4" on openrouter) are
// preserved verbatim. When only one half is known, it is returned without a
// stray separator.
func QualifiedID(provider, model string) string {
	provider = cleanSingleLine(provider)
	model = cleanSingleLine(model)
	switch {
	case provider != "" && model != "":
		return provider + "/" + model
	case model != "":
		return model
	case provider != "":
		return provider
	default:
		return ""
	}
}

// EffortLabel formats a resolved session's reasoning-effort state unambiguously:
//
//   - active concrete tier: "low", "medium", "high", "xhigh", "max"
//   - unset / provider default: "auto"
//   - stepped down from requested tier: "<requested>→<applied>" (e.g.
//     "xhigh→high", or "xhigh→auto" when stepped down to provider default)
func EffortLabel(applied, requested string) string {
	applied = normalizeResolvedEffort(applied)
	requested = normalizeResolvedEffort(requested)
	eff := cmp.Or(applied, EffortAuto)
	if requested != "" && requested != applied {
		return requested + stepDownArrow + eff
	}
	return eff
}

// Tuple formats the full canonical "provider/model (effort)" tuple for a
// resolved session or target. Returns "" when neither provider nor model is
// known so callers never render a bare "(auto)" without an identity.
func Tuple(provider, model, applied, requested string) string {
	base := QualifiedID(provider, model)
	if base == "" {
		return ""
	}
	return base + " (" + EffortLabel(applied, requested) + ")"
}

// ElideTuple fits the resolved "provider/model (effort)" tuple within maxWidth
// display cells. When truncation is needed, it shortens the provider/model part
// first so the "(effort)" suffix stays intact whenever at least one character
// plus ellipsis fits alongside it; on extremely narrow widths it truncates the
// combined string cleanly.
func ElideTuple(provider, model, applied, requested string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	base := QualifiedID(provider, model)
	if base == "" {
		return ""
	}
	suffix := effortSuffix(applied, requested)
	full := base + suffix
	if ansi.StringWidth(full) <= maxWidth {
		return full
	}
	if avail := maxWidth - ansi.StringWidth(suffix); avail >= minModelCells {
		return ansi.Truncate(base, avail, "…") + suffix
	}
	return ansi.Truncate(full, maxWidth, "…")
}

// MinTupleWidth is the narrowest width at which ElideTuple still keeps the
// "(effort)" suffix intact: the suffix plus a minimally elided model prefix.
// Callers use it to decide whether to elide or fall back to plain truncation.
func MinTupleWidth(applied, requested string) int {
	return ansi.StringWidth(effortSuffix(applied, requested)) + minModelCells
}

func effortSuffix(applied, requested string) string {
	return " (" + EffortLabel(applied, requested) + ")"
}

// cleanSingleLine strips terminal controls before trimming whitespace so
// control-wrapped whitespace or control-only inputs canonicalize cleanly.
func cleanSingleLine(s string) string {
	return strings.TrimSpace(terminaltext.SanitizeSingleLine(s))
}

func normalizeResolvedEffort(value string) string {
	value = cleanSingleLine(value)
	if value == EffortAuto {
		return ""
	}
	return value
}
