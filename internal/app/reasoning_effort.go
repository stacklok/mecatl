package app

import (
	"context"
	"strings"

	"github.com/stacklok/mecatl/engine/port"
)

// The NEUTRAL reasoning-effort vocabulary. It is deliberately NOT a port enum:
// the loop never branches on effort semantics, and per-provider adapters map
// the neutral token to their own SDK enum. "auto" / "" mean UNSET at provider
// resolution time — do not send a reasoning-effort field at all (the provider's
// own default applies). Delegation tool schemas in engine/agent/modelrouter.go
// mirror the same closed 6-token set while keeping "auto" distinct from ""
// (omitted/inherit); TestDelegationEffortVocabularyMatchesApp pins parity.
const (
	effortAuto   = "auto"
	effortLow    = "low"
	effortMedium = "medium"
	effortHigh   = "high"
	effortXHigh  = "xhigh"
	effortMax    = "max"
)

// validReasoningEfforts is the closed neutral set. "auto" is a valid INPUT
// (meaning unset) but normalises to "" so downstream code has ONE unset sentinel.
var validReasoningEfforts = map[string]struct{}{
	effortAuto:   {},
	effortLow:    {},
	effortMedium: {},
	effortHigh:   {},
	effortXHigh:  {},
	effortMax:    {},
}

// NormalizeReasoningEffort validates and canonicalises a reasoning-effort token
// against the neutral vocabulary for composition + CLI folds. It trims +
// lowercases, treats "auto" and "" as UNSET (returns "", true), and returns
// ("", false) for any token outside the closed set — the caller treats false as
// "unset + WARN" (fail-soft: an unknown token must never produce a 400-causing
// wire param). Delegation tool-call arguments use engine/agent's sibling
// validator, which preserves "auto" as an explicit provider-default reset.
func NormalizeReasoningEffort(token string) (string, bool) {
	t := strings.ToLower(strings.TrimSpace(token))
	if t == "" || t == effortAuto {
		return "", true // unset
	}
	if _, ok := validReasoningEfforts[t]; !ok {
		return "", false // unknown → caller treats as unset + WARN
	}
	return t, true
}

// sessionEffort is a session's reasoning effort: the level it asks for, which is
// what it keeps, and the level its own model is sent, which is what it echoes.
// Other models the session's provider serves (subagents, slots, plan mode) are
// checked per request.
type sessionEffort struct {
	requested string
	applied   string
}

// sessionProviderOptionsForAlias wraps a session's provider so each request
// sends the session's requested effort only when its model accepts it, and
// returns the capability intersection for the session's model. Ordinary and
// agent-bound roots share it. A provider that can't re-mint (the mock, test
// seams) is returned unchanged: it can't apply an effort, and its echo follows
// the same per-model rule.
func sessionProviderOptionsForAlias(ctx context.Context, cfg Config, reg *providerRegistry, provider port.LLMProvider, providerID, model, requestedEffort, aliasEffort string) (port.LLMProvider, sessionEffort, port.ProviderCapabilities) {
	requested := resolveSessionEffortForAlias(ctx, cfg, requestedEffort, aliasEffort)
	if requested != "" {
		// Learn the model's levels before echoing them, so the echo and the
		// first request agree on a gateway that lists models on demand.
		awaitEffortLevels(ctx, reg, providerID, model)
	}
	caps := modelCapability(reg, providerID, model)
	entry, ok := reg.Lookup(providerID)
	if !ok || entry.remint == nil {
		return provider, sessionEffort{requested: requested, applied: reg.appliedEffortFor(providerID, model, requested)}, caps
	}
	wrapped := reg.newEffortProvider(entry, model, requested, capsAdapters(entry, caps))
	return wrapped, sessionEffort{requested: requested, applied: wrapped.appliedFor(ctx, model)}, caps
}

// effortOrAuto returns the alias effort a model-bearing target carries into the
// ladder. A target that names a model without an effort pins Auto ("auto"), so
// the model and its effort travel together and never inherit the top-level
// reasoning-effort: default, which applies only to models.default.
func effortOrAuto(effort string) string {
	if strings.TrimSpace(effort) == "" {
		return effortAuto
	}
	return effort
}

// resolveSessionEffort resolves the REQUESTED reasoning effort for a session
// without an active alias effort.
func resolveSessionEffort(ctx context.Context, cfg Config, sessionEffort string) string {
	return resolveSessionEffortForAlias(ctx, cfg, sessionEffort, "")
}

// resolveSessionEffortForAlias resolves the REQUESTED reasoning effort for a
// session ("" for Auto) under the full precedence ladder:
//  1. explicit per-session selector (CreateSession.reasoning_effort / /effort)
//  2. CLI --reasoning-effort (cfg.ReasoningEffortFlagSet)
//  3. active alias effort (models.slots.plan in plan mode, else models.default /
//     --model / --default-model / agent-def alias; "auto" explicitly pins Auto,
//     which a slot, root or selector that names a model without an effort does)
//  4. top-level operator settings.yaml reasoning-effort: (deprecated; reached
//     only when models.default sets no effort)
//  5. Auto ("")
//
// An invalid per-session token WARNs and falls through; an invalid operator
// default normalises to unset with a WARN. nil-safe on diag (cfg.diag() is
// never nil).
func resolveSessionEffortForAlias(ctx context.Context, cfg Config, sessionEffort, aliasEffort string) string {
	diag := cfg.diag()
	if strings.TrimSpace(sessionEffort) != "" {
		norm, ok := NormalizeReasoningEffort(sessionEffort)
		if !ok {
			diag.Log(ctx, port.LevelWarn,
				"reasoning-effort: ignoring unknown per-session value; using the operator default",
				"value", strings.TrimSpace(sessionEffort))
			// fall through to the operator default
		} else {
			return norm
		}
	}
	if cfg.ReasoningEffortFlagSet {
		return normalizeOperatorEffort(ctx, diag, cfg.ReasoningEffort)
	}
	if strings.TrimSpace(aliasEffort) != "" {
		if norm, ok := NormalizeReasoningEffort(aliasEffort); ok {
			return norm
		}
	}
	return normalizeOperatorEffort(ctx, diag, cfg.ReasoningEffort)
}

// warnDeprecatedOperatorEffort narrates, once at startup, that the top-level
// settings.yaml reasoning-effort: key is deprecated. It now sets only the effort
// of models.default when that alias sets none; the alias's own effort replaces it.
// A --reasoning-effort flag is not the deprecated key, so it never warns.
func warnDeprecatedOperatorEffort(ctx context.Context, cfg Config) {
	if cfg.ReasoningEffortFlagSet || strings.TrimSpace(cfg.ReasoningEffort) == "" {
		return
	}
	cfg.diag().Log(ctx, port.LevelWarn,
		"reasoning-effort: the top-level settings.yaml reasoning-effort: key is deprecated and applies only to models.default when its alias sets no effort; set effort on the models.default alias instead",
		"value", strings.TrimSpace(cfg.ReasoningEffort))
}

func normalizeOperatorEffort(ctx context.Context, diag port.Diagnostics, value string) string {
	norm, ok := NormalizeReasoningEffort(value)
	if !ok {
		diag.Log(ctx, port.LevelWarn,
			"reasoning-effort: ignoring unknown operator default; using provider default (unset)",
			"value", strings.TrimSpace(value))
		return ""
	}
	return norm
}
